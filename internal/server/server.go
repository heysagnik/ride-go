package server

import (
	"context"
	"crypto/sha256"
	"crypto/subtle"
	"net/http"
	"strings"
	"time"

	"github.com/go-chi/chi/v5"
	"github.com/go-chi/cors"
	"github.com/omni/ride/internal/auth"
	"github.com/omni/ride/internal/availability"
	"github.com/omni/ride/internal/leaderboard"
	"github.com/omni/ride/internal/logistics"
	"github.com/omni/ride/internal/notify"
	"github.com/omni/ride/internal/onboarding"
	"github.com/omni/ride/internal/ondc"
	"github.com/omni/ride/internal/partner"
	"github.com/omni/ride/internal/platform/cache"
	"github.com/omni/ride/internal/platform/config"
	"github.com/omni/ride/internal/platform/db"
	"github.com/omni/ride/internal/platform/httpx"
	"github.com/omni/ride/internal/platform/realtime"
	"github.com/omni/ride/internal/referral"
	"github.com/omni/ride/internal/rides"
	"github.com/omni/ride/internal/routeplan"
	"github.com/omni/ride/internal/safety"
)

const Version = "1.0.0"

type Deps struct {
	Config       *config.Config
	Pool         *db.Pool
	Cache        *cache.Cache
	Hub          *realtime.Hub
	Auth         *auth.Service
	Onboarding   *onboarding.Handler
	Rides        *rides.Handler
	RideService  *rides.Service
	Availability *availability.Service
	Notify       *notify.Service
	Safety       *safety.Service
	Partner      *partner.Service
	Routes       *routeplan.Handler
	Leaderboard  *leaderboard.Service
	Referral     *referral.Service
	ONDC         *ondc.Service
	Logistics    *logistics.Service
}

func New(d Deps) http.Handler {
	cfg := d.Config
	r := chi.NewRouter()

	r.Use(httpx.Recoverer)
	r.Use(httpx.SecurityHeaders)
	r.Use(corsMiddleware(cfg.CORSOrigins))
	r.Use(httpx.RequestLogger)
	r.Use(httpx.RateLimit(d.Cache, "ratelimit:global", 60, 10*time.Second, httpx.ByIP))

	r.Get("/api/health", health(d))
	r.Get("/api/app/version", appVersion)
	r.Get("/track/{token}", safety.TrackPage)

	r.Route("/api/auth", func(r chi.Router) {
		r.Post("/sync-profile", d.Auth.SyncProfile)
		r.Group(func(r chi.Router) {
			r.Use(d.Auth.Middleware)
			r.Get("/me", d.Auth.Me)
			r.Post("/refresh", d.Auth.Refresh)
			r.Post("/logout", d.Auth.Logout)
		})
	})

	r.Route("/api/safety", func(r chi.Router) {
		d.Safety.MountPublic(r)
		r.Group(func(r chi.Router) {
			r.Use(d.Auth.Middleware)
			d.Safety.Mount(r)
		})
	})

	r.Group(func(r chi.Router) {
		r.Use(cronAuth(cfg.CronSecret))
		r.Post("/api/availability/cleanup", cleanupGhosts(d))
		r.Post("/api/availability/location-history-cleanup", cleanupHistory(d))
	})

	r.Route("/api/partner", d.Partner.Mount)

	r.Group(func(r chi.Router) {
		r.Use(d.Auth.Middleware)
		r.Route("/api/ride", d.Rides.MountRides)
		if d.Logistics != nil {
			r.Route("/api/delivery", d.Logistics.MountRider)
		}
		r.Route("/api/match", d.Rides.MountMatching)
		r.Route("/api/onboard", d.Onboarding.MountKYC)
		r.Route("/api/onboarding", d.Onboarding.MountOnboarding)
		r.Route("/api/availability", func(r chi.Router) {
			r.With(httpx.RoleGuard("driver")).Post("/toggle", d.Availability.Toggle)
			r.With(httpx.RoleGuard("driver")).Get("/status", d.Availability.Status)
			r.With(httpx.RoleGuard("driver")).Get("/earnings", d.Availability.Earnings)
			r.With(httpx.RoleGuard("driver")).Post("/location", d.Availability.Location)
			r.Get("/location-suggestion", d.Availability.Suggestions)
		})
		r.Route("/api/notification", func(r chi.Router) {
			r.Post("/token", registerToken(d))
			r.Delete("/token", unregisterToken(d))
		})
		r.Route("/api/customer", func(r chi.Router) {
			r.Post("/profile", updateCustomerProfile(d))
			r.Get("/profile", getCustomerProfile(d))
		})
		r.Route("/api/routes", d.Routes.Mount)
		r.With(httpx.RoleGuard("driver")).Get("/api/leaderboard", d.Leaderboard.Handle)
		r.With(httpx.RoleGuard("driver")).Get("/api/referral", d.Referral.Handle)
		r.Route("/api/realtime", func(r chi.Router) {
			r.Post("/token", realtimeToken(d))
			r.Post("/subscription-token", subscriptionToken(d))
		})
	})

	if d.Logistics != nil {
		r.Route("/logistics", d.Logistics.Mount)
		r.Route("/rsf", d.Logistics.MountRSF)
		r.Route("/admin/complaints", d.Logistics.MountComplaints)
	}
	if d.ONDC != nil {
		r.Route("/ondc", d.ONDC.Mount)
		r.Get("/ondc-site-verification.html", d.ONDC.SiteVerification)
	} else if d.Logistics != nil {
		r.Get("/ondc-site-verification.html", d.Logistics.SiteVerification)
	}

	r.NotFound(func(w http.ResponseWriter, _ *http.Request) { httpx.Error(w, http.StatusNotFound, "Not found") })
	r.MethodNotAllowed(func(w http.ResponseWriter, _ *http.Request) {
		httpx.Error(w, http.StatusMethodNotAllowed, "Method not allowed")
	})
	return r
}

func corsMiddleware(origins []string) func(http.Handler) http.Handler {
	return cors.Handler(cors.Options{
		AllowOriginFunc: func(_ *http.Request, origin string) bool {
			if len(origins) == 0 {
				return true
			}
			for _, o := range origins {
				if o == origin {
					return true
				}
			}
			return false
		},
		AllowedMethods:   []string{"GET", "POST", "PUT", "PATCH", "DELETE", "OPTIONS"},
		AllowedHeaders:   []string{"Content-Type", "Authorization", "X-Requested-With", "X-Razorpay-Signature"},
		AllowCredentials: true,
		MaxAge:           86400,
	})
}

func cronAuth(secret string) func(http.Handler) http.Handler {
	expected := sha256.Sum256([]byte("Bearer " + secret))
	return func(next http.Handler) http.Handler {
		return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			got := sha256.Sum256([]byte(r.Header.Get("Authorization")))
			if secret == "" || subtle.ConstantTimeCompare(got[:], expected[:]) != 1 {
				httpx.Error(w, http.StatusUnauthorized, "Unauthorized CRON execution")
				return
			}
			next.ServeHTTP(w, r)
		})
	}
}

func health(d Deps) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		redis := "unavailable"
		if d.Cache.Ping(r.Context()) == nil {
			redis = "connected"
		}
		httpx.JSON(w, http.StatusOK, map[string]any{
			"status": "healthy", "version": Version, "db": "postgres", "auth": "firebase", "redis": redis,
			"realtime": d.Hub.TokensEnabled(), "ondc": d.ONDC != nil,
		})
	}
}

var versionConfig = map[string]map[string]string{
	"driver": {
		"latestVersion": "1.0.0", "minVersion": "1.0.0",
		"downloadUrl":  "https://play.google.com/store/apps/details?id=com.omni.captain",
		"releaseNotes": "Initial release.",
	},
	"user": {
		"latestVersion": "1.0.0", "minVersion": "1.0.0",
		"downloadUrl":  "https://play.google.com/store/apps/details?id=com.omni.rides",
		"releaseNotes": "Initial release.",
	},
}

func appVersion(w http.ResponseWriter, r *http.Request) {
	cfg, ok := versionConfig[r.URL.Query().Get("app")]
	if !ok {
		httpx.Error(w, http.StatusBadRequest, "Unknown app. Use ?app=driver or ?app=user")
		return
	}
	httpx.JSON(w, http.StatusOK, cfg)
}

func cleanupGhosts(d Deps) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		n, err := d.Availability.CleanupGhosts(r.Context())
		if err != nil {
			httpx.WriteErr(w, err)
			return
		}
		httpx.JSON(w, http.StatusOK, map[string]any{"status": "success", "deleted": n})
	}
}

func cleanupHistory(d Deps) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		n, err := d.Availability.CleanupLocationHistory(r.Context())
		if err != nil {
			httpx.WriteErr(w, err)
			return
		}
		httpx.JSON(w, http.StatusOK, map[string]any{"status": "success", "deleted": n})
	}
}

type tokenBody struct {
	Token    string `json:"token"`
	Platform string `json:"platform"`
}

func (b *tokenBody) Validate() []httpx.FieldError {
	var errs httpx.Errs
	errs.Require(b.Token != "", "token", "Too small: expected string to have >=1 characters")
	if b.Platform == "" {
		b.Platform = "android"
	}
	errs.Require(b.Platform == "android" || b.Platform == "ios" || b.Platform == "web", "platform", "Invalid option: expected one of android, ios, web")
	return errs
}

func registerToken(d Deps) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		var body tokenBody
		if !httpx.Decode(w, r, &body) {
			return
		}
		_, err := d.Pool.Exec(r.Context(), `
			INSERT INTO device_tokens (user_id, token, platform, is_active, last_used_at) VALUES ($1, $2, $3, true, now())
			ON CONFLICT (token) DO UPDATE SET user_id = $1, is_active = true, last_used_at = now(), platform = $3`,
			httpx.MustUser(r).ID, body.Token, body.Platform)
		if err != nil {
			httpx.WriteErr(w, err)
			return
		}
		httpx.JSON(w, http.StatusOK, map[string]string{"status": "registered"})
	}
}

func unregisterToken(d Deps) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		var body struct {
			Token string `json:"token"`
		}
		if !httpx.Decode(w, r, &body) {
			return
		}
		if body.Token == "" {
			httpx.Error(w, http.StatusBadRequest, "Token is required")
			return
		}
		if _, err := d.Pool.Exec(r.Context(),
			`UPDATE device_tokens SET is_active = false WHERE user_id = $1 AND token = $2`, httpx.MustUser(r).ID, body.Token); err != nil {
			httpx.WriteErr(w, err)
			return
		}
		httpx.JSON(w, http.StatusOK, map[string]string{"status": "unregistered"})
	}
}

type profileBody struct {
	FullName string `json:"fullName"`
	Phone    string `json:"phone"`
	PhotoURL string `json:"photoUrl"`
}

func (b *profileBody) Validate() []httpx.FieldError {
	var errs httpx.Errs
	errs.Require(len([]rune(strings.TrimSpace(b.FullName))) >= 2, "fullName", "Too small: expected string to have >=2 characters")
	if b.Phone != "" {
		digits := strings.TrimPrefix(b.Phone, "+")
		errs.Require(len(digits) >= 10 && len(digits) <= 15 && strings.Trim(digits, "0123456789") == "", "phone", "Invalid phone number")
	}
	if b.PhotoURL != "" {
		errs.Require(strings.HasPrefix(b.PhotoURL, "http://") || strings.HasPrefix(b.PhotoURL, "https://"), "photoUrl", "Invalid URL")
	}
	return errs
}

func updateCustomerProfile(d Deps) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		user := httpx.MustUser(r)
		var body profileBody
		if !httpx.Decode(w, r, &body) {
			return
		}
		if user.Role != "customer" {
			httpx.Error(w, http.StatusForbidden, "Only customers can use this endpoint")
			return
		}
		if _, err := d.Pool.Exec(r.Context(), `
			UPDATE users SET full_name = $2, phone = COALESCE(NULLIF($3, ''), phone), photo_url = COALESCE(NULLIF($4, ''), photo_url)
			WHERE id = $1`, user.ID, body.FullName, body.Phone, body.PhotoURL); err != nil {
			httpx.WriteErr(w, err)
			return
		}
		httpx.JSON(w, http.StatusOK, map[string]string{"status": "updated"})
	}
}

func getCustomerProfile(d Deps) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		var p struct {
			ID        string     `json:"id"`
			FullName  *string    `json:"fullName"`
			Email     *string    `json:"email"`
			Phone     *string    `json:"phone"`
			PhotoURL  *string    `json:"photoUrl"`
			Role      string     `json:"role"`
			CreatedAt *time.Time `json:"createdAt"`
		}
		err := d.Pool.QueryRow(r.Context(),
			`SELECT id, full_name, email, phone, photo_url, role, created_at FROM users WHERE id = $1`, httpx.MustUser(r).ID).
			Scan(&p.ID, &p.FullName, &p.Email, &p.Phone, &p.PhotoURL, &p.Role, &p.CreatedAt)
		p.Role = httpx.MustUser(r).Role
		if db.IsNoRows(err) {
			httpx.Error(w, http.StatusNotFound, "User not found")
			return
		}
		if err != nil {
			httpx.WriteErr(w, err)
			return
		}
		httpx.JSON(w, http.StatusOK, p)
	}
}

const realtimeTokenTTL = 10 * time.Minute

func realtimeToken(d Deps) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		if !d.Hub.TokensEnabled() {
			httpx.Error(w, http.StatusServiceUnavailable, "Realtime is not configured")
			return
		}
		token, err := d.Hub.ConnectionToken(httpx.MustUser(r).ID, realtimeTokenTTL)
		if err != nil {
			httpx.WriteErr(w, err)
			return
		}
		httpx.JSON(w, http.StatusOK, map[string]any{"token": token, "expiresIn": int(realtimeTokenTTL.Seconds())})
	}
}

type subscriptionBody struct {
	Channel string `json:"channel"`
}

func (b *subscriptionBody) Validate() []httpx.FieldError {
	var errs httpx.Errs
	errs.Require(b.Channel != "", "channel", "channel is required")
	return errs
}

// authorizeChannel decides whether a user may subscribe to a channel.
func authorizeChannel(ctx context.Context, d Deps, user httpx.User, channel string) (bool, error) {
	kind, rest, _ := strings.Cut(channel, ":")
	switch kind {
	case "ride":
		ride, err := d.RideService.Get(ctx, rest)
		if err != nil || ride == nil {
			return false, err
		}
		return d.RideService.IsParty(ctx, ride, user.ID)
	case "user":
		id, suffix, _ := strings.Cut(rest, ":")
		return id == user.ID && suffix == "sos", nil
	case "driver":
		id, suffix, _ := strings.Cut(rest, ":")
		if suffix != "offers" || user.Role != "driver" {
			return false, nil
		}
		profile, err := d.RideService.ProfileID(ctx, user.ID)
		return err == nil && profile != "" && profile == id, err
	}
	return false, nil
}

func subscriptionToken(d Deps) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		if !d.Hub.TokensEnabled() {
			httpx.Error(w, http.StatusServiceUnavailable, "Realtime is not configured")
			return
		}
		var body subscriptionBody
		if !httpx.Decode(w, r, &body) {
			return
		}
		user := httpx.MustUser(r)
		ok, err := authorizeChannel(r.Context(), d, user, body.Channel)
		if err != nil {
			httpx.WriteErr(w, err)
			return
		}
		if !ok {
			httpx.Error(w, http.StatusForbidden, "Not allowed to subscribe to this channel")
			return
		}
		token, err := d.Hub.SubscriptionToken(user.ID, body.Channel, realtimeTokenTTL)
		if err != nil {
			httpx.WriteErr(w, err)
			return
		}
		httpx.JSON(w, http.StatusOK, map[string]any{"token": token, "channel": body.Channel, "expiresIn": int(realtimeTokenTTL.Seconds())})
	}
}
