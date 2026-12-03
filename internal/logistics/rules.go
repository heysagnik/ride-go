// Package logistics answers ONDC delivery requests (ONDC:LOG10, point to point) as the logistics provider.
package logistics

import (
	"fmt"
	"math"
	"os"
	"slices"
	"time"

	"github.com/omni/ride/internal/platform/config"
	"github.com/omni/ride/internal/platform/geo"
)

type area struct {
	name     string
	centre   geo.Point
	radiusKm float64
}

// serviceAreas are the South Bengaluru neighbourhoods served at launch.
var serviceAreas = []area{
	{"Jayanagar", geo.Point{Lat: 12.9250, Lng: 77.5938}, 2.5},
	{"JP Nagar", geo.Point{Lat: 12.9063, Lng: 77.5857}, 3},
	{"Koramangala", geo.Point{Lat: 12.9352, Lng: 77.6245}, 2.5},
	{"Begur", geo.Point{Lat: 12.8770, Lng: 77.6330}, 3},
}

// LOGISTICS_TEST_AREA ("lat,lng,radiusKm") adds a temporary area for ONDC Workbench runs, whose
// default addresses lie outside Bengaluru. Set only while a test window is open.
func init() {
	var a area
	if _, err := fmt.Sscanf(os.Getenv("LOGISTICS_TEST_AREA"), "%f,%f,%f", &a.centre.Lat, &a.centre.Lng, &a.radiusKm); err == nil && a.radiusKm > 0 {
		a.name = "Workbench test area"
		serviceAreas = append(serviceAreas, a)
	}
}

var ist = time.FixedZone("IST", 5*3600+1800)

func served(p geo.Point) bool {
	for _, a := range serviceAreas {
		if geo.DistanceKm(a.centre, p) <= a.radiusKm {
			return true
		}
	}
	return false
}

func openAt(cfg config.Logistics, t time.Time) bool {
	h := t.In(ist).Hour()
	return h >= cfg.OpenHour && h < cfg.CloseHour
}

// fee is the tax-inclusive delivery charge: a base fee, then a rate for every started kilometre beyond it.
func fee(cfg config.Logistics, distanceKm float64) float64 {
	extra := math.Max(0, math.Ceil(distanceKm-cfg.BaseKm))
	return cfg.BaseFee + extra*cfg.PerKm
}

func (s *Service) returnCharge(delivery float64) float64 {
	return math.Round(delivery*s.cfg.ReturnPercent) / 100
}

// ourFault are the reasons for which the contract puts the cost on the logistics provider: a rider never
// assigned, late pickup or delivery, or rider behaviour. "007" is the older code for a late delivery.
var ourFault = []string{"153", "154", "156", "175", "007"}

// cancellationCharge is what a buyer owes for cancelling at this point: nothing before a rider is assigned or
// when we are late, the delivery fee afterwards, and the return as well once the goods have been collected.
func (s *Service) cancellationCharge(state string, fee float64, reason string) (delivery, back float64) {
	if state == stateSearching || slices.Contains(ourFault, reason) {
		return 0, 0
	}
	if collected(state) {
		return fee, s.returnCharge(fee)
	}
	return fee, 0
}

// bill is the quote for an order, with a separate line for returning the goods when there is one.
func (s *Service) bill(delivery, back float64) map[string]any {
	var lines []any
	add := func(item, kind string, total float64) {
		charge, tax := splitTax(total, s.cfg.TaxPercent)
		for _, l := range []struct {
			kind  string
			value float64
		}{{kind, charge}, {"tax", tax}} {
			lines = append(lines, map[string]any{"@ondc/org/item_id": item, "@ondc/org/title_type": l.kind, "price": inr(l.value)})
		}
	}
	// The delivery lines are required even when a free cancellation makes them zero.
	add(itemForward, "delivery", delivery)
	if back > 0 {
		add(itemReturn, "rto", back)
	}
	return map[string]any{"price": inr(delivery + back), "breakup": lines}
}

// splitTax separates a tax-inclusive total into the charge and its tax, to two decimals.
func splitTax(total, percent float64) (charge, tax float64) {
	charge = math.Round(total/(1+percent/100)*100) / 100
	return charge, math.Round((total-charge)*100) / 100
}
