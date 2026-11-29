package safety

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"fmt"
	"net/http"
	"slices"
	"time"

	"github.com/go-chi/chi/v5"
	"github.com/google/uuid"
	"github.com/omni/ride/internal/notify"
	"github.com/omni/ride/internal/platform/db"
	"github.com/omni/ride/internal/platform/httpx"
	"github.com/omni/ride/internal/platform/realtime"
)

const shareTTL = 24 * time.Hour

type Service struct {
	pool       *db.Pool
	notify     *notify.Service
	hub        *realtime.Hub
	appBaseURL string
}

func New(pool *db.Pool, n *notify.Service, hub *realtime.Hub, appBaseURL string) *Service {
	return &Service{pool: pool, notify: n, hub: hub, appBaseURL: appBaseURL}
}

func (s *Service) MountPublic(r chi.Router) { r.Get("/share-trip/{token}", s.resolveShare) }

func (s *Service) Mount(r chi.Router) {
	r.Get("/contacts", s.listContacts)
	r.Post("/contacts", s.addContact)
	r.Delete("/contacts/{contactId}", s.deleteContact)
	r.Post("/sos", s.sos)
	r.With(httpx.RoleGuard("customer")).Post("/share-trip", s.createShare)
}

type Contact struct {
	ID           string     `json:"id"`
	UserID       string     `json:"userId"`
	Name         string     `json:"name"`
	Phone        string     `json:"phone"`
	Relationship *string    `json:"relationship"`
	CreatedAt    *time.Time `json:"createdAt"`
}

func (s *Service) contacts(ctx context.Context, userID string) ([]Contact, error) {
	rows, err := s.pool.Query(ctx, `
		SELECT id::text, user_id, name, phone, relationship, created_at
		FROM emergency_contacts WHERE user_id = $1 ORDER BY created_at ASC`, userID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := []Contact{}
	for rows.Next() {
		var c Contact
		if err := rows.Scan(&c.ID, &c.UserID, &c.Name, &c.Phone, &c.Relationship, &c.CreatedAt); err != nil {
			return nil, err
		}
		out = append(out, c)
	}
	return out, rows.Err()
}

func (s *Service) listContacts(w http.ResponseWriter, r *http.Request) {
	list, err := s.contacts(r.Context(), httpx.MustUser(r).ID)
	if err != nil {
		httpx.WriteErr(w, err)
		return
	}
	httpx.JSON(w, http.StatusOK, map[string]any{"contacts": list})
}

type contactBody struct {
	Name         string `json:"name"`
	Phone        string `json:"phone"`
	Relationship string `json:"relationship"`
}

func (b *contactBody) Validate() []httpx.FieldError {
	var errs httpx.Errs
	errs.Require(len(b.Name) >= 1 && len(b.Name) <= 255, "name", "Name must be 1-255 characters")
	errs.Require(len(b.Phone) >= 7 && len(b.Phone) <= 20, "phone", "Phone must be 7-20 characters")
	errs.Require(len(b.Relationship) <= 100, "relationship", "Relationship must be at most 100 characters")
	return errs
}

func (s *Service) addContact(w http.ResponseWriter, r *http.Request) {
	var body contactBody
	if !httpx.Decode(w, r, &body) {
		return
	}
	var rel *string
	if body.Relationship != "" {
		rel = &body.Relationship
	}
	var c Contact
	err := s.pool.QueryRow(r.Context(), `
		INSERT INTO emergency_contacts (user_id, name, phone, relationship) VALUES ($1, $2, $3, $4)
		RETURNING id::text, user_id, name, phone, relationship, created_at`,
		httpx.MustUser(r).ID, body.Name, body.Phone, rel).
		Scan(&c.ID, &c.UserID, &c.Name, &c.Phone, &c.Relationship, &c.CreatedAt)
	if err != nil {
		httpx.WriteErr(w, err)
		return
	}
	httpx.JSON(w, http.StatusCreated, map[string]any{"contact": c})
}

func (s *Service) deleteContact(w http.ResponseWriter, r *http.Request) {
	id := chi.URLParam(r, "contactId")
	if _, err := uuid.Parse(id); err == nil {
		if _, err := s.pool.Exec(r.Context(),
			`DELETE FROM emergency_contacts WHERE id = $1 AND user_id = $2`, id, httpx.MustUser(r).ID); err != nil {
			httpx.WriteErr(w, err)
			return
		}
	}
	httpx.JSON(w, http.StatusOK, map[string]string{"status": "deleted"})
}

type sosBody struct {
	RideID   string `json:"rideId"`
	Location *struct {
		Lat *float64 `json:"lat"`
		Lng *float64 `json:"lng"`
	} `json:"location"`
}

func (b *sosBody) Validate() []httpx.FieldError {
	var errs httpx.Errs
	if b.RideID != "" {
		_, err := uuid.Parse(b.RideID)
		errs.Require(err == nil, "rideId", "Invalid UUID")
	}
	if b.Location != nil {
		errs.Require(b.Location.Lat != nil && b.Location.Lng != nil, "location", "lat and lng are required")
	}
	return errs
}

type sosDriver struct {
	FullName           string  `json:"fullName"`
	VehiclePlateNumber *string `json:"vehiclePlateNumber"`
}

func (s *Service) sos(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()
	userID := httpx.MustUser(r).ID
	var body sosBody
	if !httpx.Decode(w, r, &body) {
		return
	}

	contacts, err := s.contacts(ctx, userID)
	if err != nil {
		httpx.WriteErr(w, err)
		return
	}

	var rideContext map[string]any
	var rideArg *string
	if body.RideID != "" {
		rideArg = &body.RideID
		var status, pickup, drop string
		var driverID *string
		err := s.pool.QueryRow(ctx, `SELECT status, pickup_address, drop_address, driver_id::text FROM rides WHERE id = $1`, body.RideID).
			Scan(&status, &pickup, &drop, &driverID)
		if err == nil {
			var driver *sosDriver
			if driverID != nil {
				var d sosDriver
				if err := s.pool.QueryRow(ctx, `SELECT full_name, vehicle_plate_number FROM driver_profiles WHERE id = $1`, *driverID).
					Scan(&d.FullName, &d.VehiclePlateNumber); err == nil {
					driver = &d
				}
			}
			rideContext = map[string]any{"rideId": body.RideID, "status": status, "pickup": pickup, "drop": drop, "driver": driver}
		} else if !db.IsNoRows(err) {
			httpx.WriteErr(w, err)
			return
		}
	}

	var lat, lng *float64
	if body.Location != nil {
		lat, lng = body.Location.Lat, body.Location.Lng
	}
	if _, err := s.pool.Exec(ctx, `
		INSERT INTO sos_events (ride_id, triggered_by, location_lat, location_lng, contacts_notified)
		VALUES ($1, $2, $3, $4, $5)`, rideArg, userID, lat, lng, len(contacts)); err != nil {
		httpx.WriteErr(w, err)
		return
	}

	title, text := "SOS Alert", "SOS triggered — check app for details"
	if rideContext != nil {
		name, plate := "Unknown", "Unknown"
		if d, ok := rideContext["driver"].(*sosDriver); ok && d != nil {
			name = d.FullName
			if d.VehiclePlateNumber != nil {
				plate = *d.VehiclePlateNumber
			}
		}
		text = fmt.Sprintf("Ride in progress — Driver: %s, Vehicle: %s", name, plate)
	}
	data := map[string]string{"type": "sos", "userId": userID}
	if body.RideID != "" {
		data["rideId"] = body.RideID
	}
	var location any
	if lat != nil && lng != nil {
		data["lat"], data["lng"] = fmt.Sprint(*lat), fmt.Sprint(*lng)
		location = map[string]float64{"lat": *lat, "lng": *lng}
	}

	s.notify.PushUser(ctx, userID, notify.Message{Title: title, Body: text, Data: data})
	s.notify.Publish(ctx, realtime.SOSChannel(userID), "sos_triggered", map[string]any{
		"rideContext": rideContext, "location": location, "contacts": contacts,
		"triggeredAt": time.Now().UTC().Format(time.RFC3339),
	})
	httpx.JSON(w, http.StatusOK, map[string]string{"status": "sos_triggered"})
}

type shareBody struct {
	RideID string `json:"rideId"`
}

func (b *shareBody) Validate() []httpx.FieldError {
	var errs httpx.Errs
	_, err := uuid.Parse(b.RideID)
	errs.Require(err == nil, "rideId", "Invalid UUID")
	return errs
}

func (s *Service) createShare(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()
	user := httpx.MustUser(r)
	var body shareBody
	if !httpx.Decode(w, r, &body) {
		return
	}

	var status, customerID string
	err := s.pool.QueryRow(ctx, `SELECT status, customer_id FROM rides WHERE id = $1`, body.RideID).Scan(&status, &customerID)
	if db.IsNoRows(err) {
		httpx.Error(w, http.StatusNotFound, "Ride not found")
		return
	}
	if err != nil {
		httpx.WriteErr(w, err)
		return
	}
	if customerID != user.ID {
		httpx.Error(w, http.StatusForbidden, "Unauthorized")
		return
	}
	if slices.Contains([]string{"ride_completed", "cancelled"}, status) {
		httpx.Error(w, http.StatusBadRequest, "Cannot share a completed or cancelled ride")
		return
	}

	raw := make([]byte, 32)
	if _, err := rand.Read(raw); err != nil {
		httpx.WriteErr(w, err)
		return
	}
	token := hex.EncodeToString(raw)
	if _, err := s.pool.Exec(ctx,
		`INSERT INTO trip_share_tokens (token, ride_id, created_by, expires_at) VALUES ($1, $2, $3, $4)`,
		token, body.RideID, user.ID, time.Now().Add(shareTTL)); err != nil {
		httpx.WriteErr(w, err)
		return
	}
	httpx.JSON(w, http.StatusOK, map[string]string{"token": token, "shareUrl": s.appBaseURL + "/track/" + token})
}

type sharePlace struct {
	Address string  `json:"address"`
	Lat     float64 `json:"lat"`
	Lng     float64 `json:"lng"`
}

type shareDriver struct {
	Name         string  `json:"name"`
	VehicleType  *string `json:"vehicleType"`
	VehiclePlate *string `json:"vehiclePlate"`
}

type shareRealtime struct {
	Channel           string `json:"channel"`
	ConnectionToken   string `json:"connectionToken"`
	SubscriptionToken string `json:"subscriptionToken"`
}

func (s *Service) resolveShare(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()
	token := chi.URLParam(r, "token")

	var rideID string
	var expiresAt time.Time
	err := s.pool.QueryRow(ctx, `SELECT ride_id::text, expires_at FROM trip_share_tokens WHERE token = $1`, token).Scan(&rideID, &expiresAt)
	if db.IsNoRows(err) && s.resolveDelivery(w, r, token) {
		return
	}
	if db.IsNoRows(err) || (err == nil && expiresAt.Before(time.Now())) {
		httpx.Error(w, http.StatusNotFound, "Invalid or expired share link")
		return
	}
	if err != nil {
		httpx.WriteErr(w, err)
		return
	}

	var status string
	var driverID *string
	var pickup, drop sharePlace
	if err := s.pool.QueryRow(ctx, `
		SELECT status, driver_id::text, pickup_address, pickup_lat::float8, pickup_lng::float8,
			drop_address, drop_lat::float8, drop_lng::float8
		FROM rides WHERE id = $1`, rideID).
		Scan(&status, &driverID, &pickup.Address, &pickup.Lat, &pickup.Lng, &drop.Address, &drop.Lat, &drop.Lng); err != nil {
		if db.IsNoRows(err) {
			httpx.Error(w, http.StatusNotFound, "Invalid or expired share link")
			return
		}
		httpx.WriteErr(w, err)
		return
	}

	// The driver is only visible while on this ride, not wherever they go afterwards.
	onRide := slices.Contains([]string{"driver_en_route", "driver_arrived", "ride_started"}, status)

	var driver *shareDriver
	var location map[string]float64
	if driverID != nil && onRide {
		var d shareDriver
		if err := s.pool.QueryRow(ctx,
			`SELECT full_name, vehicle_type, vehicle_plate_number FROM driver_profiles WHERE id = $1`, *driverID).
			Scan(&d.Name, &d.VehicleType, &d.VehiclePlate); err != nil {
			httpx.WriteErr(w, err)
			return
		}
		driver = &d

		var lat, lng float64
		err := s.pool.QueryRow(ctx, `
			SELECT lat::float8, lng::float8 FROM driver_location_history
			WHERE driver_id = $1 AND ride_id = $2 ORDER BY recorded_at DESC LIMIT 1`, *driverID, rideID).Scan(&lat, &lng)
		if db.IsNoRows(err) {
			err = s.pool.QueryRow(ctx, `
				SELECT latitude::float8, longitude::float8 FROM driver_availability
				WHERE driver_id = $1 AND latitude IS NOT NULL AND longitude IS NOT NULL`, *driverID).Scan(&lat, &lng)
		}
		if err == nil {
			location = map[string]float64{"lat": lat, "lng": lng}
		} else if !db.IsNoRows(err) {
			httpx.WriteErr(w, err)
			return
		}
	}

	res := map[string]any{
		"rideId": rideID, "rideStatus": status, "driverLocation": location,
		"driver": driver, "pickup": pickup, "drop": drop,
	}
	if s.hub.TokensEnabled() {
		channel := realtime.RideChannel(rideID)
		viewer := "share-" + token[:16]
		ttl := time.Until(expiresAt)
		conn, err1 := s.hub.ConnectionToken(viewer, ttl)
		sub, err2 := s.hub.SubscriptionToken(viewer, channel, ttl)
		if err1 == nil && err2 == nil {
			res["realtime"] = shareRealtime{Channel: channel, ConnectionToken: conn, SubscriptionToken: sub}
		}
	}
	httpx.JSON(w, http.StatusOK, res)
}
