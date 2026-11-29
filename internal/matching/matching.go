package matching

import (
	"context"
	"encoding/json"
	"fmt"
	"log/slog"
	"slices"
	"sort"
	"sync"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/omni/ride/internal/notify"
	"github.com/omni/ride/internal/platform/db"
	"github.com/omni/ride/internal/platform/geo"
	"github.com/omni/ride/internal/platform/jobs"
	"github.com/omni/ride/internal/platform/maps"
	"github.com/omni/ride/internal/platform/realtime"
	"github.com/omni/ride/internal/presence"
)

const (
	JobDispatch = "dispatch_matching"

	searchRadiusKm   = 10.0
	candidateLimit   = 15
	maxOffers        = 10
	offerWindow      = 2 * time.Minute
	maxDispatchTries = 3
	redispatchDelay  = 30 * time.Second
)

type Place struct {
	Lat     float64 `json:"lat"`
	Lng     float64 `json:"lng"`
	Address string  `json:"address"`
}

func (p Place) Point() geo.Point { return geo.Point{Lat: p.Lat, Lng: p.Lng} }

type Request struct {
	CustomerID string `json:"customerId"`
	Pickup     Place  `json:"pickup"`
	Drop       Place  `json:"drop"`
	RideType   string `json:"rideType"`
}

type MatchedDriver struct {
	DriverID   string
	DistanceKm float64
}

type dispatchPayload struct {
	RideID  string  `json:"rideId"`
	Request Request `json:"request"`
	Attempt int     `json:"attempt"`
}

type Service struct {
	pool     *db.Pool
	presence *presence.Store
	maps     *maps.Client
	notify   *notify.Service
	queue    *jobs.Queue
}

func New(pool *db.Pool, p *presence.Store, m *maps.Client, n *notify.Service, q *jobs.Queue) *Service {
	s := &Service{pool: pool, presence: p, maps: m, notify: n, queue: q}
	q.Register(JobDispatch, s.handleDispatch)
	return s
}

// EligibleRideTypes lists the ride types a vehicle may serve.
func EligibleRideTypes(vehicleType *string) []string {
	if vehicleType != nil {
		switch *vehicleType {
		case "bike":
			return []string{"bike", "human", "parcel"}
		case "auto", "sedan", "suv":
			return []string{"auto", "human", "parcel"}
		}
	}
	return []string{"bike", "auto", "human", "parcel"}
}

// HeadingMatch reports whether a ride fits a driver who is travelling toward their own destination.
func (s *Service) HeadingMatch(ctx context.Context, current, pickup, drop, heading geo.Point) (bool, *maps.Detour) {
	driverToDest := geo.DistanceKm(current, heading)
	if driverToDest < 0.5 {
		return true, nil
	}
	if !headingAligned(current, pickup, drop, heading) {
		return false, nil
	}

	detour, err := s.maps.Detour(ctx, current, heading, pickup, drop)
	if err != nil {
		slog.Debug("detour lookup failed, using geometric match", "err", err)
		return true, nil
	}
	if detour.ExtraTimeMins > 35 || detour.ExtraDistanceKm > 10 {
		return false, detour
	}
	return true, detour
}

// headingAligned is the geometric part of the heading test: the ride must lead roughly the same way
// the driver is going, or end near the driver's destination.
func headingAligned(current, pickup, drop, heading geo.Point) bool {
	driverToDest := geo.DistanceKm(current, heading)
	dropToDest := geo.DistanceKm(drop, heading)

	angle := geo.AngleDiff(geo.BearingDeg(current, heading), geo.BearingDeg(pickup, drop))
	aligned := angle <= 75 && dropToDest <= driverToDest+6.0
	near := geo.DistanceKm(drop, heading) <= 10.0
	return aligned || near
}

type candidate struct {
	driverID string
	pos      geo.Point
	distance float64
	heading  *geo.Point
}

func (s *Service) candidates(ctx context.Context, pickup geo.Point, rideType string) ([]candidate, error) {
	if s.presence != nil {
		nearby, err := s.presence.Nearby(ctx, pickup.Lat, pickup.Lng, searchRadiusKm, candidateLimit)
		if err == nil {
			var out []candidate
			for _, d := range nearby {
				if rideType == "parcel" && !d.Presence.AvailableForParcel || rideType != "parcel" && !d.Presence.AvailableForHuman {
					continue
				}
				c := candidate{driverID: d.DriverID, pos: geo.Point{Lat: d.Lat, Lng: d.Lng}, distance: d.DistanceKm}
				if d.Presence.HeadingLat != nil && d.Presence.HeadingLng != nil {
					c.heading = &geo.Point{Lat: *d.Presence.HeadingLat, Lng: *d.Presence.HeadingLng}
				}
				out = append(out, c)
			}
			return out, nil
		}
		slog.Warn("redis candidate search failed, using postgres", "err", err)
	}
	return s.candidatesFromPostgres(ctx, pickup, rideType)
}

func (s *Service) candidatesFromPostgres(ctx context.Context, pickup geo.Point, rideType string) ([]candidate, error) {
	box := geo.BoundingBox(pickup, searchRadiusKm)
	flag := "available_for_human"
	if rideType == "parcel" {
		flag = "available_for_parcel"
	}
	rows, err := s.pool.Query(ctx, `
		SELECT driver_id::text, latitude::float8, longitude::float8, heading_latitude::float8, heading_longitude::float8
		FROM driver_availability
		WHERE is_online = true AND updated_at >= now() - interval '15 minutes' AND `+flag+` = true
		  AND latitude::float8 BETWEEN $1 AND $2 AND longitude::float8 BETWEEN $3 AND $4`,
		box.MinLat, box.MaxLat, box.MinLng, box.MaxLng)
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	var out []candidate
	for rows.Next() {
		var id string
		var lat, lng float64
		var hLat, hLng *float64
		if err := rows.Scan(&id, &lat, &lng, &hLat, &hLng); err != nil {
			return nil, err
		}
		c := candidate{driverID: id, pos: geo.Point{Lat: lat, Lng: lng}}
		c.distance = geo.DistanceKm(pickup, c.pos)
		if c.distance > searchRadiusKm {
			continue
		}
		if hLat != nil && hLng != nil {
			c.heading = &geo.Point{Lat: *hLat, Lng: *hLng}
		}
		out = append(out, c)
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	sort.Slice(out, func(i, j int) bool { return out[i].distance < out[j].distance })
	if len(out) > candidateLimit {
		out = out[:candidateLimit]
	}
	return out, nil
}

func score(distanceKm float64, aiScore *float64) float64 {
	v := 100 - distanceKm*10
	if aiScore != nil && *aiScore != 0 {
		v += *aiScore / 10
	}
	return v
}

// FindDrivers returns up to ten eligible drivers around the pickup, best first.
func (s *Service) FindDrivers(ctx context.Context, req Request) ([]MatchedDriver, error) {
	pickup, drop := req.Pickup.Point(), req.Drop.Point()

	cands, err := s.candidates(ctx, pickup, req.RideType)
	if err != nil {
		return nil, err
	}
	if len(cands) == 0 {
		return nil, nil
	}

	kept := make([]*candidate, len(cands))
	var wg sync.WaitGroup
	for i := range cands {
		wg.Go(func() {
			c := &cands[i]
			if c.heading != nil {
				if ok, _ := s.HeadingMatch(ctx, c.pos, pickup, drop, *c.heading); !ok {
					return
				}
			}
			kept[i] = c
		})
	}
	wg.Wait()

	var nearby []candidate
	for _, c := range kept {
		if c != nil {
			nearby = append(nearby, *c)
		}
	}
	if len(nearby) == 0 {
		return nil, nil
	}

	ids := make([]string, len(nearby))
	for i, c := range nearby {
		ids[i] = c.driverID
	}
	profiles, err := s.profiles(ctx, ids)
	if err != nil {
		return nil, err
	}

	type scored struct {
		MatchedDriver
		score float64
	}
	var matches []scored
	for _, c := range nearby {
		p, ok := profiles[c.driverID]
		if !ok || !slices.Contains(EligibleRideTypes(p.vehicleType), req.RideType) {
			continue
		}
		matches = append(matches, scored{MatchedDriver{c.driverID, c.distance}, score(c.distance, p.aiScore)})
	}
	sort.SliceStable(matches, func(i, j int) bool { return matches[i].score > matches[j].score })
	if len(matches) > maxOffers {
		matches = matches[:maxOffers]
	}

	out := make([]MatchedDriver, len(matches))
	for i, m := range matches {
		out[i] = m.MatchedDriver
	}
	return out, nil
}

type profile struct {
	userID      string
	vehicleType *string
	aiScore     *float64
}

func (s *Service) profiles(ctx context.Context, driverIDs []string) (map[string]profile, error) {
	rows, err := s.pool.Query(ctx,
		`SELECT id::text, user_id, vehicle_type, ai_verification_score::float8 FROM driver_profiles WHERE id = ANY($1::uuid[])`, driverIDs)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := make(map[string]profile, len(driverIDs))
	for rows.Next() {
		var id string
		var p profile
		if err := rows.Scan(&id, &p.userID, &p.vehicleType, &p.aiScore); err != nil {
			return nil, err
		}
		out[id] = p
	}
	return out, rows.Err()
}

// SendOffers records an offer per driver, then pushes and publishes it. Drivers who already hold a live offer are skipped.
func (s *Service) SendOffers(ctx context.Context, rideID string, drivers []MatchedDriver, req Request) (int, error) {
	if len(drivers) == 0 {
		return 0, nil
	}
	ids := make([]string, len(drivers))
	for i, d := range drivers {
		ids[i] = d.DriverID
	}

	expires := time.Now().Add(offerWindow)
	rows, err := s.pool.Query(ctx, `
		INSERT INTO matching_queue (ride_id, driver_id, offer_expires_at, is_active, driver_response)
		SELECT $1::uuid, d, $3, true, 'pending' FROM unnest($2::uuid[]) AS d
		WHERE NOT EXISTS (
			SELECT 1 FROM matching_queue m
			WHERE m.ride_id = $1::uuid AND m.driver_id = d AND m.is_active AND m.offer_expires_at > now()
		)
		RETURNING driver_id::text`, rideID, ids, expires)
	if err != nil {
		return 0, err
	}
	fresh, err := pgx.CollectRows(rows, pgx.RowTo[string])
	if err != nil {
		return 0, err
	}
	if len(fresh) == 0 {
		return 0, nil
	}

	profiles, err := s.profiles(ctx, fresh)
	if err != nil {
		return 0, err
	}

	var wg sync.WaitGroup
	for _, driverID := range fresh {
		p, ok := profiles[driverID]
		if !ok {
			continue
		}
		wg.Go(func() {
			payload := map[string]any{
				"rideId": rideID, "driverId": driverID, "pickup": req.Pickup, "drop": req.Drop,
				"rideType": req.RideType, "expiresAt": expires.UTC().Format(time.RFC3339),
			}
			s.notify.Publish(ctx, realtime.OfferChannel(driverID), "ride_request", payload)
			s.notify.PushUser(ctx, p.userID, notify.Message{
				Title: "New Ride Request",
				Body:  "Pickup: " + req.Pickup.Address,
				Data:  map[string]string{"rideId": rideID, "driverId": driverID, "type": "ride_request"},
				Sound: "default",
			})
		})
	}
	wg.Wait()
	slog.Info("ride offers dispatched", "rideId", rideID, "drivers", len(fresh))
	return len(fresh), nil
}

// Dispatch queues matching so it survives a restart between ride creation and the offers going out.
func (s *Service) Dispatch(ctx context.Context, rideID string, req Request) error {
	return s.queue.Enqueue(ctx, JobDispatch, dispatchPayload{RideID: rideID, Request: req}, jobs.Options{MaxAttempts: 5})
}

func (s *Service) handleDispatch(ctx context.Context, raw json.RawMessage) error {
	var p dispatchPayload
	if err := json.Unmarshal(raw, &p); err != nil {
		return fmt.Errorf("decode dispatch payload: %w", err)
	}

	var status string
	if err := s.pool.QueryRow(ctx, `SELECT status FROM rides WHERE id = $1`, p.RideID).Scan(&status); err != nil {
		if db.IsNoRows(err) {
			return nil
		}
		return err
	}
	if status != "searching" {
		return nil
	}

	drivers, err := s.FindDrivers(ctx, p.Request)
	if err != nil {
		return err
	}
	if len(drivers) > 0 {
		_, err := s.SendOffers(ctx, p.RideID, drivers, p.Request)
		return err
	}

	slog.Warn("no drivers matched", "rideId", p.RideID, "attempt", p.Attempt)
	if p.Attempt+1 < maxDispatchTries {
		p.Attempt++
		return s.queue.Enqueue(ctx, JobDispatch, p, jobs.Options{RunAt: time.Now().Add(redispatchDelay), MaxAttempts: 5})
	}
	return nil
}
