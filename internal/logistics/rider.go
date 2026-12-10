package logistics

import (
	"context"
	"encoding/json"
	"log/slog"
	"net/http"
	"slices"
	"time"

	"github.com/go-chi/chi/v5"
	"github.com/google/uuid"
	"github.com/omni/ride/internal/platform/db"
	"github.com/omni/ride/internal/platform/geo"
	"github.com/omni/ride/internal/platform/httpx"
	"github.com/omni/ride/internal/platform/jobs"
)

// MountRider registers the driver app's delivery endpoints under /api/delivery.
func (s *Service) MountRider(r chi.Router) {
	r.Use(httpx.RoleGuard("driver"))
	r.Get("/jobs", s.listJobs)
	r.Post("/jobs/{id}/accept", s.accept)
	r.Post("/jobs/{id}/state", s.advance)
	r.Post("/jobs/{id}/release", s.release)
}

type place struct {
	Lat     float64 `json:"lat"`
	Lng     float64 `json:"lng"`
	Address any     `json:"address"`
	Contact any     `json:"contact"`
}

type jobView struct {
	ID                string  `json:"id"`
	State             string  `json:"state"`
	Fee               float64 `json:"fee"`
	DistanceKm        float64 `json:"distanceKm"`
	Ready             bool    `json:"ready"`
	NeedsPickupCode   bool    `json:"needsPickupCode"`
	NeedsDeliveryCode bool    `json:"needsDeliveryCode"`
	CancelledByBuyer  bool    `json:"cancelledByBuyer"`
	ReturnToOrigin    bool    `json:"returnToOrigin"`
	Pickup            place   `json:"pickup"`
	Drop              place   `json:"drop"`
	// On an offer to a rider who already has a job: what taking it adds.
	ExtraKm      *float64 `json:"extraKm,omitempty"`
	ExtraMinutes *float64 `json:"extraMinutes,omitempty"`
}

// placeOf reads an address from the stored order. Contacts are only given to the rider who has the job.
func placeOf(document []byte, end string, lat, lng float64, withContact bool) place {
	p := place{Lat: lat, Lng: lng}
	var raw struct {
		Fulfillments []map[string]json.RawMessage `json:"fulfillments"`
	}
	if json.Unmarshal(document, &raw) != nil || len(raw.Fulfillments) == 0 {
		return p
	}
	var stop struct {
		Location struct {
			Address map[string]any `json:"address"`
		} `json:"location"`
		Contact map[string]any `json:"contact"`
	}
	if json.Unmarshal(raw.Fulfillments[0][end], &stop) != nil {
		return p
	}
	if withContact {
		p.Address, p.Contact = stop.Location.Address, stop.Contact
	} else if stop.Location.Address != nil {
		p.Address = map[string]any{"locality": stop.Location.Address["locality"]}
	}
	return p
}

func (s *Service) driver(ctx context.Context, r *http.Request) (string, error) {
	user := httpx.MustUser(r)
	if !user.IsVerified {
		return "", httpx.NewStatusError(http.StatusForbidden, "Your account is pending verification.")
	}
	var id string
	err := s.pool.QueryRow(ctx, `SELECT id::text FROM driver_profiles WHERE user_id = $1 AND vehicle_type = 'bike'`, user.ID).Scan(&id)
	if db.IsNoRows(err) {
		return "", httpx.NewStatusError(http.StatusForbidden, "Deliveries need a bike rider account")
	}
	return id, err
}

// listJobs returns the rider's open deliveries, the order to visit their stops, and what else they can take.
func (s *Service) listJobs(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()
	driverID, err := s.driver(ctx, r)
	if err != nil {
		httpx.WriteErr(w, err)
		return
	}
	var lat, lng *float64
	var online bool
	err = s.pool.QueryRow(ctx, `SELECT latitude::float8, longitude::float8, is_online FROM driver_availability WHERE driver_id = $1`, driverID).Scan(&lat, &lng, &online)
	if err != nil && !db.IsNoRows(err) {
		httpx.WriteErr(w, err)
		return
	}
	var at *geo.Point
	if lat != nil && lng != nil {
		at = &geo.Point{Lat: *lat, Lng: *lng}
	}
	open, err := openJobs(ctx, s.pool, driverID)
	if err != nil {
		httpx.WriteErr(w, err)
		return
	}

	rows, err := s.pool.Query(ctx, `
		SELECT id::text, state, fee::float8, distance_km::float8, ready, pickup_code <> '', drop_code <> '',
			cancelled_by IS NOT NULL, pickup_lat::float8, pickup_lng::float8, drop_lat::float8, drop_lng::float8,
			document, driver_id IS NOT NULL, return_to_origin
		FROM logistics_orders
		WHERE (driver_id = $1 AND state NOT IN ($2, $3, $4, $6)) OR (driver_id IS NULL AND state = $5 AND NOT released_by @> ARRAY[$1::uuid])
		ORDER BY driver_id NULLS LAST, created_at LIMIT 50`,
		driverID, stateDelivered, stateCancelled, stateReturned, stateSearching, stateDisposed)
	if err != nil {
		httpx.WriteErr(w, err)
		return
	}
	defer rows.Close()
	held := []jobView{}
	available := []jobView{}
	for rows.Next() {
		var j jobView
		var pLat, pLng, dLat, dLng float64
		var document []byte
		var mine bool
		if err := rows.Scan(&j.ID, &j.State, &j.Fee, &j.DistanceKm, &j.Ready, &j.NeedsPickupCode, &j.NeedsDeliveryCode,
			&j.CancelledByBuyer, &pLat, &pLng, &dLat, &dLng, &document, &mine, &j.ReturnToOrigin); err != nil {
			httpx.WriteErr(w, err)
			return
		}
		j.Pickup = placeOf(document, "start", pLat, pLng, mine)
		j.Drop = placeOf(document, "end", dLat, dLng, mine)
		pickup, drop := geo.Point{Lat: pLat, Lng: pLng}, geo.Point{Lat: dLat, Lng: dLng}
		switch {
		case mine:
			held = append(held, j)
		case online && at != nil && geo.DistanceKm(*at, pickup) <= riderRadiusKm:
			extra, ok := takes(at, open, pickup, drop)
			if !ok {
				continue
			}
			if len(open) > 0 {
				j.ExtraKm, j.ExtraMinutes = &extra.km, &extra.minutes
			}
			available = append(available, j)
		}
	}
	if err := rows.Err(); err != nil {
		httpx.WriteErr(w, err)
		return
	}
	stops := plan(at, open)
	if stops == nil {
		stops = []tripStop{}
	}
	// "active" is the job of the next stop, which is all that earlier app versions read.
	var active *jobView
	for i := range held {
		if len(stops) > 0 && held[i].ID == stops[0].JobID {
			active = &held[i]
		}
	}
	httpx.JSON(w, http.StatusOK, map[string]any{"active": active, "jobs": held, "stops": stops, "available": available})
}

func (s *Service) accept(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()
	driverID, err := s.driver(ctx, r)
	if err != nil {
		httpx.WriteErr(w, err)
		return
	}
	id := chi.URLParam(r, "id")
	if _, err := uuid.Parse(id); err != nil {
		httpx.Error(w, http.StatusNotFound, "Delivery not found")
		return
	}
	if err := s.take(ctx, driverID, id); err != nil {
		httpx.WriteErr(w, err)
		return
	}
	s.announce(ctx, id, "on_status")
	httpx.JSON(w, http.StatusOK, map[string]string{"state": stateAssigned})
}

// take assigns a waiting delivery. The rider's row is locked so two accepts cannot both slip under the limit.
func (s *Service) take(ctx context.Context, driverID, id string) error {
	gone := httpx.NewStatusError(http.StatusConflict, "This delivery is no longer available")
	tx, err := s.pool.Begin(ctx)
	if err != nil {
		return err
	}
	defer func() { _ = tx.Rollback(ctx) }()

	var at geo.Point
	var lat, lng *float64
	if err := tx.QueryRow(ctx, `SELECT id::text FROM driver_profiles WHERE id = $1 FOR UPDATE`, driverID).Scan(new(string)); err != nil {
		return err
	}
	err = tx.QueryRow(ctx, `SELECT latitude::float8, longitude::float8 FROM driver_availability WHERE driver_id = $1`, driverID).Scan(&lat, &lng)
	if err != nil && !db.IsNoRows(err) {
		return err
	}
	var from *geo.Point
	if lat != nil && lng != nil {
		at = geo.Point{Lat: *lat, Lng: *lng}
		from = &at
	}
	var pickup, drop geo.Point
	err = tx.QueryRow(ctx, `
		SELECT pickup_lat::float8, pickup_lng::float8, drop_lat::float8, drop_lng::float8 FROM logistics_orders
		WHERE id = $1 AND driver_id IS NULL AND state = $2 AND NOT released_by @> ARRAY[$3::uuid]`, id, stateSearching, driverID).
		Scan(&pickup.Lat, &pickup.Lng, &drop.Lat, &drop.Lng)
	if db.IsNoRows(err) {
		return gone
	}
	if err != nil {
		return err
	}
	open, err := openJobs(ctx, tx, driverID)
	if err != nil {
		return err
	}
	if _, ok := takes(from, open, pickup, drop); !ok {
		return httpx.NewStatusError(http.StatusConflict, "This delivery does not fit your current trip")
	}
	tag, err := tx.Exec(ctx, `
		UPDATE logistics_orders SET driver_id = $2, state = $3, updated_at = now()
		WHERE id = $1 AND driver_id IS NULL AND state = $4`, id, driverID, stateAssigned, stateSearching)
	if err != nil {
		return err
	}
	if tag.RowsAffected() == 0 {
		return gone
	}
	return tx.Commit(ctx)
}

type advanceBody struct {
	State string `json:"state"`
	Code  string `json:"code"`
	// Reason says why a delivery failed; it defaults to the buyer not being found.
	Reason string `json:"reason"`
	// ProofURL is a photo of the parcel, given when collecting or handing it over.
	ProofURL   string `json:"proofUrl"`
	ReceivedBy string `json:"receivedBy"`
}

func (b *advanceBody) Validate() []httpx.FieldError {
	var errs httpx.Errs
	errs.Require(b.State != "", "state", "state is required")
	if b.Reason == "" {
		b.Reason = reasonBuyerNotFound
		if b.State == stateCancelled {
			b.Reason = reasonPickupFailed
		}
	}
	errs.Require(slices.Contains([]string{reasonBuyerNotFound, reasonBuyerRefused, reasonWrongAddress, reasonCannotDeliver, reasonPickupFailed}, b.Reason),
		"reason", "reason must be one of 106, 126, 127, 128, 130")
	if b.ProofURL != "" {
		errs.Require(proofType(b.ProofURL) != "", "proofUrl", "proofUrl must be an https link to a jpg, png or webp image")
		errs.Require(b.State == statePickedUp || b.State == stateDelivered, "proofUrl", "a photo goes with pickup or delivery")
	}
	errs.Require(len(b.ReceivedBy) <= 100, "receivedBy", "receivedBy is too long")
	return errs
}

func (s *Service) advance(w http.ResponseWriter, r *http.Request) {
	var body advanceBody
	if !httpx.Decode(w, r, &body) {
		return
	}
	ctx := r.Context()
	driverID, err := s.driver(ctx, r)
	if err != nil {
		httpx.WriteErr(w, err)
		return
	}
	id := chi.URLParam(r, "id")
	var state, pickupCode, dropCode string
	var fee float64
	var toOrigin bool
	if _, err = uuid.Parse(id); err == nil {
		err = s.pool.QueryRow(ctx, `SELECT state, pickup_code, drop_code, fee::float8, return_to_origin FROM logistics_orders WHERE id = $1 AND driver_id = $2`, id, driverID).
			Scan(&state, &pickupCode, &dropCode, &fee, &toOrigin)
	}
	if err != nil {
		httpx.Error(w, http.StatusNotFound, "Delivery not found")
		return
	}
	if !canMove(state, body.State) {
		httpx.Error(w, http.StatusBadRequest, "Cannot move from "+state+" to "+body.State)
		return
	}
	if body.State == stateReturned && !toOrigin || body.State == stateDisposed && toOrigin {
		httpx.Error(w, http.StatusBadRequest, "This parcel cannot be "+body.State)
		return
	}
	// A return costs extra only if the parcel travels back and the failure was not ours.
	back := 0.0
	if toOrigin && body.Reason != reasonCannotDeliver {
		back = s.returnCharge(fee)
	}
	want := map[string]string{statePickedUp: pickupCode, stateDelivered: dropCode}[body.State]
	if want != "" && body.Code != want {
		httpx.Error(w, http.StatusBadRequest, "Incorrect code")
		return
	}
	tag, err := s.pool.Exec(ctx, `
		UPDATE logistics_orders SET state = $3, returning_goods = returning_goods OR $4,
			return_charge = CASE WHEN $4 THEN $5 ELSE return_charge END,
			cancelled_by = CASE WHEN $4 OR $8 THEN COALESCE(cancelled_by, $6) ELSE cancelled_by END,
			cancel_reason = CASE WHEN $4 OR $8 THEN COALESCE(cancel_reason, $7) ELSE cancel_reason END,
			updated_at = now()
		WHERE id = $1 AND state = $2`, id, state, body.State, body.State == stateReturning, back, s.cfg.SubscriberID, body.Reason, body.State == stateCancelled)
	if err != nil {
		httpx.WriteErr(w, err)
		return
	}
	if tag.RowsAffected() == 0 {
		httpx.Error(w, http.StatusConflict, "The delivery changed. Refresh and try again.")
		return
	}
	s.recordTime(ctx, id, body.State)
	if body.State == stateCancelled {
		s.refundUnused(ctx, id)
	}
	proved := body.ProofURL != "" && s.saveProof(ctx, id, body)
	// A return cancels the forward delivery, so the buyer hears about it as a cancellation.
	callback := "on_status"
	if body.State == stateReturning || body.State == stateCancelled {
		callback = "on_cancel"
	}
	// Arriving at the drop is visible through status, but is not pushed: the network's flows do not expect it.
	switch {
	case proved:
		// The buyer hears of the photo first, as an order update, and then of the new state.
		s.announce(ctx, id, "on_update")
		s.announceAfter(ctx, id, callback, 3*time.Second)
	case body.State != stateAtDelivery:
		s.announce(ctx, id, callback)
	}
	httpx.JSON(w, http.StatusOK, map[string]string{"state": body.State})
}

// release gives a job back before the goods are collected, so another rider can take it.
func (s *Service) release(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()
	driverID, err := s.driver(ctx, r)
	if err != nil {
		httpx.WriteErr(w, err)
		return
	}
	id := chi.URLParam(r, "id")
	if _, err := uuid.Parse(id); err != nil {
		httpx.Error(w, http.StatusNotFound, "Delivery not found")
		return
	}
	var pickup geo.Point
	err = s.pool.QueryRow(ctx, `
		UPDATE logistics_orders SET driver_id = NULL, state = $3, searching_since = now(),
			released_by = array_append(released_by, $2::uuid), updated_at = now()
		WHERE id = $1 AND driver_id = $2 AND state IN ($4, $5)
		RETURNING pickup_lat::float8, pickup_lng::float8`,
		id, driverID, stateSearching, stateAssigned, stateAtPickup).Scan(&pickup.Lat, &pickup.Lng)
	if db.IsNoRows(err) {
		httpx.Error(w, http.StatusConflict, "This delivery can no longer be released")
		return
	}
	if err != nil {
		httpx.WriteErr(w, err)
		return
	}
	if err := s.queue.Enqueue(ctx, jobExpire, orderJob{ID: id}, jobs.Options{RunAt: time.Now().Add(assignWithin)}); err != nil {
		slog.Error("queue delivery expiry", "order", id, "err", err)
	}
	s.announce(ctx, id, "on_status")
	s.offer(ctx, id, pickup)
	httpx.JSON(w, http.StatusOK, map[string]string{"state": stateSearching})
}
