package maps

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"sort"
	"time"

	"github.com/omni/ride/internal/platform/breaker"
	"github.com/omni/ride/internal/platform/cache"
	"github.com/omni/ride/internal/platform/geo"
)

const baseURL = "https://maps.googleapis.com/maps/api"

var ErrNotConfigured = errors.New("google maps is not configured")

type Client struct {
	key     string
	http    *http.Client
	breaker *breaker.Breaker
	cache   *cache.Cache
}

func New(key string, c *cache.Cache) *Client {
	return &Client{
		key:     key,
		http:    &http.Client{Timeout: 5 * time.Second},
		breaker: breaker.New("google-maps", 5, 30*time.Second),
		cache:   c,
	}
}

func (c *Client) Configured() bool { return c.key != "" && c.key != "your_google_maps_key" }

// GetJSON calls a Maps endpoint through the circuit breaker. Query values must not include the key.
func (c *Client) GetJSON(ctx context.Context, path string, q url.Values, dst any) error {
	if !c.Configured() {
		return ErrNotConfigured
	}
	q.Set("key", c.key)
	return c.breaker.Do(func() error {
		req, err := http.NewRequestWithContext(ctx, http.MethodGet, baseURL+path+"?"+q.Encode(), nil)
		if err != nil {
			return err
		}
		resp, err := c.http.Do(req)
		if err != nil {
			return errors.New("maps request failed")
		}
		defer resp.Body.Close()
		return json.NewDecoder(resp.Body).Decode(dst)
	})
}

type Route struct {
	DistanceKm  float64
	DurationMin float64
}

type distanceMatrixReply struct {
	Status string `json:"status"`
	Rows   []struct {
		Elements []struct {
			Status   string                  `json:"status"`
			Distance struct{ Value float64 } `json:"distance"`
			Duration struct{ Value float64 } `json:"duration"`
		} `json:"elements"`
	} `json:"rows"`
}

func latLng(p geo.Point) string { return fmt.Sprintf("%v,%v", p.Lat, p.Lng) }

func routeCacheKey(a, b geo.Point) string {
	return fmt.Sprintf("route:%.5f,%.5f|%.5f,%.5f", a.Lat, a.Lng, b.Lat, b.Lng)
}

// Route returns driving distance and duration, falling back to a straight-line estimate when Maps is unavailable.
func (c *Client) Route(ctx context.Context, origin, dest geo.Point) Route {
	if !c.Configured() {
		return estimate(origin, dest)
	}
	key := routeCacheKey(origin, dest)
	var cached Route
	if hit, err := c.cache.GetJSON(ctx, key, &cached); err == nil && hit {
		return cached
	}

	var reply distanceMatrixReply
	err := c.GetJSON(ctx, "/distancematrix/json", url.Values{
		"origins":      {latLng(origin)},
		"destinations": {latLng(dest)},
	}, &reply)
	if err != nil || reply.Status != "OK" || len(reply.Rows) == 0 || len(reply.Rows[0].Elements) == 0 || reply.Rows[0].Elements[0].Status != "OK" {
		return estimate(origin, dest)
	}
	el := reply.Rows[0].Elements[0]
	route := Route{DistanceKm: el.Distance.Value / 1000, DurationMin: el.Duration.Value / 60}
	_ = c.cache.SetJSON(ctx, key, route, 60*time.Second)
	return route
}

func estimate(a, b geo.Point) Route {
	d, m := geo.RoadEstimate(a, b)
	return Route{DistanceKm: d, DurationMin: m}
}

type Eta struct {
	DurationMins        float64
	DistanceKm          float64
	TrafficDurationMins float64
}

type directionsReply struct {
	Status string `json:"status"`
	Routes []struct {
		Legs []struct {
			Distance          struct{ Value float64 } `json:"distance"`
			Duration          struct{ Value float64 } `json:"duration"`
			DurationInTraffic struct{ Value float64 } `json:"duration_in_traffic"`
		} `json:"legs"`
	} `json:"routes"`
}

func (c *Client) Eta(ctx context.Context, origin, dest geo.Point) Eta {
	fallback := func() Eta {
		d, m := geo.RoadEstimate(origin, dest)
		return Eta{DurationMins: m, DistanceKm: d}
	}
	if !c.Configured() {
		return fallback()
	}
	var reply directionsReply
	err := c.GetJSON(ctx, "/directions/json", url.Values{
		"origin":         {latLng(origin)},
		"destination":    {latLng(dest)},
		"departure_time": {"now"},
	}, &reply)
	if err != nil || reply.Status != "OK" || len(reply.Routes) == 0 || len(reply.Routes[0].Legs) == 0 {
		return fallback()
	}
	leg := reply.Routes[0].Legs[0]
	return Eta{
		DurationMins:        leg.Duration.Value / 60,
		DistanceKm:          leg.Distance.Value / 1000,
		TrafficDurationMins: leg.DurationInTraffic.Value / 60,
	}
}

type Detour struct {
	ExtraDistanceKm float64 `json:"extraDistanceKm"`
	ExtraTimeMins   float64 `json:"extraTimeMins"`
}

// Detour measures how much a pickup and drop add to a driver's route toward their own destination.
func (c *Client) Detour(ctx context.Context, origin, dest, pickup, drop geo.Point) (*Detour, error) {
	var base, withRide directionsReply
	if err := c.GetJSON(ctx, "/directions/json", url.Values{
		"origin": {latLng(origin)}, "destination": {latLng(dest)},
	}, &base); err != nil {
		return nil, err
	}
	if base.Status != "OK" || len(base.Routes) == 0 || len(base.Routes[0].Legs) == 0 {
		return nil, errors.New("no base route")
	}
	if err := c.GetJSON(ctx, "/directions/json", url.Values{
		"origin": {latLng(origin)}, "destination": {latLng(dest)},
		"waypoints": {latLng(pickup) + "|" + latLng(drop)},
	}, &withRide); err != nil {
		return nil, err
	}
	if withRide.Status != "OK" || len(withRide.Routes) == 0 {
		return nil, errors.New("no ride route")
	}

	var rideDist, rideDur float64
	for _, leg := range withRide.Routes[0].Legs {
		rideDist += leg.Distance.Value
		rideDur += leg.Duration.Value
	}
	b := base.Routes[0].Legs[0]
	return &Detour{
		ExtraDistanceKm: (rideDist - b.Distance.Value) / 1000,
		ExtraTimeMins:   (rideDur - b.Duration.Value) / 60,
	}, nil
}

type GeocodeResult struct {
	FormattedAddress  string   `json:"formatted_address"`
	Types             []string `json:"types"`
	PartialMatch      bool     `json:"partial_match"`
	AddressComponents []struct {
		LongName string   `json:"long_name"`
		Types    []string `json:"types"`
	} `json:"address_components"`
	Geometry struct {
		Location     geo.Point `json:"location"`
		LocationType string    `json:"location_type"`
	} `json:"geometry"`
}

type GeocodeReply struct {
	Status       string          `json:"status"`
	ErrorMessage string          `json:"error_message"`
	Results      []GeocodeResult `json:"results"`
}

func (c *Client) GeocodeRaw(ctx context.Context, address, components string, near *geo.Point) (*GeocodeReply, error) {
	q := url.Values{"address": {address}, "components": {components}}
	if near != nil {
		q.Set("bounds", fmt.Sprintf("%v,%v|%v,%v", near.Lat-0.5, near.Lng-0.5, near.Lat+0.5, near.Lng+0.5))
	}
	var reply GeocodeReply
	if err := c.GetJSON(ctx, "/geocode/json", q, &reply); err != nil {
		return nil, err
	}
	return &reply, nil
}

func (c *Client) Geocode(ctx context.Context, query string) *geo.Point {
	if len(query) < 3 {
		return nil
	}
	reply, err := c.GeocodeRaw(ctx, query, "country:in", nil)
	if err != nil || reply.Status != "OK" || len(reply.Results) == 0 {
		return nil
	}
	p := reply.Results[0].Geometry.Location
	return &p
}

type Suggestion struct {
	Description    string `json:"description"`
	PlaceID        string `json:"place_id"`
	MainText       string `json:"main_text"`
	SecondaryText  string `json:"secondary_text"`
	DistanceMeters *int   `json:"distance_meters,omitempty"`
}

type autocompleteReply struct {
	Status      string `json:"status"`
	Predictions []struct {
		Description          string `json:"description"`
		PlaceID              string `json:"place_id"`
		DistanceMeters       *int   `json:"distance_meters"`
		StructuredFormatting struct {
			MainText      string `json:"main_text"`
			SecondaryText string `json:"secondary_text"`
		} `json:"structured_formatting"`
	} `json:"predictions"`
}

func (c *Client) Autocomplete(ctx context.Context, input string, near *geo.Point) []Suggestion {
	if len(input) < 3 {
		return []Suggestion{}
	}
	base := url.Values{"input": {input}, "components": {"country:in"}}
	var reply autocompleteReply

	query := func(extra url.Values) bool {
		q := url.Values{}
		for k, v := range base {
			q[k] = v
		}
		for k, v := range extra {
			q[k] = v
		}
		reply = autocompleteReply{}
		return c.GetJSON(ctx, "/place/autocomplete/json", q, &reply) == nil && reply.Status == "OK" && len(reply.Predictions) > 0
	}

	switch {
	case near != nil:
		loc := latLng(*near)
		strict := url.Values{"location": {loc}, "radius": {"50000"}, "strictbounds": {"true"}, "origin": {loc}}
		if !query(strict) {
			query(url.Values{"location": {loc}, "radius": {"50000"}, "origin": {loc}})
		}
	default:
		query(nil)
	}

	out := make([]Suggestion, 0, len(reply.Predictions))
	if reply.Status != "OK" {
		return out
	}
	for _, p := range reply.Predictions {
		main := p.StructuredFormatting.MainText
		if main == "" {
			main = p.Description
		}
		out = append(out, Suggestion{
			Description: p.Description, PlaceID: p.PlaceID, MainText: main,
			SecondaryText: p.StructuredFormatting.SecondaryText, DistanceMeters: p.DistanceMeters,
		})
	}
	sort.SliceStable(out, func(i, j int) bool {
		a, b := out[i].DistanceMeters, out[j].DistanceMeters
		switch {
		case a != nil && b != nil:
			return *a < *b
		case a != nil:
			return true
		default:
			return false
		}
	})
	return out
}
