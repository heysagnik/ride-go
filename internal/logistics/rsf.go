package logistics

import (
	"context"
	"encoding/json"
	"io"
	"log/slog"
	"math"
	"net/http"
	"strconv"
	"strings"
	"time"

	"github.com/go-chi/chi/v5"
	"github.com/omni/ride/internal/platform/db"
	"github.com/omni/ride/internal/platform/jobs"
)

// Reconciliation and settlement (RSF 2.0, domain ONDC:NTS10). The buyer app collects the money and
// pays us; before it does, it sends /recon with what it believes it owes for each order. We check
// each order against our own figures and answer /on_recon: agreed, or our amounts and the difference.

const (
	rsfDomain   = "ONDC:NTS10"
	jobRecon    = "logistics_recon"
	reconWindow = 7 * 24 * time.Hour // when we expect an unpaid amount, counted from the delivery
)

type rsfContext struct {
	Domain   string `json:"domain"`
	Location struct {
		Country struct {
			Code string `json:"code"`
		} `json:"country"`
		City struct {
			Code string `json:"code"`
		} `json:"city"`
	} `json:"location"`
	Version       string `json:"version"`
	Action        string `json:"action"`
	BapID         string `json:"bap_id"`
	BapURI        string `json:"bap_uri"`
	BppID         string `json:"bpp_id"`
	BppURI        string `json:"bpp_uri"`
	TransactionID string `json:"transaction_id"`
	MessageID     string `json:"message_id"`
	Timestamp     string `json:"timestamp"`
	TTL           string `json:"ttl"`
}

// rsfVersions are the reconciliation versions we answer; 2.1.0 carries the order quote and per-side statuses.
var rsfVersions = map[string]bool{"2.0.0": true, "2.1.0": true}

type reconRequest struct {
	Context rsfContext `json:"context"`
	Message struct {
		Orders []map[string]any `json:"orders"`
	} `json:"message"`
}

// MountRSF serves the reconciliation endpoint buyer apps call.
func (s *Service) MountRSF(r chi.Router) {
	r.Post("/recon", s.observed("recon", s.recon))
	r.Post("/on_subscribe", s.onSubscribe)
}

func (s *Service) recon(w http.ResponseWriter, r *http.Request) {
	body, err := io.ReadAll(http.MaxBytesReader(w, r.Body, maxBody))
	var req reconRequest
	if err != nil || json.Unmarshal(body, &req) != nil {
		nack(w, http.StatusBadRequest, "JSON-SCHEMA-ERROR", codeBadRequest, "body is not valid JSON")
		return
	}
	c := req.Context
	if c.Domain != rsfDomain || !rsfVersions[c.Version] || c.Action != "recon" || c.BapID == "" || c.BapURI == "" ||
		c.TransactionID == "" || c.MessageID == "" || len(req.Message.Orders) == 0 {
		nack(w, http.StatusBadRequest, "CONTEXT-ERROR", codeBadRequest, "invalid recon context or no orders")
		return
	}
	if err := s.authenticate(r.Context(), r, body, c.BapID); err != nil {
		slog.Warn("recon refused", "bap", c.BapID, "err", err)
		nack(w, http.StatusUnauthorized, "CONTEXT-ERROR", "10001", "signature could not be verified")
		return
	}
	if _, err := s.pool.Exec(r.Context(), `
		INSERT INTO ondc_messages (transaction_id, message_id, bap_id, direction, action, payload, signature_valid)
		VALUES ($1, $2, $3, 'in', 'recon', $4, true) ON CONFLICT DO NOTHING`, c.TransactionID, c.MessageID, c.BapID, body); err != nil {
		slog.Error("recon accept", "err", err)
		nack(w, http.StatusInternalServerError, "CORE-ERROR", codeBadRequest, "could not accept the request")
		return
	}
	if err := s.queue.Enqueue(r.Context(), jobRecon, json.RawMessage(body), jobs.Options{MaxAttempts: 8}); err != nil {
		nack(w, http.StatusInternalServerError, "CORE-ERROR", codeBadRequest, "could not accept the request")
		return
	}
	writeJSON(w, http.StatusOK, ackBody("ACK"))
}

// ourView is what we believe about one order: what the buyer app owes us, and whether it has paid.
type ourView struct {
	found     bool
	amount    float64
	completed time.Time
	reference string
}

func (s *Service) ourView(ctx context.Context, bapID, orderID string) (ourView, error) {
	var v ourView
	var ref *string
	// The collector's id on the settlement network can differ from its delivery id, so an order id alone is enough when it is unique.
	err := s.pool.QueryRow(ctx, `
		SELECT (CASE WHEN o.state = 'Cancelled' THEN COALESCE(o.cancel_charge, 0) ELSE o.fee END + o.return_charge)::float8,
			COALESCE(o.returned_at, o.delivered_at, o.updated_at), x.received_ref
		FROM logistics_orders o LEFT JOIN logistics_settlements x ON x.order_id = o.id
		WHERE o.order_id = $2 AND (o.bap_id = $1 OR NOT EXISTS (
			SELECT 1 FROM logistics_orders d WHERE d.order_id = $2 AND d.id <> o.id))
		ORDER BY (o.bap_id = $1) DESC LIMIT 1`, bapID, orderID).Scan(&v.amount, &v.completed, &ref)
	if db.IsNoRows(err) {
		return v, nil
	}
	if ref != nil {
		v.reference = *ref
	}
	v.found = err == nil
	return v, err
}

func money2(v float64) string { return strconv.FormatFloat(math.Round(v*100)/100, 'f', 2, 64) }

func value(m any) float64 {
	obj, _ := m.(map[string]any)
	s, _ := obj["value"].(string)
	v, _ := strconv.ParseFloat(s, 64)
	return v
}

var rsfMoneyFields = []string{"amount", "commission", "withholding_amount", "tcs", "tds"}

// settlementStatus reads the settlement's state, named "status" in 2.0.0 and "receiver_status" in 2.1.0.
func settlementStatus(st map[string]any) string {
	if s, ok := st["receiver_status"].(string); ok {
		return s
	}
	s, _ := st["status"].(string)
	return s
}

func unsettled(st map[string]any) bool {
	s := settlementStatus(st)
	return s == "PENDING" || s == "TO_BE_INITIATED"
}

// answerOrder compares one order with our books and writes our side into it: agreed, or our
// amounts with the difference. Everything the buyer app sent is kept.
func (s *Service) answerOrder(order map[string]any, view ourView, version string, now time.Time) bool {
	settlements, _ := order["settlements"].([]any)
	theirs := 0.0
	for _, raw := range settlements {
		st, _ := raw.(map[string]any)
		theirs += value(st["amount"])
	}
	diff := view.amount - theirs
	agreed := math.Abs(diff) < 0.005
	if version == "2.0.0" {
		agreed = agreed && math.Abs(value(order["amount"])-theirs) < 0.005
		order["amount"] = map[string]any{"currency": "INR", "value": money2(view.amount)}
	}
	order["recon_accord"] = agreed

	due := view.completed.Add(reconWindow)
	if due.Before(now) {
		due = now.Add(24 * time.Hour)
	}
	adjusted := false
	for _, raw := range settlements {
		st, ok := raw.(map[string]any)
		if !ok {
			continue
		}
		open := unsettled(st)
		for _, f := range rsfMoneyFields {
			m, _ := st[f].(map[string]any)
			if m == nil {
				m = map[string]any{}
			}
			m["currency"], m["value"] = "INR", money2(value(m))
			if !agreed && open {
				m["diff_value"] = "0.00"
			} else {
				delete(m, "diff_value")
			}
			st[f] = m
		}
		if version != "2.0.0" {
			st["collector_status"] = settlementStatus(st)
		}
		switch {
		case !agreed && open && !adjusted:
			// The whole difference sits on the first open settlement, so the settlements still add up to our figure.
			amount := st["amount"].(map[string]any)
			amount["value"] = money2(math.Max(value(amount)+diff, 0))
			amount["diff_value"] = money2(math.Abs(diff))
			st["remarks"] = map[string]any{"short_desc": "Amount mismatch",
				"long_desc": "Receiver books show INR " + money2(view.amount) + " for this order, INR " + money2(math.Abs(diff)) + " different from the recon"}
			adjusted = true
		case agreed && open:
			if _, ok := st["due_date"]; !ok {
				st["due_date"] = due.In(ist).Format("2006-01-02")
			}
			st["remarks"] = map[string]any{"short_desc": "Recon accord", "long_desc": "Matches receiver books; settle on the due date"}
		case agreed && settlementStatus(st) == "SETTLED":
			if _, ok := st["settlement_ref_no"]; !ok && view.reference != "" {
				st["settlement_ref_no"] = view.reference
			}
		}
		if adj, ok := st["adjustment_amount"].([]any); ok {
			for _, a := range adj {
				if m, ok := a.(map[string]any); ok {
					m["diff_value"] = "0.00"
				}
			}
		}
		st["updated_at"] = stamp(now)
	}
	return agreed
}

// answerRecon is the queued work: compare every order and send /on_recon.
func (s *Service) answerRecon(ctx context.Context, raw json.RawMessage) error {
	var req reconRequest
	if json.Unmarshal(raw, &req) != nil {
		return nil
	}
	c := req.Context
	now := s.now()
	reply := c
	reply.Action = "on_recon"
	// The answer carries the recon's own bpp fields back unchanged; we fill them only when they were left out.
	if reply.BppID == "" {
		reply.BppID = s.cfg.SubscriberID
	}
	if reply.BppURI == "" {
		reply.BppURI = s.rsfURL()
	}
	reply.Timestamp = stamp(now)
	if !(c.Timestamp < reply.Timestamp) {
		reply.Timestamp = stamp(now.Add(time.Millisecond))
	}
	if reply.TTL == "" {
		reply.TTL = "P1D"
	}
	to := requestContext{BapID: c.BapID, BapURI: c.BapURI, TransactionID: c.TransactionID, MessageID: c.MessageID}

	views := make([]ourView, len(req.Message.Orders))
	for i, order := range req.Message.Orders {
		id, _ := order["id"].(string)
		view, err := s.ourView(ctx, c.BapID, id)
		if err != nil {
			return err
		}
		if !view.found {
			return s.send(ctx, to, "on_recon", map[string]any{"context": reply,
				"error": map[string]any{"code": "70030", "message": "Invalid Order Id"}})
		}
		views[i] = view
	}
	for i, order := range req.Message.Orders {
		if !s.answerOrder(order, views[i], c.Version, now) {
			continue
		}
		// A settled order the buyer app agrees with closes our receivable too.
		id, _ := order["id"].(string)
		settlements, _ := order["settlements"].([]any)
		for _, raw := range settlements {
			st, _ := raw.(map[string]any)
			if ref, _ := st["settlement_ref_no"].(string); settlementStatus(st) == "SETTLED" && ref != "" {
				if _, err := s.pool.Exec(ctx, `
					UPDATE logistics_settlements x SET receivable_status = 'received', received_ref = $2, received_at = now()
					FROM logistics_orders o WHERE o.id = x.order_id AND o.order_id = $1 AND x.receivable_status = 'expected'`, id, ref); err != nil {
					return err
				}
			}
		}
	}
	return s.send(ctx, to, "on_recon", map[string]any{"context": reply, "message": map[string]any{"orders": req.Message.Orders}})
}

// rsfURL is where buyer apps reach our reconciliation endpoint.
func (s *Service) rsfURL() string {
	if s.cfg.RSFURL != "" {
		return s.cfg.RSFURL
	}
	return strings.TrimSuffix(s.cfg.SubscriberURL, "/logistics") + "/rsf"
}
