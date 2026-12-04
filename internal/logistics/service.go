package logistics

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"html"
	"io"
	"log/slog"
	"net/http"
	"strings"
	"time"

	"github.com/go-chi/chi/v5"
	"github.com/omni/ride/internal/notify"
	"github.com/omni/ride/internal/ondc"
	"github.com/omni/ride/internal/platform/config"
	"github.com/omni/ride/internal/platform/db"
	"github.com/omni/ride/internal/platform/jobs"
	"github.com/omni/ride/internal/platform/maps"
)

const (
	jobProcess   = "logistics_process"
	jobPush      = "logistics_push"
	jobExpire    = "logistics_expire"
	assignWithin = 10 * time.Minute
	maxBody      = 1 << 20
	signSkew     = 30 * time.Second
	outboundTTL  = 5 * time.Minute
)

type Service struct {
	cfg       config.Logistics
	pool      *db.Pool
	maps      *maps.Client
	queue     *jobs.Queue
	keys      *ondc.Keys
	registry  *ondc.Registry
	challenge *ondc.Challenge
	http      *http.Client
	now       func() time.Time
	notify    *notify.Service
	appURL    string
}

type Deps struct {
	Config config.Logistics
	Pool   *db.Pool
	Maps   *maps.Client
	Queue  *jobs.Queue
	Now    func() time.Time
	Notify *notify.Service
	AppURL string
}

func New(d Deps) (*Service, error) {
	c := d.Config
	keys, err := ondc.NewKeys(c.SubscriberID, c.UniqueKeyID, c.SigningPrivateKey, c.SigningPublicKey)
	if err != nil {
		return nil, err
	}
	s := &Service{
		cfg: c, pool: d.Pool, maps: d.Maps, queue: d.Queue, keys: keys, now: d.Now,
		registry: ondc.NewRegistry(c.RegistryURL, "IND", domain, keys),
		http:     &http.Client{Timeout: 10 * time.Second},
		notify:   d.Notify, appURL: d.AppURL,
	}
	if s.now == nil {
		s.now = time.Now
	}
	if c.EncryptionPrivate != "" && c.NetworkPublicKey != "" {
		if s.challenge, err = ondc.NewChallenge(c.EncryptionPrivate, c.NetworkPublicKey); err != nil {
			return nil, err
		}
	}
	d.Queue.Register(jobProcess, s.process)
	d.Queue.Register(jobPush, s.push)
	d.Queue.Register(jobExpire, s.expire)
	d.Queue.Register(jobIssuePush, s.pushIssue)
	d.Queue.Register(jobObserve, s.pushObservation)
	d.Queue.Register(jobRecon, s.answerRecon)
	d.Queue.Register(jobDesk, s.runDesk)
	return s, nil
}

func (s *Service) Mount(r chi.Router) {
	for _, action := range []string{"search", "init", "confirm", "status", "track", "cancel", "update", "issue", "issue_status"} {
		r.Post("/"+action, s.observed(action, s.inbound(action)))
	}
	r.Post("/on_subscribe", s.onSubscribe)
}

// SiteVerification is the page the ONDC registry reads to confirm we own the subscriber domain:
// the request id from the portal, signed with our signing key.
func (s *Service) SiteVerification(w http.ResponseWriter, _ *http.Request) {
	if s.cfg.SiteRequestID == "" {
		http.NotFound(w, nil)
		return
	}
	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	_, _ = fmt.Fprintf(w, `<html><head><meta name="ondc-site-verification" content="%s" /></head><body>ONDC Site Verification Page</body></html>`,
		html.EscapeString(s.keys.SignRequestID(s.cfg.SiteRequestID)))
}

func writeJSON(w http.ResponseWriter, status int, body any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(body)
}

func ackBody(status string) map[string]any {
	return map[string]any{"message": map[string]any{"ack": map[string]string{"status": status}}}
}

func nack(w http.ResponseWriter, status int, kind, code, message string) {
	body := ackBody("NACK")
	body["error"] = map[string]string{"type": kind, "code": code, "message": message}
	writeJSON(w, status, body)
}

func (s *Service) onSubscribe(w http.ResponseWriter, r *http.Request) {
	var body struct {
		Challenge string `json:"challenge"`
	}
	if s.challenge == nil || json.NewDecoder(http.MaxBytesReader(w, r.Body, maxBody)).Decode(&body) != nil {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "cannot answer challenge"})
		return
	}
	answer, err := s.challenge.Answer(body.Challenge)
	if err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "could not decrypt challenge"})
		return
	}
	writeJSON(w, http.StatusOK, map[string]string{"answer": answer})
}

type envelope struct {
	Context requestContext  `json:"context"`
	Message json.RawMessage `json:"message"`
}

// inbound authenticates a request, records it once and queues the answer, which is sent as an on_* call.
func (s *Service) inbound(action string) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		ctx := r.Context()
		body, err := io.ReadAll(http.MaxBytesReader(w, r.Body, maxBody))
		var env envelope
		if err != nil || json.Unmarshal(body, &env) != nil {
			nack(w, http.StatusBadRequest, "JSON-SCHEMA-ERROR", codeBadRequest, "body is not valid JSON")
			return
		}
		c := env.Context
		// Complaints may carry the IGM version instead of the delivery contract's.
		versionOK := c.CoreVersion == coreVersion || isIssueAction(action) && c.CoreVersion == igmCoreVersion
		if c.Domain != domain || c.Action != action || !versionOK ||
			c.BapID == "" || c.BapURI == "" || c.TransactionID == "" || c.MessageID == "" ||
			(c.BppID != "" && c.BppID != s.cfg.SubscriberID) {
			nack(w, http.StatusBadRequest, "CONTEXT-ERROR", codeBadRequest, "invalid context")
			return
		}
		sent, err := time.Parse(time.RFC3339Nano, c.Timestamp)
		if age := s.now().Sub(sent); err != nil || age > 5*time.Minute || age < -signSkew {
			nack(w, http.StatusBadRequest, "CONTEXT-ERROR", codeBadRequest, "context.timestamp is outside the allowed window")
			return
		}
		if err := s.authenticate(ctx, r, body, c.BapID); err != nil {
			slog.Warn("logistics request refused", "bap", c.BapID, "action", action, "err", err)
			nack(w, http.StatusUnauthorized, "CONTEXT-ERROR", "10001", "signature could not be verified")
			return
		}
		inserted, err := s.pool.Exec(ctx, `
			INSERT INTO ondc_messages (transaction_id, message_id, bap_id, direction, action, payload, signature_valid)
			VALUES ($1, $2, $3, 'in', $4, $5, true) ON CONFLICT DO NOTHING`, c.TransactionID, c.MessageID, c.BapID, action, body)
		if err == nil && inserted.RowsAffected() == 1 {
			// Answer a moment later so the buyer app has recorded our ACK before the on_* call arrives.
			err = s.queue.Enqueue(ctx, jobProcess, json.RawMessage(body), jobs.Options{MaxAttempts: 8, RunAt: time.Now().Add(2 * time.Second)})
		}
		if err != nil {
			slog.Error("logistics accept", "err", err)
			nack(w, http.StatusInternalServerError, "CORE-ERROR", codeBadRequest, "could not accept the request")
			return
		}
		writeJSON(w, http.StatusOK, ackBody("ACK"))
	}
}

func (s *Service) authenticate(ctx context.Context, r *http.Request, body []byte, bapID string) error {
	auth, err := ondc.ParseAuthorization(r.Header.Get("Authorization"))
	if err != nil {
		return err
	}
	if auth.SubscriberID != bapID {
		return fmt.Errorf("signature subscriber does not match context.bap_id")
	}
	pub, err := s.registry.SigningKey(ctx, auth.SubscriberID, auth.UniqueKeyID, "BAP")
	if err != nil {
		return err
	}
	return ondc.VerifySignature(auth, body, pub, s.now(), signSkew)
}

type refusal struct{ code, message string }

func (e *refusal) Error() string { return e.message }

func refuse(code, message string) error { return &refusal{code, message} }

func (s *Service) process(ctx context.Context, raw json.RawMessage) error {
	var env envelope
	if json.Unmarshal(raw, &env) != nil {
		return nil
	}
	c := env.Context
	var message map[string]any
	var err error
	switch c.Action {
	case "search":
		message, err = s.search(ctx, env)
	case "init":
		message, err = s.initOrder(ctx, env)
	case "confirm":
		message, err = s.confirm(ctx, env)
	case "status":
		message, err = s.status(ctx, env)
	case "track":
		message, err = s.track(ctx, env)
	case "cancel":
		message, err = s.cancel(ctx, env)
	case "update":
		message, err = s.update(ctx, env)
	case "issue":
		message, err = s.issue(ctx, env)
	case "issue_status":
		message, err = s.issueStatus(ctx, env)
	default:
		return nil
	}

	reply := c
	reply.Action = "on_" + c.Action
	reply.BppID, reply.BppURI = s.cfg.SubscriberID, s.cfg.SubscriberURL
	reply.Timestamp = s.now().UTC().Format("2006-01-02T15:04:05.000Z")
	reply.TTL = ""
	// Complaint replies must carry a ttl; delivery replies do not.
	if isIssueAction(c.Action) {
		reply.TTL = "PT30S"
	}
	body := map[string]any{"context": reply}

	var refused *refusal
	switch {
	case errors.As(err, &refused):
		// A search we cannot serve is simply not answered.
		if c.Action == "search" {
			slog.Info("logistics search not served", "bap", c.BapID, "reason", refused.message)
			return nil
		}
		body["error"] = map[string]string{"type": "DOMAIN-ERROR", "code": refused.code, "message": refused.message}
	case err != nil:
		return err
	case message == nil:
		return nil
	default:
		trimTags(message, reply.Action)
		body["message"] = message
	}
	return s.send(ctx, c, reply.Action, body)
}

func (s *Service) send(ctx context.Context, c requestContext, action string, body map[string]any) error {
	raw, err := json.Marshal(body)
	if err != nil {
		return err
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, strings.TrimRight(c.BapURI, "/")+"/"+action, bytes.NewReader(raw))
	if err != nil {
		return err
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Authorization", s.keys.AuthorizationHeader(raw, s.now(), outboundTTL))
	status := 0
	var answer []byte
	resp, err := s.http.Do(req)
	if err == nil {
		status = resp.StatusCode
		answer, _ = io.ReadAll(io.LimitReader(resp.Body, 64<<10))
		_ = resp.Body.Close()
	}
	logged := map[string]any{"context": body["context"], "message": body["message"]}
	if e, ok := body["error"]; ok {
		logged["error"] = e
	}
	switch {
	case err != nil:
		logged["error"] = techError(0, err.Error())
	case status >= 400 && len(answer) == 0:
		logged["error"] = techError(status, http.StatusText(status))
	}
	s.observe(ctx, action, logged)
	if err == nil {
		s.observe(ctx, action+"_response", syncReply(body["context"], answer))
	}
	if _, logErr := s.pool.Exec(context.WithoutCancel(ctx), `
		INSERT INTO ondc_messages (transaction_id, message_id, bap_id, direction, action, payload, http_status)
		VALUES ($1, $2, $3, 'out', $4, $5, $6)`, c.TransactionID, c.MessageID, c.BapID, action, raw, status); logErr != nil {
		slog.Warn("logistics audit log", "err", logErr)
	}
	switch {
	case err != nil:
		return fmt.Errorf("deliver %s to %s: %w", action, c.BapID, err)
	case status >= 500 || status == http.StatusTooManyRequests:
		return fmt.Errorf("%s answered %s with %d", c.BapID, action, status)
	case status >= 400:
		slog.Warn("logistics callback rejected", "bap", c.BapID, "action", action, "status", status)
	}
	return nil
}
