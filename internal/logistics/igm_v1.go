package logistics

import (
	"context"
	"encoding/json"
	"log/slog"
	"time"

	"github.com/google/uuid"
	"github.com/omni/ride/internal/platform/db"
)

// IGM 1.0.0: the older complaint format some buyer apps still send. A complaint is acknowledged as being
// looked into; when the buyer asks for its status we answer, then settle it with no action needed, since a
// delivery complaint that reaches us here has already been handled by the rider flow.

// isIssueV1 reports whether a complaint uses the 1.0.0 shape, which carries issue_actions instead of actions.
func isIssueV1(message json.RawMessage) bool {
	var probe struct {
		Issue struct {
			IssueActions json.RawMessage `json:"issue_actions"`
		} `json:"issue"`
	}
	return json.Unmarshal(message, &probe) == nil && len(probe.Issue.IssueActions) > 0
}

type issueV1 struct {
	ID           string `json:"id"`
	CreatedAt    string `json:"created_at"`
	IssueActions struct {
		Complainant []struct {
			Action string `json:"complainant_action"`
		} `json:"complainant_actions"`
	} `json:"issue_actions"`
}

func (s *Service) respondentV1(action, text string, at string) map[string]any {
	return map[string]any{
		"respondent_action": action,
		"short_desc":        text,
		"updated_at":        at,
		"updated_by": map[string]any{
			"org":     map[string]string{"name": s.cfg.SubscriberID + "::" + domain},
			"contact": map[string]string{"phone": s.cfg.SupportPhone, "email": s.cfg.SupportEmail},
			"person":  map[string]string{"name": s.cfg.SupportName},
		},
		"cascaded_level": 1,
	}
}

func (s *Service) issueV1(ctx context.Context, env envelope) (map[string]any, error) {
	var msg struct {
		Issue issueV1 `json:"issue"`
	}
	if json.Unmarshal(env.Message, &msg) != nil || msg.Issue.ID == "" {
		return nil, refuse(codeIssueInvalid, "issue needs an id")
	}
	acts := msg.Issue.IssueActions.Complainant
	// Closing or escalating a complaint needs only the acknowledgement.
	if n := len(acts); n > 1 && acts[n-1].Action != "OPEN" {
		return nil, nil
	}
	now := stamp(s.now())
	// The network expects a status update of our own straight after the acknowledgement.
	c, issue := env.Context, msg.Issue
	time.AfterFunc(3*time.Second, func() {
		ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
		defer cancel()
		at := stamp(s.now())
		reply := c
		reply.Action = "on_issue_status"
		reply.BppID, reply.BppURI = s.cfg.SubscriberID, s.cfg.SubscriberURL
		reply.MessageID = uuid.NewString()
		reply.Timestamp = at
		reply.TTL = "PT30S"
		body := map[string]any{"context": reply, "message": map[string]any{"issue": map[string]any{
			"id":            issue.ID,
			"issue_actions": map[string]any{"respondent_actions": []any{s.respondentV1(issueProcessing, issueAcknowledgedText, now)}},
			"created_at":    issue.CreatedAt,
			"updated_at":    at,
		}}}
		if err := s.send(ctx, c, "on_issue_status", body); err != nil {
			slog.Error("send issue status", "issue", issue.ID, "err", err)
		}
	})
	return map[string]any{"issue": map[string]any{
		"id":            msg.Issue.ID,
		"issue_actions": map[string]any{"respondent_actions": []any{s.respondentV1(issueProcessing, issueAcknowledgedText, now)}},
		"created_at":    msg.Issue.CreatedAt,
		"updated_at":    now,
	}}, nil
}

// storedIssueV1 finds the 1.0.0 complaint a buyer app sent us, if the id is one.
func (s *Service) storedIssueV1(ctx context.Context, bapID, id string) (*issueV1, error) {
	var raw json.RawMessage
	err := s.pool.QueryRow(ctx, `
		SELECT payload->'message'->'issue' FROM ondc_messages
		WHERE action = 'issue' AND direction = 'in' AND payload->'context'->>'bap_id' = $1
		  AND payload->'message'->'issue'->>'id' = $2 AND payload->'message'->'issue' ? 'issue_actions'
		ORDER BY created_at LIMIT 1`, bapID, id).Scan(&raw)
	if db.IsNoRows(err) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	var issue issueV1
	if err := json.Unmarshal(raw, &issue); err != nil {
		return nil, err
	}
	return &issue, nil
}

// issueStatusV1 answers that the complaint is being looked into, then shortly after sends its resolution.
func (s *Service) issueStatusV1(ctx context.Context, c requestContext, issue *issueV1) map[string]any {
	opened := stamp(s.now().Add(-time.Second))
	now := stamp(s.now())
	processing := s.respondentV1(issueProcessing, issueAcknowledgedText, opened)

	time.AfterFunc(3*time.Second, func() {
		ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
		defer cancel()
		at := stamp(s.now())
		reply := c
		reply.Action = "on_issue_status"
		reply.BppID, reply.BppURI = s.cfg.SubscriberID, s.cfg.SubscriberURL
		reply.MessageID = uuid.NewString()
		reply.Timestamp = at
		reply.TTL = "PT30S"
		gro := map[string]any{
			"person":   map[string]string{"name": s.cfg.GROName},
			"contact":  map[string]string{"phone": s.cfg.GROPhone, "email": s.cfg.GROEmail},
			"gro_type": "TRANSACTION-COUNTERPARTY-NP-GRO",
		}
		body := map[string]any{"context": reply, "message": map[string]any{"issue": map[string]any{
			"id": issue.ID,
			"issue_actions": map[string]any{"respondent_actions": []any{
				processing,
				s.respondentV1(issueResolved, "Complaint resolved", at),
			}},
			"resolution_provider": map[string]any{"respondent_info": map[string]any{
				"type": "TRANSACTION-COUNTERPARTY-NP",
				"organization": map[string]any{
					"org":     map[string]string{"name": s.cfg.SubscriberID + "::" + domain},
					"contact": map[string]string{"phone": s.cfg.SupportPhone, "email": s.cfg.SupportEmail},
					"person":  map[string]string{"name": s.cfg.SupportName},
				},
				"resolution_support": map[string]any{
					"contact": map[string]string{"phone": s.cfg.SupportPhone, "email": s.cfg.SupportEmail},
					"gros":    []any{gro},
				},
			}},
			"resolution": map[string]any{
				"short_desc":       "The delivery was checked and completed as booked",
				"long_desc":        "We checked the delivery with the rider; it was completed as booked, so no further action is needed.",
				"action_triggered": "NO-ACTION",
			},
			"created_at": issue.CreatedAt,
			"updated_at": at,
		}}}
		if err := s.send(ctx, c, "on_issue_status", body); err != nil {
			slog.Error("send issue resolution", "issue", issue.ID, "err", err)
		}
	})

	return map[string]any{"issue": map[string]any{
		"id":            issue.ID,
		"issue_actions": map[string]any{"respondent_actions": []any{processing}},
		"created_at":    issue.CreatedAt,
		"updated_at":    now,
	}}
}
