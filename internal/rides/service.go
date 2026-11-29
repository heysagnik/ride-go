package rides

import (
	"context"
	"encoding/json"
	"fmt"
	"log/slog"
	"strconv"
	"sync"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/omni/ride/internal/coupons"
	"github.com/omni/ride/internal/fare"
	"github.com/omni/ride/internal/matching"
	"github.com/omni/ride/internal/notify"
	"github.com/omni/ride/internal/platform/cache"
	"github.com/omni/ride/internal/platform/db"
	"github.com/omni/ride/internal/platform/geo"
	"github.com/omni/ride/internal/platform/httpx"
	"github.com/omni/ride/internal/platform/maps"
	"github.com/omni/ride/internal/presence"
)

// EventSink receives ride lifecycle events, for example to forward them to partners.
type EventSink interface {
	RideEvent(ctx context.Context, rideID, event string, data map[string]any)
}

type Service struct {
	pool     *db.Pool
	cache    *cache.Cache
	fare     *fare.Service
	coupons  *coupons.Service
	matching *matching.Service
	notify   *notify.Service
	presence *presence.Store
	maps     *maps.Client

	sinks []EventSink
	bg    sync.WaitGroup
}

type Deps struct {
	Pool     *db.Pool
	Cache    *cache.Cache
	Fare     *fare.Service
	Coupons  *coupons.Service
	Matching *matching.Service
	Notify   *notify.Service
	Presence *presence.Store
	Maps     *maps.Client
}

func New(d Deps) *Service {
	return &Service{
		pool: d.Pool, cache: d.Cache, fare: d.Fare, coupons: d.Coupons,
		matching: d.Matching, notify: d.Notify, presence: d.Presence, maps: d.Maps,
	}
}

func (s *Service) AddSink(sink EventSink) { s.sinks = append(s.sinks, sink) }

// Wait blocks until background work started by the service has finished.
func (s *Service) Wait() { s.bg.Wait() }

func (s *Service) background(fn func(ctx context.Context)) {
	s.bg.Go(func() {
		ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
		defer cancel()
		fn(ctx)
	})
}

func (s *Service) emit(ctx context.Context, rideID, event string, data map[string]any) {
	for _, sink := range s.sinks {
		sink.RideEvent(ctx, rideID, event, data)
	}
}

type CreateInput struct {
	CustomerID     string
	Pickup, Drop   matching.Place
	RideType       string
	PaymentMethod  string
	CouponCode     string
	IdempotencyKey string
	// Quote, when set, is the price the customer already agreed to; the fare is not recomputed.
	Quote *fare.Estimate
}

type CreateResult struct {
	RideID           string          `json:"rideId"`
	Status           string          `json:"status"`
	EstimatedFare    float64         `json:"estimatedFare"`
	FareBreakdown    json.RawMessage `json:"fareBreakdown"`
	IdempotentReplay bool            `json:"idempotentReplay,omitempty"`
}

type ConflictError struct {
	RideID string
	Status string
}

func (e *ConflictError) Error() string { return "You already have an active ride" }

type storedBreakdown struct {
	fare.Breakdown
	OriginalFare float64 `json:"originalFare"`
	Discount     float64 `json:"discount"`
	CouponCode   *string `json:"couponCode"`
}

func (s *Service) replay(ctx context.Context, customerID, key string) (*CreateResult, error) {
	var res CreateResult
	var estimated *string
	var breakdown []byte
	err := s.pool.QueryRow(ctx,
		`SELECT id::text, status, estimated_fare::text, fare_breakdown FROM rides WHERE customer_id = $1 AND idempotency_key = $2`,
		customerID, key).Scan(&res.RideID, &res.Status, &estimated, &breakdown)
	if db.IsNoRows(err) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	if estimated != nil {
		res.EstimatedFare = parseFloat(*estimated)
	}
	res.FareBreakdown = breakdown
	if len(res.FareBreakdown) == 0 {
		res.FareBreakdown = json.RawMessage(`{}`)
	}
	res.IdempotentReplay = true
	return &res, nil
}

func (s *Service) isExternalCustomer(ctx context.Context, customerID string) bool {
	var source *string
	if err := s.pool.QueryRow(ctx, `SELECT external_source FROM users WHERE id = $1`, customerID).Scan(&source); err != nil {
		return false
	}
	return source != nil
}

func (s *Service) Create(ctx context.Context, in CreateInput) (*CreateResult, error) {
	if in.IdempotencyKey != "" {
		if res, err := s.replay(ctx, in.CustomerID, in.IdempotencyKey); err != nil || res != nil {
			return res, err
		}
	}

	// Partner and marketplace customers book many rides at once, so the single-active-ride rule does not apply to them.
	if !s.isExternalCustomer(ctx, in.CustomerID) {
		if _, err := s.pool.Exec(ctx,
			`UPDATE rides SET status = 'cancelled' WHERE customer_id = $1 AND status = 'searching' AND created_at < now() - interval '5 minutes'`,
			in.CustomerID); err != nil {
			return nil, err
		}
		var activeID, activeStatus string
		err := s.pool.QueryRow(ctx,
			`SELECT id::text, status FROM rides WHERE customer_id = $1 AND status = ANY($2) LIMIT 1`,
			in.CustomerID, activeCustomerStatuses).Scan(&activeID, &activeStatus)
		if err == nil {
			return nil, &ConflictError{RideID: activeID, Status: activeStatus}
		}
		if !db.IsNoRows(err) {
			return nil, err
		}
	}

	var estimate fare.Estimate
	if in.Quote != nil {
		estimate = *in.Quote
	} else {
		estimate = s.fare.Calculate(ctx, in.Pickup.Point(), in.Drop.Point(), in.RideType)
	}
	finalFare := estimate.EstimatedFare
	discount := 0.0
	var offer *coupons.Offer

	if in.CouponCode != "" {
		found, err := s.coupons.Find(ctx, in.CouponCode, in.CustomerID)
		if err != nil {
			return nil, err
		}
		if found != nil && found.MeetsMinFare(estimate.EstimatedFare) {
			offer = found
			discount = found.Discount(estimate.EstimatedFare)
			finalFare = max(0, estimate.EstimatedFare-discount)
		}
	}

	stored := storedBreakdown{Breakdown: estimate.Breakdown, OriginalFare: estimate.EstimatedFare, Discount: discount}
	if in.CouponCode != "" {
		code := in.CouponCode
		stored.CouponCode = &code
	}
	storedJSON, err := json.Marshal(stored)
	if err != nil {
		return nil, err
	}

	var idemKey *string
	if in.IdempotencyKey != "" {
		idemKey = &in.IdempotencyKey
	}

	var rideID string
	err = db.InTx(ctx, s.pool, func(tx pgx.Tx) error {
		if err := tx.QueryRow(ctx, `
			INSERT INTO rides (customer_id, pickup_address, drop_address, pickup_lat, pickup_lng, drop_lat, drop_lng,
				ride_type, payment_method, status, estimated_fare, fare_breakdown, idempotency_key)
			VALUES ($1, $2, $3, $4::numeric, $5::numeric, $6::numeric, $7::numeric, $8, $9, 'searching', $10::numeric, $11, $12)
			RETURNING id::text`,
			in.CustomerID, in.Pickup.Address, in.Drop.Address,
			fstr(in.Pickup.Lat), fstr(in.Pickup.Lng), fstr(in.Drop.Lat), fstr(in.Drop.Lng),
			in.RideType, in.PaymentMethod, fstr(finalFare), storedJSON, idemKey,
		).Scan(&rideID); err != nil {
			return err
		}
		if offer != nil {
			return coupons.Redeem(ctx, tx, offer.ID, in.CustomerID, rideID)
		}
		return nil
	})
	if err != nil {
		if db.IsUniqueViolation(err) && in.IdempotencyKey != "" {
			return s.replay(ctx, in.CustomerID, in.IdempotencyKey)
		}
		return nil, err
	}

	slog.Info("ride created", "rideId", rideID, "customerId", in.CustomerID, "fare", finalFare, "rideType", in.RideType)

	if err := s.matching.Dispatch(ctx, rideID, matching.Request{
		CustomerID: in.CustomerID, Pickup: in.Pickup, Drop: in.Drop, RideType: in.RideType,
	}); err != nil {
		return nil, fmt.Errorf("queue matching: %w", err)
	}
	s.emit(ctx, rideID, "ride_created", map[string]any{"status": StatusSearching, "estimatedFare": finalFare})

	breakdownJSON, _ := json.Marshal(estimate.Breakdown)
	return &CreateResult{RideID: rideID, Status: StatusSearching, EstimatedFare: finalFare, FareBreakdown: breakdownJSON}, nil
}

type Actor struct {
	IsCustomer bool
	IsDriver   bool
}

type CancelResult struct {
	Status           string `json:"status"`
	IdempotentReplay bool   `json:"idempotentReplay,omitempty"`
}

var errFinalized = httpx.NewStatusError(400, "Ride already finalized")

// Cancel ends a ride that is not yet completed. Authorization is the caller's responsibility.
func (s *Service) Cancel(ctx context.Context, rideID string, actor Actor, reason, idempotencyKey string) (*CancelResult, error) {
	if !actor.IsCustomer && !actor.IsDriver {
		return nil, httpx.NewStatusError(403, "Unauthorized")
	}

	var reasonArg, keyArg *string
	if reason != "" {
		reasonArg = &reason
	}
	if idempotencyKey != "" {
		keyArg = &idempotencyKey
	}
	cancelledBy := "driver"
	if actor.IsCustomer {
		cancelledBy = "user"
	}

	var driverID *string
	var customerID string
	var restored *restoredDriver

	err := db.InTx(ctx, s.pool, func(tx pgx.Tx) error {
		err := tx.QueryRow(ctx, `
			UPDATE rides SET status = 'cancelled', completed_at = now(), cancelled_idempotency_key = $2,
				cancelled_by = $3, cancellation_reason = $4
			WHERE id = $1 AND status NOT IN ('ride_completed', 'cancelled')
			RETURNING driver_id::text, customer_id`, rideID, keyArg, cancelledBy, reasonArg).Scan(&driverID, &customerID)
		if err != nil {
			return err
		}
		if _, err := tx.Exec(ctx,
			`UPDATE matching_queue SET is_active = false, driver_response = 'cancelled' WHERE ride_id = $1`, rideID); err != nil {
			return err
		}
		if driverID == nil {
			return nil
		}
		restored, err = restoreDriver(ctx, tx, *driverID)
		return err
	})
	if db.IsNoRows(err) {
		return s.cancelNoop(ctx, rideID, idempotencyKey)
	}
	if err != nil {
		return nil, err
	}

	if driverID != nil && restored != nil {
		s.presence.SetOnline(ctx, *driverID, restored.lat, restored.lng, restored.presence())
	}

	role := "driver"
	notifyTarget := customerID
	if actor.IsCustomer {
		role = "customer"
		notifyTarget = ""
		if driverID != nil {
			notifyTarget = s.driverUserID(ctx, *driverID)
		}
	}
	event := map[string]any{"cancelledBy": role, "reason": reason}
	s.notify.Publish(ctx, "ride:"+rideID, "ride_cancelled", event)
	if notifyTarget != "" {
		s.notify.PushUser(ctx, notifyTarget, notify.Message{
			Title: "Ride Cancelled",
			Body:  fmt.Sprintf("The %s has cancelled the ride.", role),
			Data:  map[string]string{"type": "cancellation", "rideId": rideID},
		})
	}
	s.emit(ctx, rideID, "ride_cancelled", event)

	slog.Info("ride cancelled", "rideId", rideID, "by", role)
	return &CancelResult{Status: "cancelled"}, nil
}

func (s *Service) cancelNoop(ctx context.Context, rideID, idempotencyKey string) (*CancelResult, error) {
	var status string
	var key *string
	err := s.pool.QueryRow(ctx, `SELECT status, cancelled_idempotency_key FROM rides WHERE id = $1`, rideID).Scan(&status, &key)
	if db.IsNoRows(err) {
		return nil, httpx.NewStatusError(404, "Ride not found")
	}
	if err != nil {
		return nil, err
	}
	if idempotencyKey != "" && key != nil && *key == idempotencyKey {
		return &CancelResult{Status: "cancelled", IdempotentReplay: true}, nil
	}
	return nil, errFinalized
}

type restoredDriver struct {
	lat, lng    float64
	vehicleType *string
}

func (r *restoredDriver) presence() presence.Presence {
	return presence.Presence{VehicleType: r.vehicleType, AvailableForHuman: true, AvailableForParcel: true}
}

// restoreDriver puts a driver back online after their ride ended and returns their last known position.
func restoreDriver(ctx context.Context, tx pgx.Tx, driverID string) (*restoredDriver, error) {
	if _, err := tx.Exec(ctx, `UPDATE driver_profiles SET is_online = true WHERE id = $1`, driverID); err != nil {
		return nil, err
	}
	var lat, lng *float64
	err := tx.QueryRow(ctx, `
		UPDATE driver_availability SET is_online = true, heading_latitude = NULL, heading_longitude = NULL,
			heading_location_name = NULL, updated_at = now()
		WHERE driver_id = $1 RETURNING latitude::float8, longitude::float8`, driverID).Scan(&lat, &lng)
	if db.IsNoRows(err) || (err == nil && (lat == nil || lng == nil)) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	var vehicle *string
	if err := tx.QueryRow(ctx, `SELECT vehicle_type FROM driver_profiles WHERE id = $1`, driverID).Scan(&vehicle); err != nil {
		return nil, err
	}
	return &restoredDriver{lat: *lat, lng: *lng, vehicleType: vehicle}, nil
}

func (s *Service) driverUserID(ctx context.Context, driverID string) string {
	var userID string
	if err := s.pool.QueryRow(ctx, `SELECT user_id FROM driver_profiles WHERE id = $1`, driverID).Scan(&userID); err != nil {
		return ""
	}
	return userID
}

// ProfileID returns the driver profile id for a user, or "" if the user has no driver profile.
func (s *Service) ProfileID(ctx context.Context, userID string) (string, error) {
	var id string
	err := s.pool.QueryRow(ctx, `SELECT id::text FROM driver_profiles WHERE user_id = $1`, userID).Scan(&id)
	if db.IsNoRows(err) {
		return "", nil
	}
	return id, err
}

// Get loads a ride by id without the OTP.
func (s *Service) Get(ctx context.Context, rideID string) (*Ride, error) {
	r, err := scanRide(s.pool.QueryRow(ctx, `SELECT `+rideCols+` FROM rides r WHERE r.id = $1`, rideID))
	if db.IsNoRows(err) {
		return nil, nil
	}
	return r, err
}

// IsParty reports whether the user is the ride's customer or its assigned driver.
func (s *Service) IsParty(ctx context.Context, r *Ride, userID string) (bool, error) {
	if r.CustomerID == userID {
		return true, nil
	}
	if r.DriverID == nil {
		return false, nil
	}
	profileID, err := s.ProfileID(ctx, userID)
	if err != nil {
		return false, err
	}
	return profileID != "" && profileID == *r.DriverID, nil
}

func fstr(v float64) string { return strconv.FormatFloat(v, 'f', -1, 64) }

func parseFloat(s string) float64 {
	v, _ := strconv.ParseFloat(s, 64)
	return v
}

func pointOf(lat, lng string) geo.Point { return geo.Point{Lat: parseFloat(lat), Lng: parseFloat(lng)} }

// PendingOTP returns the code a driver must be given, while one is outstanding.
func (s *Service) PendingOTP(ctx context.Context, rideID string) string {
	var code *string
	err := s.pool.QueryRow(ctx,
		`SELECT otp_code FROM rides WHERE id = $1 AND otp_verified = false AND otp_generated_at > now() - interval '10 minutes'`,
		rideID).Scan(&code)
	if err != nil || code == nil {
		return ""
	}
	return *code
}
