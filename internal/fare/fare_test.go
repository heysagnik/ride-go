package fare

import "testing"

func TestComputeAppliesRateCardAndMinimum(t *testing.T) {
	tests := []struct {
		name     string
		rideType string
		km, min  float64
		surge    float64
		want     float64
	}{
		{"bike 10 km", "bike", 10, 25, 1, 65},
		{"auto 10 km", "auto", 10, 25, 1, 140},
		{"parcel 4 km", "parcel", 4, 10, 1, 43},
		{"minimum fare wins on a tiny trip", "bike", 0.2, 2, 1, 20},
		{"surge multiplies", "auto", 10, 25, 1.5, 210},
		{"unknown type prices as bike", "hovercraft", 10, 25, 1, 65},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got := Compute(tt.rideType, tt.km, tt.min, tt.surge, "r")
			if got.EstimatedFare != tt.want {
				t.Fatalf("fare = %v, want %v", got.EstimatedFare, tt.want)
			}
		})
	}
}

func TestComputeBreakdownAddsUp(t *testing.T) {
	e := Compute("auto", 12.4, 30, 1.3, "busy")
	b := e.Breakdown
	if b.Base != 40 || b.Distance != 124 || b.SurgeMultiplier != 1.3 || b.SurgeReason != "busy" {
		t.Fatalf("breakdown: %+v", b)
	}
	if b.SurgeAmount != 49 {
		t.Fatalf("surge amount = %v, want 49", b.SurgeAmount)
	}
}

func TestComputeSurge(t *testing.T) {
	tests := []struct {
		name           string
		drivers, ask   int
		hour           int
		wantMultiplier float64
	}{
		{"balanced daytime", 10, 10, 14, 1.0},
		{"demand just under threshold", 10, 12, 14, 1.0},
		{"high demand", 5, 15, 14, 1.9},
		{"capped at 2.5", 1, 50, 14, 2.5},
		{"no drivers but demand", 0, 3, 14, 1.5},
		{"no drivers no demand", 0, 0, 14, 1.0},
		{"night floor", 10, 1, 23, 1.2},
		{"early morning floor", 10, 1, 5, 1.2},
		{"night does not lower surge", 1, 50, 23, 2.5},
		{"morning is normal", 10, 1, 8, 1.0},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if got := ComputeSurge(tt.drivers, tt.ask, tt.hour); got.Multiplier != tt.wantMultiplier {
				t.Fatalf("multiplier = %v, want %v (%s)", got.Multiplier, tt.wantMultiplier, got.Reason)
			}
		})
	}
}

func TestValidRideType(t *testing.T) {
	for _, ok := range []string{"bike", "auto", "parcel", "human"} {
		if !ValidRideType(ok) {
			t.Errorf("%s should be valid", ok)
		}
	}
	if ValidRideType("") || ValidRideType("truck") {
		t.Error("unknown ride types must be rejected")
	}
}
