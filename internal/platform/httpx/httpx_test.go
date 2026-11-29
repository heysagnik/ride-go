package httpx

import (
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

type sample struct {
	Name string `json:"name"`
	Age  int    `json:"age"`
}

func (s *sample) Validate() []FieldError {
	var errs Errs
	errs.Require(s.Name != "", "name", "name is required")
	errs.Require(s.Age >= 0, "age", "age must not be negative")
	return errs
}

func decode(body string) (*httptest.ResponseRecorder, sample, bool) {
	rec := httptest.NewRecorder()
	req := httptest.NewRequest("POST", "/", strings.NewReader(body))
	var s sample
	ok := Decode(rec, req, &s)
	return rec, s, ok
}

func TestDecodeAcceptsValidBodies(t *testing.T) {
	_, s, ok := decode(`{"name":"Asha","age":30}`)
	if !ok || s.Name != "Asha" || s.Age != 30 {
		t.Fatalf("decoded %+v ok=%v", s, ok)
	}
}

func TestDecodeReportsFieldErrorsInTheZodShape(t *testing.T) {
	rec, _, ok := decode(`{"age":-1}`)
	if ok || rec.Code != http.StatusBadRequest {
		t.Fatalf("ok=%v status=%d", ok, rec.Code)
	}
	body := rec.Body.String()
	for _, want := range []string{`"error":"Validation Error"`, `"path":"name"`, `"path":"age"`} {
		if !strings.Contains(body, want) {
			t.Errorf("response %s lacks %s", body, want)
		}
	}
}

func TestDecodeHandlesEmptyAndBrokenBodies(t *testing.T) {
	if rec, _, ok := decode(``); ok || rec.Code != 400 {
		t.Errorf("an empty body fails validation: ok=%v status=%d", ok, rec.Code)
	}
	if rec, _, ok := decode(`{not json`); ok || rec.Code != 400 {
		t.Errorf("broken json: ok=%v status=%d", ok, rec.Code)
	}
	if rec, _, ok := decode(`{"name": 5}`); ok || rec.Code != 400 {
		t.Errorf("wrong type: ok=%v status=%d", ok, rec.Code)
	}
}

func TestBearer(t *testing.T) {
	r := httptest.NewRequest("GET", "/", nil)
	if _, ok := Bearer(r); ok {
		t.Error("no header")
	}
	r.Header.Set("Authorization", "Basic abc")
	if _, ok := Bearer(r); ok {
		t.Error("wrong scheme")
	}
	r.Header.Set("Authorization", "Bearer  tok123 ")
	if tok, ok := Bearer(r); !ok || tok != "tok123" {
		t.Errorf("token %q %v", tok, ok)
	}
}

func TestWriteErrMapsStatusErrors(t *testing.T) {
	rec := httptest.NewRecorder()
	WriteErr(rec, NewStatusError(409, "taken %s", "already"))
	if rec.Code != 409 || !strings.Contains(rec.Body.String(), `"error":"taken already"`) {
		t.Fatalf("%d %s", rec.Code, rec.Body.String())
	}
	rec = httptest.NewRecorder()
	WriteErr(rec, http.ErrAbortHandler)
	if rec.Code != 500 || strings.Contains(rec.Body.String(), "abort") {
		t.Fatalf("unexpected errors must not leak details: %d %s", rec.Code, rec.Body.String())
	}
}

func TestRoleGuard(t *testing.T) {
	handler := RoleGuard("driver", "admin")(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) { w.WriteHeader(204) }))
	call := func(role string) int {
		req := httptest.NewRequest("GET", "/", nil)
		if role != "" {
			req = req.WithContext(WithUser(req.Context(), User{ID: "u", Role: role}))
		}
		rec := httptest.NewRecorder()
		handler.ServeHTTP(rec, req)
		return rec.Code
	}
	if call("driver") != 204 || call("admin") != 204 {
		t.Error("allowed roles pass")
	}
	if call("customer") != 403 || call("") != 403 {
		t.Error("other roles and anonymous callers are refused")
	}
}

func TestRecovererTurnsPanicsInto500(t *testing.T) {
	h := Recoverer(http.HandlerFunc(func(http.ResponseWriter, *http.Request) { panic("boom") }))
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, httptest.NewRequest("GET", "/", nil))
	if rec.Code != 500 || strings.Contains(rec.Body.String(), "boom") {
		t.Fatalf("%d %s", rec.Code, rec.Body.String())
	}
}

func TestClientIP(t *testing.T) {
	r := httptest.NewRequest("GET", "/", nil)
	r.RemoteAddr = "10.0.0.5:1234"
	if ClientIP(r) != "10.0.0.5" {
		t.Error("remote addr")
	}
	r.Header.Set("X-Forwarded-For", "203.0.113.9, 10.0.0.1")
	if ClientIP(r) != "203.0.113.9" {
		t.Error("first forwarded address")
	}
}
