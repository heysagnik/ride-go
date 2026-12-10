package logistics

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"log/slog"
	"time"

	"github.com/google/uuid"
	"github.com/omni/ride/internal/notify"
	"github.com/omni/ride/internal/platform/db"
	"github.com/omni/ride/internal/platform/geo"
	"github.com/omni/ride/internal/platform/jobs"
)

type record struct {
	id, bapID, bapURI, orderID, transactionID, city string
	state                                           string
	driverID                                        *string
	fee, returnCharge                               float64
	cancelCharge                                    *float64
	returning                                       bool
	cancelledBy, reason                             *string
	token                                           string
	document                                        []byte
	created                                         time.Time
	pickedUpAt, deliveredAt                         *time.Time
	returnToOrigin                                  bool
	returnStartedAt, returnedAt                     *time.Time
	pickupProof, deliveryProof                      []byte
}

func newToken() (string, error) {
	raw := make([]byte, 32)
	if _, err := rand.Read(raw); err != nil {
		return "", err
	}
	return hex.EncodeToString(raw), nil
}

// load returns the one order matching where, or nil.
func (s *Service) load(ctx context.Context, where string, args ...any) (*record, error) {
	var r record
	err := s.pool.QueryRow(ctx, `
		SELECT id::text, bap_id, bap_uri, order_id, transaction_id, city, state, driver_id::text, fee::float8,
			returning_goods, cancelled_by, cancel_reason, track_token, document, return_charge::float8, cancel_charge::float8,
			created_at, picked_up_at, delivered_at, return_started_at, returned_at, return_to_origin,
			pickup_proof, delivery_proof
		FROM logistics_orders WHERE `+where, args...).
		Scan(&r.id, &r.bapID, &r.bapURI, &r.orderID, &r.transactionID, &r.city, &r.state, &r.driverID, &r.fee,
			&r.returning, &r.cancelledBy, &r.reason, &r.token, &r.document, &r.returnCharge, &r.cancelCharge,
			&r.created, &r.pickedUpAt, &r.deliveredAt, &r.returnStartedAt, &r.returnedAt, &r.returnToOrigin,
			&r.pickupProof, &r.deliveryProof)
	if db.IsNoRows(err) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	return &r, nil
}

// render writes the order as the buyer sent it, overlaid with where it stands now.
func (s *Service) render(ctx context.Context, r *record) (map[string]any, error) {
	var doc map[string]any
	if err := json.Unmarshal(r.document, &doc); err != nil {
		return nil, err
	}
	list, _ := doc["fulfillments"].([]any)
	if len(list) == 0 {
		return nil, errors.New("stored order has no fulfillment")
	}
	first, ok := list[0].(map[string]any)
	if !ok {
		return nil, errors.New("stored fulfillment is malformed")
	}
	stateOf := func(code string) map[string]any {
		return map[string]any{"descriptor": map[string]string{"code": code}}
	}

	code := r.state
	if r.returning {
		// The forward shipment ends as RTO and a second fulfillment carries the return.
		code = fulfillReturnState
		doc["fulfillments"] = append(list, returnLeg(r))
		tags, _ := first["tags"].([]any)
		first["tags"] = append(tags, returnEvent(r))
	}
	first["state"] = stateOf(code)
	addProofs(first, r)
	s.annotate(doc, first, r)

	if r.driverID != nil {
		var name string
		var phone, plate *string
		if err := s.pool.QueryRow(ctx, `
			SELECT p.full_name, u.phone, p.vehicle_plate_number
			FROM driver_profiles p JOIN users u ON u.id = p.user_id WHERE p.id = $1`, *r.driverID).Scan(&name, &phone, &plate); err != nil {
			return nil, err
		}
		agent := map[string]any{"name": name}
		if phone != nil {
			agent["phone"] = *phone
		}
		first["agent"] = agent
		if plate != nil {
			first["vehicle"] = map[string]string{"registration": *plate}
		}
	}

	// What the buyer owes: the delivery fee, or the cancellation fee, plus any return.
	delivery := r.fee
	if r.cancelCharge != nil {
		delivery = *r.cancelCharge
	}
	doc["quote"] = s.bill(delivery, r.returnCharge)
	doc["id"] = r.orderID
	doc["state"] = orderState(r.state, r.cancelledBy != nil)
	doc["updated_at"] = s.now().UTC().Format("2006-01-02T15:04:05.000Z")
	if r.cancelledBy != nil {
		doc["cancellation"] = map[string]any{"cancelled_by": *r.cancelledBy, "reason": map[string]any{"id": r.reason}}
	}
	return map[string]any{"order": doc}, nil
}

type orderJob struct {
	ID     string `json:"id"`
	Action string `json:"action,omitempty"`
	// Issue is the complaint an order update acts on.
	Issue string `json:"issue,omitempty"`
}

// announceAfter is announce, held back so that an earlier callback arrives first.
func (s *Service) announceAfter(ctx context.Context, id, action string, wait time.Duration) {
	if err := s.queue.Enqueue(ctx, jobPush, orderJob{ID: id, Action: action}, jobs.Options{MaxAttempts: 8, RunAt: time.Now().Add(wait)}); err != nil {
		slog.Error("queue logistics callback", "order", id, "err", err)
	}
}

// announce queues an unsolicited callback telling the buyer how the order now stands.
func (s *Service) announce(ctx context.Context, id, action string) {
	if err := s.queue.Enqueue(ctx, jobPush, orderJob{ID: id, Action: action}, jobs.Options{MaxAttempts: 8}); err != nil {
		slog.Error("queue logistics callback", "order", id, "err", err)
	}
}

func (s *Service) push(ctx context.Context, raw json.RawMessage) error {
	var job orderJob
	if json.Unmarshal(raw, &job) != nil {
		return nil
	}
	r, err := s.load(ctx, "id = $1", job.ID)
	if err != nil || r == nil {
		return err
	}
	message, err := s.render(ctx, r)
	if err != nil {
		return err
	}
	if order, ok := message["order"].(map[string]any); ok && job.Issue != "" {
		tags, _ := order["tags"].([]any)
		order["tags"] = append(tags, map[string]any{"code": "igm_request", "list": []any{map[string]string{"code": "id", "value": job.Issue}}})
	}
	trimTags(message, job.Action)
	c := requestContext{
		Domain: domain, Country: "IND", City: r.city, Action: job.Action, CoreVersion: coreVersion,
		BapID: r.bapID, BapURI: r.bapURI, BppID: s.cfg.SubscriberID, BppURI: s.cfg.SubscriberURL,
		TransactionID: r.transactionID, MessageID: uuid.NewString(),
		Timestamp: s.now().UTC().Format("2006-01-02T15:04:05.000Z"),
	}
	return s.send(ctx, c, job.Action, map[string]any{"context": c, "message": message})
}

// expire cancels an order no rider took in time.
func (s *Service) expire(ctx context.Context, raw json.RawMessage) error {
	var job orderJob
	if json.Unmarshal(raw, &job) != nil {
		return nil
	}
	// A job released and offered again has a newer clock, so an earlier timer does not cut it short.
	tag, err := s.pool.Exec(ctx, `
		UPDATE logistics_orders SET state = $2, cancelled_by = $3, cancel_reason = $4, cancel_charge = 0, updated_at = now()
		WHERE id = $1 AND state = $5 AND driver_id IS NULL AND searching_since <= now() - interval '9 minutes'`,
		job.ID, stateCancelled, s.cfg.SubscriberID, reasonNoRider, stateSearching)
	if err == nil && tag.RowsAffected() == 1 {
		s.refundUnused(ctx, job.ID)
		s.announce(ctx, job.ID, "on_cancel")
	}
	return err
}

func (s *Service) find(ctx context.Context, env envelope) (*record, orderRef, error) {
	var msg orderRef
	if json.Unmarshal(env.Message, &msg) != nil || msg.OrderID == "" {
		return nil, msg, refuse(codeNotFound, "order_id is required")
	}
	r, err := s.load(ctx, "bap_id = $1 AND order_id = $2", env.Context.BapID, msg.OrderID)
	if err == nil && r == nil {
		err = refuse(codeNotFound, "order not found")
	}
	return r, msg, err
}

func (s *Service) status(ctx context.Context, env envelope) (map[string]any, error) {
	r, _, err := s.find(ctx, env)
	if err != nil {
		return nil, err
	}
	return s.render(ctx, r)
}

func (s *Service) track(ctx context.Context, env envelope) (map[string]any, error) {
	r, _, err := s.find(ctx, env)
	if err != nil {
		return nil, err
	}
	tracking := map[string]any{"id": fulfillForth, "status": "inactive"}
	if r.driverID != nil && moves[r.state] != nil {
		tracking["status"] = "active"
		tracking["url"] = s.appURL + "/track/" + r.token
		var lat, lng *float64
		err := s.pool.QueryRow(ctx, `SELECT latitude::float8, longitude::float8 FROM driver_availability WHERE driver_id = $1`, *r.driverID).Scan(&lat, &lng)
		if err != nil && !db.IsNoRows(err) {
			return nil, err
		}
		if lat != nil && lng != nil {
			tracking["location"] = map[string]any{
				"gps":  formatGPS(*lat, *lng),
				"time": map[string]string{"timestamp": s.now().UTC().Format("2006-01-02T15:04:05.000Z")},
			}
		}
	}
	return map[string]any{"tracking": tracking}, nil
}

// cancel ends an order for the buyer. Goods already collected have to be taken back to the sender.
func (s *Service) cancel(ctx context.Context, env envelope) (map[string]any, error) {
	r, msg, err := s.find(ctx, env)
	if err != nil {
		return nil, err
	}
	if r.cancelledBy == nil {
		if r.state == stateDelivered || r.state == stateReturned || r.state == stateDisposed || r.state == stateReturning {
			return nil, refuse(codeCannotCancel, "the order can no longer be cancelled")
		}
		next := stateCancelled
		if collected(r.state) {
			next = stateReturning
		}
		charge, back := s.cancellationCharge(r.state, r.fee, msg.ReasonID)
		if !r.returnToOrigin {
			back = 0
		}
		tag, err := s.pool.Exec(ctx, `
			UPDATE logistics_orders SET state = $3, returning_goods = $4, cancelled_by = $5, cancel_reason = $6,
				cancel_charge = $7, return_charge = $8, updated_at = now()
			WHERE id = $1 AND state = $2`, r.id, r.state, next, next == stateReturning, r.bapID, msg.ReasonID, charge, back)
		if err != nil {
			return nil, err
		}
		if tag.RowsAffected() == 0 {
			return nil, errors.New("order changed while cancelling")
		}
		s.recordTime(ctx, r.id, next)
		s.refundUnused(ctx, r.id)
		s.tellRider(ctx, r.driverID, "Delivery cancelled", next)
		if r, err = s.load(ctx, "id = $1", r.id); err != nil {
			return nil, err
		}
	}
	return s.render(ctx, r)
}

// update takes readiness and handover codes from the buyer.
func (s *Service) update(ctx context.Context, env envelope) (map[string]any, error) {
	var msg orderMessage
	if json.Unmarshal(env.Message, &msg) != nil || msg.Order.ID == "" {
		return nil, refuse(codeNotFound, "order.id is required")
	}
	r, err := s.load(ctx, "bap_id = $1 AND order_id = $2", env.Context.BapID, msg.Order.ID)
	if err != nil {
		return nil, err
	}
	if r == nil {
		return nil, refuse(codeNotFound, "order not found")
	}
	if len(msg.Order.Fulfillments) > 0 {
		f := msg.Order.Fulfillments[0]
		ready := tagValue(f.Tags, "state", "ready_to_ship") == "yes"
		if _, err := s.pool.Exec(ctx, `
			UPDATE logistics_orders SET ready = ready OR $2, pickup_code = COALESCE(NULLIF($3, ''), pickup_code),
				drop_code = COALESCE(NULLIF($4, ''), drop_code), updated_at = now() WHERE id = $1`,
			r.id, ready, handoverCode(f.Start.Instructions.ShortDesc), handoverCode(f.End.Instructions.ShortDesc)); err != nil {
			return nil, err
		}
		if ready {
			s.tellRider(ctx, r.driverID, "Order is ready for pickup", r.state)
		}
	}
	return s.render(ctx, r)
}

func (s *Service) tellRider(ctx context.Context, driverID *string, title, state string) {
	if s.notify == nil || driverID == nil {
		return
	}
	var userID string
	if err := s.pool.QueryRow(ctx, `SELECT user_id FROM driver_profiles WHERE id = $1`, *driverID).Scan(&userID); err != nil {
		return
	}
	s.notify.PushUser(ctx, userID, notify.Message{Title: title, Body: title, Data: map[string]string{"type": "delivery_update", "state": state}})
}

// offer tells nearby free riders that a job is waiting.
func (s *Service) offer(ctx context.Context, id string, pickup geo.Point) {
	if s.notify == nil {
		return
	}
	box := geo.BoundingBox(pickup, riderRadiusKm)
	rows, err := s.pool.Query(ctx, `
		SELECT p.user_id FROM driver_availability a JOIN driver_profiles p ON p.id = a.driver_id
		WHERE a.is_online AND a.available_for_parcel AND p.is_verified AND p.vehicle_type = 'bike'
		  AND a.latitude::float8 BETWEEN $1 AND $2 AND a.longitude::float8 BETWEEN $3 AND $4`,
		box.MinLat, box.MaxLat, box.MinLng, box.MaxLng)
	if err != nil {
		slog.Warn("find riders to offer", "err", err)
		return
	}
	defer rows.Close()
	var users []string
	for rows.Next() {
		var u string
		if rows.Scan(&u) == nil {
			users = append(users, u)
		}
	}
	s.notify.PushUsers(ctx, users, notify.Message{
		Title: "New delivery", Body: "A delivery is waiting near you",
		Data: map[string]string{"type": "delivery_offer", "deliveryId": id},
	})
}
