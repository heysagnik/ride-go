package logistics

import (
	"testing"

	"github.com/omni/ride/internal/platform/config"
	"github.com/omni/ride/internal/platform/geo"
)

func TestFee(t *testing.T) {
	cfg := config.Logistics{BaseFee: 30, BaseKm: 2, PerKm: 8}
	for km, want := range map[float64]float64{0.5: 30, 2: 30, 2.1: 38, 4: 46, 8: 78} {
		if got := fee(cfg, km); got != want {
			t.Errorf("fee(%v) = %v, want %v", km, got, want)
		}
	}
}

func TestServiceArea(t *testing.T) {
	if !served(geo.Point{Lat: 12.9250, Lng: 77.5938}) {
		t.Error("Jayanagar is served")
	}
	if served(geo.Point{Lat: 13.0355, Lng: 77.5560}) {
		t.Error("Yeshwanthpur is not served")
	}
}

func TestCancellationCharge(t *testing.T) {
	s := &Service{cfg: config.Logistics{ReturnPercent: 50, TaxPercent: 18}}
	for _, c := range []struct {
		state, reason  string
		delivery, back float64
	}{
		{stateSearching, "001", 0, 0},
		{stateAssigned, "001", 40, 0},
		{statePickedUp, "001", 40, 20},
		{statePickedUp, "175", 0, 0},
		{stateAtPickup, "154", 0, 0},
	} {
		if d, b := s.cancellationCharge(c.state, 40, c.reason); d != c.delivery || b != c.back {
			t.Errorf("%s/%s = %v, %v", c.state, c.reason, d, b)
		}
	}
}

func TestFreeCancellationStillHasLines(t *testing.T) {
	s := &Service{cfg: config.Logistics{TaxPercent: 18}}
	if lines := s.bill(0, 0)["breakup"].([]any); len(lines) != 2 {
		t.Fatalf("breakup = %v", lines)
	}
}
