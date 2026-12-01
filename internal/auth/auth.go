package auth

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"log/slog"
	"net/http"
	"strings"
	"time"

	"github.com/omni/ride/internal/onboarding"
	"github.com/omni/ride/internal/platform/cache"
	"github.com/omni/ride/internal/platform/db"
	"github.com/omni/ride/internal/platform/firebase"
	"github.com/omni/ride/internal/platform/httpx"
)

const (
	sessionTTL      = 30 * 24 * time.Hour
	sessionCacheTTL = 30 * time.Second
)

// IdentityProvider verifies Firebase sign-ins and publishes custom claims.
type IdentityProvider interface {
	AuthEnabled() bool
	VerifyIDToken(ctx context.Context, token string) (*firebase.Identity, error)
	SetClaims(ctx context.Context, uid, role string, verified bool) error
}

type Service struct {
	pool       *db.Pool
	cache      *cache.Cache
	fb         IdentityProvider
	onboarding *onboarding.Service
}

func New(pool *db.Pool, c *cache.Cache, fb IdentityProvider, ob *onboarding.Service) *Service {
	return &Service{pool: pool, cache: c, fb: fb, onboarding: ob}
}

func randomHex(n int) (string, error) {
	b := make([]byte, n)
	if _, err := rand.Read(b); err != nil {
		return "", err
	}
	return hex.EncodeToString(b), nil
}

type sessionData struct {
	UserID           string    `json:"userId"`
	ExpiresAt        time.Time `json:"expiresAt"`
	Email            string    `json:"email"`
	Role             string    `json:"role"`
	IsActive         bool      `json:"isActive"`
	DriverIsVerified bool      `json:"driverIsVerified"`
}

func sessionKey(token string) string { return "session:" + token }

func (s *Service) lookup(ctx context.Context, token string) (*sessionData, error) {
	var data sessionData
	if hit, err := s.cache.GetJSON(ctx, sessionKey(token), &data); err == nil && hit {
		return &data, nil
	}

	var email *string
	var verified *bool
	err := s.pool.QueryRow(ctx, `
		SELECT s.user_id, s.expires_at, u.email, COALESCE(s.role, u.role), u.is_active, dp.is_verified
		FROM sessions s
		JOIN users u ON u.id = s.user_id
		LEFT JOIN driver_profiles dp ON dp.user_id = u.id
		WHERE s.token = $1`, token).Scan(&data.UserID, &data.ExpiresAt, &email, &data.Role, &data.IsActive, &verified)
	if db.IsNoRows(err) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	if email != nil {
		data.Email = *email
	}
	data.DriverIsVerified = verified != nil && *verified
	_ = s.cache.SetJSON(ctx, sessionKey(token), data, sessionCacheTTL)
	return &data, nil
}

// Middleware authenticates a session token and attaches the user to the request context.
func (s *Service) Middleware(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		token, ok := httpx.Bearer(r)
		if !ok {
			httpx.Error(w, http.StatusUnauthorized, "Missing authorization header")
			return
		}
		data, err := s.lookup(r.Context(), token)
		if err != nil {
			slog.Error("session lookup", "err", err)
			httpx.Error(w, http.StatusUnauthorized, "Authentication failed")
			return
		}
		switch {
		case data == nil:
			httpx.Error(w, http.StatusUnauthorized, "Invalid or expired session")
			return
		case data.ExpiresAt.Before(time.Now()):
			httpx.Error(w, http.StatusUnauthorized, "Session expired")
			return
		case !data.IsActive:
			httpx.Error(w, http.StatusForbidden, "Account is deactivated")
			return
		}

		verified := true
		if data.Role == "driver" {
			verified = data.DriverIsVerified
		}
		next.ServeHTTP(w, r.WithContext(httpx.WithUser(r.Context(), httpx.User{
			ID: data.UserID, Email: data.Email, Role: data.Role, IsVerified: verified,
		})))
	})
}

// CreateSession signs the user in with a role of its own; empty follows the account's role.
func (s *Service) CreateSession(ctx context.Context, userID, role string) (string, error) {
	token, err := randomHex(48)
	if err != nil {
		return "", err
	}
	id, err := randomHex(16)
	if err != nil {
		return "", err
	}
	if _, err := s.pool.Exec(ctx,
		`INSERT INTO sessions (id, user_id, token, expires_at, role) VALUES ($1, $2, $3, $4, NULLIF($5, ''))`,
		id, userID, token, time.Now().Add(sessionTTL), role); err != nil {
		return "", err
	}
	if _, err := s.pool.Exec(ctx, `DELETE FROM sessions WHERE user_id = $1 AND expires_at < now()`, userID); err != nil {
		slog.Warn("prune expired sessions", "userId", userID, "err", err)
	}
	return token, nil
}

func (s *Service) revoke(ctx context.Context, token string) error {
	if _, err := s.pool.Exec(ctx, `DELETE FROM sessions WHERE token = $1`, token); err != nil {
		return err
	}
	return s.cache.Del(ctx, sessionKey(token))
}

// InvalidateUser drops cached sessions for a user so role and verification changes apply immediately.
func (s *Service) InvalidateUser(ctx context.Context, userID string) {
	rows, err := s.pool.Query(ctx, `SELECT token FROM sessions WHERE user_id = $1`, userID)
	if err != nil {
		return
	}
	defer rows.Close()
	var keys []string
	for rows.Next() {
		var t string
		if rows.Scan(&t) == nil {
			keys = append(keys, sessionKey(t))
		}
	}
	_ = s.cache.Del(ctx, keys...)
}

type user struct {
	ID       string
	Role     string
	FullName *string
	Phone    *string
}

func (s *Service) syncUser(ctx context.Context, id, email, role string, fullName, photoURL, fcmToken string) (*user, error) {
	safeRole := "customer"
	if role == "driver" {
		safeRole = "driver"
	}

	// Sessions from before roles were kept per session hold on to what they have now.
	if _, err := s.pool.Exec(ctx, `UPDATE sessions s SET role = u.role FROM users u WHERE u.id = s.user_id AND u.id = $1 AND s.role IS NULL`, id); err != nil {
		return nil, err
	}

	var u user
	err := s.pool.QueryRow(ctx, `
		INSERT INTO users (id, email, role, full_name, photo_url, last_login_at)
		VALUES ($1, $2, $3, NULLIF($4, ''), NULLIF($5, ''), now())
		ON CONFLICT (id) DO UPDATE SET
			email = EXCLUDED.email, last_login_at = now(),
			role = CASE WHEN users.role IN ('driver', 'admin') THEN users.role ELSE EXCLUDED.role END,
			full_name = COALESCE(NULLIF($4, ''), users.full_name),
			photo_url = COALESCE(NULLIF($5, ''), users.photo_url)
		RETURNING id, role, full_name, phone`, id, email, safeRole, fullName, photoURL).Scan(&u.ID, &u.Role, &u.FullName, &u.Phone)
	if err != nil {
		return nil, err
	}
	// From here on Role is what this sign-in is for.
	if u.Role != "admin" {
		u.Role = safeRole
	}

	if fcmToken != "" {
		if _, err := s.pool.Exec(ctx, `
			INSERT INTO device_tokens (user_id, token, is_active, last_used_at) VALUES ($1, $2, true, now())
			ON CONFLICT (token) DO UPDATE SET user_id = $1, is_active = true, last_used_at = now()`, id, fcmToken); err != nil {
			slog.Warn("persist fcm token", "userId", id, "err", err)
		}
	}
	return &u, nil
}

type syncBody struct {
	Role     string `json:"role"`
	FullName string `json:"fullName"`
	Email    string `json:"email"`
	FCMToken string `json:"fcmToken"`
	PhotoURL string `json:"photoUrl"`
}

func (s *Service) SyncProfile(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()
	token, ok := httpx.Bearer(r)
	if !ok {
		httpx.Error(w, http.StatusUnauthorized, "Missing Firebase ID token")
		return
	}
	if !s.fb.AuthEnabled() {
		httpx.Error(w, http.StatusInternalServerError, "Server auth config error")
		return
	}
	identity, err := s.fb.VerifyIDToken(ctx, token)
	if err != nil {
		httpx.Error(w, http.StatusUnauthorized, "Invalid Firebase token")
		return
	}

	var body syncBody
	if !httpx.Decode(w, r, &body) {
		return
	}
	email := body.Email
	if email == "" {
		email = identity.Email
	}

	u, err := s.syncUser(ctx, identity.UID, email, body.Role, body.FullName, body.PhotoURL, body.FCMToken)
	if err != nil {
		httpx.WriteErr(w, err)
		return
	}

	isKycStarted, isVerified, isOnline := true, false, false
	var state *onboarding.State
	if u.Role == "driver" {
		profile, err := s.onboarding.EnsureDriverProfile(ctx, u.ID, body.FullName)
		if err != nil {
			httpx.WriteErr(w, err)
			return
		}
		isKycStarted = profile.LicenseNumber != nil && strings.TrimSpace(*profile.LicenseNumber) != ""
		isVerified, isOnline = profile.IsVerified, profile.IsOnline
		if state, err = s.onboarding.State(ctx, u.ID); err != nil {
			httpx.WriteErr(w, err)
			return
		}
	}

	sessionToken, err := s.CreateSession(ctx, u.ID, u.Role)
	if err != nil {
		httpx.WriteErr(w, err)
		return
	}

	go func() {
		bg, cancel := context.WithTimeout(context.WithoutCancel(ctx), 10*time.Second)
		defer cancel()
		if err := s.fb.SetClaims(bg, u.ID, u.Role, isVerified); err != nil {
			slog.Warn("set firebase claims", "uid", u.ID, "err", err)
		}
	}()

	httpx.JSON(w, http.StatusOK, map[string]any{
		"status":       "synced",
		"sessionToken": sessionToken,
		"userId":       u.ID,
		"isNewUser":    u.FullName == nil || *u.FullName == "",
		"hasPhone":     u.Phone != nil && strings.TrimSpace(*u.Phone) != "",
		"isKycStarted": isKycStarted,
		"isVerified":   isVerified,
		"isOnline":     isOnline,
		"role":         u.Role,
		"onboarding":   state,
	})
}

func (s *Service) Me(w http.ResponseWriter, r *http.Request) {
	u := httpx.MustUser(r)
	profile, err := s.onboarding.Profile(r.Context(), u.ID)
	if err != nil {
		httpx.WriteErr(w, err)
		return
	}
	// A customer sign-in is a customer even when the account also drives.
	if profile == nil || u.Role == "customer" {
		httpx.JSON(w, http.StatusOK, map[string]any{"user": u, "role": "customer"})
		return
	}
	httpx.JSON(w, http.StatusOK, map[string]any{"user": u, "profile": profile, "role": "driver"})
}

// Refresh issues a new session token and revokes the one that was presented.
func (s *Service) Refresh(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()
	old, _ := httpx.Bearer(r)
	token, err := s.CreateSession(ctx, httpx.MustUser(r).ID, httpx.MustUser(r).Role)
	if err != nil {
		httpx.WriteErr(w, err)
		return
	}
	if err := s.revoke(ctx, old); err != nil {
		slog.Warn("revoke previous session", "err", err)
	}
	httpx.JSON(w, http.StatusOK, map[string]string{"sessionToken": token})
}

func (s *Service) Logout(w http.ResponseWriter, r *http.Request) {
	token, _ := httpx.Bearer(r)
	if err := s.revoke(r.Context(), token); err != nil {
		httpx.WriteErr(w, err)
		return
	}
	httpx.JSON(w, http.StatusOK, map[string]string{"status": "logged_out"})
}
