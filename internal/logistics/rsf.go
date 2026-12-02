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
	rsfVersion  = "2.0.0"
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

type rsfMoney struct {
	Currency  string `json:"currency"`
	Value     string `json:"value"`
	DiffValue string `json:"diff_value,omitempty"`
}

type rsfSettlement struct {
	ID                string   `json:"id"`
	PaymentID         string   `json:"payment_id"`
	Status            string   `json:"status"`
	Amount            rsfMoney `json:"amount"`
	Commission        rsfMoney `json:"commission"`
	WithholdingAmount rsfMoney `json:"withholding_amount"`
	TCS               rsfMoney `json:"tcs"`
	TDS               rsfMoney `json:"tds"`
	SettlementRefNo   string   `json:"settlement_ref_no,omitempty"`
	DueDate           string   `json:"due_date,omitempty"`
	UpdatedAt         string   `json:"updated_at"`
}

type rsfOrder struct {
	ID          string          `json:"id"`
	Amount      rsfMoney        `json:"amount"`
	ReconAccord *bool           `json:"recon_accord,omitempty"`
	Settlements []rsfSettlement `json:"settlements"`
}

type reconRequest struct {
	Context rsfContext `json:"context"`
	Message struct {
		Orders []rsfOrder `json:"orders"`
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
	if c.Domain != rsfDomain || c.Version != rsfVersion || c.Action != "recon" || c.BapID == "" || c.BapURI == "" ||
		c.TransactionID == "" || c.MessageID == "" || (c.BppID != "" && c.BppID != s.cfg.SubscriberID) || len(req.Message.Orders) == 0 {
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
	received  bool
	reference string
}

func (s *Service) ourView(ctx context.Context, bapID, orderID string) (ourView, error) {
	var v ourView
	var ref *string
	err := s.pool.QueryRow(ctx, `
		SELECT (CASE WHEN o.state = 'Cancelled' THEN COALESCE(o.cancel_charge, 0) ELSE o.fee END + o.return_charge)::float8,
			COALESCE(o.returned_at, o.delivered_at, o.updated_at),
			COALESCE(x.receivable_status = 'received', false), x.received_ref
		FROM logistics_orders o LEFT JOIN logistics_settlements x ON x.order_id = o.id
		WHERE o.bap_id = $1 AND o.order_id = $2`, bapID, orderID).Scan(&v.amount, &v.completed, &v.received, &ref)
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

func parseMoney(m rsfMoney) float64 {
	v, _ := strconv.ParseFloat(m.Value, 64)
	return v
}

// answerOrder compares one order and returns our side of it.
func (s *Service) answerOrder(ctx context.Context, bapID string, in rsfOrder, now time.Time) (rsfOrder, error) {
	view, err := s.ourView(ctx, bapID, in.ID)
	if err != nil {
		return rsfOrder{}, err
	}
	theirs := 0.0
	for _, st := range in.Settlements {
		theirs += parseMoney(st.Amount)
	}
	ours := theirs
	if view.found {
		ours = view.amount
	}
	agreed := view.found && math.Abs(ours-theirs) < 0.005 && math.Abs(parseMoney(in.Amount)-theirs) < 0.005

	out := rsfOrder{ID: in.ID, Amount: rsfMoney{Currency: "INR", Value: money2(ours)}, ReconAccord: &agreed}
	if len(in.Settlements) == 0 {
		in.Settlements = []rsfSettlement{{ID: "S-" + in.ID, PaymentID: in.ID, Status: "TO_BE_INITIATED"}}
	}
	due := view.completed.Add(reconWindow)
	if !view.found || due.Before(now) {
		due = now.Add(24 * time.Hour)
	}
	for i, st := range in.Settlements {
		zero := func(m rsfMoney) rsfMoney {
			if m.Value == "" {
				return rsfMoney{Currency: "INR", Value: "0.00"}
			}
			return rsfMoney{Currency: "INR", Value: money2(parseMoney(m))}
		}
		st.Amount, st.Commission, st.WithholdingAmount, st.TCS, st.TDS =
			zero(st.Amount), zero(st.Commission), zero(st.WithholdingAmount), zero(st.TCS), zero(st.TDS)
		if !agreed && i == 0 {
			// Our total differs: carry the whole difference on the first settlement, so the settlements still add up to the order.
			corrected := parseMoney(st.Amount) + (ours - theirs)
			st.Amount = rsfMoney{Currency: "INR", Value: money2(math.Max(corrected, 0)), DiffValue: money2(math.Abs(ours - theirs))}
		}
		switch {
		case st.Status == "SETTLED" && st.SettlementRefNo == "" && view.reference != "":
			st.SettlementRefNo = view.reference
		case st.Status == "PENDING" || st.Status == "TO_BE_INITIATED":
			if st.DueDate == "" {
				st.DueDate = due.In(ist).Format("2006-01-02")
			}
		}
		st.UpdatedAt = stamp(now)
		in.Settlements[i] = st
	}
	out.Settlements = in.Settlements
	return out, nil
}

// answerRecon is the queued work: compare every order and send /on_recon.
func (s *Service) answerRecon(ctx context.Context, raw json.RawMessage) error {
	var req reconRequest
	if json.Unmarshal(raw, &req) != nil {
		return nil
	}
	c := req.Context
	now := s.now()
	orders := make([]rsfOrder, 0, len(req.Message.Orders))
	for _, o := range req.Message.Orders {
		answered, err := s.answerOrder(ctx, c.BapID, o, now)
		if err != nil {
			return err
		}
		orders = append(orders, answered)
		// A settled order the buyer app agrees with closes our receivable too.
		if *answered.ReconAccord {
			for _, st := range o.Settlements {
				if st.Status == "SETTLED" && st.SettlementRefNo != "" {
					if _, err := s.pool.Exec(ctx, `
						UPDATE logistics_settlements x SET receivable_status = 'received', received_ref = $3, received_at = now()
						FROM logistics_orders o WHERE o.id = x.order_id AND o.bap_id = $1 AND o.order_id = $2 AND x.receivable_status = 'expected'`,
						c.BapID, o.ID, st.SettlementRefNo); err != nil {
						return err
					}
				}
			}
		}
	}

	reply := c
	reply.Action = "on_recon"
	reply.BppID, reply.BppURI = s.cfg.SubscriberID, s.rsfURL()
	reply.Timestamp = stamp(now)
	if !(c.Timestamp < reply.Timestamp) {
		reply.Timestamp = stamp(now.Add(time.Millisecond))
	}
	if reply.TTL == "" {
		reply.TTL = "P1D"
	}
	body := map[string]any{"context": reply, "message": map[string]any{"orders": orders}}
	return s.send(ctx, requestContext{BapID: c.BapID, BapURI: c.BapURI, TransactionID: c.TransactionID, MessageID: c.MessageID}, "on_recon", body)
}

// rsfURL is where buyer apps reach our reconciliation endpoint.
func (s *Service) rsfURL() string {
	if s.cfg.RSFURL != "" {
		return s.cfg.RSFURL
	}
	return strings.TrimSuffix(s.cfg.SubscriberURL, "/logistics") + "/rsf"
}
