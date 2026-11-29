package ondc

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"slices"
	"strings"
	"time"

	"github.com/go-chi/chi/v5"
	"github.com/google/uuid"
	"github.com/omni/ride/internal/fare"
	"github.com/omni/ride/internal/matching"
	"github.com/omni/ride/internal/partner"
	"github.com/omni/ride/internal/platform/cache"
	"github.com/omni/ride/internal/platform/config"
	"github.com/omni/ride/internal/platform/db"
	"github.com/omni/ride/internal/platform/geo"
	"github.com/omni/ride/internal/platform/jobs"
	"github.com/omni/ride/internal/presence"
	"github.com/omni/ride/internal/rides"
)

const (
	JobProcess    = "ondc_process"
	JobPushStatus = "ondc_push_status"

	maxBody       = 1 << 20
	signatureSkew = 30 * time.Second
	outboundTTL   = 5 * time.Minute
	quoteTTL      = 5 * time.Minute
	externalSrc   = "ondc"
)

type Service struct {
	cfg       config.ONDC
	appURL    string
	pool      *db.Pool
	cache     *cache.Cache
	keys      *Keys
	registry  *Registry
	challenge *Challenge
	fare      *fare.Service
	rides     *rides.Service
	presence  *presence.Store
	queue     *jobs.Queue
	http      *http.Client
}

type Deps struct {
	Config   config.ONDC
	AppURL   string
	Pool     *db.Pool
	Cache    *cache.Cache
	Fare     *fare.Service
	Rides    *rides.Service
	Presence *presence.Store
	Queue    *jobs.Queue
}

func New(d Deps) (*Service, error) {
	keys, err := NewKeys(d.Config.SubscriberID, d.Config.UniqueKeyID, d.Config.SigningPrivateKey, d.Config.SigningPublicKey)
	if err != nil {
		return nil, err
	}
	s := &Service{
		cfg: d.Config, appURL: d.AppURL, pool: d.Pool, cache: d.Cache, keys: keys,
		registry: NewRegistry(d.Config.RegistryURL, d.Config.CountryCode, d.Config.Domain, keys),
		fare:     d.Fare, rides: d.Rides, presence: d.Presence, queue: d.Queue,
		http: &http.Client{Timeout: 10 * time.Second},
	}
	if d.Config.EncryptionPrivate != "" && d.Config.ONDCPublicKey != "" {
		if s.challenge, err = NewChallenge(d.Config.EncryptionPrivate, d.Config.ONDCPublicKey); err != nil {
			return nil, err
		}
	}
	d.Queue.Register(JobProcess, s.process)
	d.Queue.Register(JobPushStatus, s.pushStatus)
	d.Rides.AddSink(s)
	return s, nil
}

func (s *Service) Mount(r chi.Router) {
	for _, action := range actions {
		r.Post("/"+action, s.inbound(action))
	}
	r.Post("/on_subscribe", s.onSubscribe)
}

func (s *Service) SiteVerification(w http.ResponseWriter, _ *http.Request) {
	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	fmt.Fprintf(w, `<html><head><meta name="ondc-site-verification" content="%s" /></head><body>ONDC Site Verification Page</body></html>`,
		s.cfg.SiteVerification)
}

func writeJSON(w http.ResponseWriter, status int, body any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(body)
}

func (s *Service) onSubscribe(w http.ResponseWriter, r *http.Request) {
	if s.challenge == nil {
		writeJSON(w, http.StatusServiceUnavailable, map[string]string{"error": "subscription keys are not configured"})
		return
	}
	var body struct {
		SubscriberID string `json:"subscriber_id"`
		Challenge    string `json:"challenge"`
	}
	if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, maxBody)).Decode(&body); err != nil || body.Challenge == "" {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "challenge is required"})
		return
	}
	answer, err := s.challenge.Answer(body.Challenge)
	if err != nil {
		slog.Warn("ondc challenge failed", "err", err)
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "could not decrypt challenge"})
		return
	}
	writeJSON(w, http.StatusOK, map[string]string{"answer": answer})
}

// inbound authenticates a network request, records it once, and answers with an ACK. The real answer
// travels back asynchronously as an on_* call from a worker.
func (s *Service) inbound(action string) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		ctx := r.Context()
		body, err := io.ReadAll(http.MaxBytesReader(w, r.Body, maxBody))
		if err != nil {
			writeJSON(w, http.StatusBadRequest, nack(errTypeContext, errCodeBadRequest, "unreadable body"))
			return
		}

		var env Envelope
		if err := json.Unmarshal(body, &env); err != nil {
			writeJSON(w, http.StatusBadRequest, nack(errTypeContext, errCodeBadRequest, "body is not valid JSON"))
			return
		}
		c := &env.Context
		if err := c.Validate(action, s.cfg.Domain); err != nil {
			writeJSON(w, http.StatusBadRequest, nack(errTypeContext, errCodeBadRequest, err.Error()))
			return
		}
		if c.BppID != "" && c.BppID != s.cfg.SubscriberID {
			writeJSON(w, http.StatusBadRequest, nack(errTypeContext, errCodeBadRequest, "request is addressed to another participant"))
			return
		}
		if !c.Fresh(time.Now()) {
			writeJSON(w, http.StatusBadRequest, nack(errTypeContext, errCodeBadRequest, "context.timestamp is outside the allowed window"))
			return
		}

		valid, reason := s.authenticate(ctx, r, body, c.BapID)
		s.recordInbound(ctx, c, action, body, valid)
		if !valid {
			writeJSON(w, http.StatusUnauthorized, nack(errTypeContext, errCodeInvalidSignature, reason))
			return
		}

		fresh, err := s.markReceived(ctx, c, action)
		if err != nil {
			slog.Error("ondc record message", "err", err)
			writeJSON(w, http.StatusInternalServerError, nack(errTypeCore, errCodeInternal, "could not accept the request"))
			return
		}
		if fresh {
			if err := s.queue.Enqueue(ctx, JobProcess, processJob{Envelope: body}, jobs.Options{MaxAttempts: 8}); err != nil {
				slog.Error("ondc enqueue", "err", err)
				writeJSON(w, http.StatusInternalServerError, nack(errTypeCore, errCodeInternal, "could not accept the request"))
				return
			}
		}
		writeJSON(w, http.StatusOK, ack())
	}
}

func (s *Service) authenticate(ctx context.Context, r *http.Request, body []byte, bapID string) (bool, string) {
	auth, err := ParseAuthorization(r.Header.Get("Authorization"))
	if err != nil {
		return false, err.Error()
	}
	if auth.SubscriberID != bapID {
		return false, "signature subscriber does not match context.bap_id"
	}
	pub, err := s.registry.SigningKey(ctx, auth.SubscriberID, auth.UniqueKeyID, "BAP")
	if err != nil {
		slog.Warn("ondc registry lookup", "subscriber", auth.SubscriberID, "err", err)
		return false, "sender could not be verified against the registry"
	}
	if err := VerifySignature(auth, body, pub, time.Now(), signatureSkew); err != nil {
		return false, err.Error()
	}
	return true, ""
}

func (s *Service) recordInbound(ctx context.Context, c *Context, action string, body []byte, valid bool) {
	_, err := s.pool.Exec(ctx, `
		INSERT INTO ondc_messages (transaction_id, message_id, bap_id, direction, action, payload, signature_valid)
		VALUES ($1, $2, $3, 'in_raw', $4, $5, $6)`, c.TransactionID, c.MessageID, c.BapID, action, body, valid)
	if err != nil {
		slog.Warn("ondc audit log", "err", err)
	}
}

// markReceived registers the message id once. It reports false for a replay, which is ACKed without reprocessing.
func (s *Service) markReceived(ctx context.Context, c *Context, action string) (bool, error) {
	err := db.InTx(ctx, s.pool, func(tx pgxTx) error {
		if _, err := tx.Exec(ctx, `
			INSERT INTO ondc_transactions (transaction_id, bap_id, bap_uri, domain, version, city)
			VALUES ($1, $2, $3, $4, $5, $6)
			ON CONFLICT (transaction_id, bap_id) DO UPDATE SET bap_uri = EXCLUDED.bap_uri, updated_at = now()`,
			c.TransactionID, c.BapID, c.BapURI, c.Domain, firstNonEmpty(c.Version, c.CoreVersion), firstNonEmpty(c.Location.City.Code, c.City)); err != nil {
			return err
		}
		tag, err := tx.Exec(ctx, `
			INSERT INTO ondc_messages (transaction_id, message_id, bap_id, direction, action, payload, signature_valid)
			VALUES ($1, $2, $3, 'in', $4, '{}'::jsonb, true) ON CONFLICT DO NOTHING`,
			c.TransactionID, c.MessageID, c.BapID, action)
		if err != nil {
			return err
		}
		if tag.RowsAffected() == 0 {
			return errDuplicate
		}
		return nil
	})
	if errors.Is(err, errDuplicate) {
		return false, nil
	}
	return err == nil, err
}

func firstNonEmpty(values ...string) string {
	for _, v := range values {
		if v != "" {
			return v
		}
	}
	return ""
}

type processJob struct {
	Envelope json.RawMessage `json:"envelope"`
}

type protoError struct {
	Type    string
	Code    string
	Message string
}

func (e *protoError) Error() string { return e.Message }

func domainErr(code, format string, args ...any) *protoError {
	return &protoError{Type: errTypeDomain, Code: code, Message: fmt.Sprintf(format, args...)}
}

// process builds the on_* answer for a request and delivers it to the buyer app.
func (s *Service) process(ctx context.Context, raw json.RawMessage) error {
	var job processJob
	if err := json.Unmarshal(raw, &job); err != nil {
		return nil
	}
	var env Envelope
	if err := json.Unmarshal(job.Envelope, &env); err != nil {
		return nil
	}

	message, perr := s.answer(ctx, &env)
	body := map[string]any{"context": s.replyContext(env.Context, "on_"+env.Context.Action, env.Context.MessageID)}
	if perr != nil {
		body["error"] = map[string]string{"type": perr.Type, "code": perr.Code, "message": perr.Message}
	} else {
		body["message"] = message
	}
	return s.send(ctx, env.Context.BapURI, env.Context.BapID, env.Context.TransactionID, "on_"+env.Context.Action, body)
}

func (s *Service) answer(ctx context.Context, env *Envelope) (map[string]any, *protoError) {
	c := &env.Context
	var (
		out map[string]any
		err error
	)
	switch c.Action {
	case "search":
		out, err = s.onSearch(ctx, env)
	case "select":
		out, err = s.onSelect(ctx, env)
	case "init":
		out, err = s.onInit(ctx, env)
	case "confirm":
		out, err = s.onConfirm(ctx, env)
	case "status":
		out, err = s.onStatus(ctx, env)
	case "track":
		out, err = s.onTrack(ctx, env)
	case "cancel":
		out, err = s.onCancel(ctx, env)
	case "update":
		out, err = s.onUpdate(ctx, env)
	case "rating":
		out, err = s.onRating(ctx, env)
	case "support":
		out, err = s.onSupport(ctx, env)
	default:
		err = domainErr(errCodeBadRequest, "unsupported action %q", c.Action)
	}

	var perr *protoError
	switch {
	case err == nil:
		return out, nil
	case errors.As(err, &perr):
		return nil, perr
	default:
		slog.Error("ondc handler failed", "action", c.Action, "transaction", c.TransactionID, "err", err)
		return nil, &protoError{Type: errTypeCore, Code: errCodeInternal, Message: "internal error"}
	}
}

func (s *Service) replyContext(in Context, action, messageID string) map[string]any {
	ctx := map[string]any{
		"domain":         in.Domain,
		"action":         action,
		"version":        s.cfg.CoreVersion,
		"location":       map[string]any{"city": map[string]string{"code": firstNonEmpty(in.Location.City.Code, in.City, s.cfg.CityCode)}, "country": map[string]string{"code": s.cfg.CountryCode}},
		"bap_id":         in.BapID,
		"bap_uri":        in.BapURI,
		"bpp_id":         s.cfg.SubscriberID,
		"bpp_uri":        s.cfg.SubscriberURL,
		"transaction_id": in.TransactionID,
		"message_id":     messageID,
		"timestamp":      time.Now().UTC().Format("2006-01-02T15:04:05.000Z"),
		"ttl":            defaultTTL,
	}
	return ctx
}

// send signs and posts one callback, recording it. Server errors and rate limits are retried by the job queue.
func (s *Service) send(ctx context.Context, bapURI, bapID, transactionID, action string, body map[string]any) error {
	raw, err := json.Marshal(body)
	if err != nil {
		return err
	}
	url := strings.TrimRight(bapURI, "/") + "/" + action
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, url, bytes.NewReader(raw))
	if err != nil {
		return err
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Authorization", s.keys.AuthorizationHeader(raw, time.Now(), outboundTTL))

	messageID, _ := body["context"].(map[string]any)["message_id"].(string)
	status := 0
	var reply []byte
	resp, err := s.http.Do(req)
	if err == nil {
		defer resp.Body.Close()
		status = resp.StatusCode
		reply, _ = io.ReadAll(io.LimitReader(resp.Body, 64<<10))
	}

	var replyJSON any
	if json.Valid(reply) {
		replyJSON = json.RawMessage(reply)
	}
	if _, logErr := s.pool.Exec(context.WithoutCancel(ctx), `
		INSERT INTO ondc_messages (transaction_id, message_id, bap_id, direction, action, payload, http_status, response)
		VALUES ($1, $2, $3, 'out', $4, $5, $6, $7)`, transactionID, messageID, bapID, action, raw, status, replyJSON); logErr != nil {
		slog.Warn("ondc audit log", "err", logErr)
	}

	switch {
	case err != nil:
		return fmt.Errorf("deliver %s to %s: %w", action, bapID, err)
	case status >= 500 || status == http.StatusTooManyRequests:
		return fmt.Errorf("buyer app %s answered %s with %d", bapID, action, status)
	case status >= 400:
		slog.Warn("ondc callback rejected", "bap", bapID, "action", action, "status", status, "response", string(reply))
	}
	return nil
}

// ---- ride lifecycle events -------------------------------------------------

type pushJob struct {
	RideID      string `json:"rideId"`
	Fulfillment string `json:"fulfillment,omitempty"`
}

// RideEvent forwards lifecycle changes of ONDC-originated rides to the buyer app as unsolicited on_status calls.
func (s *Service) RideEvent(ctx context.Context, rideID, event string, _ map[string]any) {
	var linked bool
	if err := s.pool.QueryRow(ctx, `SELECT EXISTS (SELECT 1 FROM ondc_ride_links WHERE ride_id = $1)`, rideID).Scan(&linked); err != nil || !linked {
		return
	}
	job := pushJob{RideID: rideID}
	switch event {
	case "driver_assigned":
		job.Fulfillment = fulfillmentAssigned
	case "status_update", "ride_completed", "ride_cancelled":
	default:
		return
	}
	if err := s.queue.Enqueue(ctx, JobPushStatus, job, jobs.Options{MaxAttempts: 8}); err != nil {
		slog.Error("queue ondc on_status", "rideId", rideID, "err", err)
	}
}

func (s *Service) pushStatus(ctx context.Context, raw json.RawMessage) error {
	var job pushJob
	if err := json.Unmarshal(raw, &job); err != nil {
		return nil
	}
	link, err := s.loadLink(ctx, "l.ride_id = $1", job.RideID)
	if err != nil || link == nil {
		return err
	}
	order, err := s.buildOrder(ctx, link, job.Fulfillment)
	if err != nil {
		return err
	}
	in := Context{
		Domain: s.cfg.Domain, BapID: link.bapID, BapURI: link.bapURI, TransactionID: link.transactionID,
	}
	body := map[string]any{
		"context": s.replyContext(in, "on_status", uuid.NewString()),
		"message": map[string]any{"order": order},
	}
	return s.send(ctx, link.bapURI, link.bapID, link.transactionID, "on_status", body)
}

// ---- shared helpers --------------------------------------------------------

func rideTypeOfItem(itemID string) (string, bool) {
	t, ok := strings.CutPrefix(itemID, "ride-")
	return t, ok && slices.Contains(offeredRideTypes, t)
}

func itemID(rideType string) string        { return "ride-" + rideType }
func fulfillmentID(rideType string) string { return "f-" + rideType }

func idempotencyKey(bapID, transactionID, item string) string {
	sum := sha256.Sum256([]byte(bapID + "|" + transactionID + "|" + item))
	return "ondc-" + hex.EncodeToString(sum[:])[:40]
}

func (s *Service) driverAvailable(ctx context.Context, pickup geo.Point, rideType string) bool {
	if s.presence == nil {
		return true
	}
	nearby, err := s.presence.Nearby(ctx, pickup.Lat, pickup.Lng, 5, 10)
	if err != nil {
		return true
	}
	for _, d := range nearby {
		if slices.Contains(matching.EligibleRideTypes(d.Presence.VehicleType), rideType) {
			return true
		}
	}
	return false
}

func externalCustomerID(bapID, buyerKey string) string {
	return partner.CustomerID(externalSrc, bapID+"|"+buyerKey)
}
