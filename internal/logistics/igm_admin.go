package logistics

import (
	"context"
	"crypto/subtle"
	_ "embed"
	"encoding/json"
	"errors"
	"io"
	"log/slog"
	"math"
	"net/http"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/go-chi/chi/v5"
	"github.com/google/uuid"
	"github.com/omni/ride/internal/platform/db"
	"github.com/omni/ride/internal/platform/jobs"
)

//go:embed complaints.html
var complaintsPage []byte

const (
	jobIssuePush  = "logistics_issue_push"
	minAdminToken = 32
)

// Resolutions we offer on a delivery.
var offerable = []string{"REFUND", "NO_ACTION", "CANCEL", "RETURN"}

// MountComplaints serves the complaints desk. It stays off until a long enough admin token is set.
func (s *Service) MountComplaints(r chi.Router) {
	if len(s.cfg.AdminToken) < minAdminToken {
		return
	}
	r.Get("/", func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "text/html; charset=utf-8")
		w.Header().Set("Cache-Control", "no-store")
		w.Header().Set("Content-Security-Policy", "default-src 'none'; script-src 'unsafe-inline'; style-src 'unsafe-inline'; connect-src 'self'; frame-ancestors 'none'")
		_, _ = w.Write(complaintsPage)
	})
	r.Route("/api", func(r chi.Router) {
		r.Use(s.requireAdmin)
		r.Get("/", s.listIssues)
		r.Get("/{ref}", s.showIssue)
		r.Post("/{ref}/request-info", s.requestInfo)
		r.Post("/{ref}/propose", s.propose)
		r.Post("/{ref}/resolve", s.resolveIssue)
	})
}

func (s *Service) requireAdmin(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		given := strings.TrimPrefix(r.Header.Get("Authorization"), "Bearer ")
		if subtle.ConstantTimeCompare([]byte(given), []byte(s.cfg.AdminToken)) != 1 {
			writeJSON(w, http.StatusUnauthorized, map[string]string{"error": "wrong or missing admin key"})
			return
		}
		w.Header().Set("Cache-Control", "no-store")
		next.ServeHTTP(w, r)
	})
}

var isoDuration = regexp.MustCompile(`^P(?:(\d+)D)?(?:T(?:(\d+)H)?(?:(\d+)M)?)?$`)

// due adds the time the complainant expects, such as PT2H or P1D, to when the complaint arrived.
func due(from time.Time, expected any) *time.Time {
	m, _ := expected.(map[string]any)
	value, _ := m["duration"].(string)
	parts := isoDuration.FindStringSubmatch(value)
	if parts == nil {
		return nil
	}
	n := func(i int) time.Duration {
		v, _ := strconv.Atoi(parts[i])
		return time.Duration(v)
	}
	at := from.Add(n(1)*24*time.Hour + n(2)*time.Hour + n(3)*time.Minute)
	return &at
}

type issueSummary struct {
	Ref           string     `json:"ref"`
	IssueID       string     `json:"issueId"`
	Buyer         string     `json:"buyer"`
	OrderID       string     `json:"orderId"`
	Category      string     `json:"category"`
	Status        string     `json:"status"`
	Level         string     `json:"level"`
	CreatedAt     time.Time  `json:"createdAt"`
	ResolutionDue *time.Time `json:"resolutionDue"`
	Overdue       bool       `json:"overdue"`
}

func (s *Service) listIssues(w http.ResponseWriter, r *http.Request) {
	rows, err := s.pool.Query(r.Context(), `
		SELECT i.ref::text, i.issue_id, i.bap_id, o.order_id, i.category, i.status, i.level, i.created_at, i.document
		FROM igm_issues i JOIN logistics_orders o ON o.id = i.order_id
		ORDER BY (i.status IN ('CLOSED', 'RESOLVED')), i.created_at DESC LIMIT 200`)
	if err != nil {
		adminFailure(w, err)
		return
	}
	defer rows.Close()
	list := []issueSummary{}
	for rows.Next() {
		var i issueSummary
		var document []byte
		if err := rows.Scan(&i.Ref, &i.IssueID, &i.Buyer, &i.OrderID, &i.Category, &i.Status, &i.Level, &i.CreatedAt, &document); err != nil {
			adminFailure(w, err)
			return
		}
		var doc map[string]any
		_ = json.Unmarshal(document, &doc)
		i.ResolutionDue = due(i.CreatedAt, doc["expected_resolution_time"])
		open := i.Status != issueResolved && i.Status != issueClosed
		i.Overdue = open && i.ResolutionDue != nil && s.now().After(*i.ResolutionDue)
		list = append(list, i)
	}
	if err := rows.Err(); err != nil {
		adminFailure(w, err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"complaints": list})
}

type issueKey struct {
	bapID, issueID, status, orderID string
}

func (s *Service) issueByRef(ctx context.Context, ref string) (issueKey, error) {
	var k issueKey
	if _, err := uuid.Parse(ref); err != nil {
		return k, errNoIssue
	}
	err := s.pool.QueryRow(ctx, `SELECT bap_id, issue_id, status, order_id::text FROM igm_issues WHERE ref = $1`, ref).
		Scan(&k.bapID, &k.issueID, &k.status, &k.orderID)
	if db.IsNoRows(err) {
		return k, errNoIssue
	}
	return k, err
}

var errNoIssue = errors.New("complaint not found")

func adminFailure(w http.ResponseWriter, err error) {
	if errors.Is(err, errNoIssue) {
		writeJSON(w, http.StatusNotFound, map[string]string{"error": err.Error()})
		return
	}
	slog.Error("complaints desk", "err", err)
	writeJSON(w, http.StatusInternalServerError, map[string]string{"error": "something went wrong"})
}

// showIssue returns the complaint with what is needed to judge it: the delivery's record.
func (s *Service) showIssue(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()
	k, err := s.issueByRef(ctx, chi.URLParam(r, "ref"))
	if err != nil {
		adminFailure(w, err)
		return
	}
	complaint, err := s.renderIssue(ctx, k.bapID, k.issueID)
	if err != nil {
		adminFailure(w, err)
		return
	}
	order, err := s.load(ctx, "id = $1", k.orderID)
	if err != nil || order == nil {
		adminFailure(w, errors.Join(errNoIssue, err))
		return
	}
	delivery := map[string]any{
		"orderId": order.orderID, "state": order.state, "fee": order.fee, "total": s.total(order),
		"createdAt": order.created, "pickedUpAt": order.pickedUpAt, "deliveredAt": order.deliveredAt,
		"returnedAt": order.returnedAt, "cancelReason": order.reason,
	}
	if order.driverID != nil {
		var name string
		var phone *string
		if err := s.pool.QueryRow(ctx, `SELECT p.full_name, u.phone FROM driver_profiles p JOIN users u ON u.id = p.user_id WHERE p.id = $1`,
			*order.driverID).Scan(&name, &phone); err != nil && !db.IsNoRows(err) {
			adminFailure(w, err)
			return
		}
		delivery["rider"] = map[string]any{"name": name, "phone": phone}
	}
	writeJSON(w, http.StatusOK, map[string]any{"complaint": complaint, "delivery": delivery})
}

// total is the most a delivery can cost the buyer, which caps any refund.
func (s *Service) total(r *record) float64 {
	delivery := r.fee
	if r.cancelCharge != nil {
		delivery = *r.cancelCharge
	}
	value, _ := strconv.ParseFloat(s.bill(delivery, r.returnCharge)["price"].(money).Value, 64)
	return value
}

func readBody(w http.ResponseWriter, r *http.Request, into any) bool {
	if json.NewDecoder(io.LimitReader(r.Body, 8<<10)).Decode(into) != nil {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "invalid request"})
		return false
	}
	return true
}

// openIssue finds a complaint that can still be worked on.
func (s *Service) openIssue(w http.ResponseWriter, r *http.Request) (issueKey, bool) {
	k, err := s.issueByRef(r.Context(), chi.URLParam(r, "ref"))
	if err != nil {
		adminFailure(w, err)
		return k, false
	}
	if k.status == issueClosed || k.status == issueResolved {
		writeJSON(w, http.StatusConflict, map[string]string{"error": "the complaint is already " + strings.ToLower(k.status)})
		return k, false
	}
	return k, true
}

// act adds our step to the trail and queues the message telling the complainant.
func (s *Service) act(ctx context.Context, k issueKey, descriptor map[string]string, extra map[string]any) error {
	action := map[string]any{
		"id": "OMNI-" + uuid.NewString(), "descriptor": descriptor, "updated_at": stamp(s.now()),
		"action_by": ourActorID, "actor_details": map[string]string{"name": s.cfg.SupportName},
	}
	for key, v := range extra {
		action[key] = v
	}
	if err := s.addAction(ctx, k.bapID, k.issueID, action); err != nil {
		return err
	}
	if _, err := s.pool.Exec(ctx, `UPDATE igm_issues SET updated_at = now() WHERE bap_id = $1 AND issue_id = $2`, k.bapID, k.issueID); err != nil {
		return err
	}
	return s.queue.Enqueue(ctx, jobIssuePush, issuePush{BapID: k.bapID, IssueID: k.issueID}, jobs.Options{MaxAttempts: 8})
}

func (s *Service) done(w http.ResponseWriter, err error) {
	if err != nil {
		adminFailure(w, err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]bool{"ok": true})
}

func (s *Service) requestInfo(w http.ResponseWriter, r *http.Request) {
	var in struct {
		Question string `json:"question"`
	}
	if !readBody(w, r, &in) {
		return
	}
	if strings.TrimSpace(in.Question) == "" {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "write the question to ask"})
		return
	}
	k, ok := s.openIssue(w, r)
	if !ok {
		return
	}
	s.done(w, s.act(r.Context(), k, map[string]string{"code": "INFO_REQUESTED", "name": "INFO001", "short_desc": in.Question}, nil))
}

func (s *Service) propose(w http.ResponseWriter, r *http.Request) {
	var in struct {
		Options []struct {
			Code         string  `json:"code"`
			Note         string  `json:"note"`
			RefundAmount float64 `json:"refundAmount"`
		} `json:"options"`
	}
	if !readBody(w, r, &in) {
		return
	}
	k, ok := s.openIssue(w, r)
	if !ok {
		return
	}
	order, err := s.load(r.Context(), "id = $1", k.orderID)
	if err != nil || order == nil {
		adminFailure(w, errors.Join(errNoIssue, err))
		return
	}
	bad := func(message string) { writeJSON(w, http.StatusBadRequest, map[string]string{"error": message}) }
	if len(in.Options) == 0 || len(in.Options) > len(offerable) {
		bad("offer between one and four options")
		return
	}

	parent := "RP-" + uuid.NewString()
	at := stamp(s.now())
	resolutions := []any{map[string]any{
		"id": parent, "updated_at": at, "proposed_by": ourActorID,
		"descriptor": map[string]string{"code": "PARENT", "short_desc": "Please select one of the options"},
	}}
	for _, o := range in.Options {
		if !slices.Contains(offerable, o.Code) || strings.TrimSpace(o.Note) == "" {
			bad("each option needs a known code and a note")
			return
		}
		details := []any{map[string]any{"descriptor": map[string]string{"code": "ITEM"}, "value": itemForward}}
		if o.Code == "REFUND" {
			amount := math.Round(o.RefundAmount*100) / 100
			if amount <= 0 || amount > s.total(order) {
				bad("the refund must be above zero and no more than the delivery's total")
				return
			}
			details = append(details, map[string]any{"descriptor": map[string]string{"code": "REFUND_AMOUNT"},
				"value": strconv.FormatFloat(amount, 'f', 2, 64)})
		}
		resolutions = append(resolutions, map[string]any{
			"id": "R-" + uuid.NewString(), "ref_id": parent, "ref_type": "PARENT", "updated_at": at, "proposed_by": ourActorID,
			"descriptor": map[string]string{"code": o.Code, "short_desc": o.Note},
			"tags":       []any{map[string]any{"descriptor": map[string]string{"code": "RESOLUTION_DETAILS"}, "list": details}},
		})
	}
	raw, err := json.Marshal(resolutions)
	if err != nil {
		adminFailure(w, err)
		return
	}
	if _, err := s.pool.Exec(r.Context(), `UPDATE igm_issues SET resolutions = $3 WHERE bap_id = $1 AND issue_id = $2`,
		k.bapID, k.issueID, raw); err != nil {
		adminFailure(w, err)
		return
	}
	s.done(w, s.act(r.Context(), k, map[string]string{"code": "RESOLUTION_PROPOSED", "short_desc": "Resolution is proposed"},
		map[string]any{"ref_id": parent, "ref_type": "RESOLUTIONS"}))
}

// resolveIssue closes our side without the complainant choosing an option.
func (s *Service) resolveIssue(w http.ResponseWriter, r *http.Request) {
	var in struct {
		Note string `json:"note"`
	}
	if !readBody(w, r, &in) {
		return
	}
	if strings.TrimSpace(in.Note) == "" {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "say how it was resolved"})
		return
	}
	k, ok := s.openIssue(w, r)
	if !ok {
		return
	}
	if _, err := s.pool.Exec(r.Context(), `UPDATE igm_issues SET status = $3 WHERE bap_id = $1 AND issue_id = $2`,
		k.bapID, k.issueID, issueResolved); err != nil {
		adminFailure(w, err)
		return
	}
	s.done(w, s.act(r.Context(), k, map[string]string{"code": issueResolved, "short_desc": in.Note}, nil))
}

type issuePush struct {
	BapID   string `json:"bap"`
	IssueID string `json:"issue"`
}

// pushIssue sends an unprompted on_issue with the complaint as it now stands.
func (s *Service) pushIssue(ctx context.Context, raw json.RawMessage) error {
	var job issuePush
	if json.Unmarshal(raw, &job) != nil {
		return nil
	}
	var stored []byte
	err := s.pool.QueryRow(ctx, `SELECT context FROM igm_issues WHERE bap_id = $1 AND issue_id = $2`, job.BapID, job.IssueID).Scan(&stored)
	if db.IsNoRows(err) {
		return nil
	}
	if err != nil {
		return err
	}
	var c requestContext
	if err := json.Unmarshal(stored, &c); err != nil {
		return err
	}
	current, err := s.renderIssue(ctx, job.BapID, job.IssueID)
	if err != nil {
		return err
	}
	c.Action, c.MessageID, c.TTL = "on_issue", uuid.NewString(), "PT30S"
	c.BppID, c.BppURI = s.cfg.SubscriberID, s.cfg.SubscriberURL
	c.Timestamp = s.now().UTC().Format("2006-01-02T15:04:05.000Z")
	return s.send(ctx, c, c.Action, map[string]any{"context": c, "message": issueMessage(current)})
}
