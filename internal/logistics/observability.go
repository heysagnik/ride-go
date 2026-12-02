package logistics

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"strconv"

	"github.com/omni/ride/internal/platform/jobs"
)

// Network observability: every request and response we exchange on ONDC, with its ACK or NACK,
// is also sent to ONDC's analytics API as {"type": ..., "data": ...}. Personal details are masked
// first; city and pincode are kept, as ONDC asks.

const jobObserve = "logistics_observe"

type observation struct {
	Type string          `json:"type"`
	Data json.RawMessage `json:"data"`
}

// observe queues one log entry. It does nothing until a network observability token is set.
func (s *Service) observe(ctx context.Context, typ string, data any) {
	if s.cfg.NOToken == "" {
		return
	}
	raw, err := json.Marshal(data)
	if err != nil {
		return
	}
	var doc any
	if json.Unmarshal(raw, &doc) != nil {
		return
	}
	masked, err := json.Marshal(mask(doc, ""))
	if err != nil {
		return
	}
	if err := s.queue.Enqueue(context.WithoutCancel(ctx), jobObserve, observation{Type: typ, Data: masked}, jobs.Options{MaxAttempts: 6}); err != nil {
		slog.Warn("network observability queue", "type", typ, "err", err)
	}
}

// personal holds the keys whose "name" is a person's name rather than a place or a product.
var personal = map[string]bool{"person": true, "billing": true, "complainant_info": true, "agent": true, "customer": true}

// mask replaces phone numbers, emails and people's names with "****", leaving everything else as it is.
func mask(v any, parent string) any {
	switch t := v.(type) {
	case map[string]any:
		out := make(map[string]any, len(t))
		for k, val := range t {
			switch {
			case k == "phone" || k == "email" || k == "mobile":
				if _, ok := val.(string); ok {
					out[k] = "****"
					continue
				}
			case k == "name" && personal[parent]:
				if _, ok := val.(string); ok {
					out[k] = "****"
					continue
				}
			}
			out[k] = mask(val, k)
		}
		return out
	case []any:
		out := make([]any, len(t))
		for i, val := range t {
			out[i] = mask(val, parent)
		}
		return out
	default:
		return v
	}
}

// syncReply is how a synchronous ACK or NACK is logged: the request's context with the answer.
func syncReply(reqContext any, answer []byte) map[string]any {
	reply := map[string]any{"context": reqContext}
	var parsed map[string]any
	if json.Unmarshal(answer, &parsed) == nil {
		if m, ok := parsed["message"]; ok {
			reply["message"] = m
		}
		if e, ok := parsed["error"]; ok {
			reply["error"] = e
		}
	}
	return reply
}

// techError marks a call that failed outside the API contract, such as a 5xx or a timeout.
func techError(status int, message string) map[string]any {
	code := "500"
	if status != 0 {
		code = strconv.Itoa(status)
	}
	return map[string]any{"type": "TECH-ERROR", "code": code, "message": message}
}

func (s *Service) pushObservation(ctx context.Context, raw json.RawMessage) error {
	if s.cfg.NOToken == "" {
		return nil
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, s.cfg.NOURL, bytes.NewReader(raw))
	if err != nil {
		return nil
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Authorization", "Bearer "+s.cfg.NOToken)
	resp, err := s.http.Do(req)
	if err != nil {
		return fmt.Errorf("network observability: %w", err)
	}
	defer resp.Body.Close()
	body, _ := io.ReadAll(io.LimitReader(resp.Body, 4096))
	switch {
	case resp.StatusCode >= 500 || resp.StatusCode == http.StatusTooManyRequests:
		return fmt.Errorf("network observability answered %d", resp.StatusCode)
	case resp.StatusCode >= 400:
		// A rejected log will be rejected again: record why and move on.
		slog.Warn("network observability rejected a log", "status", resp.StatusCode, "body", string(body))
	}
	return nil
}

// capture keeps a copy of what a handler wrote, so the synchronous answer can be logged too.
type capture struct {
	http.ResponseWriter
	buf bytes.Buffer
}

func (c *capture) Write(b []byte) (int, error) {
	c.buf.Write(b)
	return c.ResponseWriter.Write(b)
}

// observed logs an incoming request and our ACK or NACK once the handler has answered.
func (s *Service) observed(action string, next http.HandlerFunc) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		if s.cfg.NOToken == "" {
			next(w, r)
			return
		}
		body, err := io.ReadAll(http.MaxBytesReader(w, r.Body, maxBody))
		if err != nil {
			nack(w, http.StatusBadRequest, "JSON-SCHEMA-ERROR", codeBadRequest, "body is too large")
			return
		}
		r.Body = io.NopCloser(bytes.NewReader(body))
		rec := &capture{ResponseWriter: w}
		next(rec, r)

		var request map[string]any
		if json.Unmarshal(body, &request) != nil || request["context"] == nil {
			return // nothing to attribute the log to
		}
		s.observe(r.Context(), action, request)
		s.observe(r.Context(), action+"_response", syncReply(request["context"], rec.buf.Bytes()))
	}
}
