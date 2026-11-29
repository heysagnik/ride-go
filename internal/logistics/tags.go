package logistics

import "slices"

// Fulfillment tags the contract allows on each callback. Callbacks not listed keep every tag.
var sharedTags = []string{
	"linked_provider", "linked_order", "linked_order_item", "cod_settlement_detail", "rto_verification",
	"shipping_label", "fulfill_request", "fulfill_response", "ebn", "linked_order_diff", "linked_order_diff_proof",
	"special_req", "linked_package",
}

var allowedTags = map[string][]string{
	"on_update": append([]string{"rider_details", "fulfillment_delay", "fulfillment_proof", "tracking", "motorable distance"}, sharedTags...),
	"on_status": append([]string{
		"tracking", "cod_collection_detail", "rider_details", "rto_event", "reverseqc_input", "reverseqc_output",
		"precancel_state", "fulfillment_delay", "fulfillment_proof", "motorable distance",
	}, sharedTags...),
	"on_cancel": append([]string{"igm_request", "precancel_state", "cod_collection_detail", "rto_event"}, sharedTags...),
}

// trimTags drops the fulfillment tags a callback may not carry, such as the buyer's ready_to_ship.
func trimTags(message map[string]any, action string) {
	allowed, limited := allowedTags[action]
	order, ok := message["order"].(map[string]any)
	if !limited || !ok {
		return
	}
	fulfillments, _ := order["fulfillments"].([]any)
	for _, entry := range fulfillments {
		f, ok := entry.(map[string]any)
		if !ok {
			continue
		}
		tags, _ := f["tags"].([]any)
		var kept []any
		for _, t := range tags {
			if tag, ok := t.(map[string]any); ok {
				if code, _ := tag["code"].(string); slices.Contains(allowed, code) {
					kept = append(kept, tag)
				}
			}
		}
		if kept == nil {
			delete(f, "tags")
		} else {
			f["tags"] = kept
		}
	}
}
