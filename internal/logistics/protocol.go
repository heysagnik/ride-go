package logistics

import (
	"fmt"
	"strconv"
	"strings"

	"github.com/omni/ride/internal/platform/geo"
)

const (
	domain      = "ONDC:LOG10"
	coreVersion = "1.2.5"

	categoryImmediate = "Immediate Delivery"
	categoryExpress   = "Express Delivery"
	categoryStandard  = "Standard Delivery"
	// categoryInstant is quick commerce: riders booked in a batch for a store's orders.
	categoryInstant = "Instant Delivery"

	providerID    = "P1"
	itemForward   = "I1"
	itemReturn    = "I2"
	fulfillForth  = "1"
	fulfillReturn = "2"

	codeBadRequest      = "65001"
	codePickupUnserved  = "60001"
	codeDropUnserved    = "60002"
	codeNoRider         = "60004"
	codeTooHeavy        = "60008"
	codeConditionsUnmet = "65005"
	codeInvalidOrder    = "66002"
	codeNotFound        = "66004"
	codeCannotCancel    = "60009"
	reasonNoRider       = "101"
	reasonBuyerNotFound = "126"
	reasonBuyerRefused  = "127"
	reasonWrongAddress  = "128"
	reasonCannotDeliver = "130"
	// reasonPickupFailed: the rider could not collect the parcel (not ready, or the store closed).
	reasonPickupFailed = "106"
)

type requestContext struct {
	Domain        string `json:"domain"`
	Country       string `json:"country"`
	City          string `json:"city"`
	Action        string `json:"action"`
	CoreVersion   string `json:"core_version"`
	BapID         string `json:"bap_id"`
	BapURI        string `json:"bap_uri"`
	BppID         string `json:"bpp_id,omitempty"`
	BppURI        string `json:"bpp_uri,omitempty"`
	TransactionID string `json:"transaction_id"`
	MessageID     string `json:"message_id"`
	Timestamp     string `json:"timestamp"`
	TTL           string `json:"ttl,omitempty"`
}

type location struct {
	GPS string `json:"gps"`
}

type instructions struct {
	ShortDesc string `json:"short_desc"`
}

type stop struct {
	Location     location     `json:"location"`
	Instructions instructions `json:"instructions"`
}

type tag struct {
	Code string `json:"code"`
	List []struct {
		Code  string `json:"code"`
		Value string `json:"value"`
	} `json:"list"`
}

type fulfillment struct {
	ID    string `json:"id"`
	Type  string `json:"type"`
	Start stop   `json:"start"`
	End   stop   `json:"end"`
	Tags  []tag  `json:"tags"`
}

type measure struct {
	Unit  string  `json:"unit"`
	Value float64 `json:"value"`
}

func (m measure) kilograms() float64 {
	if strings.EqualFold(m.Unit, "gram") {
		return m.Value / 1000
	}
	return m.Value
}

type searchMessage struct {
	Intent struct {
		Category struct {
			ID string `json:"id"`
		} `json:"category"`
		Fulfillment fulfillment `json:"fulfillment"`
		Payment     struct {
			Type       string `json:"type"`
			Collection string `json:"@ondc/org/collection_amount"`
		} `json:"payment"`
		Payload struct {
			Weight    measure `json:"weight"`
			Dangerous bool    `json:"dangerous_goods"`
		} `json:"@ondc/org/payload_details"`
	} `json:"intent"`
}

type money struct {
	Currency string `json:"currency"`
	Value    string `json:"value"`
}

type order struct {
	ID    string `json:"id"`
	Items []struct {
		ID string `json:"id"`
	} `json:"items"`
	Fulfillments []fulfillment `json:"fulfillments"`
	Quote        struct {
		Price money `json:"price"`
	} `json:"quote"`
}

type orderMessage struct {
	Order order `json:"order"`
}

type orderRef struct {
	OrderID  string `json:"order_id"`
	ReasonID string `json:"cancellation_reason_id"`
}

// handoverCode reads a static pickup or delivery code; free-text instructions are not codes.
func handoverCode(s string) string {
	s = strings.TrimSpace(s)
	if len(s) < 4 || len(s) > 6 || strings.Trim(s, "0123456789") != "" {
		return ""
	}
	return s
}

func inr(v float64) money { return money{Currency: "INR", Value: strconv.FormatFloat(v, 'f', 2, 64)} }

// normalisePrice renders a buyer's price the way quotes are written, so "30" and "30.0" match "30.00".
func normalisePrice(s string) string {
	v, err := strconv.ParseFloat(s, 64)
	if err != nil {
		return ""
	}
	return inr(v).Value
}

func formatGPS(lat, lng float64) string { return fmt.Sprintf("%.6f,%.6f", lat, lng) }

func parseGPS(s string) (geo.Point, error) {
	lat, lng, ok := strings.Cut(s, ",")
	a, err1 := strconv.ParseFloat(strings.TrimSpace(lat), 64)
	b, err2 := strconv.ParseFloat(strings.TrimSpace(lng), 64)
	if !ok || err1 != nil || err2 != nil || a < -90 || a > 90 || b < -180 || b > 180 {
		return geo.Point{}, fmt.Errorf("invalid gps %q", s)
	}
	return geo.Point{Lat: a, Lng: b}, nil
}

func tagValue(tags []tag, code, key string) string {
	for _, t := range tags {
		if t.Code != code {
			continue
		}
		for _, e := range t.List {
			if e.Code == key {
				return e.Value
			}
		}
	}
	return ""
}
