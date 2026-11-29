package routeplan

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"log/slog"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/omni/ride/internal/platform/cache"
	"github.com/omni/ride/internal/platform/geo"
	"github.com/omni/ride/internal/platform/maps"
)

type Resolved struct {
	Point            *geo.Point `json:"point"`
	Confidence       Confidence `json:"confidence"`
	FormattedAddress string     `json:"formattedAddress"`
	Precise          bool       `json:"precise"`
	Problem          string     `json:"problem,omitempty"`
}

var notFound = Resolved{Confidence: ConfNone}

const dropCacheTTL = 24 * time.Hour

type lookupError struct{ status string }

func (e *lookupError) Error() string { return "Google Maps lookup failed: " + e.status }

type Resolver struct {
	maps  *maps.Client
	cache *cache.Cache
}

func NewResolver(m *maps.Client, c *cache.Cache) *Resolver { return &Resolver{maps: m, cache: c} }

// cacheKey is a hash so no address text sits in Redis keys.
func cacheKey(query string, near *geo.Point) string {
	n := ""
	if near != nil {
		n = fmt.Sprintf("%.1f,%.1f", near.Lat, near.Lng)
	}
	sum := sha256.Sum256([]byte(strings.ToLower(query) + "|" + n))
	return "route:resolve:v3:drop:" + hex.EncodeToString(sum[:])[:32]
}

func (r *Resolver) geocodeRequest(ctx context.Context, query, components string, near *geo.Point) (*maps.GeocodeReply, error) {
	reply, err := r.maps.GeocodeRaw(ctx, query, components, near)
	if err != nil {
		return nil, err
	}
	// "No results" is an answer. Anything else (REQUEST_DENIED, OVER_QUERY_LIMIT) is a fault to surface.
	if reply.Status != "" && reply.Status != "OK" && reply.Status != "ZERO_RESULTS" {
		slog.Error("geocoding refused by Google", "status", reply.Status, "message", reply.ErrorMessage)
		return nil, &lookupError{status: reply.Status}
	}
	return reply, nil
}

// geocode restricts the search to the pincode first when one is known: Indian locality names repeat across a city.
func (r *Resolver) geocode(ctx context.Context, query, pincode string, near *geo.Point, strict bool) (Resolved, error) {
	var reply *maps.GeocodeReply
	if pincode != "" && strict {
		res, err := r.geocodeRequest(ctx, query, "country:IN|postal_code:"+pincode, near)
		if err != nil {
			return notFound, err
		}
		if res.Status == "OK" && len(res.Results) > 0 {
			reply = res
		}
	}
	if reply == nil {
		res, err := r.geocodeRequest(ctx, query, "country:IN", near)
		if err != nil {
			return notFound, err
		}
		reply = res
	}
	if reply.Status != "OK" || len(reply.Results) == 0 {
		return notFound, nil
	}
	return toResolved(reply.Results[0], pincode, near), nil
}

func (r *Resolver) geocodeWithFallback(ctx context.Context, query, pincode string, near *geo.Point) (Resolved, error) {
	full, err := r.geocode(ctx, query, pincode, near, true)
	if err != nil || full.Point != nil {
		return full, err
	}
	coarse := SimplifyAddress(query)
	if coarse == "" || coarse == query {
		return full, nil
	}
	area, err := r.geocode(ctx, coarse, pincode, near, true)
	if err != nil {
		return full, err
	}
	if area.Point != nil {
		// Without the house number this can only ever be "roughly here".
		area.Confidence = capConfidence(area.Confidence, ConfLow)
		return area, nil
	}
	return full, nil
}

func toResolved(best maps.GeocodeResult, pincode string, near *geo.Point) Resolved {
	point := best.Geometry.Location
	conf := ScoreGeocode(best, pincode, near)

	// A doubtful match far from the rider, often the wrong pincode, would bend the whole route.
	if conf == ConfLow && near != nil && geo.DistanceKm(*near, point) > maxStopKm {
		return Resolved{Confidence: ConfNone, FormattedAddress: best.FormattedAddress}
	}
	return Resolved{Point: &point, Confidence: conf, FormattedAddress: best.FormattedAddress, Precise: hasAny(best.Types, preciseTypes)}
}

// namedMatch upgrades a precise result whose address repeats the building name we asked for.
func namedMatch(res Resolved, name string) Resolved {
	if res.Point == nil || !res.Precise || name == "" || res.FormattedAddress == "" {
		return res
	}
	if len(strings.Fields(name)) < 2 || NameOverlap(name, res.FormattedAddress) < 0.66 {
		return res
	}
	res.Confidence = ConfHigh
	return res
}

func pickBest(results []Resolved) (Resolved, bool) {
	var best Resolved
	found := false
	for _, r := range results {
		if r.Point == nil {
			continue
		}
		if !found || rank(r.Confidence) > rank(best.Confidence) {
			best, found = r, true
		}
	}
	return best, found
}

// bestDrop tries the address as shown, then without the flat number, then the building name with the area.
func (r *Resolver) bestDrop(ctx context.Context, place ParsedPlace, near *geo.Point) Resolved {
	v := DropQueryVariants(place)
	pincode := str(place.Pincode)

	seen := map[string]bool{}
	fresh := func(q string) string {
		key := strings.ToLower(q)
		if q == "" || seen[key] {
			return ""
		}
		seen[key] = true
		return q
	}
	rawQ, unitQ, plainQ := fresh(v.Raw), fresh(v.WithUnit), fresh(v.WithoutUnit)

	var mu sync.Mutex
	var problems []string
	safe := func(run func() (Resolved, error)) Resolved {
		res, err := run()
		if err != nil {
			mu.Lock()
			if le, ok := err.(*lookupError); ok {
				problems = append(problems, le.status)
			} else {
				problems = append(problems, "LOOKUP_FAILED")
			}
			mu.Unlock()
			return notFound
		}
		return res
	}

	first := make([]Resolved, 3)
	var wg sync.WaitGroup
	run := func(i int, q string, fn func() (Resolved, error)) {
		if q == "" {
			first[i] = notFound
			return
		}
		wg.Go(func() { first[i] = namedMatch(safe(fn), v.Name) })
	}
	run(0, rawQ, func() (Resolved, error) { return r.geocode(ctx, rawQ, pincode, near, false) })
	run(1, unitQ, func() (Resolved, error) { return r.geocode(ctx, unitQ, pincode, near, false) })
	run(2, plainQ, func() (Resolved, error) { return r.geocodeWithFallback(ctx, plainQ, pincode, near) })
	wg.Wait()

	if best, ok := pickBest(first); ok && rank(best.Confidence) >= rank(ConfMedium) {
		return best
	}

	byName := make([]Resolved, len(v.ByName))
	for i, q := range v.ByName {
		wg.Go(func() {
			res := safe(func() (Resolved, error) { return r.geocode(ctx, q, pincode, near, false) })
			if res.Point != nil {
				res.Confidence = capConfidence(res.Confidence, ConfMedium)
			}
			byName[i] = namedMatch(res, v.Name)
		})
	}
	wg.Wait()

	if best, ok := pickBest(slices.Concat(first, byName)); ok {
		return best
	}
	if len(problems) > 0 {
		return Resolved{Confidence: ConfNone, Problem: problems[0]}
	}
	return notFound
}

// ResolveDrop places a customer address. The house number and building name are kept: they pin the exact place.
func (r *Resolver) ResolveDrop(ctx context.Context, place ParsedPlace, near *geo.Point) Resolved {
	v := DropQueryVariants(place)
	var parts []string
	for _, q := range []string{v.Raw, v.WithUnit, v.WithoutUnit} {
		if q != "" {
			parts = append(parts, q)
		}
	}
	if len(parts) == 0 {
		return notFound
	}

	key := cacheKey(strings.Join(parts, "|"), near)
	var cached Resolved
	if hit, err := r.cache.GetJSON(ctx, key, &cached); err == nil && hit {
		return cached
	}

	res := r.bestDrop(ctx, place, near)
	if res.Point != nil && (res.Confidence == ConfHigh || res.Confidence == ConfMedium) {
		_ = r.cache.SetJSON(ctx, key, res, dropCacheTTL)
	}
	return res
}

// NavigationTarget is what to hand Google Maps for a stop. Coordinates win: Maps silently drops a stop
// whose address text it cannot resolve, which would turn a multi-stop route into a one-stop route.
func NavigationTarget(place ParsedPlace, res *Resolved) string {
	if res != nil && res.Point != nil {
		return fmt.Sprintf("%v,%v", res.Point.Lat, res.Point.Lng)
	}
	if raw := strings.TrimSpace(str(place.Raw)); raw != "" {
		return raw
	}
	if g := AddressForGeocoding(place); g != "" {
		return g
	}
	return strings.TrimSpace(str(place.Address))
}
