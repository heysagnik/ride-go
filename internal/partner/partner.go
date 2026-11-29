package partner

import (
	"bytes"
	"context"
	"crypto/hmac"
	"crypto/sha256"
	"crypto/subtle"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"strconv"
	"time"

	"github.com/go-chi/chi/v5"
	"github.com/omni/ride/internal/fare"
	"github.com/omni/ride/internal/platform/config"
	"github.com/omni/ride/internal/platform/db"
	"github.com/omni/ride/internal/platform/geo"
	"github.com/omni/ride/internal/platform/httpx"
	"github.com/omni/ride/internal/platform/jobs"
	"github.com/omni/ride/internal/platform/maps"
	"github.com/omni/ride/internal/rides"
)

const JobWebhook = "partner_webhook"

type Service struct {
	pool     *db.Pool
	rides    *rides.Service
	fare     *fare.Service
	maps     *maps.Client
	queue    *jobs.Queue
	keys     []keyHash
	webhooks map[string]config.WebhookConfig
	http     *http.Client
}

type keyHash struct {
	slug string
	hash [32]byte
}

func New(pool *db.Pool, r *rides.Service, f *fare.Service, m *maps.Client, q *jobs.Queue, cfg *config.Config) *Service {
	s := &Service{
		pool: pool, rides: r, fare: f, maps: m, queue: q,
		webhooks: cfg.PartnerWebhooks, http: &http.Client{Timeout: 10 * time.Second},
	}
	for _, k := range cfg.PartnerKeys {
		s.keys = append(s.keys, keyHash{slug: k.Slug, hash: sha256.Sum256([]byte(k.Key))})
	}
	q.Register(JobWebhook, s.deliver)
	r.AddSink(s)
	return s
}

// CustomerID derives a stable customer id from the partner and its own user id, so partners never collide.
func CustomerID(partnerSlug, externalID string) string {
	sum := sha256.Sum256([]byte(partnerSlug + ":" + externalID))
	return "partner_" + hex.EncodeToString(sum[:])[:32]
}

// EnsureCustomer provisions the customer row a partner's end user rides under.
func EnsureCustomer(ctx context.Context, pool *db.Pool, source, externalID string) (string, error) {
	id := CustomerID(source, externalID)
	_, err := pool.Exec(ctx, `
		INSERT INTO users (id, role, is_active, external_source, external_id, last_login_at)
		VALUES ($1, 'customer', true, $2, $3, now())
		ON CONFLICT (id) DO UPDATE SET last_login_at = now()`, id, source, externalID)
	return id, err
}

// OwnedRide returns the ride only when it belongs to this partner's named end user.
func (s *Service) OwnedRide(ctx context.Context, source, externalID, rideID string) (*rides.Ride, error) {
	ride, err := s.rides.Get(ctx, rideID)
	if err != nil || ride == nil {
		return nil, err
	}
	var src, ext *string
	err = s.pool.QueryRow(ctx, `SELECT external_source, external_id FROM users WHERE id = $1`, ride.CustomerID).Scan(&src, &ext)
	if err != nil {
		if db.IsNoRows(err) {
			return nil, nil
		}
		return nil, err
	}
	if src == nil || ext == nil || *src != source || *ext != externalID {
		return nil, nil
	}
	return ride, nil
}

type webhookEvent struct {
	Event          string         `json:"event"`
	RideID         string         `json:"rideId"`
	ExternalUserID *string        `json:"externalUserId"`
	Data           map[string]any `json:"data"`
	SentAt         string         `json:"sentAt"`
}

type webhookJob struct {
	Slug  string       `json:"slug"`
	Event webhookEvent `json:"event"`
}

// RideEvent queues a webhook when the ride belongs to a partner that configured one.
func (s *Service) RideEvent(ctx context.Context, rideID, event string, data map[string]any) {
	if len(s.webhooks) == 0 {
		return
	}
	var source, external *string
	err := s.pool.QueryRow(ctx, `
		SELECT u.external_source, u.external_id FROM rides r JOIN users u ON u.id = r.customer_id WHERE r.id = $1`, rideID).
		Scan(&source, &external)
	if err != nil || source == nil {
		return
	}
	if _, ok := s.webhooks[*source]; !ok {
		return
	}

	if event == "driver_assigned" {
		data = s.enrichDriver(ctx, data)
	}
	job := webhookJob{Slug: *source, Event: webhookEvent{
		Event: event, RideID: rideID, ExternalUserID: external, Data: data,
		SentAt: time.Now().UTC().Format(time.RFC3339Nano),
	}}
	if err := s.queue.Enqueue(ctx, JobWebhook, job, jobs.Options{MaxAttempts: 6}); err != nil {
		slog.Error("queue partner webhook", "partner", *source, "err", err)
	}
}

func (s *Service) enrichDriver(ctx context.Context, data map[string]any) map[string]any {
	driverID, _ := data["driverId"].(string)
	if driverID == "" {
		return data
	}
	var name, phone, vehicle, plate *string
	err := s.pool.QueryRow(ctx, `
		SELECT u.full_name, u.phone, dp.vehicle_type, dp.vehicle_plate_number
		FROM driver_profiles dp LEFT JOIN users u ON u.id = dp.user_id WHERE dp.id = $1`, driverID).
		Scan(&name, &phone, &vehicle, &plate)
	if err != nil {
		return data
	}
	out := make(map[string]any, len(data)+4)
	for k, v := range data {
		out[k] = v
	}
	out["driverName"], out["driverPhone"], out["vehicleType"], out["vehiclePlateNumber"] = name, phone, vehicle, plate
	return out
}

func (s *Service) deliver(ctx context.Context, raw json.RawMessage) error {
	var job webhookJob
	if err := json.Unmarshal(raw, &job); err != nil {
		return nil
	}
	cfg, ok := s.webhooks[job.Slug]
	if !ok {
		return nil
	}
	body, err := json.Marshal(job.Event)
	if err != nil {
		return err
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, cfg.URL, bytes.NewReader(body))
	if err != nil {
		return err
	}
	req.Header.Set("Content-Type", "application/json")
	if cfg.Secret != "" {
		req.Header.Set("X-Ride-Signature", Sign(cfg.Secret, body))
	}
	resp, err := s.http.Do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	if resp.StatusCode >= 500 || resp.StatusCode == http.StatusTooManyRequests {
		return fmt.Errorf("partner %s responded %d", job.Slug, resp.StatusCode)
	}
	if resp.StatusCode >= 400 {
		slog.Warn("partner webhook rejected", "partner", job.Slug, "status", resp.StatusCode, "event", job.Event.Event)
	}
	return nil
}

func Sign(secret string, body []byte) string {
	mac := hmac.New(sha256.New, []byte(secret))
	mac.Write(body)
	return hex.EncodeToString(mac.Sum(nil))
}

type ctxKey struct{}

// Auth validates the partner API key. Every configured key is compared, so timing does not reveal which one matched.
func (s *Service) Auth(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if len(s.keys) == 0 {
			httpx.Error(w, http.StatusServiceUnavailable, "Partner API not configured")
			return
		}
		token, ok := httpx.Bearer(r)
		if !ok {
			httpx.Error(w, http.StatusUnauthorized, "Missing API key")
			return
		}
		provided := sha256.Sum256([]byte(token))
		matched := ""
		for _, k := range s.keys {
			if subtle.ConstantTimeCompare(provided[:], k.hash[:]) == 1 {
				matched = k.slug
			}
		}
		if matched == "" {
			httpx.Error(w, http.StatusUnauthorized, "Invalid API key")
			return
		}
		next.ServeHTTP(w, r.WithContext(context.WithValue(r.Context(), ctxKey{}, matched)))
	})
}

func slugOf(r *http.Request) string {
	slug, _ := r.Context().Value(ctxKey{}).(string)
	return slug
}

func (s *Service) Mount(r chi.Router) {
	r.Use(s.Auth)
	r.Get("/fare-estimate", s.fareEstimate)
	r.Get("/geocode", s.geocode)
	r.Post("/rides", s.createRide)
	r.Get("/rides/{rideId}", s.getRide)
	r.Post("/rides/{rideId}/cancel", s.cancelRide)
}

func floatParam(r *http.Request, name string, min, max float64, errs *httpx.Errs) float64 {
	v, err := strconv.ParseFloat(r.URL.Query().Get(name), 64)
	if err != nil || v < min || v > max {
		errs.Add(name, fmt.Sprintf("%s must be a number between %v and %v", name, min, max))
	}
	return v
}

func (s *Service) fareEstimate(w http.ResponseWriter, r *http.Request) {
	var errs httpx.Errs
	pLat := floatParam(r, "pickupLat", -90, 90, &errs)
	pLng := floatParam(r, "pickupLng", -180, 180, &errs)
	dLat := floatParam(r, "dropLat", -90, 90, &errs)
	dLng := floatParam(r, "dropLng", -180, 180, &errs)
	rideType := r.URL.Query().Get("rideType")
	if rideType == "" {
		rideType = "parcel"
	}
	errs.Require(fare.ValidRideType(rideType), "rideType", "Invalid option: expected one of bike, auto, parcel, human")
	if len(errs) > 0 {
		httpx.ValidationError(w, errs...)
		return
	}
	httpx.JSON(w, http.StatusOK, s.fare.Calculate(r.Context(), geo.Point{Lat: pLat, Lng: pLng}, geo.Point{Lat: dLat, Lng: dLng}, rideType))
}

func (s *Service) geocode(w http.ResponseWriter, r *http.Request) {
	address := r.URL.Query().Get("address")
	if len(address) < 3 {
		httpx.ValidationError(w, httpx.FieldError{Path: "address", Message: "Too small: expected string to have >=3 characters"})
		return
	}
	p := s.maps.Geocode(r.Context(), address)
	if p == nil {
		httpx.Error(w, http.StatusNotFound, "Could not resolve address")
		return
	}
	httpx.JSON(w, http.StatusOK, p)
}

type placeIn struct {
	Lat     *float64 `json:"lat"`
	Lng     *float64 `json:"lng"`
	Address *string  `json:"address"`
}

type createBody struct {
	ExternalUserID string  `json:"externalUserId"`
	Pickup         placeIn `json:"pickup"`
	Drop           placeIn `json:"drop"`
	RideType       string  `json:"rideType"`
	PaymentMethod  string  `json:"paymentMethod"`
	IdempotencyKey string  `json:"idempotencyKey"`
}

func (p placeIn) check(path string, errs *httpx.Errs) {
	errs.Require(p.Lat != nil && p.Lng != nil && p.Address != nil, path, "lat, lng and address are required")
}

func (b *createBody) Validate() []httpx.FieldError {
	var errs httpx.Errs
	errs.Require(len(b.ExternalUserID) >= 1 && len(b.ExternalUserID) <= 128, "externalUserId", "externalUserId must be 1-128 characters")
	b.Pickup.check("pickup", &errs)
	b.Drop.check("drop", &errs)
	if b.RideType == "" {
		b.RideType = "parcel"
	}
	if b.PaymentMethod == "" {
		b.PaymentMethod = "cash"
	}
	errs.Require(fare.ValidRideType(b.RideType), "rideType", "Invalid option")
	errs.Require(rides.ValidPaymentMethod(b.PaymentMethod), "paymentMethod", "Invalid option")
	if b.IdempotencyKey != "" {
		errs.Require(len(b.IdempotencyKey) >= 8 && len(b.IdempotencyKey) <= 80, "idempotencyKey", "Must be 8-80 characters")
	}
	return errs
}

func (s *Service) createRide(w http.ResponseWriter, r *http.Request) {
	var body createBody
	if !httpx.Decode(w, r, &body) {
		return
	}
	customerID, err := EnsureCustomer(r.Context(), s.pool, slugOf(r), body.ExternalUserID)
	if err != nil {
		httpx.WriteErr(w, err)
		return
	}
	res, err := s.rides.Create(r.Context(), rides.CreateInput{
		CustomerID: customerID,
		Pickup:     toPlace(body.Pickup), Drop: toPlace(body.Drop),
		RideType: body.RideType, PaymentMethod: body.PaymentMethod, IdempotencyKey: body.IdempotencyKey,
	})
	rides.WriteCreateResult(w, res, err, "This user already has an active ride")
}

func (s *Service) externalUser(r *http.Request) (string, bool) {
	v := r.URL.Query().Get("externalUserId")
	return v, len(v) >= 1 && len(v) <= 128
}

func (s *Service) getRide(w http.ResponseWriter, r *http.Request) {
	external, ok := s.externalUser(r)
	if !ok {
		httpx.ValidationError(w, httpx.FieldError{Path: "externalUserId", Message: "externalUserId must be 1-128 characters"})
		return
	}
	ride, err := s.OwnedRide(r.Context(), slugOf(r), external, chi.URLParam(r, "rideId"))
	if err != nil {
		httpx.WriteErr(w, err)
		return
	}
	if ride == nil {
		httpx.Error(w, http.StatusNotFound, "Ride not found")
		return
	}
	httpx.JSON(w, http.StatusOK, ride)
}

type cancelBody struct {
	ExternalUserID string `json:"externalUserId"`
	Reason         string `json:"reason"`
	IdempotencyKey string `json:"idempotencyKey"`
}

func (b *cancelBody) Validate() []httpx.FieldError {
	var errs httpx.Errs
	errs.Require(len(b.ExternalUserID) >= 1 && len(b.ExternalUserID) <= 128, "externalUserId", "externalUserId must be 1-128 characters")
	return errs
}

func (s *Service) cancelRide(w http.ResponseWriter, r *http.Request) {
	var body cancelBody
	if !httpx.Decode(w, r, &body) {
		return
	}
	rideID := chi.URLParam(r, "rideId")
	ride, err := s.OwnedRide(r.Context(), slugOf(r), body.ExternalUserID, rideID)
	if err != nil {
		httpx.WriteErr(w, err)
		return
	}
	if ride == nil {
		httpx.Error(w, http.StatusNotFound, "Ride not found")
		return
	}
	res, err := s.rides.Cancel(r.Context(), rideID, rides.Actor{IsCustomer: true}, body.Reason, body.IdempotencyKey)
	if err != nil {
		var se *httpx.StatusError
		if errors.As(err, &se) {
			httpx.Error(w, se.Status, se.Message)
			return
		}
		httpx.WriteErr(w, err)
		return
	}
	httpx.JSON(w, http.StatusOK, res)
}
