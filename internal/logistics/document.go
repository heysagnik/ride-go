package logistics

import (
	"context"
	"log/slog"
	"strings"
	"time"
)

const pickupLocationID = "L1"

func stamp(t time.Time) string { return t.UTC().Format("2006-01-02T15:04:05.000Z") }

// object returns parent[key] as a map, creating it if the buyer did not send one.
func object(parent map[string]any, key string) map[string]any {
	child, ok := parent[key].(map[string]any)
	if !ok {
		child = map[string]any{}
		parent[key] = child
	}
	return child
}

func fill(m map[string]any, key string, value any) {
	if v, ok := m[key]; !ok || v == nil || v == "" {
		m[key] = value
	}
}

// complete adds what the contract requires of an order and a buyer may leave out.
func complete(order, first map[string]any) {
	fill(object(order, "provider"), "id", providerID)
	fill(object(object(first, "start"), "location"), "id", pickupLocationID)
	fill(object(order, "payment"), "collected_by", "BPP")
	// A FIFO or batch order may name no drop yet; until the buyer gives one, the pickup stands in for it.
	// A batch booking may come with an unnamed fulfillment and items not linked to it.
	if id, _ := first["id"].(string); id == "" {
		first["id"] = fulfillForth
	}
	items, _ := order["items"].([]any)
	for _, entry := range items {
		if item, ok := entry.(map[string]any); ok && (item["fulfillment_id"] == nil || item["fulfillment_id"] == "") && item["fulfillment_ids"] == nil {
			item["fulfillment_id"] = first["id"]
		}
	}
	t, _ := first["type"].(string)
	// A batch booking becomes ordinary deliveries once confirmed: the network reads the drop from Delivery fulfillments.
	if strings.EqualFold(t, "Batch") {
		first["type"] = "Delivery"
	}
	if openDrop(t) {
		end := object(first, "end")
		if loc := object(end, "location"); loc["gps"] == nil || loc["gps"] == "" {
			end["location"] = object(first, "start")["location"]
			if c, ok := object(first, "start")["contact"]; ok {
				fill(end, "contact", c)
			}
		}
	}
}

// annotate adds what depends on how far the order has got.
func (s *Service) annotate(order, first map[string]any, r *record) {
	complete(order, first)
	// A prepaid order was marked paid when it was confirmed; every other kind is settled later.
	if !prepaid(order) {
		object(order, "payment")["status"] = "NOT-PAID"
	}

	items, _ := order["items"].([]any)
	for _, entry := range items {
		if item, ok := entry.(map[string]any); ok {
			fill(item, "category_id", categoryImmediate)
			item["time"] = tat(r.created)
		}
	}
	for _, end := range []string{"start", "end"} {
		stop := object(first, end)
		if address, ok := object(stop, "location")["address"].(map[string]any); ok {
			fill(object(stop, "person"), "name", address["name"])
		}
	}

	at := func(stop map[string]any, t *time.Time) {
		if t != nil {
			object(stop, "time")["timestamp"] = stamp(*t)
		}
	}
	at(object(first, "start"), r.pickedUpAt)
	at(object(first, "end"), r.deliveredAt)
}

// returnLeg is the second fulfillment that carries goods back to the sender.
func returnLeg(r *record) map[string]any {
	leg := map[string]any{"id": fulfillReturn, "type": "RTO", "state": map[string]any{"descriptor": map[string]string{"code": r.state}}}
	if r.returnStartedAt != nil {
		leg["start"] = map[string]any{"time": map[string]string{"timestamp": stamp(*r.returnStartedAt)}}
	}
	if r.returnedAt != nil {
		leg["end"] = map[string]any{"time": map[string]string{"timestamp": stamp(*r.returnedAt)}}
	}
	return leg
}

func returnEvent(r *record) map[string]any {
	entry := func(code, value string) map[string]string { return map[string]string{"code": code, "value": value} }
	list := []any{entry("retry_count", "0"), entry("rto_id", fulfillReturn)}
	if r.reason != nil {
		list = append(list, entry("cancellation_reason_id", *r.reason))
	}
	if r.cancelledBy != nil {
		list = append(list, entry("cancelled_by", *r.cancelledBy))
	}
	return map[string]any{"code": "rto_event", "list": list}
}

var timeColumns = map[string]string{
	statePickedUp:  "picked_up_at",
	stateDelivered: "delivered_at",
	stateReturning: "return_started_at",
	stateReturned:  "returned_at",
	stateDisposed:  "returned_at",
}

// recordTime notes when the order reached a state the buyer must be given a time for.
func (s *Service) recordTime(ctx context.Context, id, state string) {
	column, ok := timeColumns[state]
	if !ok {
		return
	}
	if _, err := s.pool.Exec(ctx, "UPDATE logistics_orders SET "+column+" = now() WHERE id = $1", id); err != nil {
		slog.Error("record delivery time", "order", id, "state", state, "err", err)
	}
}
