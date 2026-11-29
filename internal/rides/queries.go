package rides

import (
	"context"
	"math"
	"slices"
	"sort"
	"sync"
	"time"

	"github.com/omni/ride/internal/matching"
	"github.com/omni/ride/internal/platform/db"
	"github.com/omni/ride/internal/platform/geo"
	"github.com/omni/ride/internal/platform/httpx"
	"github.com/omni/ride/internal/platform/maps"
)

type LocationObj struct {
	Lat     float64 `json:"lat"`
	Lng     float64 `json:"lng"`
	Address string  `json:"address"`
}

type activeBase struct {
	*Ride
	PickupLat     float64 `json:"pickupLat"`
	PickupLng     float64 `json:"pickupLng"`
	DropLat       float64 `json:"dropLat"`
	DropLng       float64 `json:"dropLng"`
	EstimatedFare float64 `json:"estimatedFare"`
}

func newActiveBase(r *Ride) activeBase {
	return activeBase{
		Ride:          r,
		PickupLat:     parseFloat(r.PickupLat),
		PickupLng:     parseFloat(r.PickupLng),
		DropLat:       parseFloat(r.DropLat),
		DropLng:       parseFloat(r.DropLng),
		EstimatedFare: r.FareValue(),
	}
}

type DriverActiveRide struct {
	activeBase
	PassengerName  string      `json:"passengerName"`
	PassengerPhone *string     `json:"passengerPhone"`
	PickupLocation LocationObj `json:"pickupLocation"`
	DropLocation   LocationObj `json:"dropLocation"`
}

type DriverInfo struct {
	ID                 string   `json:"id"`
	Name               string   `json:"name"`
	FullName           string   `json:"fullName"`
	Phone              *string  `json:"phone"`
	PhotoURL           *string  `json:"photoUrl"`
	VehicleType        *string  `json:"vehicleType"`
	VehiclePlateNumber *string  `json:"vehiclePlateNumber"`
	VehiclePlate       *string  `json:"vehiclePlate"`
	VehicleModel       *string  `json:"vehicleModel"`
	Rating             float64  `json:"rating"`
	Lat                *float64 `json:"lat"`
	Lng                *float64 `json:"lng"`
}

type CustomerActiveRide struct {
	activeBase
	Driver *DriverInfo `json:"driver"`
}

type ActiveResult struct {
	HasActiveRide bool   `json:"hasActiveRide"`
	Role          string `json:"role,omitempty"`
	Ride          any    `json:"ride"`
}

var driverActiveStatuses = []string{statusDriverAssigned, StatusEnRoute, StatusArrived, StatusStarted}

func (s *Service) Active(ctx context.Context, user httpx.User) (*ActiveResult, error) {
	if user.Role == "driver" {
		res, err := s.activeForDriver(ctx, user.ID)
		if err != nil || res != nil {
			return res, err
		}
	}
	return s.activeForCustomer(ctx, user.ID)
}

func (s *Service) activeForDriver(ctx context.Context, userID string) (*ActiveResult, error) {
	var name, phone *string
	var ride Ride
	dest := append(rideDest(&ride), &name, &phone)
	err := s.pool.QueryRow(ctx, `
		SELECT `+rideCols+`, u.full_name, u.phone
		FROM driver_profiles dp
		JOIN rides r ON r.driver_id = dp.id AND r.status = ANY($2) AND r.deleted_at IS NULL
		LEFT JOIN users u ON u.id = r.customer_id
		WHERE dp.user_id = $1
		ORDER BY r.created_at DESC LIMIT 1`, userID, driverActiveStatuses).Scan(dest...)
	if db.IsNoRows(err) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}

	passenger := "Rider"
	if name != nil {
		passenger = *name
	}
	base := newActiveBase(&ride)
	return &ActiveResult{HasActiveRide: true, Role: "driver", Ride: DriverActiveRide{
		activeBase:     base,
		PassengerName:  passenger,
		PassengerPhone: phone,
		PickupLocation: LocationObj{Lat: base.PickupLat, Lng: base.PickupLng, Address: ride.PickupAddress},
		DropLocation:   LocationObj{Lat: base.DropLat, Lng: base.DropLng, Address: ride.DropAddress},
	}}, nil
}

func (s *Service) activeForCustomer(ctx context.Context, userID string) (*ActiveResult, error) {
	statuses := append([]string{StatusSearching}, driverActiveStatuses...)

	var ride Ride
	var driverName, driverPhone, driverPhoto, vehicleType, plate *string
	var driverLat, driverLng *float64
	var rating *float64
	dest := append(rideDest(&ride), &driverName, &driverPhone, &driverPhoto, &vehicleType, &plate, &driverLat, &driverLng, &rating)

	err := s.pool.QueryRow(ctx, `
		SELECT `+rideCols+`, du.full_name, du.phone, du.photo_url, dp.vehicle_type, dp.vehicle_plate_number,
			da.latitude::float8, da.longitude::float8,
			(SELECT round(avg(rating)::numeric, 1)::float8 FROM ratings WHERE ratee_id = r.driver_id::text)
		FROM rides r
		LEFT JOIN driver_profiles dp ON dp.id = r.driver_id
		LEFT JOIN users du ON du.id = dp.user_id
		LEFT JOIN driver_availability da ON da.driver_id = r.driver_id
		WHERE r.customer_id = $1 AND r.status = ANY($2) AND r.deleted_at IS NULL
		ORDER BY r.created_at DESC LIMIT 1`, userID, statuses).Scan(dest...)
	if db.IsNoRows(err) {
		return &ActiveResult{HasActiveRide: false, Ride: nil}, nil
	}
	if err != nil {
		return nil, err
	}

	out := CustomerActiveRide{activeBase: newActiveBase(&ride)}
	if ride.DriverID != nil {
		name := "Driver"
		if driverName != nil {
			name = *driverName
		}
		avg := 0.0
		if rating != nil {
			avg = *rating
		}
		out.Driver = &DriverInfo{
			ID: *ride.DriverID, Name: name, FullName: name, Phone: driverPhone, PhotoURL: driverPhoto,
			VehicleType: vehicleType, VehiclePlateNumber: plate, VehiclePlate: plate, VehicleModel: vehicleType,
			Rating: avg, Lat: driverLat, Lng: driverLng,
		}
	}
	return &ActiveResult{HasActiveRide: true, Role: "customer", Ride: out}, nil
}

type CustomerRef struct {
	FullName string  `json:"fullName"`
	Phone    *string `json:"phone,omitempty"`
}

type RideWithCustomer struct {
	*Ride
	Customer CustomerRef `json:"customer"`
}

func (s *Service) History(ctx context.Context, user httpx.User) ([]RideWithCustomer, error) {
	where := `r.customer_id = $1`
	if user.Role == "driver" {
		where = `r.driver_id = (SELECT id FROM driver_profiles WHERE user_id = $1)`
	}
	rows, err := s.pool.Query(ctx, `
		SELECT `+rideCols+`, u.full_name
		FROM rides r LEFT JOIN users u ON u.id = r.customer_id
		WHERE `+where+` AND r.deleted_at IS NULL
		ORDER BY r.created_at DESC LIMIT 20`, user.ID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	out := []RideWithCustomer{}
	for rows.Next() {
		var r Ride
		var name *string
		if err := rows.Scan(append(rideDest(&r), &name)...); err != nil {
			return nil, err
		}
		out = append(out, RideWithCustomer{Ride: &r, Customer: CustomerRef{FullName: derefOr(name, "Rider")}})
	}
	return out, rows.Err()
}

// GetForParty returns a ride with its customer's contact details, if the user is a party to it.
func (s *Service) GetForParty(ctx context.Context, userID, rideID string) (*RideWithCustomer, error) {
	var r Ride
	var name, phone *string
	err := s.pool.QueryRow(ctx, `
		SELECT `+rideCols+`, u.full_name, u.phone
		FROM rides r LEFT JOIN users u ON u.id = r.customer_id WHERE r.id = $1`, rideID).
		Scan(append(rideDest(&r), &name, &phone)...)
	if db.IsNoRows(err) {
		return nil, httpx.NewStatusError(404, "Ride not found")
	}
	if err != nil {
		return nil, err
	}
	if ok, err := s.IsParty(ctx, &r, userID); err != nil {
		return nil, err
	} else if !ok {
		return nil, httpx.NewStatusError(403, "Unauthorized")
	}
	return &RideWithCustomer{Ride: &r, Customer: CustomerRef{FullName: derefOr(name, "Rider"), Phone: phone}}, nil
}

type DriverLocation struct {
	Lat        float64    `json:"lat"`
	Lng        float64    `json:"lng"`
	RecordedAt *time.Time `json:"recordedAt"`
}

// DriverPosition returns the driver's latest known location for a ride.
func (s *Service) DriverPosition(ctx context.Context, rideID, driverID string) (*DriverLocation, error) {
	var loc DriverLocation
	err := s.pool.QueryRow(ctx, `
		SELECT lat::float8, lng::float8, recorded_at FROM driver_location_history
		WHERE driver_id = $1 AND ride_id = $2 ORDER BY recorded_at DESC LIMIT 1`, driverID, rideID).
		Scan(&loc.Lat, &loc.Lng, &loc.RecordedAt)
	if err == nil {
		return &loc, nil
	}
	if !db.IsNoRows(err) {
		return nil, err
	}

	err = s.pool.QueryRow(ctx, `
		SELECT latitude::float8, longitude::float8, updated_at FROM driver_availability
		WHERE driver_id = $1 AND latitude IS NOT NULL AND longitude IS NOT NULL`, driverID).
		Scan(&loc.Lat, &loc.Lng, &loc.RecordedAt)
	if db.IsNoRows(err) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	return &loc, nil
}

type TrackResult struct {
	DriverLocation *DriverLocation `json:"driverLocation"`
	RideStatus     string          `json:"rideStatus"`
	AblyChan       string          `json:"ablyChan"`
	Channel        string          `json:"channel"`
}

func (s *Service) Track(ctx context.Context, userID, rideID string) (*TrackResult, error) {
	r, err := s.partyRide(ctx, userID, rideID)
	if err != nil {
		return nil, err
	}
	if !slices.Contains([]string{StatusEnRoute, StatusArrived, StatusStarted}, r.Status) {
		return nil, httpx.NewStatusError(400, "Ride is not active")
	}
	var loc *DriverLocation
	if r.DriverID != nil {
		if loc, err = s.DriverPosition(ctx, rideID, *r.DriverID); err != nil {
			return nil, err
		}
	}
	return &TrackResult{DriverLocation: loc, RideStatus: r.Status, AblyChan: "ride:" + rideID, Channel: "ride:" + rideID}, nil
}

func (s *Service) partyRide(ctx context.Context, userID, rideID string) (*Ride, error) {
	r, err := s.Get(ctx, rideID)
	if err != nil {
		return nil, err
	}
	if r == nil {
		return nil, httpx.NewStatusError(404, "Ride not found")
	}
	ok, err := s.IsParty(ctx, r, userID)
	if err != nil {
		return nil, err
	}
	if !ok {
		return nil, httpx.NewStatusError(403, "Unauthorized")
	}
	return r, nil
}

type EtaResult struct {
	Phase          string  `json:"phase"`
	EtaMins        int     `json:"etaMins"`
	DistanceKm     float64 `json:"distanceKm"`
	TrafficEtaMins *int    `json:"trafficEtaMins,omitempty"`
}

func (s *Service) Eta(ctx context.Context, userID, rideID string) (*EtaResult, error) {
	r, err := s.partyRide(ctx, userID, rideID)
	if err != nil {
		return nil, err
	}
	unavailable := httpx.NewStatusError(400, "Ride is not active or driver location unavailable")
	if !slices.Contains([]string{StatusEnRoute, StatusArrived, StatusStarted}, r.Status) || r.DriverID == nil {
		return nil, unavailable
	}
	loc, err := s.DriverPosition(ctx, rideID, *r.DriverID)
	if err != nil {
		return nil, err
	}
	if loc == nil {
		return nil, unavailable
	}

	prePickup := r.Status != StatusStarted
	dest := pointOf(r.DropLat, r.DropLng)
	phase := "in_ride"
	if prePickup {
		dest = pointOf(r.PickupLat, r.PickupLng)
		phase = "pre_pickup"
	}
	eta := s.maps.Eta(ctx, geo.Point{Lat: loc.Lat, Lng: loc.Lng}, dest)

	res := &EtaResult{Phase: phase, EtaMins: int(math.Round(eta.DurationMins)), DistanceKm: math.Round(eta.DistanceKm*100) / 100}
	if eta.TrafficDurationMins > 0 {
		t := int(math.Round(eta.TrafficDurationMins))
		res.TrafficEtaMins = &t
	}
	return res, nil
}

func (s *Service) Rate(ctx context.Context, userID, role, rideID string, rating int, comment string) error {
	r, err := s.Get(ctx, rideID)
	if err != nil {
		return err
	}
	if r == nil {
		return httpx.NewStatusError(404, "Ride not found")
	}
	if r.Status != StatusCompleted {
		return httpx.NewStatusError(400, "Can only rate a completed ride")
	}
	if ok, err := s.IsParty(ctx, r, userID); err != nil {
		return err
	} else if !ok {
		return httpx.NewStatusError(403, "Unauthorized")
	}

	ratee := r.CustomerID
	if role == "customer" {
		if r.DriverID == nil {
			return httpx.NewStatusError(400, "Cannot rate this ride")
		}
		ratee = *r.DriverID
	}

	var commentArg *string
	if comment != "" {
		commentArg = &comment
	}
	tag, err := s.pool.Exec(ctx, `
		INSERT INTO ratings (ride_id, rater_id, ratee_id, rating, comment)
		SELECT $1::uuid, $2::varchar, $3::varchar, $4::int, $5::text
		WHERE NOT EXISTS (SELECT 1 FROM ratings WHERE ride_id = $1::uuid AND rater_id = $2::varchar)`,
		rideID, userID, ratee, rating, commentArg)
	if err != nil {
		return err
	}
	if tag.RowsAffected() == 0 {
		return httpx.NewStatusError(400, "You have already rated this ride")
	}
	return nil
}

type DriverCard struct {
	ID                 string  `json:"id"`
	FullName           string  `json:"fullName"`
	PhotoURL           *string `json:"photoUrl"`
	VehiclePlateNumber *string `json:"vehiclePlateNumber"`
	VehicleType        *string `json:"vehicleType"`
	Rating             float64 `json:"rating"`
	RatingCount        int     `json:"ratingCount"`
}

func (s *Service) DriverCard(ctx context.Context, driverID string) (*DriverCard, error) {
	var c DriverCard
	var name *string
	var avg *float64
	err := s.pool.QueryRow(ctx, `
		SELECT dp.id::text, u.full_name, u.photo_url, dp.vehicle_plate_number, dp.vehicle_type,
			(SELECT round(avg(rating)::numeric, 1)::float8 FROM ratings WHERE ratee_id = dp.id::text),
			(SELECT count(*)::int FROM ratings WHERE ratee_id = dp.id::text)
		FROM driver_profiles dp LEFT JOIN users u ON u.id = dp.user_id
		WHERE dp.id = $1`, driverID).Scan(&c.ID, &name, &c.PhotoURL, &c.VehiclePlateNumber, &c.VehicleType, &avg, &c.RatingCount)
	if db.IsNoRows(err) {
		return nil, httpx.NewStatusError(404, "Driver not found")
	}
	if err != nil {
		return nil, err
	}
	c.FullName = derefOr(name, "Pending")
	if c.FullName == "" {
		c.FullName = "Pending"
	}
	if avg != nil {
		c.Rating = *avg
	}
	return &c, nil
}

// RetryMatching re-runs the driver search for a customer's own searching ride.
func (s *Service) RetryMatching(ctx context.Context, userID, rideID string) (int, error) {
	r, err := scanRide(s.pool.QueryRow(ctx,
		`SELECT `+rideCols+` FROM rides r WHERE r.id = $1 AND r.customer_id = $2 AND r.status = 'searching'`, rideID, userID))
	if db.IsNoRows(err) {
		return 0, httpx.NewStatusError(404, "Active searching ride not found")
	}
	if err != nil {
		return 0, err
	}
	req := requestFor(r)
	drivers, err := s.matching.FindDrivers(ctx, req)
	if err != nil {
		return 0, err
	}
	return s.matching.SendOffers(ctx, r.ID, drivers, req)
}

func requestFor(r *Ride) matching.Request {
	pLat, pLng := r.PickupPoint()
	dLat, dLng := r.DropPoint()
	return matching.Request{
		CustomerID: r.CustomerID,
		Pickup:     matching.Place{Lat: pLat, Lng: pLng, Address: r.PickupAddress},
		Drop:       matching.Place{Lat: dLat, Lng: dLng, Address: r.DropAddress},
		RideType:   r.RideType,
	}
}

type DriverRequest struct {
	*Ride
	Detour   *maps.Detour `json:"detour"`
	Customer CustomerRef  `json:"customer"`
}

type RequestsResult struct {
	Rides   []DriverRequest `json:"rides"`
	Message string          `json:"message,omitempty"`
}

const (
	requestRadiusKm = 10.0
	requestMaxAge   = 5 * time.Minute
	requestLimit    = 5
)

// RequestsForDriver lists nearby searching rides a driver may serve, for the polling path.
func (s *Service) RequestsForDriver(ctx context.Context, userID string) (*RequestsResult, error) {
	var driverID string
	var vehicle *string
	var online *bool
	var lat, lng, hLat, hLng *float64
	err := s.pool.QueryRow(ctx, `
		SELECT dp.id::text, dp.vehicle_type, da.is_online, da.latitude::float8, da.longitude::float8,
			da.heading_latitude::float8, da.heading_longitude::float8
		FROM driver_profiles dp LEFT JOIN driver_availability da ON da.driver_id = dp.id
		WHERE dp.user_id = $1`, userID).Scan(&driverID, &vehicle, &online, &lat, &lng, &hLat, &hLng)
	if db.IsNoRows(err) {
		return nil, httpx.NewStatusError(403, "Driver profile not found")
	}
	if err != nil {
		return nil, err
	}
	if online == nil || !*online {
		return nil, httpx.NewStatusError(400, "Driver is offline")
	}
	if lat == nil || lng == nil {
		return &RequestsResult{Rides: []DriverRequest{}}, nil
	}

	here := geo.Point{Lat: *lat, Lng: *lng}
	box := geo.BoundingBox(here, requestRadiusKm)
	rows, err := s.pool.Query(ctx, `
		SELECT `+rideCols+`, u.full_name, u.phone
		FROM rides r LEFT JOIN users u ON u.id = r.customer_id
		WHERE r.status = 'searching' AND r.ride_type = ANY($1) AND r.created_at > now() - make_interval(secs => $6)
		  AND r.pickup_lat::float8 BETWEEN $2 AND $3 AND r.pickup_lng::float8 BETWEEN $4 AND $5`,
		matching.EligibleRideTypes(vehicle), box.MinLat, box.MaxLat, box.MinLng, box.MaxLng, requestMaxAge.Seconds())
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	type found struct {
		ride     *Ride
		name     *string
		phone    *string
		distance float64
	}
	var candidates []found
	for rows.Next() {
		var r Ride
		var name, phone *string
		if err := rows.Scan(append(rideDest(&r), &name, &phone)...); err != nil {
			return nil, err
		}
		d := geo.DistanceKm(here, pointOf(r.PickupLat, r.PickupLng))
		if d <= requestRadiusKm {
			candidates = append(candidates, found{&r, name, phone, d})
		}
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	sort.Slice(candidates, func(i, j int) bool { return candidates[i].distance < candidates[j].distance })
	if len(candidates) > requestLimit {
		candidates = candidates[:requestLimit]
	}

	hasHeading := hLat != nil && hLng != nil
	results := make([]*DriverRequest, len(candidates))
	var wg sync.WaitGroup
	for i, c := range candidates {
		wg.Go(func() {
			var detour *maps.Detour
			if hasHeading {
				ok, d := s.matching.HeadingMatch(ctx, here, pointOf(c.ride.PickupLat, c.ride.PickupLng),
					pointOf(c.ride.DropLat, c.ride.DropLng), geo.Point{Lat: *hLat, Lng: *hLng})
				if !ok {
					return
				}
				detour = d
			}
			results[i] = &DriverRequest{
				Ride: c.ride, Detour: detour,
				Customer: CustomerRef{FullName: derefOr(c.name, "Rider"), Phone: c.phone},
			}
		})
	}
	wg.Wait()

	out := &RequestsResult{Rides: []DriverRequest{}}
	for _, r := range results {
		if r != nil {
			out.Rides = append(out.Rides, *r)
		}
	}
	if len(out.Rides) == 0 && hasHeading {
		out.Message = "No ride requests available for your selected route at the moment."
	}
	return out, nil
}

// SweepStale marks searching rides nobody claimed within five minutes.
func (s *Service) SweepStale(ctx context.Context) (int64, error) {
	tag, err := s.pool.Exec(ctx,
		`UPDATE rides SET status = 'stale' WHERE status = 'searching' AND created_at < now() - interval '5 minutes'`)
	if err != nil {
		return 0, err
	}
	if _, err := s.pool.Exec(ctx,
		`UPDATE matching_queue SET is_active = false WHERE is_active AND offer_expires_at < now()`); err != nil {
		return 0, err
	}
	return tag.RowsAffected(), nil
}

func derefOr(s *string, fallback string) string {
	if s == nil {
		return fallback
	}
	return *s
}
