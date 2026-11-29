package httpx

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"strings"
)

type ctxKey int

const userKey ctxKey = 1

type User struct {
	ID         string `json:"id"`
	Email      string `json:"email"`
	Role       string `json:"role"`
	IsVerified bool   `json:"isVerified"`
}

func WithUser(ctx context.Context, u User) context.Context { return context.WithValue(ctx, userKey, u) }

func UserFrom(ctx context.Context) (User, bool) {
	u, ok := ctx.Value(userKey).(User)
	return u, ok
}

func MustUser(r *http.Request) User {
	u, _ := UserFrom(r.Context())
	return u
}

func JSON(w http.ResponseWriter, status int, body any) {
	w.Header().Set("Content-Type", "application/json; charset=utf-8")
	w.WriteHeader(status)
	if err := json.NewEncoder(w).Encode(body); err != nil {
		slog.Warn("encode response", "err", err)
	}
}

func Error(w http.ResponseWriter, status int, message string) {
	JSON(w, status, map[string]string{"error": message})
}

type FieldError struct {
	Path    string `json:"path"`
	Message string `json:"message"`
}

func ValidationError(w http.ResponseWriter, details ...FieldError) {
	JSON(w, http.StatusBadRequest, map[string]any{"error": "Validation Error", "details": details})
}

// Validator is implemented by request bodies that can check themselves.
type Validator interface {
	Validate() []FieldError
}

const maxBody = 1 << 20

func Decode(w http.ResponseWriter, r *http.Request, dst any) bool {
	body, err := io.ReadAll(http.MaxBytesReader(w, r.Body, maxBody))
	if err != nil {
		Error(w, http.StatusBadRequest, "Invalid request body")
		return false
	}
	if len(strings.TrimSpace(string(body))) == 0 {
		body = []byte("{}")
	}
	if err := json.Unmarshal(body, dst); err != nil {
		ValidationError(w, FieldError{Path: "", Message: "Invalid JSON: " + err.Error()})
		return false
	}
	if v, ok := dst.(Validator); ok {
		if errs := v.Validate(); len(errs) > 0 {
			ValidationError(w, errs...)
			return false
		}
	}
	return true
}

func Bearer(r *http.Request) (string, bool) {
	h := r.Header.Get("Authorization")
	if !strings.HasPrefix(h, "Bearer ") {
		return "", false
	}
	return strings.TrimSpace(h[7:]), true
}

// StatusError carries an HTTP status through service layers.
type StatusError struct {
	Status  int
	Message string
}

func (e *StatusError) Error() string { return e.Message }

func NewStatusError(status int, format string, args ...any) *StatusError {
	return &StatusError{Status: status, Message: fmt.Sprintf(format, args...)}
}

func WriteErr(w http.ResponseWriter, err error) {
	var se *StatusError
	if errors.As(err, &se) {
		Error(w, se.Status, se.Message)
		return
	}
	slog.Error("unhandled error", "err", err)
	Error(w, http.StatusInternalServerError, "Internal Server Error")
}

// Errs collects field errors for hand-written validation.
type Errs []FieldError

func (e *Errs) Add(path, message string) { *e = append(*e, FieldError{Path: path, Message: message}) }

func (e *Errs) Require(ok bool, path, message string) {
	if !ok {
		e.Add(path, message)
	}
}
