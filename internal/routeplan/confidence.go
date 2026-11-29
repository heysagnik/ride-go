package routeplan

import (
	"regexp"
	"slices"
	"strings"

	"github.com/omni/ride/internal/platform/geo"
	"github.com/omni/ride/internal/platform/maps"
)

type Confidence string

const (
	ConfNone   Confidence = "none"
	ConfLow    Confidence = "low"
	ConfMedium Confidence = "medium"
	ConfHigh   Confidence = "high"
)

var confidenceOrder = []Confidence{ConfNone, ConfLow, ConfMedium, ConfHigh}

func rank(c Confidence) int { return slices.Index(confidenceOrder, c) }

func capConfidence(c, ceiling Confidence) Confidence {
	if rank(c) > rank(ceiling) {
		return ceiling
	}
	return c
}

const (
	// maxPlausibleKm is the distance beyond which a match is almost certainly the wrong place.
	maxPlausibleKm = 60.0
	// maxStopKm drops a doubtful match this far from the rider: quick-delivery stops are close.
	maxStopKm = 20.0
)

var (
	preciseTypes = []string{"street_address", "premise", "subpremise", "establishment", "point_of_interest"}
	coarseTypes  = []string{"sublocality", "sublocality_level_1", "sublocality_level_2", "locality", "neighborhood",
		"postal_code", "administrative_area_level_2", "administrative_area_level_1"}
)

func hasAny(types, wanted []string) bool {
	return slices.ContainsFunc(types, func(t string) bool { return slices.Contains(wanted, t) })
}

// ScoreGeocode says how far a geocoding result can be trusted. A wrong pin sends a rider to the wrong street,
// so anything vague is flagged for the rider to check.
func ScoreGeocode(r maps.GeocodeResult, pincode string, near *geo.Point) Confidence {
	score := 2
	switch {
	case hasAny(r.Types, preciseTypes):
		score = 3
	case slices.Contains(r.Types, "route"):
		score = 2
	case hasAny(r.Types, coarseTypes):
		score = 1
	}

	if r.Geometry.LocationType == "APPROXIMATE" {
		score--
	}
	if r.PartialMatch {
		score--
	}
	if pincode != "" {
		for _, c := range r.AddressComponents {
			if slices.Contains(c.Types, "postal_code") {
				if c.LongName == pincode {
					score++
				} else {
					score -= 2
				}
				break
			}
		}
	}

	if near != nil && geo.DistanceKm(*near, r.Geometry.Location) > maxPlausibleKm {
		return ConfLow
	}
	switch {
	case score >= 3:
		return ConfHigh
	case score == 2:
		return ConfMedium
	}
	return ConfLow
}

var (
	nonAlnum  = regexp.MustCompile(`[^a-z0-9\s]`)
	stopWords = map[string]bool{"the": true, "and": true, "of": true, "in": true, "at": true, "store": true, "dark": true,
		"darkstore": true, "restaurant": true, "pvt": true, "ltd": true, "private": true, "limited": true}
	addressStopWords = map[string]bool{"road": true, "main": true, "layout": true, "bengaluru": true, "bangalore": true,
		"karnataka": true, "india": true, "floor": true, "near": true, "opposite": true, "building": true, "cross": true,
		"block": true, "street": true, "st": true, "no": true, "gf": true, "survey": true, "situated": true, "nagar": true,
		"village": true, "hobli": true, "post": true, "ro": true, "rd": true}
	allDigits = regexp.MustCompile(`^\d+$`)
)

func tokens(s string) []string {
	var out []string
	for _, t := range strings.Fields(nonAlnum.ReplaceAllString(strings.ToLower(s), " ")) {
		if len(t) > 1 && !stopWords[t] {
			out = append(out, t)
		}
	}
	return out
}

// NameOverlap is the share of the wanted name's words that appear in the place Google found.
func NameOverlap(wanted, found string) float64 {
	want := tokens(wanted)
	if len(want) == 0 {
		return 0
	}
	have := tokens(found)
	n := 0
	for _, w := range want {
		if slices.Contains(have, w) {
			n++
		}
	}
	return float64(n) / float64(len(want))
}

// AddressOverlap is the share of the wanted address's distinctive words found in Google's address.
func AddressOverlap(wanted, found string) (overlap float64, words int) {
	var want []string
	for _, t := range tokens(wanted) {
		if !addressStopWords[t] && !allDigits.MatchString(t) {
			want = append(want, t)
		}
	}
	if len(want) == 0 {
		return 1, 0
	}
	have := tokens(found)
	n := 0
	for _, w := range want {
		if slices.Contains(have, w) {
			n++
		}
	}
	return float64(n) / float64(len(want)), len(want)
}
