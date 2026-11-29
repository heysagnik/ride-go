package ondc

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/omni/ride/internal/fare"
	"github.com/omni/ride/internal/matching"
	"github.com/omni/ride/internal/partner"
	"github.com/omni/ride/internal/platform/db"
	"github.com/omni/ride/internal/platform/geo"
	"github.com/omni/ride/internal/platform/httpx"
	"github.com/omni/ride/internal/rides"
)

type pgxTx = pgx.Tx

var errDuplicate = errors.New("duplicate message")

func parseMessage[T any](env *Envelope) (T, error) {
	var m T
	if err := json.Unmarshal(env.Message, &m); err != nil {
		return m, domainErr(errCodeBadRequest, "message is malformed: %v", err)
	}
	return m, nil
}

func routeFromStops(stops []Stop) (pickup, drop geo.Point, start, end Stop, err error) {
	start, end, ok := endpoints(stops)
	if !ok {
		return pickup, drop, start, end, domainErr(errCodeBadRequest, "fulfillment needs a START and an END stop")
	}
	pickup, ok1 := ParseGPS(start.Location.GPS)
	drop, ok2 := ParseGPS(end.Location.GPS)
	if !ok1 || !ok2 {
		return pickup, drop, start, end, domainErr(errCodeBadRequest, "stop locations must carry a valid gps value")
	}
	return pickup, drop, start, end, nil
}

func stopJSON(kind string, p geo.Point, label string) map[string]any {
	loc := map[string]any{"gps": FormatGPS(p.Lat, p.Lng)}
	if label != "" {
		loc["address"] = label
	}
	return map[string]any{"type": kind, "location": loc}
}

func stopLabel(s Stop) string { return firstNonEmpty(s.Location.Address, s.Location.Name) }

// ---- search ----------------------------------------------------------------

func (s *Service) onSearch(ctx context.Context, env *Envelope) (map[string]any, error) {
	msg, err := parseMessage[searchMessage](env)
	if err != nil {
		return nil, err
	}
	pickup, drop, start, end, err := routeFromStops(msg.Intent.Fulfillment.Stops)
	if err != nil {
		return nil, err
	}

	var items, fulfillments []map[string]any
	for _, rideType := range offeredRideTypes {
		if !s.driverAvailable(ctx, pickup, rideType) {
			continue
		}
		est := s.fare.Calculate(ctx, pickup, drop, rideType)
		items = append(items, map[string]any{
			"id":              itemID(rideType),
			"descriptor":      map[string]string{"code": "RIDE", "name": strings.ToUpper(rideType[:1]) + rideType[1:]},
			"price":           money(est.EstimatedFare),
			"fulfillment_ids": []string{fulfillmentID(rideType)},
			"tags":            routeTags(est),
		})
		fulfillments = append(fulfillments, map[string]any{
			"id":      fulfillmentID(rideType),
			"type":    "DELIVERY",
			"vehicle": map[string]string{"category": vehicleCategories[rideType]},
			"stops":   []map[string]any{stopJSON("START", pickup, stopLabel(start)), stopJSON("END", drop, stopLabel(end))},
		})
	}

	providers := []map[string]any{}
	if len(items) > 0 {
		providers = append(providers, map[string]any{
			"id":           s.cfg.SubscriberID,
			"descriptor":   map[string]string{"name": "Omni Rides"},
			"items":        items,
			"fulfillments": fulfillments,
		})
	}
	return map[string]any{"catalog": map[string]any{
		"descriptor": map[string]string{"name": "Omni Rides"},
		"providers":  providers,
	}}, nil
}

func routeTags(est fare.Estimate) []map[string]any {
	return []map[string]any{{
		"descriptor": map[string]string{"code": "ROUTE_INFO"},
		"list": []map[string]any{
			{"descriptor": map[string]string{"code": "DISTANCE_IN_KM"}, "value": strconv.FormatFloat(math.Round(est.DistanceKm*100)/100, 'f', 2, 64)},
			{"descriptor": map[string]string{"code": "DURATION_IN_MIN"}, "value": strconv.FormatFloat(math.Round(est.DurationMin), 'f', 0, 64)},
		},
	}}
}

// ---- select / init ---------------------------------------------------------

type storedQuote struct {
	ID       string
	ItemID   string
	RideType string
	Pickup   geo.Point
	Drop     geo.Point
	PickupAd string
	DropAd   string
	Estimate fare.Estimate
}

func quoteJSON(q storedQuote) map[string]any {
	b := q.Estimate.Breakdown
	fareTotal := q.Estimate.EstimatedFare
	breakup := []map[string]any{}
	distance := b.Distance
	surge := math.Max(b.SurgeAmount, 0)
	base := fareTotal - distance - surge
	breakup = append(breakup,
		map[string]any{"title": "BASE_FARE", "price": money(base)},
		map[string]any{"title": "DISTANCE_FARE", "price": money(distance)},
	)
	if surge > 0 {
		breakup = append(breakup, map[string]any{"title": "SURGE_CHARGE", "price": money(surge)})
	}
	return map[string]any{"id": q.ID, "price": money(fareTotal), "breakup": breakup, "ttl": "PT5M"}
}

func (s *Service) orderEcho(q storedQuote) map[string]any {
	return map[string]any{
		"provider": map[string]string{"id": s.cfg.SubscriberID},
		"items":    []map[string]any{{"id": q.ItemID, "fulfillment_ids": []string{fulfillmentID(q.RideType)}}},
		"fulfillments": []map[string]any{{
			"id":      fulfillmentID(q.RideType),
			"type":    "DELIVERY",
			"vehicle": map[string]string{"category": vehicleCategories[q.RideType]},
			"stops":   []map[string]any{stopJSON("START", q.Pickup, q.PickupAd), stopJSON("END", q.Drop, q.DropAd)},
		}},
		"quote": quoteJSON(q),
	}
}

func (s *Service) onSelect(ctx context.Context, env *Envelope) (map[string]any, error) {
	msg, err := parseMessage[orderMessage](env)
	if err != nil {
		return nil, err
	}
	if len(msg.Order.Items) == 0 || len(msg.Order.Fulfillments) == 0 {
		return nil, domainErr(errCodeBadRequest, "order needs an item and a fulfillment")
	}
	rideType, ok := rideTypeOfItem(msg.Order.Items[0].ID)
	if !ok {
		return nil, domainErr(errCodeNotFound, "unknown item %q", msg.Order.Items[0].ID)
	}
	pickup, drop, start, end, err := routeFromStops(msg.Order.Fulfillments[0].Stops)
	if err != nil {
		return nil, err
	}

	est := s.fare.Calculate(ctx, pickup, drop, rideType)
	q := storedQuote{
		ID: newID(), ItemID: itemID(rideType), RideType: rideType, Pickup: pickup, Drop: drop,
		PickupAd: stopLabel(start), DropAd: stopLabel(end), Estimate: est,
	}
	breakdown, err := json.Marshal(est)
	if err != nil {
		return nil, err
	}
	_, err = s.pool.Exec(ctx, `
		INSERT INTO ondc_quotes (id, transaction_id, bap_id, item_id, ride_type, pickup_lat, pickup_lng, drop_lat, drop_lng,
			pickup_address, drop_address, fare, breakdown, expires_at)
		VALUES ($1, $2, $3, $4, $5, $6::numeric, $7::numeric, $8::numeric, $9::numeric, $10, $11, $12::numeric, $13, $14)`,
		q.ID, env.Context.TransactionID, env.Context.BapID, q.ItemID, rideType,
		fnum(pickup.Lat), fnum(pickup.Lng), fnum(drop.Lat), fnum(drop.Lng), q.PickupAd, q.DropAd,
		fnum(est.EstimatedFare), breakdown, time.Now().Add(quoteTTL))
	if err != nil {
		return nil, err
	}
	return map[string]any{"order": s.orderEcho(q)}, nil
}

func fnum(v float64) string { return strconv.FormatFloat(v, 'f', -1, 64) }

func newID() string {
	b := make([]byte, 16)
	_, _ = rand.Read(b)
	b[6] = (b[6] & 0x0f) | 0x40
	b[8] = (b[8] & 0x3f) | 0x80
	h := hex.EncodeToString(b)
	return h[0:8] + "-" + h[8:12] + "-" + h[12:16] + "-" + h[16:20] + "-" + h[20:]
}

// latestQuote finds the live quote a buyer agreed to for this item in this transaction.
func (s *Service) latestQuote(ctx context.Context, env *Envelope, item string) (*storedQuote, error) {
	var q storedQuote
	var estimate []byte
	var pLat, pLng, dLat, dLng float64
	var pAd, dAd *string
	err := s.pool.QueryRow(ctx, `
		SELECT id::text, item_id, ride_type, pickup_lat::float8, pickup_lng::float8, drop_lat::float8, drop_lng::float8,
			pickup_address, drop_address, breakdown
		FROM ondc_quotes
		WHERE transaction_id = $1 AND bap_id = $2 AND item_id = $3 AND expires_at > now()
		ORDER BY created_at DESC LIMIT 1`, env.Context.TransactionID, env.Context.BapID, item).
		Scan(&q.ID, &q.ItemID, &q.RideType, &pLat, &pLng, &dLat, &dLng, &pAd, &dAd, &estimate)
	if db.IsNoRows(err) {
		return nil, domainErr(errCodeQuoteExpired, "no live quote for this item; send select again")
	}
	if err != nil {
		return nil, err
	}
	if err := json.Unmarshal(estimate, &q.Estimate); err != nil {
		return nil, err
	}
	q.Pickup, q.Drop = geo.Point{Lat: pLat, Lng: pLng}, geo.Point{Lat: dLat, Lng: dLng}
	if pAd != nil {
		q.PickupAd = *pAd
	}
	if dAd != nil {
		q.DropAd = *dAd
	}
	return &q, nil
}

func (s *Service) paymentJSON(amount float64, paid bool) map[string]any {
	status := paymentNotPaid
	if paid {
		status = paymentPaid
	}
	return map[string]any{
		"type": "ON-FULFILLMENT", "collected_by": "BPP", "status": status,
		"params": map[string]string{"currency": "INR", "amount": strconv.FormatFloat(amount, 'f', 2, 64)},
	}
}

func (s *Service) onInit(ctx context.Context, env *Envelope) (map[string]any, error) {
	msg, err := parseMessage[orderMessage](env)
	if err != nil {
		return nil, err
	}
	if len(msg.Order.Items) == 0 {
		return nil, domainErr(errCodeBadRequest, "order needs an item")
	}
	q, err := s.latestQuote(ctx, env, msg.Order.Items[0].ID)
	if err != nil {
		return nil, err
	}
	order := s.orderEcho(*q)
	order["payments"] = []map[string]any{s.paymentJSON(q.Estimate.EstimatedFare, false)}
	return map[string]any{"order": order}, nil
}

// ---- confirm ---------------------------------------------------------------

func buyerOf(o OrderIn) (name, phone string) {
	if len(o.Fulfillments) > 0 {
		c := o.Fulfillments[0].Customer
		name, phone = c.Person.Name, c.Contact.Phone
	}
	return firstNonEmpty(name, o.Billing.Name), firstNonEmpty(phone, o.Billing.Phone)
}

func (s *Service) onConfirm(ctx context.Context, env *Envelope) (map[string]any, error) {
	msg, err := parseMessage[orderMessage](env)
	if err != nil {
		return nil, err
	}
	if len(msg.Order.Items) == 0 {
		return nil, domainErr(errCodeBadRequest, "order needs an item")
	}
	c := &env.Context
	q, err := s.latestQuote(ctx, env, msg.Order.Items[0].ID)
	if err != nil {
		return nil, err
	}

	name, phone := buyerOf(msg.Order)
	buyerKey := firstNonEmpty(phone, c.TransactionID)
	customerID, err := partner.EnsureCustomer(ctx, s.pool, externalSrc, c.BapID+"|"+buyerKey)
	if err != nil {
		return nil, err
	}
	if name != "" || phone != "" {
		if _, err := s.pool.Exec(ctx,
			`UPDATE users SET full_name = COALESCE(NULLIF($2, ''), full_name), phone = COALESCE(NULLIF($3, ''), phone) WHERE id = $1`,
			customerID, name, phone); err != nil {
			return nil, err
		}
	}

	res, err := s.rides.Create(ctx, rides.CreateInput{
		CustomerID:     customerID,
		Pickup:         matching.Place{Lat: q.Pickup.Lat, Lng: q.Pickup.Lng, Address: nonEmpty(q.PickupAd, FormatGPS(q.Pickup.Lat, q.Pickup.Lng))},
		Drop:           matching.Place{Lat: q.Drop.Lat, Lng: q.Drop.Lng, Address: nonEmpty(q.DropAd, FormatGPS(q.Drop.Lat, q.Drop.Lng))},
		RideType:       q.RideType,
		PaymentMethod:  "cash",
		IdempotencyKey: idempotencyKey(c.BapID, c.TransactionID, q.ItemID),
		Quote:          &q.Estimate,
	})
	if err != nil {
		return nil, err
	}

	quote, _ := json.Marshal(quoteJSON(*q))
	buyer, _ := json.Marshal(map[string]string{"name": name, "phone": phone})
	_, err = s.pool.Exec(ctx, `
		INSERT INTO ondc_ride_links (ride_id, transaction_id, bap_id, bap_uri, ondc_order_id, fulfillment_id, item_id, quote, buyer)
		VALUES ($1::uuid, $2, $3, $4, $5, $6, $7, $8, $9)
		ON CONFLICT (ride_id) DO NOTHING`,
		res.RideID, c.TransactionID, c.BapID, c.BapURI, res.RideID, fulfillmentID(q.RideType), q.ItemID, quote, buyer)
	if err != nil {
		return nil, err
	}

	link, err := s.loadLink(ctx, "l.ride_id = $1", res.RideID)
	if err != nil || link == nil {
		return nil, fmt.Errorf("ondc link missing after confirm: %w", err)
	}
	order, err := s.buildOrder(ctx, link, "")
	if err != nil {
		return nil, err
	}
	return map[string]any{"order": order}, nil
}

func nonEmpty(v, fallback string) string {
	if strings.TrimSpace(v) != "" {
		return v
	}
	return fallback
}

// ---- order view ------------------------------------------------------------

type link struct {
	orderID       string
	rideID        string
	transactionID string
	bapID         string
	bapURI        string
	fulfillmentID string
	itemID        string
	quote         json.RawMessage
	buyer         json.RawMessage
}

func (s *Service) loadLink(ctx context.Context, where string, args ...any) (*link, error) {
	var l link
	err := s.pool.QueryRow(ctx, `
		SELECT l.ondc_order_id, l.ride_id::text, l.transaction_id, l.bap_id, l.bap_uri, l.fulfillment_id, l.item_id,
			coalesce(l.quote, '{}'::jsonb), coalesce(l.buyer, '{}'::jsonb)
		FROM ondc_ride_links l WHERE `+where, args...).
		Scan(&l.orderID, &l.rideID, &l.transactionID, &l.bapID, &l.bapURI, &l.fulfillmentID, &l.itemID, &l.quote, &l.buyer)
	if db.IsNoRows(err) {
		return nil, nil
	}
	return &l, err
}

type rideRow struct {
	status      string
	pickupAd    string
	dropAd      string
	pickup      geo.Point
	drop        geo.Point
	fare        float64
	createdAt   time.Time
	completedAt *time.Time
	cancelledBy *string
	reason      *string
	driverName  *string
	driverPhone *string
	vehicleType *string
	plate       *string
	driverLat   *float64
	driverLng   *float64
}

func (s *Service) loadRide(ctx context.Context, rideID string) (*rideRow, error) {
	var r rideRow
	err := s.pool.QueryRow(ctx, `
		SELECT r.status, r.pickup_address, r.drop_address, r.pickup_lat::float8, r.pickup_lng::float8,
			r.drop_lat::float8, r.drop_lng::float8, coalesce(r.final_fare, r.estimated_fare, 0)::float8, r.created_at,
			r.completed_at, r.cancelled_by, r.cancellation_reason,
			u.full_name, u.phone, dp.vehicle_type, dp.vehicle_plate_number, da.latitude::float8, da.longitude::float8
		FROM rides r
		LEFT JOIN driver_profiles dp ON dp.id = r.driver_id
		LEFT JOIN users u ON u.id = dp.user_id
		LEFT JOIN driver_availability da ON da.driver_id = r.driver_id
		WHERE r.id = $1`, rideID).
		Scan(&r.status, &r.pickupAd, &r.dropAd, &r.pickup.Lat, &r.pickup.Lng, &r.drop.Lat, &r.drop.Lng, &r.fare, &r.createdAt,
			&r.completedAt, &r.cancelledBy, &r.reason, &r.driverName, &r.driverPhone, &r.vehicleType, &r.plate, &r.driverLat, &r.driverLng)
	if err != nil {
		return nil, err
	}
	return &r, nil
}

func orderState(status string) string {
	switch status {
	case rides.StatusCompleted:
		return orderComplete
	case rides.StatusCancelled, rides.StatusStale:
		return orderCancelled
	}
	return orderActive
}

func fulfillmentCode(status string) string {
	switch status {
	case rides.StatusEnRoute:
		return fulfillmentEnrouteToStart
	case rides.StatusArrived:
		return fulfillmentArrived
	case rides.StatusStarted:
		return fulfillmentStarted
	case rides.StatusCompleted:
		return fulfillmentEnded
	case rides.StatusCancelled, rides.StatusStale:
		return fulfillmentCancelled
	}
	return ""
}

// buildOrder renders the current state of a linked ride as a protocol order.
func (s *Service) buildOrder(ctx context.Context, l *link, stateOverride string) (map[string]any, error) {
	r, err := s.loadRide(ctx, l.rideID)
	if err != nil {
		return nil, err
	}

	rideType := strings.TrimPrefix(l.itemID, "ride-")
	startStop := stopJSON("START", r.pickup, r.pickupAd)
	if otp := s.rides.PendingOTP(ctx, l.rideID); otp != "" && r.status == rides.StatusArrived {
		startStop["authorization"] = map[string]string{"type": "OTP", "token": otp}
	}

	f := map[string]any{
		"id": l.fulfillmentID, "type": "DELIVERY",
		"vehicle": map[string]any{"category": vehicleCategories[rideType]},
		"stops":   []map[string]any{startStop, stopJSON("END", r.drop, r.dropAd)},
	}
	if code := firstNonEmpty(stateOverride, fulfillmentCode(r.status)); code != "" {
		f["state"] = map[string]any{"descriptor": map[string]string{"code": code}}
	}
	if r.driverName != nil {
		agent := map[string]any{"person": map[string]string{"name": *r.driverName}}
		if r.driverPhone != nil {
			agent["contact"] = map[string]string{"phone": *r.driverPhone}
		}
		f["agent"] = agent
		if r.plate != nil {
			f["vehicle"] = map[string]any{"category": vehicleCategories[rideType], "registration": *r.plate}
		}
	}

	order := map[string]any{
		"id":           l.orderID,
		"status":       orderState(r.status),
		"provider":     map[string]string{"id": s.cfg.SubscriberID},
		"items":        []map[string]any{{"id": l.itemID, "fulfillment_ids": []string{l.fulfillmentID}}},
		"fulfillments": []map[string]any{f},
		"quote":        json.RawMessage(l.quote),
		"payments":     []map[string]any{s.paymentJSON(r.fare, false)},
		"created_at":   r.createdAt.UTC().Format(time.RFC3339),
		"updated_at":   time.Now().UTC().Format(time.RFC3339),
	}
	if r.status == rides.StatusCancelled {
		by := "CONSUMER"
		if r.cancelledBy != nil && *r.cancelledBy == "driver" {
			by = "PROVIDER"
		}
		cancellation := map[string]any{"cancelled_by": by}
		if r.reason != nil {
			cancellation["reason"] = map[string]string{"descriptor": *r.reason}
		}
		order["cancellation"] = cancellation
	}
	return order, nil
}

func (s *Service) orderFor(ctx context.Context, env *Envelope, orderID string) (*link, error) {
	l, err := s.loadLink(ctx, "l.ondc_order_id = $1 AND l.bap_id = $2", orderID, env.Context.BapID)
	if err != nil {
		return nil, err
	}
	if l == nil {
		return nil, domainErr(errCodeNotFound, "order %q not found", orderID)
	}
	return l, nil
}

// ---- status / track / cancel / update / rating / support -------------------

func (s *Service) onStatus(ctx context.Context, env *Envelope) (map[string]any, error) {
	msg, err := parseMessage[orderIDMessage](env)
	if err != nil {
		return nil, err
	}
	l, err := s.orderFor(ctx, env, msg.OrderID)
	if err != nil {
		return nil, err
	}
	order, err := s.buildOrder(ctx, l, "")
	if err != nil {
		return nil, err
	}
	return map[string]any{"order": order}, nil
}

func (s *Service) onTrack(ctx context.Context, env *Envelope) (map[string]any, error) {
	msg, err := parseMessage[orderIDMessage](env)
	if err != nil {
		return nil, err
	}
	l, err := s.orderFor(ctx, env, msg.OrderID)
	if err != nil {
		return nil, err
	}
	r, err := s.loadRide(ctx, l.rideID)
	if err != nil {
		return nil, err
	}

	tracking := map[string]any{"id": l.orderID, "status": "inactive"}
	if slices.Contains([]string{rides.StatusEnRoute, rides.StatusArrived, rides.StatusStarted}, r.status) {
		tracking["status"] = "active"
		token, err := s.shareToken(ctx, l.rideID)
		if err != nil {
			return nil, err
		}
		tracking["url"] = s.appURL + "/track/" + token
		if r.driverLat != nil && r.driverLng != nil {
			tracking["location"] = map[string]any{
				"gps":  FormatGPS(*r.driverLat, *r.driverLng),
				"time": map[string]string{"timestamp": time.Now().UTC().Format(time.RFC3339)},
			}
		}
	}
	return map[string]any{"tracking": tracking}, nil
}

// shareToken returns a live tracking token for the ride, creating one if needed.
func (s *Service) shareToken(ctx context.Context, rideID string) (string, error) {
	var token string
	err := s.pool.QueryRow(ctx, `
		SELECT token FROM trip_share_tokens WHERE ride_id = $1 AND created_by = 'ondc' AND expires_at > now() + interval '1 hour'
		ORDER BY created_at DESC LIMIT 1`, rideID).Scan(&token)
	if err == nil {
		return token, nil
	}
	if !db.IsNoRows(err) {
		return "", err
	}
	raw := make([]byte, 32)
	if _, err := rand.Read(raw); err != nil {
		return "", err
	}
	token = hex.EncodeToString(raw)
	_, err = s.pool.Exec(ctx,
		`INSERT INTO trip_share_tokens (token, ride_id, created_by, expires_at) VALUES ($1, $2, 'ondc', now() + interval '24 hours')`,
		token, rideID)
	return token, err
}

func (s *Service) onCancel(ctx context.Context, env *Envelope) (map[string]any, error) {
	msg, err := parseMessage[orderIDMessage](env)
	if err != nil {
		return nil, err
	}
	l, err := s.orderFor(ctx, env, msg.OrderID)
	if err != nil {
		return nil, err
	}

	reason := firstNonEmpty(msg.Descriptor.ShortDesc, msg.Descriptor.Name, msg.CancellationReasonID)
	if _, err := s.rides.Cancel(ctx, l.rideID, rides.Actor{IsCustomer: true}, reason, "ondc-cancel-"+env.Context.MessageID); err != nil {
		var se *httpx.StatusError
		if errors.As(err, &se) && se.Status == 400 {
			return nil, domainErr(errCodeBadRequest, "%s", se.Message)
		}
		return nil, err
	}
	order, err := s.buildOrder(ctx, l, "")
	if err != nil {
		return nil, err
	}
	return map[string]any{"order": order}, nil
}

// onUpdate returns the current order. No buyer-initiated mutations are supported yet.
func (s *Service) onUpdate(ctx context.Context, env *Envelope) (map[string]any, error) {
	msg, err := parseMessage[orderMessage](env)
	if err != nil {
		return nil, err
	}
	l, err := s.orderFor(ctx, env, msg.Order.ID)
	if err != nil {
		return nil, err
	}
	order, err := s.buildOrder(ctx, l, "")
	if err != nil {
		return nil, err
	}
	return map[string]any{"order": order}, nil
}

func (s *Service) onRating(ctx context.Context, env *Envelope) (map[string]any, error) {
	msg, err := parseMessage[ratingMessage](env)
	if err != nil {
		return nil, err
	}
	if len(msg.Ratings) == 0 {
		return nil, domainErr(errCodeBadRequest, "ratings is empty")
	}
	for _, rating := range msg.Ratings {
		l, err := s.orderFor(ctx, env, rating.ID)
		if err != nil {
			return nil, err
		}
		value, convErr := strconv.Atoi(strings.TrimSpace(rating.Value))
		if convErr != nil || value < 1 || value > 5 {
			return nil, domainErr(errCodeBadRequest, "rating value must be an integer from 1 to 5")
		}
		var customerID string
		if err := s.pool.QueryRow(ctx, `SELECT customer_id FROM rides WHERE id = $1`, l.rideID).Scan(&customerID); err != nil {
			return nil, err
		}
		if err := s.rides.Rate(ctx, customerID, "customer", l.rideID, value, ""); err != nil {
			var se *httpx.StatusError
			if errors.As(err, &se) && se.Status == 400 {
				return nil, domainErr(errCodeBadRequest, "%s", se.Message)
			}
			return nil, err
		}
	}
	return map[string]any{"feedback_ack": true, "rating_ack": true}, nil
}

func (s *Service) onSupport(_ context.Context, env *Envelope) (map[string]any, error) {
	msg, err := parseMessage[supportMessage](env)
	if err != nil {
		return nil, err
	}
	return map[string]any{"support": map[string]string{
		"order_id": msg.Support.OrderID, "ref_id": msg.Support.RefID, "url": s.appURL,
	}}, nil
}
