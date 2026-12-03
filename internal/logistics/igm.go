package logistics

import (
	"context"
	"encoding/json"
	"log/slog"
	"strings"

	"github.com/google/uuid"
	"github.com/omni/ride/internal/platform/db"
	"github.com/omni/ride/internal/platform/jobs"
)

// Issue and grievance management (IGM 2.0): a buyer app complains about a delivery and we answer.
const (
	issueProcessing    = "PROCESSING"
	issueClosed        = "CLOSED"
	issueResolved      = "RESOLVED"
	issueGrievance     = "GRIEVANCE"
	issueGrievanceWire = "GREVIENCE"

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

// issueOrder finds the delivery a complaint is about. A real order number is held to its fulfillment and item
// ids. Otherwise the complaint's transaction identifies the order, within the same buyer app: ONDC's test buyer
// sends placeholder ids.
func (s *Service) issueOrder(ctx context.Context, bapID, transactionID string, refs []issueRef) (string, error) {
	var orderRef string
	var wrong error
	for _, ref := range refs {
		switch ref.Type {
		case "ORDER":
			orderRef = ref.ID
		case "FULFILLMENT":
			if ref.ID != fulfillForth && ref.ID != fulfillReturn {
				wrong = refuse(codeIssueFulfillment, "fulfillment does not exist")
			}
		case "ITEM":
			if ref.ID != itemForward && ref.ID != itemReturn {
				wrong = refuse(codeIssueItem, "item does not exist")
			}
		}
	}
	var id string
	err := s.pool.QueryRow(ctx, `SELECT id::text FROM logistics_orders WHERE bap_id = $1 AND order_id = $2`, bapID, orderRef).Scan(&id)
	if err == nil {
		return id, wrong
	}
	if !db.IsNoRows(err) {
		return "", err
	}
	err = s.pool.QueryRow(ctx, `
		SELECT id::text FROM logistics_orders WHERE bap_id = $1 AND transaction_id = $2 ORDER BY created_at DESC LIMIT 1`,
		bapID, transactionID).Scan(&id)
	if db.IsNoRows(err) {
		return "", refuse(codeIssueOrder, "order does not exist")
	}
	return id, err
}

// counterparties returns the ids under which a copy of the complaint refers to us or our grievance officer.
func counterparties(doc map[string]any) map[string]bool {
	ids := map[string]bool{ourActorID: true}
	actors, _ := doc["actors"].([]any)
	for _, a := range actors {
		actor, _ := a.(map[string]any)
		id, _ := actor["id"].(string)
		if kind, _ := actor["type"].(string); id != "" && strings.HasPrefix(kind, "COUNTERPARTY_NP") {
			ids[id] = true
		}
	}
	return ids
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
	if isIssueV1(env.Message) {
		return s.issueV1(ctx, env)
	}
	f, doc, err := parseIssue(env.Message)
	if err != nil {
		return nil, err
	}
	c := env.Context
	orderID, err := s.issueOrder(ctx, c.BapID, c.TransactionID, f.Refs)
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

	var stored, level string
	var offered []byte
	err = s.pool.QueryRow(ctx, `SELECT status, level, resolutions FROM igm_issues WHERE bap_id = $1 AND issue_id = $2`, c.BapID, f.ID).
		Scan(&stored, &level, &offered)
	if err != nil && !db.IsNoRows(err) {
		return nil, err
	}

	latest := f.Actions[len(f.Actions)-1]
	latestID, _ := latest["id"].(string)
	descriptor, _ := latest["descriptor"].(map[string]any)
	code, _ := descriptor["code"].(string)

	// Where this step leaves the complaint, and what we answer with.
	status := issueProcessing
	reply := map[string]string{"code": issueProcessing, "short_desc": issueAcknowledgedText}
	var replyRef map[string]any
	switch {
	case stored == issueClosed || f.Status == issueClosed:
		status = issueClosed
	case code == "RESOLUTION_ACCEPTED" && len(offered) > len("[]"):
		status = issueResolved
		reply = map[string]string{"code": issueResolved, "short_desc": "Resolution accepted. Any refund is recorded and will be settled"}
		if ref, _ := latest["ref_id"].(string); ref != "" {
			replyRef = map[string]any{"ref_id": ref, "ref_type": "RESOLUTIONS"}
		}
	case f.Status == issueResolved:
		status = issueResolved
	}
	if f.Level == issueGrievanceWire {
		f.Level = issueGrievance
	}
	if level == issueGrievance || code == "ESCALATED" {
		level = issueGrievance
	} else {
		level = f.Level
	}

	document, err := json.Marshal(doc)
	if err != nil {
		return nil, err
	}
	replyContext := c
	replyContext.BppID, replyContext.BppURI = s.cfg.SubscriberID, s.cfg.SubscriberURL
	contextJSON, err := json.Marshal(replyContext)
	if err != nil {
		return nil, err
	}
	if _, err := s.pool.Exec(ctx, `
		INSERT INTO igm_issues (bap_id, issue_id, bap_uri, transaction_id, order_id, category, status, level, document, context)
		VALUES ($1, $2, $3, $4, $5, $6, $7, $8, $9, $10)
		ON CONFLICT (bap_id, issue_id) DO UPDATE SET bap_uri = $3, status = $7, level = $8, document = $9, context = $10, updated_at = now()`,
		c.BapID, f.ID, c.BapURI, c.TransactionID, orderID, f.Descriptor.Code, status, level, document, contextJSON); err != nil {
		return nil, err
	}
	ours := counterparties(doc)
	for _, action := range f.Actions {
		if by, _ := action["action_by"].(string); ours[by] {
			continue
		}
		if err := s.addAction(ctx, c.BapID, f.ID, action); err != nil {
			return nil, err
		}
	}
	if stored == "" {
		slog.Warn("new delivery complaint", "bap", c.BapID, "issue", f.ID, "category", f.Descriptor.Code)
	}

	// Closing needs no answer. An accepted resolution is then reflected on the order itself.
	if status == issueClosed {
		// The order is only updated for an accepted offer that changes something. An accepted id we do not know
		// (ONDC's test buyer sends its own) counts as whichever offer could change the order.
		var changes bool
		if err := s.pool.QueryRow(ctx, `
			SELECT EXISTS (
				SELECT 1 FROM igm_actions a JOIN igm_issues i USING (bap_id, issue_id),
				     jsonb_array_elements(i.resolutions) r
				WHERE a.bap_id = $1 AND a.issue_id = $2 AND a.action->'descriptor'->>'code' = 'RESOLUTION_ACCEPTED'
				  AND r->'descriptor'->>'code' NOT IN ('PARENT', 'NO_ACTION')
				  AND (r->>'id' = a.action->>'ref_id' OR NOT EXISTS (
				       SELECT 1 FROM jsonb_array_elements(i.resolutions) o WHERE o->>'id' = a.action->>'ref_id')))`,
			c.BapID, f.ID).Scan(&changes); err != nil {
			return nil, err
		}
		if stored != issueClosed && changes {
			return nil, s.queue.Enqueue(ctx, jobPush, orderJob{ID: orderID, Action: "on_update", Issue: f.ID}, jobs.Options{MaxAttempts: 8})
		}
		return nil, nil
	}
	// Each step from the complainant is answered once.
	answer := map[string]any{
		"id":            "OMNI-" + uuid.NewSHA1(uuid.NameSpaceOID, []byte(c.BapID+"|"+f.ID+"|"+latestID)).String(),
		"descriptor":    reply,
		"updated_at":    stamp(s.now()),
		"action_by":     ourActorID,
		"actor_details": map[string]string{"name": s.cfg.SupportName},
	}
	for k, v := range replyRef {
		answer[k] = v
	}
	if err := s.addAction(ctx, c.BapID, f.ID, answer); err != nil {
		return nil, err
	}

	current, err := s.renderIssue(ctx, c.BapID, f.ID)
	if err != nil {
		return nil, err
	}
	return issueMessage(current), nil
}

func issueMessage(current map[string]any) map[string]any {
	return map[string]any{
		"update_target": []any{map[string]string{"path": "issue.actions", "action": "APPENDED"}},
		"issue":         current,
	}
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
	var document, offered []byte
	err := s.pool.QueryRow(ctx, `SELECT status, level, document, resolutions FROM igm_issues WHERE bap_id = $1 AND issue_id = $2`, bapID, issueID).
		Scan(&status, &level, &document, &offered)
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

	theirs := counterparties(doc)
	listed, _ := doc["actors"].([]any)
	var actors []any
	for _, a := range listed {
		actor, _ := a.(map[string]any)
		if id, _ := actor["id"].(string); !theirs[id] {
			actors = append(actors, a)
		}
	}
	actors = append(actors, s.ourActor())
	given, _ := doc["respondent_ids"].([]any)
	respondents := []any{ourActorID}
	for _, id := range given {
		if name, _ := id.(string); !theirs[name] {
			respondents = append(respondents, id)
		}
	}
	var resolutions []any
	if err := json.Unmarshal(offered, &resolutions); err != nil {
		return nil, err
	}
	if len(resolutions) > 0 {
		doc["resolutions"], doc["resolver_ids"] = resolutions, []any{ourActorID}
	}
	// A grievance officer is named only when one has been appointed.
	const groID = ourActorID + "-GRO"
	if s.cfg.GROName != "" && (len(resolutions) > 0 || level == issueGrievance) {
		actors = append(actors, map[string]any{"id": groID, "type": "COUNTERPARTY_NP_GRO", "info": map[string]any{
			"org":     map[string]string{"name": s.cfg.SubscriberID + "::" + domain},
			"contact": map[string]string{"phone": s.cfg.GROPhone, "email": s.cfg.GROEmail},
			"person":  map[string]string{"name": s.cfg.GROName},
		}})
	}
	doc["actors"], doc["respondent_ids"] = actors, respondents
	doc["actions"], doc["last_action_id"] = actions, last
	if level == issueGrievance {
		// IGM 2.0.0 spells the grievance level this way, and the network validates against it.
		level = issueGrievanceWire
	}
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
	old, err := s.storedIssueV1(ctx, env.Context.BapID, id)
	if err != nil {
		return nil, err
	}
	if old != nil {
		return s.issueStatusV1(ctx, env.Context, old), nil
	}
	current, err := s.renderIssue(ctx, env.Context.BapID, id)
	if err != nil {
		return nil, err
	}
	return map[string]any{"issue": current}, nil
}
