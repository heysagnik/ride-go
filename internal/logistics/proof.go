package logistics

import (
	"context"
	"encoding/json"
	"log/slog"
	"net/url"
	"path"
	"strings"
)

// Proof of delivery: the rider's photo at pickup and at the drop, passed to the buyer as a
// fulfillment_proof tag.
type proof struct {
	URL        string `json:"url"`
	ReceivedBy string `json:"receivedBy,omitempty"`
}

// proofType is the image type of a usable proof link, or "".
func proofType(link string) string {
	u, err := url.Parse(link)
	if err != nil || u.Scheme != "https" || u.Host == "" || len(link) > 500 {
		return ""
	}
	switch ext := strings.TrimPrefix(strings.ToLower(path.Ext(u.Path)), "."); ext {
	case "jpg", "jpeg", "png", "webp":
		return ext
	}
	return ""
}

func (s *Service) saveProof(ctx context.Context, orderID string, body advanceBody) bool {
	column := "pickup_proof"
	if body.State == stateDelivered {
		column = "delivery_proof"
	}
	raw, err := json.Marshal(proof{URL: body.ProofURL, ReceivedBy: body.ReceivedBy})
	if err == nil {
		_, err = s.pool.Exec(ctx, "UPDATE logistics_orders SET "+column+" = $2 WHERE id = $1", orderID, raw)
	}
	if err != nil {
		slog.Error("save delivery proof", "order", orderID, "err", err)
	}
	return err == nil
}

// addProofs puts the photos taken so far on the fulfillment.
func addProofs(first map[string]any, r *record) {
	for _, p := range []struct {
		state string
		raw   []byte
	}{{statePickedUp, r.pickupProof}, {stateDelivered, r.deliveryProof}} {
		var saved proof
		if len(p.raw) == 0 || json.Unmarshal(p.raw, &saved) != nil {
			continue
		}
		entry := func(code, value string) any { return map[string]string{"code": code, "value": value} }
		list := []any{entry("state", p.state), entry("type", proofType(saved.URL)), entry("url", saved.URL)}
		if saved.ReceivedBy != "" {
			list = append(list, entry("received_by", saved.ReceivedBy))
		}
		tags, _ := first["tags"].([]any)
		first["tags"] = append(tags, map[string]any{"code": "fulfillment_proof", "list": list})
	}
}
