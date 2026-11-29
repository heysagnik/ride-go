package rides

import (
	"context"
	"crypto/rand"
	"crypto/subtle"
	"fmt"
	"log/slog"
	"math/big"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/omni/ride/internal/notify"
	"github.com/omni/ride/internal/platform/db"
	"github.com/omni/ride/internal/platform/geo"
	"github.com/omni/ride/internal/platform/httpx"
)

const otpValidity = 10 * time.Minute

type driverProfile struct {
	ID         string
	UserID     string
	IsVerified bool
}

func (s *Service) driverProfile(ctx context.Context, userID string) (*driverProfile, error) {
	var p driverProfile
	err := s.pool.QueryRow(ctx, `SELECT id::text, user_id, is_verified FROM driver_profiles WHERE user_id = $1`, userID).
		Scan(&p.ID, &p.UserID, &p.IsVerified)
	if db.IsNoRows(err) {
		return nil, httpx.NewStatusError(403, "Driver profile not found")
	}
	return &p, err
}

// Respond handles a driver's answer to an offer they hold.
func (s *Service) Respond(ctx context.Context, userID, rideID string, accepted bool, loc *geo.Point) (*Ride, error) {
	driver, err := s.driverProfile(ctx, userID)
	if err != nil {
		return nil, err
	}

	var offerID string
	err = s.pool.QueryRow(ctx, `
		SELECT id::text FROM matching_queue
		WHERE driver_id = $1 AND ride_id = $2 AND is_active = true AND offer_expires_at > now()
		LIMIT 1`, driver.ID, rideID).Scan(&offerID)
	if db.IsNoRows(err) {
		return nil, httpx.NewStatusError(400, "Offer expired or invalid")
	}
	if err != nil {
		return nil, err
	}

	if !accepted {
		_, err := s.pool.Exec(ctx, `UPDATE matching_queue SET driver_response = 'rejected', is_active = false WHERE id = $1`, offerID)
		return nil, err
	}
	ride, err := s.claim(ctx, driver, rideID, loc)
	if err != nil {
		return nil, err
	}
	if _, err := s.pool.Exec(ctx, `UPDATE matching_queue SET driver_response = 'accepted' WHERE id = $1`, offerID); err != nil {
		slog.Warn("mark offer accepted", "err", err)
	}
	return ride, nil
}

// Accept lets a driver take a searching ride directly, without holding an offer.
func (s *Service) Accept(ctx context.Context, userID, rideID string, loc *geo.Point) (*Ride, error) {
	driver, err := s.driverProfile(ctx, userID)
	if err != nil {
		return nil, err
	}
	return s.claim(ctx, driver, rideID, loc)
}

// claim assigns the ride with a conditional update, so the first driver wins.
func (s *Service) claim(ctx context.Context, driver *driverProfile, rideID string, loc *geo.Point) (*Ride, error) {
	if !driver.IsVerified {
		return nil, httpx.NewStatusError(403, "Your account is pending verification. You cannot accept rides until approved.")
	}

	ride, err := scanRide(s.pool.QueryRow(ctx, `
		UPDATE rides AS r SET status = 'driver_en_route', driver_id = $2, accepted_at = now(), matched_at = now()
		WHERE r.id = $1 AND r.status = 'searching'
		RETURNING `+rideCols, rideID, driver.ID))
	switch {
	case db.IsDriverOneActiveRide(err):
		return nil, httpx.NewStatusError(409, "You already have an active ride")
	case db.IsNoRows(err):
		return nil, httpx.NewStatusError(409, "Ride already taken or cancelled")
	case err != nil:
		return nil, err
	}

	s.logStatus(ctx, rideID, StatusSearching, StatusEnRoute, driver.UserID)

	s.background(func(ctx context.Context) { s.afterClaim(ctx, driver, ride, loc) })
	return ride, nil
}

func (s *Service) afterClaim(ctx context.Context, driver *driverProfile, ride *Ride, loc *geo.Point) {
	if _, err := s.pool.Exec(ctx, `UPDATE driver_profiles SET is_online = false WHERE id = $1`, driver.ID); err != nil {
		slog.Error("post-claim: driver profile", "rideId", ride.ID, "err", err)
	}
	if _, err := s.pool.Exec(ctx, `UPDATE driver_availability SET is_online = false, updated_at = now() WHERE driver_id = $1`, driver.ID); err != nil {
		slog.Error("post-claim: driver availability", "rideId", ride.ID, "err", err)
	}
	if _, err := s.pool.Exec(ctx, `UPDATE matching_queue SET is_active = false WHERE ride_id = $1`, ride.ID); err != nil {
		slog.Error("post-claim: offers", "rideId", ride.ID, "err", err)
	}
	s.presence.SetOffline(ctx, driver.ID)

	data := map[string]any{"driverId": driver.ID, "location": loc}
	s.notify.RideEvent(ctx, ride.ID, "driver_assigned", ride.CustomerID, data, "Driver assigned", "Your driver is on the way.")
	s.emit(ctx, ride.ID, "driver_assigned", data)
}

var statusCopy = map[string][2]string{
	StatusEnRoute:   {"Driver on the way", "Your driver is heading to the pickup point."},
	StatusArrived:   {"Driver has arrived", "Your driver is waiting at the pickup point."},
	StatusCompleted: {"Ride completed", "Thanks for riding with us!"},
}

// allowedFrom lists the states from which a driver may move a ride to the requested status.
var allowedFrom = map[string][]string{
	StatusEnRoute:   {StatusEnRoute},
	StatusArrived:   {StatusEnRoute},
	StatusCompleted: {StatusStarted},
}

func (s *Service) logStatus(ctx context.Context, rideID, from, to, actor string) {
	if _, err := s.pool.Exec(ctx,
		`INSERT INTO ride_status_log (ride_id, from_status, to_status, actor) VALUES ($1, NULLIF($2, ''), $3, $4)`,
		rideID, from, to, actor); err != nil {
		slog.Warn("log ride status", "rideId", rideID, "err", err)
	}
}

// UpdateStatus moves a ride forward on behalf of its assigned driver.
func (s *Service) UpdateStatus(ctx context.Context, userID, rideID, status string) error {
	from, ok := allowedFrom[status]
	if !ok {
		return httpx.NewStatusError(400, "Unsupported status")
	}

	profileID, err := s.ProfileID(ctx, userID)
	if err != nil {
		return err
	}

	var driverID *string
	var customerID, current string
	err = s.pool.QueryRow(ctx, `SELECT driver_id::text, customer_id, status FROM rides WHERE id = $1`, rideID).Scan(&driverID, &customerID, &current)
	if db.IsNoRows(err) {
		return httpx.NewStatusError(404, "Ride not found")
	}
	if err != nil {
		return err
	}
	if profileID == "" || driverID == nil || *driverID != profileID {
		return httpx.NewStatusError(403, "Unauthorized")
	}
	if current == status && status == StatusEnRoute {
		return nil
	}

	var method string
	var fareAmount *string
	err = s.pool.QueryRow(ctx, `
		UPDATE rides SET status = $2::text,
			completed_at = CASE WHEN $2::text = 'ride_completed' THEN now() ELSE completed_at END,
			final_fare = CASE WHEN $2::text = 'ride_completed' THEN estimated_fare ELSE final_fare END
		WHERE id = $1 AND driver_id = $3 AND status = ANY($4)
		RETURNING payment_method, estimated_fare::text`, rideID, status, profileID, from).Scan(&method, &fareAmount)
	if db.IsNoRows(err) {
		return httpx.NewStatusError(400, "Cannot move a ride from %s to %s", current, status)
	}
	if err != nil {
		return err
	}
	s.logStatus(ctx, rideID, current, status, userID)

	switch status {
	case StatusArrived:
		otp, err := s.issueOTP(ctx, rideID)
		if err != nil {
			return err
		}
		s.notify.PushUser(ctx, customerID, notify.Message{
			Title: "Your driver has arrived!",
			Body:  fmt.Sprintf("Share OTP %s with your driver to start the ride.", otp),
			Data:  map[string]string{"type": "otp", "otp": otp, "rideId": rideID},
		})
		s.notify.Publish(ctx, "ride:"+rideID, "otp_issued", map[string]any{"rideId": rideID})

	case StatusCompleted:
		if err := s.completeRide(ctx, rideID, profileID, method, fareAmount); err != nil {
			return err
		}
	}

	text := statusCopy[status]
	s.notify.RideEvent(ctx, rideID, "status_update", customerID,
		map[string]any{"status": status, "updatedAt": time.Now().UTC().Format(time.RFC3339)}, text[0], text[1])

	event := "status_update"
	if status == StatusCompleted {
		event = "ride_completed"
	}
	s.emit(ctx, rideID, event, map[string]any{"status": status})
	return nil
}

func (s *Service) completeRide(ctx context.Context, rideID, driverID, method string, fare *string) error {
	var restored *restoredDriver
	err := db.InTx(ctx, s.pool, func(tx pgx.Tx) error {
		amount := "0"
		if fare != nil {
			amount = *fare
		}
		if _, err := tx.Exec(ctx, `
			INSERT INTO ride_payments (ride_id, method, amount, status) VALUES ($1, $2, $3::numeric, 'due')
			ON CONFLICT (ride_id) DO NOTHING`, rideID, method, amount); err != nil {
			return err
		}
		var err error
		restored, err = restoreDriver(ctx, tx, driverID)
		return err
	})
	if err != nil {
		return err
	}
	if restored != nil {
		s.presence.SetOnline(ctx, driverID, restored.lat, restored.lng, restored.presence())
	}
	return nil
}

func newOTP() (string, error) {
	n, err := rand.Int(rand.Reader, big.NewInt(10000))
	if err != nil {
		return "", err
	}
	return fmt.Sprintf("%04d", n.Int64()), nil
}

func (s *Service) issueOTP(ctx context.Context, rideID string) (string, error) {
	otp, err := newOTP()
	if err != nil {
		return "", err
	}
	_, err = s.pool.Exec(ctx,
		`UPDATE rides SET otp_code = $2, otp_generated_at = now(), otp_verified = false WHERE id = $1`, rideID, otp)
	return otp, err
}

// VerifyOTP starts the ride when the driver supplies the customer's code. The reason is user-facing.
func (s *Service) VerifyOTP(ctx context.Context, userID, rideID, input string) error {
	profileID, err := s.ProfileID(ctx, userID)
	if err != nil {
		return err
	}
	if profileID == "" {
		return httpx.NewStatusError(404, "Driver profile not found")
	}

	var code *string
	var generatedAt *time.Time
	var verified bool
	var driverID *string
	var status, customerID string
	err = s.pool.QueryRow(ctx,
		`SELECT otp_code, otp_generated_at, otp_verified, driver_id::text, status, customer_id FROM rides WHERE id = $1`, rideID).
		Scan(&code, &generatedAt, &verified, &driverID, &status, &customerID)
	if db.IsNoRows(err) {
		return httpx.NewStatusError(400, "Ride not found")
	}
	if err != nil {
		return err
	}

	switch {
	case driverID == nil || *driverID != profileID:
		return httpx.NewStatusError(400, "Unauthorized")
	case verified:
		return httpx.NewStatusError(400, "OTP already used")
	case code == nil || generatedAt == nil:
		return httpx.NewStatusError(400, "No OTP issued for this ride")
	case time.Since(*generatedAt) > otpValidity:
		return httpx.NewStatusError(400, "OTP has expired")
	case subtle.ConstantTimeCompare([]byte(*code), []byte(input)) != 1:
		return httpx.NewStatusError(400, "Invalid OTP")
	}

	tag, err := s.pool.Exec(ctx, `
		UPDATE rides SET otp_verified = true, status = 'ride_started', started_at = now()
		WHERE id = $1 AND otp_verified = false AND status = 'driver_arrived'`, rideID)
	if err != nil {
		return err
	}
	if tag.RowsAffected() == 0 {
		return httpx.NewStatusError(400, "Ride is not waiting for OTP verification")
	}
	s.logStatus(ctx, rideID, StatusArrived, StatusStarted, userID)

	s.notify.RideEvent(ctx, rideID, "status_update", customerID,
		map[string]any{"status": StatusStarted, "verifiedAt": time.Now().UTC().Format(time.RFC3339)},
		"Ride started", "Your ride is now in progress.")
	s.emit(ctx, rideID, "status_update", map[string]any{"status": StatusStarted})
	return nil
}

func (s *Service) ResendOTP(ctx context.Context, userID, rideID string) error {
	profileID, err := s.ProfileID(ctx, userID)
	if err != nil {
		return err
	}
	if profileID == "" {
		return httpx.NewStatusError(404, "Driver profile not found")
	}

	var verified bool
	var driverID *string
	var status, customerID string
	err = s.pool.QueryRow(ctx, `SELECT otp_verified, driver_id::text, status, customer_id FROM rides WHERE id = $1`, rideID).
		Scan(&verified, &driverID, &status, &customerID)
	if db.IsNoRows(err) {
		return httpx.NewStatusError(404, "Ride not found")
	}
	if err != nil {
		return err
	}
	switch {
	case driverID == nil || *driverID != profileID:
		return httpx.NewStatusError(403, "Unauthorized")
	case status != StatusArrived:
		return httpx.NewStatusError(400, "OTP can only be resent when driver has arrived")
	case verified:
		return httpx.NewStatusError(400, "OTP already used")
	}

	otp, err := s.issueOTP(ctx, rideID)
	if err != nil {
		return err
	}
	s.notify.PushUser(ctx, customerID, notify.Message{
		Title: "Your driver has arrived!",
		Body:  fmt.Sprintf("Your OTP is %s. Share it with your driver.", otp),
		Data:  map[string]string{"type": "otp", "otp": otp, "rideId": rideID},
	})
	s.notify.Publish(ctx, "ride:"+rideID, "otp_issued", map[string]any{"rideId": rideID})
	return nil
}
