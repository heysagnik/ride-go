package logistics

import (
	"context"
	"encoding/json"
	"slices"

	"github.com/google/uuid"
	"github.com/omni/ride/internal/platform/db"
)

// Issue and grievance management (IGM 2.0): a buyer app complains about a delivery and we answer.
const (
	issueProcessing = "PROCESSING"
	issueClosed     = "CLOSED"
	issueResolved   = "RESOLVED"
	issueEscalated  = "GRIEVANCE"

	ourActorID = "OMNI-NP"

	codeIssueInvalid      = "IGM001"
	codeIssueOrder        = "IGM002"
	codeIssueFulfillment  = "IGM003"
	codeIssueItem         = "IGM004"
	codeIssueUnknown      = "IGM005"
	codeIssueDuplicate    = "IGM008"
	igmCoreVersion        = "2.0.0"
	issueAcknowledgedText = "Complaint received and being looked into"
)

func isIssueAction(action string) bool { return action == "issue" || action == "issue_status" }

type issueRef struct {
	ID   string `json:"ref_id"`
	Type string `json:"ref_type"`
}

type issueFields struct {
	ID         string     `json:"id"`
	Status     string     `json:"status"`
	Level      string     `json:"level"`
	Refs       []issueRef `json:"refs"`
	Descriptor struct {
		Code string `json:"code"`
	} `json:"descriptor"`
	Actions []map[string]any `json:"actions"`
}

// parseIssue returns the typed fields and the whole object, so that nothing the complainant sent is lost.
func parseIssue(message json.RawMessage) (issueFields, map[string]any, error) {
	var typed struct {
		Issue issueFields `json:"issue"`
	}
	var raw struct {
		Issue map[string]any `json:"issue"`
	}
	invalid := refuse(codeIssueInvalid, "issue needs id, status, level, refs and actions")
	if json.Unmarshal(message, &typed) != nil || json.Unmarshal(message, &raw) != nil {
		return issueFields{}, nil, invalid
	}
	f := typed.Issue
	if f.ID == "" || f.Status == "" || f.Level == "" || len(f.Refs) == 0 || len(f.Actions) == 0 {
		return issueFields{}, nil, invalid
	}
	for _, a := range f.Actions {
		if id, _ := a["id"].(string); id == "" {
			return issueFields{}, nil, invalid
		}
	}
	return f, raw.Issue, nil
}

// issueOrder finds the delivery a complaint is about and checks the other references against it.
func (s *Service) issueOrder(ctx context.Context, bapID string, refs []issueRef) (string, error) {
	var orderRef string
	for _, ref := range refs {
		switch ref.Type {
		case "ORDER":
			orderRef = ref.ID
		case "FULFILLMENT":
			if ref.ID != fulfillForth && ref.ID != fulfillReturn {
				return "", refuse(codeIssueFulfillment, "fulfillment does not exist")
			}
		case "ITEM":
			if ref.ID != itemForward && ref.ID != itemReturn {
				return "", refuse(codeIssueItem, "item does not exist")
			}
		}
	}
	var id string
	err := s.pool.QueryRow(ctx, `SELECT id::text FROM logistics_orders WHERE bap_id = $1 AND order_id = $2`, bapID, orderRef).Scan(&id)
	if db.IsNoRows(err) {
		return "", refuse(codeIssueOrder, "order does not exist")
	}
	return id, err
}

// ourActor is how we appear in a complaint.
func (s *Service) ourActor() map[string]any {
	return map[string]any{"id": ourActorID, "type": "COUNTERPARTY_NP", "info": map[string]any{
		"org":     map[string]string{"name": s.cfg.SubscriberID + "::" + domain},
		"contact": map[string]string{"phone": s.cfg.SupportPhone, "email": s.cfg.SupportEmail},
		"person":  map[string]string{"name": s.cfg.SupportName},
	}}
}

// issue records a complaint or its next step and acknowledges it.
func (s *Service) issue(ctx context.Context, env envelope) (map[string]any, error) {
	f, doc, err := parseIssue(env.Message)
	if err != nil {
		return nil, err
	}
	c := env.Context
	orderID, err := s.issueOrder(ctx, c.BapID, f.Refs)
	if err != nil {
		return nil, err
	}

	var duplicate bool
	if err := s.pool.QueryRow(ctx, `
		SELECT EXISTS (SELECT 1 FROM igm_issues WHERE bap_id = $1 AND order_id = $2 AND category = $3 AND category <> ''
		               AND issue_id <> $4 AND status <> $5)`,
		c.BapID, orderID, f.Descriptor.Code, f.ID, issueClosed).Scan(&duplicate); err != nil {
		return nil, err
	}
	if duplicate {
		return nil, refuse(codeIssueDuplicate, "an open complaint already exists for this order and category")
	}

	// A complaint we already resolved or closed stays that way unless it is escalated.
	status := issueProcessing
	if f.Status == issueClosed || f.Status == issueResolved {
		status = f.Status
	}
	document, err := json.Marshal(doc)
	if err != nil {
		return nil, err
	}
	if _, err := s.pool.Exec(ctx, `
		INSERT INTO igm_issues (bap_id, issue_id, bap_uri, transaction_id, order_id, category, status, level, document)
		VALUES ($1, $2, $3, $4, $5, $6, $7, $8, $9)
		ON CONFLICT (bap_id, issue_id) DO UPDATE SET bap_uri = $3, status = $7, level = $8, document = $9, updated_at = now()`,
		c.BapID, f.ID, c.BapURI, c.TransactionID, orderID, f.Descriptor.Code, status, f.Level, document); err != nil {
		return nil, err
	}

	for _, action := range f.Actions {
		if err := s.addAction(ctx, c.BapID, f.ID, action); err != nil {
			return nil, err
		}
	}
	// Each step from the complainant is acknowledged once; closing needs no answer beyond the record.
	if status != issueClosed {
		last, _ := f.Actions[len(f.Actions)-1]["id"].(string)
		ours := map[string]any{
			"id":            "OMNI-" + uuid.NewSHA1(uuid.NameSpaceOID, []byte(c.BapID+"|"+f.ID+"|"+last)).String(),
			"descriptor":    map[string]string{"code": issueProcessing, "short_desc": issueAcknowledgedText},
			"updated_at":    stamp(s.now()),
			"action_by":     ourActorID,
			"actor_details": map[string]string{"name": s.cfg.SupportName},
		}
		if err := s.addAction(ctx, c.BapID, f.ID, ours); err != nil {
			return nil, err
		}
	}

	current, err := s.renderIssue(ctx, c.BapID, f.ID)
	if err != nil {
		return nil, err
	}
	return map[string]any{
		"update_target": []any{map[string]string{"path": "issue.actions", "action": "APPENDED"}},
		"issue":         current,
	}, nil
}

func (s *Service) addAction(ctx context.Context, bapID, issueID string, action map[string]any) error {
	raw, err := json.Marshal(action)
	if err != nil {
		return err
	}
	id, _ := action["id"].(string)
	_, err = s.pool.Exec(ctx, `
		INSERT INTO igm_actions (bap_id, issue_id, action_id, action) VALUES ($1, $2, $3, $4)
		ON CONFLICT (bap_id, issue_id, action_id) DO NOTHING`, bapID, issueID, id, raw)
	return err
}

// renderIssue writes the complaint as it stands, with the full trail and ourselves as respondent.
func (s *Service) renderIssue(ctx context.Context, bapID, issueID string) (map[string]any, error) {
	var status, level string
	var document []byte
	err := s.pool.QueryRow(ctx, `SELECT status, level, document FROM igm_issues WHERE bap_id = $1 AND issue_id = $2`, bapID, issueID).
		Scan(&status, &level, &document)
	if db.IsNoRows(err) {
		return nil, refuse(codeIssueUnknown, "issue does not exist")
	}
	if err != nil {
		return nil, err
	}
	var doc map[string]any
	if err := json.Unmarshal(document, &doc); err != nil {
		return nil, err
	}

	rows, err := s.pool.Query(ctx, `SELECT action FROM igm_actions WHERE bap_id = $1 AND issue_id = $2 ORDER BY seq`, bapID, issueID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var actions []any
	var last string
	for rows.Next() {
		var raw []byte
		var action map[string]any
		if err := rows.Scan(&raw); err != nil {
			return nil, err
		}
		if err := json.Unmarshal(raw, &action); err != nil {
			return nil, err
		}
		last, _ = action["id"].(string)
		actions = append(actions, action)
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}

	actors, _ := doc["actors"].([]any)
	if !slices.ContainsFunc(actors, func(a any) bool {
		actor, _ := a.(map[string]any)
		return actor["id"] == ourActorID
	}) {
		actors = append(actors, s.ourActor())
	}
	respondents, _ := doc["respondent_ids"].([]any)
	if !slices.Contains(respondents, any(ourActorID)) {
		respondents = append(respondents, ourActorID)
	}
	doc["actors"], doc["respondent_ids"] = actors, respondents
	doc["actions"], doc["last_action_id"] = actions, last
	doc["status"], doc["level"] = status, level
	doc["updated_at"] = stamp(s.now())
	return doc, nil
}

func (s *Service) issueStatus(ctx context.Context, env envelope) (map[string]any, error) {
	var msg struct {
		IssueID string `json:"issue_id"`
		Issue   struct {
			ID string `json:"id"`
		} `json:"issue"`
	}
	if json.Unmarshal(env.Message, &msg) != nil {
		return nil, refuse(codeIssueInvalid, "issue_id is required")
	}
	id := msg.IssueID
	if id == "" {
		id = msg.Issue.ID
	}
	current, err := s.renderIssue(ctx, env.Context.BapID, id)
	if err != nil {
		return nil, err
	}
	return map[string]any{"issue": current}, nil
}
