package availability

import (
	"context"
	"log/slog"
	"math"
	"net/http"
	"regexp"
	"strconv"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/omni/ride/internal/notify"
	"github.com/omni/ride/internal/platform/cache"
	"github.com/omni/ride/internal/platform/db"
	"github.com/omni/ride/internal/platform/geo"
	"github.com/omni/ride/internal/platform/httpx"
	"github.com/omni/ride/internal/platform/maps"
	"github.com/omni/ride/internal/platform/realtime"
	"github.com/omni/ride/internal/presence"
)

type Service struct {
	pool     *db.Pool
	cache    *cache.Cache
	maps     *maps.Client
	presence *presence.Store
	notify   *notify.Service
}

func New(pool *db.Pool, c *cache.Cache, m *maps.Client, p *presence.Store, n *notify.Service) *Service {
	return &Service{pool: pool, cache: c, maps: m, presence: p, notify: n}
}

type toggleBody struct {
	IsOnline        *bool      `json:"isOnline"`
	Location        *geo.Point `json:"location"`
	HeadingLocation string     `json:"headingLocation"`
}

func (b *toggleBody) Validate() []httpx.FieldError {
	var errs httpx.Errs
	errs.Require(b.IsOnline != nil, "isOnline", "Invalid input: expected boolean, received undefined")
	errs.Require(b.Location != nil, "location", "Invalid input: expected object, received undefined")
	return errs
}

func (s *Service) Toggle(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()
	user := httpx.MustUser(r)

	var body toggleBody
	if !httpx.Decode(w, r, &body) {
		return
	}
	online, loc := *body.IsOnline, *body.Location

	if online && !user.IsVerified {
		httpx.Error(w, http.StatusForbidden, "Your account is pending verification. You cannot go online until approved.")
		return
	}

	var driverID string
	var vehicle *string
	err := s.pool.QueryRow(ctx, `SELECT id::text, vehicle_type FROM driver_profiles WHERE user_id = $1`, user.ID).Scan(&driverID, &vehicle)
	if db.IsNoRows(err) {
		httpx.Error(w, http.StatusNotFound, "Driver profile not found")
		return
	}
	if err != nil {
		httpx.WriteErr(w, err)
		return
	}

	heading := strings.TrimSpace(body.HeadingLocation)
	var headingCoords *geo.Point
	if heading != "" {
		headingCoords = s.maps.Geocode(ctx, heading)
	}

	err = db.InTx(ctx, s.pool, func(tx pgx.Tx) error {
		if online {
			var hLat, hLng *string
			if headingCoords != nil {
				a, b := fstr(headingCoords.Lat), fstr(headingCoords.Lng)
				hLat, hLng = &a, &b
			}
			var name *string
			if heading != "" {
				name = &heading
			}
			if _, err := tx.Exec(ctx, `
				INSERT INTO driver_availability (driver_id, is_online, latitude, longitude, speed_kmh,
					heading_latitude, heading_longitude, heading_location_name, updated_at)
				VALUES ($1, true, $2::numeric, $3::numeric, 0, $4::numeric, $5::numeric, $6, now())
				ON CONFLICT (driver_id) DO UPDATE SET
					is_online = true, latitude = EXCLUDED.latitude, longitude = EXCLUDED.longitude, speed_kmh = 0,
					heading_latitude = CASE WHEN $7 THEN EXCLUDED.heading_latitude ELSE driver_availability.heading_latitude END,
					heading_longitude = CASE WHEN $7 THEN EXCLUDED.heading_longitude ELSE driver_availability.heading_longitude END,
					heading_location_name = CASE WHEN $7 THEN EXCLUDED.heading_location_name ELSE driver_availability.heading_location_name END,
					updated_at = now()`,
				driverID, fstr(loc.Lat), fstr(loc.Lng), hLat, hLng, name, heading != ""); err != nil {
				return err
			}
		} else if _, err := tx.Exec(ctx, `
			UPDATE driver_availability SET is_online = false, heading_latitude = NULL, heading_longitude = NULL,
				heading_location_name = NULL, updated_at = now() WHERE driver_id = $1`, driverID); err != nil {
			return err
		}
		_, err := tx.Exec(ctx, `UPDATE driver_profiles SET is_online = $2 WHERE id = $1`, driverID, online)
		return err
	})
	if err != nil {
		httpx.WriteErr(w, err)
		return
	}

	status := "offline"
	if online {
		status = "online"
		p := presence.Presence{VehicleType: vehicle, AvailableForHuman: true, AvailableForParcel: true}
		if headingCoords != nil {
			p.HeadingLat, p.HeadingLng = &headingCoords.Lat, &headingCoords.Lng
		}
		s.presence.SetOnline(ctx, driverID, loc.Lat, loc.Lng, p)
	} else {
		s.presence.SetOffline(ctx, driverID)
	}
	httpx.JSON(w, http.StatusOK, map[string]any{"status": status, "headingCoords": headingCoords})
}

func (s *Service) Status(w http.ResponseWriter, r *http.Request) {
	var online *bool
	var lat, lng, hLat, hLng *float64
	var hName *string
	err := s.pool.QueryRow(r.Context(), `
		SELECT da.is_online, da.latitude::float8, da.longitude::float8,
			da.heading_latitude::float8, da.heading_longitude::float8, da.heading_location_name
		FROM driver_profiles dp LEFT JOIN driver_availability da ON da.driver_id = dp.id
		WHERE dp.user_id = $1`, httpx.MustUser(r).ID).Scan(&online, &lat, &lng, &hLat, &hLng, &hName)
	if db.IsNoRows(err) {
		httpx.Error(w, http.StatusNotFound, "Driver profile not found")
		return
	}
	if err != nil {
		httpx.WriteErr(w, err)
		return
	}

	res := map[string]any{"isOnline": online != nil && *online, "location": nil, "heading": nil}
	if lat != nil && lng != nil {
		res["location"] = geo.Point{Lat: *lat, Lng: *lng}
	}
	if hName != nil && *hName != "" && hLat != nil && hLng != nil {
		res["heading"] = map[string]any{"lat": *hLat, "lng": *hLng, "name": *hName}
	}
	httpx.JSON(w, http.StatusOK, res)
}

var datePattern = regexp.MustCompile(`^\d{4}-\d{2}-\d{2}$`)

type earningRide struct {
	ID            string     `json:"id"`
	EstimatedFare *string    `json:"estimatedFare"`
	Status        string     `json:"status"`
	CompletedAt   *time.Time `json:"completedAt"`
}

func (s *Service) Earnings(w http.ResponseWriter, r *http.Request) {
	date := r.URL.Query().Get("date")
	if date == "" {
		date = time.Now().UTC().Format("2006-01-02")
	}
	day, err := time.Parse("2006-01-02", date)
	if err != nil || !datePattern.MatchString(date) {
		httpx.Error(w, http.StatusBadRequest, "date must be YYYY-MM-DD")
		return
	}

	rows, err := s.pool.Query(r.Context(), `
		SELECT r.id::text, coalesce(r.final_fare, r.estimated_fare)::text, r.status, r.completed_at
		FROM rides r JOIN driver_profiles dp ON dp.id = r.driver_id
		WHERE dp.user_id = $1 AND r.status = 'ride_completed' AND r.completed_at >= $2 AND r.completed_at < $3`,
		httpx.MustUser(r).ID, day, day.Add(24*time.Hour))
	if err != nil {
		httpx.WriteErr(w, err)
		return
	}
	defer rows.Close()

	list := []earningRide{}
	total := 0.0
	for rows.Next() {
		var e earningRide
		if err := rows.Scan(&e.ID, &e.EstimatedFare, &e.Status, &e.CompletedAt); err != nil {
			httpx.WriteErr(w, err)
			return
		}
		if e.EstimatedFare != nil {
			v, _ := strconv.ParseFloat(*e.EstimatedFare, 64)
			total += v
		}
		list = append(list, e)
	}
	httpx.JSON(w, http.StatusOK, map[string]any{
		"date": date, "totalRides": len(list), "totalEarnings": math.Round(total*100) / 100, "rides": list,
	})
}

func (s *Service) Suggestions(w http.ResponseWriter, r *http.Request) {
	q := r.URL.Query()
	query := q.Get("query")
	if len(query) < 3 {
		httpx.Error(w, http.StatusBadRequest, "Query must be at least 3 characters")
		return
	}
	var near *geo.Point
	lat, err1 := strconv.ParseFloat(q.Get("lat"), 64)
	lng, err2 := strconv.ParseFloat(q.Get("lng"), 64)
	if err1 == nil && err2 == nil {
		near = &geo.Point{Lat: lat, Lng: lng}
	}
	httpx.JSON(w, http.StatusOK, map[string]any{"suggestions": s.maps.Autocomplete(r.Context(), query, near)})
}

type locationBody struct {
	Lat      *float64 `json:"lat"`
	Lng      *float64 `json:"lng"`
	SpeedKmh *float64 `json:"speedKmh"`
}

func (b *locationBody) Validate() []httpx.FieldError {
	var errs httpx.Errs
	errs.Require(b.Lat != nil && *b.Lat >= -90 && *b.Lat <= 90, "lat", "lat must be between -90 and 90")
	errs.Require(b.Lng != nil && *b.Lng >= -180 && *b.Lng <= 180, "lng", "lng must be between -180 and 180")
	return errs
}

const (
	activeRideTTL      = 5 * time.Second
	availabilityEvery  = 10 * time.Second
	historyEvery       = 3 * time.Second
	driverLocationName = "driver_location"
)

type activeRide struct {
	RideID string `json:"rideId"`
}

// Location records a driver's position. It keeps matching, tracking and the trip trail current.
func (s *Service) Location(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()
	var body locationBody
	if !httpx.Decode(w, r, &body) {
		return
	}
	lat, lng := *body.Lat, *body.Lng
	speed := 0.0
	if body.SpeedKmh != nil {
		speed = math.Max(0, math.Min(*body.SpeedKmh, 999))
	}

	var driverID string
	err := s.pool.QueryRow(ctx, `SELECT id::text FROM driver_profiles WHERE user_id = $1`, httpx.MustUser(r).ID).Scan(&driverID)
	if db.IsNoRows(err) {
		httpx.Error(w, http.StatusNotFound, "Driver profile not found")
		return
	}
	if err != nil {
		httpx.WriteErr(w, err)
		return
	}

	s.presence.Touch(ctx, driverID, lat, lng)

	if s.cache.SetNX(ctx, "loc:db:"+driverID, availabilityEvery) {
		if _, err := s.pool.Exec(ctx, `
			UPDATE driver_availability SET latitude = $2::numeric, longitude = $3::numeric, speed_kmh = $4::numeric, updated_at = now()
			WHERE driver_id = $1`, driverID, fstr(lat), fstr(lng), fstr(speed)); err != nil {
			slog.Warn("update driver availability", "driverId", driverID, "err", err)
		}
	}

	rideID, err := s.activeRideID(ctx, driverID)
	if err != nil {
		slog.Warn("lookup driver active ride", "driverId", driverID, "err", err)
	}
	if rideID != "" && s.cache.SetNX(ctx, "loc:trail:"+driverID, historyEvery) {
		now := time.Now().UTC()
		if _, err := s.pool.Exec(ctx, `
			INSERT INTO driver_location_history (driver_id, ride_id, lat, lng, recorded_at)
			VALUES ($1, $2, $3::numeric, $4::numeric, $5)`, driverID, rideID, fstr(lat), fstr(lng), now); err != nil {
			slog.Warn("record trip trail", "rideId", rideID, "err", err)
		}
		s.notify.Publish(ctx, realtime.RideChannel(rideID), driverLocationName,
			map[string]any{"lat": lat, "lng": lng, "speedKmh": speed, "recordedAt": now.Format(time.RFC3339)})
	}
	httpx.JSON(w, http.StatusOK, map[string]string{"status": "ok"})
}

func (s *Service) activeRideID(ctx context.Context, driverID string) (string, error) {
	key := "driver:ride:" + driverID
	var cached activeRide
	if hit, err := s.cache.GetJSON(ctx, key, &cached); err == nil && hit {
		return cached.RideID, nil
	}
	var id string
	err := s.pool.QueryRow(ctx,
		`SELECT id::text FROM rides WHERE driver_id = $1 AND status IN ('driver_en_route', 'driver_arrived', 'ride_started') AND deleted_at IS NULL LIMIT 1`,
		driverID).Scan(&id)
	if err != nil && !db.IsNoRows(err) {
		return "", err
	}
	_ = s.cache.SetJSON(ctx, key, activeRide{RideID: id}, activeRideTTL)
	return id, nil
}

// CleanupGhosts removes availability rows that stopped updating and marks those drivers offline.
func (s *Service) CleanupGhosts(ctx context.Context) (int, error) {
	rows, err := s.pool.Query(ctx,
		`DELETE FROM driver_availability WHERE updated_at < now() - interval '5 minutes' RETURNING driver_id::text`)
	if err != nil {
		return 0, err
	}
	var ids []string
	for rows.Next() {
		var id string
		if err := rows.Scan(&id); err != nil {
			rows.Close()
			return 0, err
		}
		ids = append(ids, id)
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return 0, err
	}
	if len(ids) == 0 {
		return 0, nil
	}
	if _, err := s.pool.Exec(ctx, `UPDATE driver_profiles SET is_online = false WHERE id = ANY($1::uuid[])`, ids); err != nil {
		return 0, err
	}
	for _, id := range ids {
		s.presence.SetOffline(ctx, id)
	}
	return len(ids), nil
}

// CleanupLocationHistory keeps 30 days of GPS trail for audits and fare disputes.
func (s *Service) CleanupLocationHistory(ctx context.Context) (int64, error) {
	tag, err := s.pool.Exec(ctx, `DELETE FROM driver_location_history WHERE recorded_at < now() - interval '30 days'`)
	if err != nil {
		return 0, err
	}
	return tag.RowsAffected(), nil
}

func fstr(v float64) string { return strconv.FormatFloat(v, 'f', -1, 64) }
