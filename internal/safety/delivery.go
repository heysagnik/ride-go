package safety

import (
	"net/http"
	"slices"
	"time"

	"github.com/omni/ride/internal/platform/db"
	"github.com/omni/ride/internal/platform/httpx"
)

// resolveDelivery answers a tracking token that belongs to a delivery. It reports false if none does.
func (s *Service) resolveDelivery(w http.ResponseWriter, r *http.Request, token string) bool {
	var state string
	var driverID *string
	var pickup, drop sharePlace
	var created time.Time
	err := s.pool.QueryRow(r.Context(), `
		SELECT state, driver_id::text, pickup_lat::float8, pickup_lng::float8, drop_lat::float8, drop_lng::float8, created_at
		FROM logistics_orders WHERE track_token = $1`, token).
		Scan(&state, &driverID, &pickup.Lat, &pickup.Lng, &drop.Lat, &drop.Lng, &created)
	if db.IsNoRows(err) || (err == nil && time.Since(created) > shareTTL) {
		return false
	}
	if err != nil {
		httpx.WriteErr(w, err)
		return true
	}

	var driver *shareDriver
	var location map[string]float64
	finished := slices.Contains([]string{"Order-delivered", "Cancelled", "RTO-Delivered", "RTO-Disposed"}, state)
	if driverID != nil && !finished {
		var d shareDriver
		var lat, lng *float64
		if err := s.pool.QueryRow(r.Context(), `
			SELECT p.full_name, p.vehicle_type, p.vehicle_plate_number, a.latitude::float8, a.longitude::float8
			FROM driver_profiles p LEFT JOIN driver_availability a ON a.driver_id = p.id WHERE p.id = $1`, *driverID).
			Scan(&d.Name, &d.VehicleType, &d.VehiclePlate, &lat, &lng); err != nil {
			httpx.WriteErr(w, err)
			return true
		}
		driver = &d
		if lat != nil && lng != nil {
			location = map[string]float64{"lat": *lat, "lng": *lng}
		}
	}
	httpx.JSON(w, http.StatusOK, map[string]any{
		"rideStatus": state, "driverLocation": location, "driver": driver, "pickup": pickup, "drop": drop,
	})
	return true
}
