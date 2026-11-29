package ondc

import (
	"encoding/json"
	"fmt"
	"strconv"
	"strings"
	"time"

	"github.com/omni/ride/internal/platform/geo"
)

// Every protocol constant that the ONDC mobility spec defines lives here so a spec revision touches one place.
const (
	ackStatus  = "ACK"
	nackStatus = "NACK"

	errTypeContext = "CONTEXT-ERROR"
	errTypeDomain  = "DOMAIN-ERROR"
	errTypeCore    = "CORE-ERROR"

	errCodeInvalidSignature = "10001"
	errCodeBadRequest       = "10000"
	errCodeNotFound         = "27001"
	errCodeQuoteExpired     = "30004"
	errCodeInternal         = "23001"

	orderActive    = "ACTIVE"
	orderComplete  = "COMPLETE"
	orderCancelled = "CANCELLED"

	fulfillmentAssigned       = "RIDE_ASSIGNED"
	fulfillmentEnrouteToStart = "RIDE_ENROUTE_PICKUP"
	fulfillmentArrived        = "RIDE_ARRIVED_PICKUP"
	fulfillmentStarted        = "RIDE_STARTED"
	fulfillmentEnded          = "RIDE_ENDED"
	fulfillmentCancelled      = "RIDE_CANCELLED"

	paymentNotPaid = "NOT-PAID"
	paymentPaid    = "PAID"

	defaultTTL = "PT30S"
)

var actions = []string{"search", "select", "init", "confirm", "status", "track", "cancel", "update", "rating", "support"}

// vehicleCategories maps this platform's ride types to the network's vehicle categories.
var vehicleCategories = map[string]string{
	"auto": "AUTO_RICKSHAW",
	"bike": "TWO_WHEELER",
}

// offeredRideTypes are the ride types exposed to the network, in catalogue order.
var offeredRideTypes = []string{"auto", "bike"}

type Context struct {
	Domain        string `json:"domain"`
	Action        string `json:"action"`
	Version       string `json:"version,omitempty"`
	CoreVersion   string `json:"core_version,omitempty"`
	BapID         string `json:"bap_id"`
	BapURI        string `json:"bap_uri"`
	BppID         string `json:"bpp_id,omitempty"`
	BppURI        string `json:"bpp_uri,omitempty"`
	TransactionID string `json:"transaction_id"`
	MessageID     string `json:"message_id"`
	Timestamp     string `json:"timestamp"`
	TTL           string `json:"ttl,omitempty"`
	Location      struct {
		City struct {
			Code string `json:"code"`
		} `json:"city"`
		Country struct {
			Code string `json:"code"`
		} `json:"country"`
	} `json:"location"`
	City    string `json:"city,omitempty"`
	Country string `json:"country,omitempty"`
}

func (c *Context) Validate(action, domain string) error {
	switch {
	case c.Domain != domain:
		return fmt.Errorf("unsupported domain %q", c.Domain)
	case c.Action != action:
		return fmt.Errorf("context.action %q does not match the endpoint", c.Action)
	case c.BapID == "" || c.BapURI == "":
		return fmt.Errorf("bap_id and bap_uri are required")
	case c.TransactionID == "" || c.MessageID == "":
		return fmt.Errorf("transaction_id and message_id are required")
	}
	return nil
}

// Fresh reports whether the context timestamp is within its ttl of now.
func (c *Context) Fresh(now time.Time) bool {
	ts, err := time.Parse(time.RFC3339Nano, c.Timestamp)
	if err != nil {
		return false
	}
	ttl := parseISODuration(c.TTL, 30*time.Second)
	return ts.Before(now.Add(ttl)) && now.Before(ts.Add(ttl*10))
}

// parseISODuration reads the PT30S / PT5M / PT1H forms the protocol uses.
func parseISODuration(s string, fallback time.Duration) time.Duration {
	rest, ok := strings.CutPrefix(strings.ToUpper(s), "PT")
	if !ok || rest == "" {
		return fallback
	}
	var total time.Duration
	num := ""
	for _, r := range rest {
		switch {
		case r >= '0' && r <= '9':
			num += string(r)
		case r == 'H' || r == 'M' || r == 'S':
			n, err := strconv.Atoi(num)
			if err != nil {
				return fallback
			}
			unit := map[rune]time.Duration{'H': time.Hour, 'M': time.Minute, 'S': time.Second}[r]
			total += time.Duration(n) * unit
			num = ""
		default:
			return fallback
		}
	}
	if total == 0 {
		return fallback
	}
	return total
}

type Envelope struct {
	Context Context         `json:"context"`
	Message json.RawMessage `json:"message"`
}

type Stop struct {
	Type     string `json:"type"`
	Location struct {
		GPS     string `json:"gps"`
		Address string `json:"address,omitempty"`
		Name    string `json:"name,omitempty"`
	} `json:"location"`
	Authorization *struct {
		Type  string `json:"type"`
		Token string `json:"token"`
	} `json:"authorization,omitempty"`
}

type Fulfillment struct {
	ID       string `json:"id"`
	Stops    []Stop `json:"stops"`
	Customer struct {
		Person struct {
			Name string `json:"name"`
		} `json:"person"`
		Contact struct {
			Phone string `json:"phone"`
		} `json:"contact"`
	} `json:"customer"`
}

type Item struct {
	ID             string   `json:"id"`
	FulfillmentIDs []string `json:"fulfillment_ids"`
}

type OrderIn struct {
	ID       string `json:"id"`
	Provider struct {
		ID string `json:"id"`
	} `json:"provider"`
	Items        []Item        `json:"items"`
	Fulfillments []Fulfillment `json:"fulfillments"`
	Billing      struct {
		Name  string `json:"name"`
		Phone string `json:"phone"`
	} `json:"billing"`
}

type searchMessage struct {
	Intent struct {
		Fulfillment struct {
			Stops []Stop `json:"stops"`
		} `json:"fulfillment"`
	} `json:"intent"`
}

type orderMessage struct {
	Order OrderIn `json:"order"`
}

type orderIDMessage struct {
	OrderID              string `json:"order_id"`
	CancellationReasonID string `json:"cancellation_reason_id"`
	Descriptor           struct {
		Name      string `json:"name"`
		ShortDesc string `json:"short_desc"`
	} `json:"descriptor"`
}

type ratingMessage struct {
	Ratings []struct {
		ID    string `json:"id"`
		Value string `json:"value"`
	} `json:"ratings"`
}

type supportMessage struct {
	Support struct {
		OrderID string `json:"order_id"`
		RefID   string `json:"ref_id"`
	} `json:"support"`
}

// ParseGPS reads the protocol's "lat,lng" string.
func ParseGPS(s string) (geo.Point, bool) {
	latS, lngS, ok := strings.Cut(strings.TrimSpace(s), ",")
	if !ok {
		return geo.Point{}, false
	}
	lat, err1 := strconv.ParseFloat(strings.TrimSpace(latS), 64)
	lng, err2 := strconv.ParseFloat(strings.TrimSpace(lngS), 64)
	if err1 != nil || err2 != nil || lat < -90 || lat > 90 || lng < -180 || lng > 180 {
		return geo.Point{}, false
	}
	return geo.Point{Lat: lat, Lng: lng}, true
}

func FormatGPS(lat, lng float64) string { return fmt.Sprintf("%v,%v", lat, lng) }

// endpoints extracts the pickup and drop from a list of stops.
func endpoints(stops []Stop) (start, end Stop, ok bool) {
	var haveStart, haveEnd bool
	for _, s := range stops {
		switch strings.ToUpper(s.Type) {
		case "START":
			start, haveStart = s, true
		case "END":
			end, haveEnd = s, true
		}
	}
	return start, end, haveStart && haveEnd
}

func ack() map[string]any {
	return map[string]any{"message": map[string]any{"ack": map[string]string{"status": ackStatus}}}
}

func nack(errType, code, message string) map[string]any {
	return map[string]any{
		"message": map[string]any{"ack": map[string]string{"status": nackStatus}},
		"error":   map[string]string{"type": errType, "code": code, "message": message},
	}
}

func money(v float64) map[string]string {
	return map[string]string{"currency": "INR", "value": strconv.FormatFloat(v, 'f', 2, 64)}
}
