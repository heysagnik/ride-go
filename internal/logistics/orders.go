package logistics

import (
	"context"
	"encoding/json"
	"github.com/jackc/pgx/v5"
	"math"
	"strconv"
	"strings"
	"time"

	"github.com/omni/ride/internal/platform/db"
	"github.com/omni/ride/internal/platform/geo"
	"github.com/omni/ride/internal/platform/jobs"
)

const (
	quoteTTL      = 15 * time.Minute
	pickupMinutes = 15
	tatMinutes    = 60
	riderRadiusKm = 3.0
)

// riderFree reports whether a recently seen bike rider near the pickup can take this delivery:
// one with nothing to carry, or one it is on the way for.
func (s *Service) riderFree(ctx context.Context, pickup, drop geo.Point) (bool, error) {
	box := geo.BoundingBox(pickup, riderRadiusKm)
	rows, err := s.pool.Query(ctx, `
		SELECT p.id::text, a.latitude::float8, a.longitude::float8
		FROM driver_availability a JOIN driver_profiles p ON p.id = a.driver_id
		WHERE a.is_online AND a.available_for_parcel AND a.updated_at >= now() - interval '15 minutes'
		  AND p.is_verified AND p.vehicle_type = 'bike'
		  AND a.latitude::float8 BETWEEN $1 AND $2 AND a.longitude::float8 BETWEEN $3 AND $4
		LIMIT 50`, box.MinLat, box.MaxLat, box.MinLng, box.MaxLng)
	if err != nil {
		return false, err
	}
	type rider struct {
		id string
		at geo.Point
	}
	var riders []rider
	for rows.Next() {
		var r rider
		if err := rows.Scan(&r.id, &r.at.Lat, &r.at.Lng); err != nil {
			rows.Close()
			return false, err
		}
		riders = append(riders, r)
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return false, err
	}
	for _, r := range riders {
		open, err := openJobs(ctx, s.pool, r.id)
		if err != nil {
			return false, err
		}
		if _, ok := takes(&r.at, open, pickup, drop); ok {
			return true, nil
		}
	}
	return false, nil
}

type trip struct {
	pickup, drop geo.Point
	distanceKm   float64
	fee          float64
}

// serviceable checks everything about the route and returns its price.
func (s *Service) serviceable(ctx context.Context, f fulfillment) (trip, error) {
	var t trip
	var err error
	if t.pickup, err = parseGPS(f.Start.Location.GPS); err != nil || !served(t.pickup) {
		return t, refuse(codePickupUnserved, "pickup location is not serviceable")
	}
	// A FIFO search names no drop yet: price it on the buyer's stated motorable distance.
	fifo := openDrop(f.Type) && f.End.Location.GPS == ""
	if fifo {
		t.drop = t.pickup
	} else if t.drop, err = parseGPS(f.End.Location.GPS); err != nil || !served(t.drop) {
		return t, refuse(codeDropUnserved, "drop location is not serviceable")
	}
	if !openAt(s.cfg, s.now()) {
		return t, refuse(codeNoRider, "deliveries are closed at this hour")
	}
	if fifo {
		t.distanceKm = 3
		if d, err := strconv.ParseFloat(tagValue(f.Tags, "fulfill_request", "motorable_distance"), 64); err == nil && d > 0 {
			t.distanceKm = d
		}
	} else {
		t.distanceKm = math.Round(s.maps.Route(ctx, t.pickup, t.drop).DistanceKm*100) / 100
	}
	if t.distanceKm > s.cfg.MaxDistanceKm {
		return t, refuse(codeDropUnserved, "distance is beyond the serviceable limit")
	}
	t.fee = fee(s.cfg, t.distanceKm)
	free, err := s.riderFree(ctx, t.pickup, t.drop)
	if err != nil {
		return t, err
	}
	if !free {
		return t, refuse(codeNoRider, "no rider is available")
	}
	return t, nil
}

// terms is what on_init publishes: the contract allows only the static terms there.
func (s *Service) terms() map[string]any {
	return map[string]any{"code": "bpp_terms", "list": []any{map[string]string{"code": "static_terms", "value": s.cfg.StaticTermsURL}}}
}

func tat(now time.Time) map[string]string {
	return map[string]string{"label": "TAT", "duration": "PT60M", "timestamp": now.In(ist).Format("2006-01-02")}
}

func (s *Service) search(ctx context.Context, env envelope) (map[string]any, error) {
	var msg searchMessage
	if json.Unmarshal(env.Message, &msg) != nil {
		return nil, refuse(codeBadRequest, "invalid search")
	}
	in := msg.Intent
	switch in.Category.ID {
	case categoryImmediate, categoryExpress, categoryStandard, categoryInstant:
	default:
		return nil, refuse(codeBadRequest, "category is not offered")
	}
	// Cash on delivery is collected by the rider and settled with the seller; paying when ordering is not offered.
	if in.Payment.Type == paymentOnOrder {
		_, open, err := s.walletBalance(ctx, env.Context.BapID)
		if err != nil {
			return nil, err
		}
		if !open {
			return nil, refuse(codeBadRequest, "payment on order needs a wallet with us")
		}
	}
	collect := normalisePrice(in.Payment.Collection)
	cod := collect != "" && collect != "0.00"
	// The catalogue answers under the category asked for; all of them are served the same way.
	category := in.Category.ID
	if in.Payload.Dangerous || in.Payload.Weight.kilograms() > s.cfg.MaxWeightKg {
		return nil, refuse(codeTooHeavy, "package is not accepted")
	}
	t, err := s.serviceable(ctx, in.Fulfillment)
	if err != nil {
		return nil, err
	}

	now := s.now()
	item := func(id, parent, fulfill, name string, price float64) map[string]any {
		kind := "base"
		if id == itemReturn {
			kind = "rto"
		}
		entry := map[string]any{
			"id": id, "parent_item_id": parent, "category_id": category, "fulfillment_id": fulfill,
			"descriptor": map[string]string{"code": "P2P", "name": name, "short_desc": name, "long_desc": name},
			"price":      inr(price), "time": tat(now),
		}
		// Buyers booking cash on delivery read each item's type; other searches must not carry it.
		if cod {
			entry["tags"] = []any{map[string]any{"code": "type", "list": []any{map[string]string{"code": "type", "value": kind}}}}
		}
		return entry
	}
	catalog := map[string]any{"catalog": map[string]any{
		"bpp/descriptor": map[string]any{"name": "Omni", "tags": []any{map[string]any{"code": "bpp_terms", "list": []any{
			map[string]string{"code": "static_terms", "value": ""},
			map[string]string{"code": "static_terms_new", "value": s.cfg.StaticTermsURL},
		}}}},
		"bpp/providers": []any{map[string]any{
			"id":         providerID,
			"descriptor": map[string]string{"name": "Omni", "short_desc": "Bike delivery", "long_desc": "Bike delivery in South Bengaluru"},
			"categories": []any{map[string]any{"id": category, "time": tat(now)}},
			"fulfillments": []any{
				map[string]any{
					"id": fulfillForth, "type": fulfilmentType(in.Fulfillment.Type),
					"start": map[string]any{"time": map[string]string{"duration": "PT15M"}},
					"tags": []any{map[string]any{"code": "distance", "list": []any{
						map[string]string{"code": "motorable_distance_type", "value": "kilometer"},
						map[string]string{"code": "motorable_distance", "value": inr(t.distanceKm).Value},
					}}},
				},
				map[string]any{"id": fulfillReturn, "type": "RTO"},
			},
			"items": []any{
				item(itemForward, "", fulfillForth, "60 min delivery", t.fee),
				item(itemReturn, itemForward, fulfillReturn, "Return to origin", math.Round(t.fee*s.cfg.ReturnPercent)/100),
			},
		}},
	}}
	if cod {
		providers := catalog["catalog"].(map[string]any)["bpp/providers"].([]any)
		providers[0].(map[string]any)["tags"] = providerTags(cod)
	}
	if features := lspFeatures(cod, in.Payment.Type == paymentOnOrder); features != nil {
		catalog["catalog"].(map[string]any)["tags"] = features
	}
	return catalog, nil
}

func (s *Service) quote(total float64) map[string]any {
	charge, tax := splitTax(total, s.cfg.TaxPercent)
	line := func(kind string, v float64) map[string]any {
		return map[string]any{"@ondc/org/item_id": itemForward, "@ondc/org/title_type": kind, "price": inr(v)}
	}
	return map[string]any{"price": inr(total), "breakup": []any{line("delivery", charge), line("tax", tax)}, "ttl": "PT15M"}
}

func cancellationTerms(total float64) []any {
	term := func(state string, percent float64) map[string]any {
		return map[string]any{
			"fulfillment_state": map[string]any{"descriptor": map[string]string{"code": state}},
			"cancellation_fee":  map[string]any{"percentage": inr(percent).Value, "amount": inr(total * percent / 100)},
		}
	}
	return []any{term("Pending", 0), term(stateAssigned, 100), term(stateAtPickup, 100), term(statePickedUp, 100), term(stateOutForDelivery, 100)}
}

// rawOrder keeps every field the buyer sent so it can be echoed back unchanged.
func rawOrder(env envelope) (map[string]any, map[string]any, order, error) {
	var typed orderMessage
	var raw struct {
		Order map[string]any `json:"order"`
	}
	invalid := refuse(codeInvalidOrder, "order needs item I1 and its fulfillment")
	if json.Unmarshal(env.Message, &typed) != nil || json.Unmarshal(env.Message, &raw) != nil {
		return nil, nil, order{}, invalid
	}
	o := typed.Order
	list, _ := raw.Order["fulfillments"].([]any)
	if len(o.Items) == 0 || o.Items[0].ID != itemForward || len(o.Fulfillments) == 0 || len(list) == 0 {
		return nil, nil, order{}, invalid
	}
	first, ok := list[0].(map[string]any)
	if !ok {
		return nil, nil, order{}, invalid
	}
	return raw.Order, first, o, nil
}

func (s *Service) initOrder(ctx context.Context, env envelope) (map[string]any, error) {
	raw, first, o, err := rawOrder(env)
	if err != nil {
		return nil, err
	}
	t, err := s.serviceable(ctx, o.Fulfillments[0])
	if err != nil {
		return nil, err
	}
	c := env.Context
	if _, err := s.pool.Exec(ctx, `
		INSERT INTO logistics_quotes (bap_id, transaction_id, pickup_lat, pickup_lng, drop_lat, drop_lng, distance_km, fee, expires_at)
		VALUES ($1, $2, $3, $4, $5, $6, $7, $8, $9)
		ON CONFLICT (bap_id, transaction_id) DO UPDATE SET pickup_lat = $3, pickup_lng = $4, drop_lat = $5, drop_lng = $6,
			distance_km = $7, fee = $8, expires_at = $9`,
		c.BapID, c.TransactionID, t.pickup.Lat, t.pickup.Lng, t.drop.Lat, t.drop.Lng, t.distanceKm, t.fee, s.now().Add(quoteTTL)); err != nil {
		return nil, err
	}
	first["tags"] = []any{map[string]any{"code": "rider_check", "list": []any{
		map[string]string{"code": "inline_check_for_rider", "value": "yes"},
	}}}
	complete(raw, first)
	if prepaid(raw) {
		balance, open, err := s.walletBalance(ctx, c.BapID)
		if err != nil {
			return nil, err
		}
		if !open {
			return nil, refuse(codeBadRequest, "payment on order needs a wallet with us")
		}
		payment := object(raw, "payment")
		payment["collected_by"], payment["tags"] = "BPP", walletTags(balance)
	}
	raw["quote"] = s.quote(t.fee)
	raw["cancellation_terms"] = cancellationTerms(t.fee)
	raw["tags"] = []any{s.terms()}
	return map[string]any{"order": raw}, nil
}

func (s *Service) confirm(ctx context.Context, env envelope) (map[string]any, error) {
	raw, first, o, err := rawOrder(env)
	if err != nil {
		return nil, err
	}
	c := env.Context
	if o.ID == "" {
		return nil, refuse(codeInvalidOrder, "order.id is required")
	}

	// A repeated confirm returns the order already created.
	existing, err := s.load(ctx, "bap_id = $1 AND order_id = $2", c.BapID, o.ID)
	if err != nil {
		return nil, err
	}
	if existing != nil {
		return s.render(ctx, existing)
	}

	var quoted, distance float64
	var from, to geo.Point
	var expires time.Time
	err = s.pool.QueryRow(ctx, `
		SELECT fee::float8, distance_km::float8, pickup_lat::float8, pickup_lng::float8, drop_lat::float8, drop_lng::float8, expires_at
		FROM logistics_quotes WHERE bap_id = $1 AND transaction_id = $2`, c.BapID, c.TransactionID).
		Scan(&quoted, &distance, &from.Lat, &from.Lng, &to.Lat, &to.Lng, &expires)
	if db.IsNoRows(err) || (err == nil && expires.Before(s.now())) {
		return nil, refuse(codeInvalidOrder, "there is no live quote for this transaction")
	}
	if err != nil {
		return nil, err
	}
	f := o.Fulfillments[0]
	pickup, err1 := parseGPS(f.Start.Location.GPS)
	drop, err2 := parseGPS(f.End.Location.GPS)
	if openDrop(f.Type) && f.End.Location.GPS == "" {
		drop, err2 = pickup, nil // FIFO orders name no drop; the quote priced the pickup alone
	}
	if err1 != nil || err2 != nil || geo.DistanceKm(pickup, from) > 0.1 || geo.DistanceKm(drop, to) > 0.1 ||
		normalisePrice(o.Quote.Price.Value) != inr(quoted).Value {
		return nil, refuse(codeInvalidOrder, "order does not match the quote")
	}
	if tagValue(f.Tags, "state", "ready_to_ship") == "" {
		return nil, refuse(codeConditionsUnmet, "ready_to_ship is required")
	}
	free, err := s.riderFree(ctx, pickup, drop)
	if err != nil {
		return nil, err
	}
	if !free {
		return nil, refuse(codeNoRider, "no rider is available")
	}

	now := s.now().UTC()
	window := func(from, to int) map[string]string {
		return map[string]string{"start": stamp(now.Add(time.Duration(from) * time.Minute)), "end": stamp(now.Add(time.Duration(to) * time.Minute))}
	}
	first["tracking"] = true
	if start, ok := first["start"].(map[string]any); ok {
		start["time"] = map[string]any{"duration": "PT15M", "range": window(0, pickupMinutes)}
	}
	if end, ok := first["end"].(map[string]any); ok {
		end["time"] = map[string]any{"range": window(pickupMinutes, tatMinutes)}
	}
	raw["cancellation_terms"] = cancellationTerms(quoted)
	complete(raw, first)
	fill(raw, "created_at", stamp(now))

	document, err := json.Marshal(raw)
	if err != nil {
		return nil, err
	}
	token, err := newToken()
	if err != nil {
		return nil, err
	}
	var id string
	err = db.InTx(ctx, s.pool, func(tx pgx.Tx) error {
		if err := tx.QueryRow(ctx, `
		INSERT INTO logistics_orders (bap_id, bap_uri, order_id, transaction_id, city, fee, distance_km,
			pickup_lat, pickup_lng, drop_lat, drop_lng, pickup_code, drop_code, ready, track_token, document, return_to_origin)
		VALUES ($1, $2, $3, $4, $5, $6, $7, $8, $9, $10, $11, $12, $13, $14, $15, $16, $17)
		ON CONFLICT (bap_id, order_id) DO UPDATE SET updated_at = now() RETURNING id::text`,
			c.BapID, c.BapURI, o.ID, c.TransactionID, c.City, quoted, distance, pickup.Lat, pickup.Lng, drop.Lat, drop.Lng,
			handoverCode(f.Start.Instructions.ShortDesc), handoverCode(f.End.Instructions.ShortDesc),
			tagValue(f.Tags, "state", "ready_to_ship") == "yes", token, document,
			tagValue(f.Tags, "rto_action", "return_to_origin") != "no").Scan(&id); err != nil {
			return err
		}
		if !prepaid(raw) {
			return nil
		}
		// Pay from the wallet in the same transaction, so an unpaid order is never stored.
		left, err := debit(ctx, tx, c.BapID, id, quoted)
		if err != nil {
			return err
		}
		payment := object(raw, "payment")
		payment["collected_by"], payment["status"], payment["tags"] = "BPP", paymentPaid, walletTags(left)
		payment["params"] = map[string]string{"currency": "INR", "amount": inr(quoted).Value, "transaction_id": "WAL-" + id}
		paid, err := json.Marshal(raw)
		if err != nil {
			return err
		}
		_, err = tx.Exec(ctx, `UPDATE logistics_orders SET document = $2 WHERE id = $1`, id, paid)
		return err
	})
	if err != nil {
		return nil, err
	}
	if err := s.queue.Enqueue(ctx, jobExpire, orderJob{ID: id}, jobs.Options{RunAt: time.Now().Add(assignWithin)}); err != nil {
		return nil, err
	}
	s.offer(ctx, id, pickup)
	created, err := s.load(ctx, "id = $1", id)
	if err != nil {
		return nil, err
	}
	return s.render(ctx, created)
}

// fulfilmentType echoes a FIFO request's type and otherwise answers with a plain delivery.
// providerTags confirms to a buyer asking for cash on delivery that this provider collects it.
func providerTags(cod bool) []any {
	if !cod {
		return nil
	}
	return []any{map[string]any{"code": "special_req", "list": []any{map[string]string{"code": "cod_order", "value": "yes"}}}}
}

// lspFeatures declares the optional network features this search asked for, by their ONDC codes.
func lspFeatures(cod, onOrder bool) []any {
	var list []any
	if cod {
		list = append(list, map[string]string{"code": "008", "value": "yes"}) // cash on delivery
	}
	if onOrder {
		list = append(list, map[string]string{"code": "00D", "value": "yes"}) // prepaid
	}
	if list == nil {
		return nil
	}
	return []any{map[string]any{"code": "lsp_features", "list": list}}
}

// openDrop reports whether an order of this fulfillment type may be booked before its drop is known.
func openDrop(kind string) bool {
	return strings.EqualFold(kind, "FIFO") || strings.EqualFold(kind, "Batch")
}

func fulfilmentType(asked string) string {
	for _, kind := range []string{"FIFO", "Batch"} {
		if strings.EqualFold(asked, kind) {
			return kind
		}
	}
	return "Delivery"
}
