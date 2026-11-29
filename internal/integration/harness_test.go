package integration

import (
	"bytes"
	"context"
	"crypto/ed25519"
	"crypto/rand"
	"encoding/base64"
	"encoding/json"
	"flag"
	"fmt"
	"io"
	"log/slog"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/alicebob/miniredis/v2"
	embeddedpostgres "github.com/fergusstrange/embedded-postgres"
	"github.com/google/uuid"
	"github.com/omni/ride/internal/auth"
	"github.com/omni/ride/internal/availability"
	"github.com/omni/ride/internal/coupons"
	"github.com/omni/ride/internal/fare"
	"github.com/omni/ride/internal/leaderboard"
	"github.com/omni/ride/internal/matching"
	"github.com/omni/ride/internal/notify"
	"github.com/omni/ride/internal/onboarding"
	"github.com/omni/ride/internal/ondc"
	"github.com/omni/ride/internal/partner"
	"github.com/omni/ride/internal/platform/cache"
	"github.com/omni/ride/internal/platform/config"
	"github.com/omni/ride/internal/platform/db"
	"github.com/omni/ride/internal/platform/firebase"
	"github.com/omni/ride/internal/platform/jobs"
	"github.com/omni/ride/internal/platform/maps"
	"github.com/omni/ride/internal/platform/migrate"
	"github.com/omni/ride/internal/platform/realtime"
	"github.com/omni/ride/internal/platform/storage"
	"github.com/omni/ride/internal/presence"
	"github.com/omni/ride/internal/referral"
	"github.com/omni/ride/internal/rides"
	"github.com/omni/ride/internal/routeplan"
	"github.com/omni/ride/internal/safety"
	"github.com/omni/ride/internal/server"
	"github.com/omni/ride/migrations"
)

var shared *env

type env struct {
	pool    *db.Pool
	cache   *cache.Cache
	queue   *jobs.Queue
	handler http.Handler
	rides   *rides.Service
	partner *partner.Service
	ondc    *ondc.Service
	cfg     *config.Config
	stop    func()

	maps     *maps.Client
	notifier *notify.Service

	ondcKeys      ed25519.PrivateKey
	partnerHooks  *hookSink
	registryURL   string
	registryClose func()
}

type fakeIdentity struct{}

func (fakeIdentity) AuthEnabled() bool { return true }

// VerifyIDToken accepts tokens of the form "fb|<uid>|<email>".
func (fakeIdentity) VerifyIDToken(_ context.Context, token string) (*firebase.Identity, error) {
	parts := strings.Split(token, "|")
	if len(parts) != 3 || parts[0] != "fb" {
		return nil, fmt.Errorf("invalid token")
	}
	return &firebase.Identity{UID: parts[1], Email: parts[2]}, nil
}

func (fakeIdentity) SetClaims(context.Context, string, string, bool) error { return nil }

type hookSink struct {
	events chan hookEvent
}

type hookEvent struct {
	Body      []byte
	Signature string
}

func TestMain(m *testing.M) {
	if os.Getenv("RIDE_TEST_LOG") != "" {
		slog.SetDefault(slog.New(slog.NewTextHandler(os.Stderr, &slog.HandlerOptions{Level: slog.LevelWarn})))
	} else {
		slog.SetDefault(slog.New(slog.NewTextHandler(io.Discard, nil)))
	}
	flag.Parse()
	if testing.Short() {
		os.Exit(m.Run())
	}

	e, err := start()
	if err != nil {
		fmt.Fprintln(os.Stderr, "integration setup failed:", err)
		os.Exit(1)
	}
	shared = e
	code := m.Run()
	e.stop()
	os.Exit(code)
}

func start() (*env, error) {
	ctx := context.Background()

	dir, err := os.MkdirTemp("", "ride-pg-*")
	if err != nil {
		return nil, err
	}
	port, err := freePort()
	if err != nil {
		return nil, err
	}
	pg := embeddedpostgres.NewDatabase(embeddedpostgres.DefaultConfig().
		Port(uint32(port)).DataPath(dir + "/data").RuntimePath(dir + "/run").BinariesPath(dir + "/bin").
		Logger(io.Discard))
	if err := pg.Start(); err != nil {
		return nil, fmt.Errorf("start postgres: %w", err)
	}

	url := fmt.Sprintf("postgres://postgres:postgres@localhost:%d/postgres?sslmode=disable", port)
	pool, err := db.Connect(ctx, url, false)
	if err != nil {
		_ = pg.Stop()
		return nil, err
	}
	if err := migrate.Up(ctx, pool, migrations.FS); err != nil {
		_ = pg.Stop()
		return nil, err
	}

	mr, err := miniredis.Run()
	if err != nil {
		_ = pg.Stop()
		return nil, err
	}
	rdb, err := cache.New("redis://" + mr.Addr())
	if err != nil {
		_ = pg.Stop()
		return nil, err
	}

	hooks := &hookSink{events: make(chan hookEvent, 64)}
	hookServer := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, _ := io.ReadAll(r.Body)
		hooks.events <- hookEvent{Body: body, Signature: r.Header.Get("X-Ride-Signature")}
		w.WriteHeader(http.StatusOK)
	}))

	signPub, signPriv, _ := ed25519.GenerateKey(rand.Reader)
	reg, regKey := newRegistry(signPub)

	cfg := &config.Config{
		Env: "test", AppBaseURL: "https://ride.test", CronSecret: "cron-secret",
		PartnerKeys:     []config.PartnerKey{{Slug: "kirana", Key: "kirana-secret"}},
		PartnerWebhooks: map[string]config.WebhookConfig{"kirana": {URL: hookServer.URL, Secret: "whsec"}},
		ONDC: config.ONDC{
			Enabled: true, SubscriberID: "bpp.omni.test", SubscriberURL: "https://ride.test/ondc", UniqueKeyID: "uk-1",
			SigningPrivateKey: base64.StdEncoding.EncodeToString(signPriv), SigningPublicKey: base64.StdEncoding.EncodeToString(signPub),
			RegistryURL: reg.URL, Domain: "ONDC:TRV10", CityCode: "std:080", CountryCode: "IND", CoreVersion: "2.0.0",
		},
	}

	fb, _ := firebase.New(ctx, "", "")
	store, _ := storage.New(storage.Settings{})
	hub := realtime.New("", "", "test-secret", "")
	mapsClient := maps.New("", rdb)
	queue := jobs.New(pool)
	presenceStore := presence.New(rdb)
	notifier := notify.New(pool, fb, hub)

	fareSvc := fare.New(pool, rdb, mapsClient)
	couponSvc := coupons.New(pool)
	matchSvc := matching.New(pool, presenceStore, mapsClient, notifier, queue)
	rideSvc := rides.New(rides.Deps{
		Pool: pool, Cache: rdb, Fare: fareSvc, Coupons: couponSvc, Matching: matchSvc,
		Notify: notifier, Presence: presenceStore, Maps: mapsClient,
	})
	onboardingSvc := onboarding.New(pool)
	authSvc := auth.New(pool, rdb, fakeIdentity{}, onboardingSvc)
	onboardingSvc.OnVerificationChange = authSvc.InvalidateUser
	partnerSvc := partner.New(pool, rideSvc, fareSvc, mapsClient, queue, cfg)

	ondcSvc, err := ondc.New(ondc.Deps{
		Config: cfg.ONDC, AppURL: cfg.AppBaseURL, Pool: pool, Cache: rdb, Fare: fareSvc,
		Rides: rideSvc, Presence: presenceStore, Queue: queue,
	})
	if err != nil {
		_ = pg.Stop()
		return nil, err
	}
	_ = regKey

	handler := server.New(server.Deps{
		Config: cfg, Pool: pool, Cache: rdb, Hub: hub, Auth: authSvc,
		Onboarding:   onboarding.NewHandler(onboardingSvc, pool, store, fb, notifier),
		Rides:        rides.NewHandler(rideSvc, fareSvc, couponSvc, rdb),
		RideService:  rideSvc,
		Availability: availability.New(pool, rdb, mapsClient, presenceStore, notifier),
		Notify:       notifier,
		Safety:       safety.New(pool, notifier, hub, cfg.AppBaseURL),
		Partner:      partnerSvc,
		Routes: routeplan.NewHandler(routeplan.NewParser("", "", "", ""),
			routeplan.NewResolver(mapsClient, rdb), mapsClient, rdb),
		Leaderboard: leaderboard.New(pool),
		Referral:    referral.New(pool),
		ONDC:        ondcSvc,
	})

	workerCtx, cancel := context.WithCancel(ctx)
	go queue.Run(workerCtx, 4)

	return &env{
		pool: pool, cache: rdb, queue: queue, handler: handler, rides: rideSvc, partner: partnerSvc, ondc: ondcSvc, cfg: cfg,
		maps: mapsClient, notifier: notifier,
		ondcKeys: regKey, partnerHooks: hooks, registryURL: reg.URL,
		stop: func() {
			cancel()
			hookServer.Close()
			reg.Close()
			mr.Close()
			pool.Close()
			_ = pg.Stop()
			_ = os.RemoveAll(dir)
		},
	}, nil
}

func freePort() (int, error) {
	l, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		return 0, err
	}
	defer l.Close()
	return l.Addr().(*net.TCPAddr).Port, nil
}

// ---- helpers ---------------------------------------------------------------

type user struct {
	ID        string
	Token     string
	ProfileID string
}

func (e *env) seedUser(t *testing.T, role string, verified bool) user {
	t.Helper()
	ctx := context.Background()
	id := "u-" + uuid.NewString()
	u := user{ID: id, Token: uuid.NewString() + uuid.NewString()}

	if _, err := e.pool.Exec(ctx,
		`INSERT INTO users (id, email, role, full_name, phone) VALUES ($1, $2, $3, $4, $5)`,
		id, id+"@test.dev", role, role+" "+id[2:8], "+9198"+fmt.Sprint(10000000+time.Now().UnixNano()%89999999)); err != nil {
		t.Fatalf("seed user: %v", err)
	}
	if _, err := e.pool.Exec(ctx,
		`INSERT INTO sessions (id, user_id, token, expires_at) VALUES ($1, $2, $3, now() + interval '1 day')`,
		uuid.NewString(), id, u.Token); err != nil {
		t.Fatalf("seed session: %v", err)
	}
	if role == "driver" {
		err := e.pool.QueryRow(ctx, `
			INSERT INTO driver_profiles (user_id, full_name, vehicle_type, vehicle_plate_number, is_verified, referral_code)
			VALUES ($1, $2, 'auto', $3, $4, $5) RETURNING id::text`,
			id, "Driver "+id[2:8], "KA01"+id[2:6], verified, strings.ToUpper(id[2:10])).Scan(&u.ProfileID)
		if err != nil {
			t.Fatalf("seed driver profile: %v", err)
		}
	}
	return u
}

type response struct {
	Status int
	Body   []byte
}

func (r response) JSON(t *testing.T) map[string]any {
	t.Helper()
	var out map[string]any
	if err := json.Unmarshal(r.Body, &out); err != nil {
		t.Fatalf("response is not a JSON object (status %d): %s", r.Status, r.Body)
	}
	return out
}

func (r response) Into(t *testing.T, dst any) {
	t.Helper()
	if err := json.Unmarshal(r.Body, dst); err != nil {
		t.Fatalf("decode response (status %d): %v: %s", r.Status, err, r.Body)
	}
}

func (e *env) do(method, path, token string, body any, headers ...string) response {
	var reader io.Reader
	if body != nil {
		raw, _ := json.Marshal(body)
		reader = bytes.NewReader(raw)
	}
	req := httptest.NewRequest(method, path, reader)
	req.Header.Set("Content-Type", "application/json")
	req.RemoteAddr = "10.0.0." + fmt.Sprint(time.Now().UnixNano()%250+1) + ":1234"
	if token != "" {
		req.Header.Set("Authorization", "Bearer "+token)
	}
	for i := 0; i+1 < len(headers); i += 2 {
		req.Header.Set(headers[i], headers[i+1])
	}
	rec := httptest.NewRecorder()
	e.handler.ServeHTTP(rec, req)
	return response{Status: rec.Code, Body: rec.Body.Bytes()}
}

func (e *env) goOnline(t *testing.T, d user, lat, lng float64) {
	t.Helper()
	res := e.do("POST", "/api/availability/toggle", d.Token, map[string]any{
		"isOnline": true, "location": map[string]float64{"lat": lat, "lng": lng},
	})
	if res.Status != 200 {
		t.Fatalf("go online: %d %s", res.Status, res.Body)
	}
}

func eventually(t *testing.T, what string, within time.Duration, cond func() bool) {
	t.Helper()
	deadline := time.Now().Add(within)
	for time.Now().Before(deadline) {
		if cond() {
			return
		}
		time.Sleep(50 * time.Millisecond)
	}
	t.Fatalf("timed out waiting for %s", what)
}

func skipShort(t *testing.T) {
	t.Helper()
	if testing.Short() || shared == nil {
		t.Skip("integration test")
	}
}

const (
	pickupLat, pickupLng = 12.9716, 77.5946
	dropLat, dropLng     = 12.9352, 77.6245
)

func rideRequestBody(key string) map[string]any {
	body := map[string]any{
		"pickup":   map[string]any{"lat": pickupLat, "lng": pickupLng, "address": "MG Road"},
		"drop":     map[string]any{"lat": dropLat, "lng": dropLng, "address": "Koramangala"},
		"rideType": "auto", "paymentMethod": "cash",
	}
	if key != "" {
		body["idempotencyKey"] = key
	}
	return body
}
