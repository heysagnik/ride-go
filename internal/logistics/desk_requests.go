package logistics

import (
	"bytes"
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"

	"github.com/go-chi/chi/v5"
	"github.com/omni/ride/internal/platform/db"
)

// The web admin's complaints desk reaches us through the shared database rather than over HTTP:
// it writes a desk_requests row and queues this job, and we answer by writing the result back.
const jobDesk = "logistics_desk"

func (s *Service) deskRouter() http.Handler {
	r := chi.NewRouter()
	r.Get("/{ref}", s.showIssue)
	r.Post("/{ref}/request-info", s.requestInfo)
	r.Post("/{ref}/propose", s.propose)
	r.Post("/{ref}/resolve", s.resolveIssue)
	return r
}

func (s *Service) runDesk(ctx context.Context, raw json.RawMessage) error {
	var job struct {
		ID string `json:"id"`
	}
	if json.Unmarshal(raw, &job) != nil {
		return nil
	}
	var ref, action string
	var body []byte
	err := s.pool.QueryRow(ctx, `SELECT ref, action, body FROM desk_requests WHERE id = $1 AND status = 'pending'`, job.ID).
		Scan(&ref, &action, &body)
	if db.IsNoRows(err) {
		return nil
	}
	if err != nil {
		return err
	}
	method, path := http.MethodPost, "/"+ref+"/"+action
	if action == "show" {
		method, path = http.MethodGet, "/"+ref
	}
	req := httptest.NewRequest(method, path, bytes.NewReader(body)).WithContext(ctx)
	req.Header.Set("Content-Type", "application/json")
	rec := httptest.NewRecorder()
	s.deskRouter().ServeHTTP(rec, req)

	result := rec.Body.Bytes()
	if !json.Valid(result) {
		result, _ = json.Marshal(map[string]string{"error": "something went wrong"})
	}
	_, err = s.pool.Exec(ctx, `UPDATE desk_requests SET status = 'done', http_status = $2, result = $3, finished_at = now() WHERE id = $1`,
		job.ID, rec.Code, result)
	return err
}
