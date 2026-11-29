package rides

import (
	"encoding/json"
	"time"

	"github.com/jackc/pgx/v5"
)

const (
	StatusSearching      = "searching"
	StatusEnRoute        = "driver_en_route"
	StatusArrived        = "driver_arrived"
	StatusStarted        = "ride_started"
	StatusCompleted      = "ride_completed"
	StatusCancelled      = "cancelled"
	StatusStale          = "stale"
	statusDriverAssigned = "driver_assigned"
)

var (
	activeCustomerStatuses = []string{StatusSearching, StatusEnRoute, StatusArrived, StatusStarted}
)

// Ride mirrors the rides table as the apps receive it: decimals stay strings, the OTP is never included.
type Ride struct {
	ID                      string          `json:"id"`
	CustomerID              string          `json:"customerId"`
	DriverID                *string         `json:"driverId"`
	PickupAddress           string          `json:"pickupAddress"`
	DropAddress             string          `json:"dropAddress"`
	PickupLat               string          `json:"pickupLat"`
	PickupLng               string          `json:"pickupLng"`
	DropLat                 string          `json:"dropLat"`
	DropLng                 string          `json:"dropLng"`
	RideType                string          `json:"rideType"`
	PaymentMethod           string          `json:"paymentMethod"`
	Status                  string          `json:"status"`
	EstimatedFare           *string         `json:"estimatedFare"`
	FareBreakdown           json.RawMessage `json:"fareBreakdown"`
	OtpVerified             bool            `json:"otpVerified"`
	OtpGeneratedAt          *time.Time      `json:"otpGeneratedAt"`
	IdempotencyKey          *string         `json:"idempotencyKey"`
	CancelledIdempotencyKey *string         `json:"cancelledIdempotencyKey"`
	CancelledBy             *string         `json:"cancelledBy"`
	CancellationReason      *string         `json:"cancellationReason"`
	MatchedAt               *time.Time      `json:"matchedAt"`
	AcceptedAt              *time.Time      `json:"acceptedAt"`
	StartedAt               *time.Time      `json:"startedAt"`
	CompletedAt             *time.Time      `json:"completedAt"`
	DeletedAt               *time.Time      `json:"deletedAt"`
	CreatedAt               *time.Time      `json:"createdAt"`
}

const rideCols = `r.id::text, r.customer_id, r.driver_id::text, r.pickup_address, r.drop_address,
	r.pickup_lat::text, r.pickup_lng::text, r.drop_lat::text, r.drop_lng::text,
	r.ride_type, r.payment_method, r.status, r.estimated_fare::text, r.fare_breakdown,
	r.otp_verified, r.otp_generated_at, r.idempotency_key, r.cancelled_idempotency_key,
	r.cancelled_by, r.cancellation_reason, r.matched_at, r.accepted_at, r.started_at,
	r.completed_at, r.deleted_at, r.created_at`

func rideDest(r *Ride) []any {
	return []any{
		&r.ID, &r.CustomerID, &r.DriverID, &r.PickupAddress, &r.DropAddress,
		&r.PickupLat, &r.PickupLng, &r.DropLat, &r.DropLng,
		&r.RideType, &r.PaymentMethod, &r.Status, &r.EstimatedFare, &r.FareBreakdown,
		&r.OtpVerified, &r.OtpGeneratedAt, &r.IdempotencyKey, &r.CancelledIdempotencyKey,
		&r.CancelledBy, &r.CancellationReason, &r.MatchedAt, &r.AcceptedAt, &r.StartedAt,
		&r.CompletedAt, &r.DeletedAt, &r.CreatedAt,
	}
}

func scanRide(row pgx.Row) (*Ride, error) {
	var r Ride
	if err := row.Scan(rideDest(&r)...); err != nil {
		return nil, err
	}
	return &r, nil
}

func (r *Ride) PickupPoint() (lat, lng float64) {
	return parseFloat(r.PickupLat), parseFloat(r.PickupLng)
}
func (r *Ride) DropPoint() (lat, lng float64) { return parseFloat(r.DropLat), parseFloat(r.DropLng) }

func (r *Ride) FareValue() float64 {
	if r.EstimatedFare == nil {
		return 0
	}
	return parseFloat(*r.EstimatedFare)
}
