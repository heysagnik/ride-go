package matching

import (
	"slices"
	"testing"

	"github.com/omni/ride/internal/platform/geo"
)

func ptr(s string) *string { return &s }

func TestEligibleRideTypes(t *testing.T) {
	tests := []struct {
		vehicle *string
		want    []string
	}{
		{ptr("bike"), []string{"bike", "human", "parcel"}},
		{ptr("auto"), []string{"auto", "human", "parcel"}},
		{ptr("sedan"), []string{"auto", "human", "parcel"}},
		{ptr("suv"), []string{"auto", "human", "parcel"}},
		{nil, []string{"bike", "auto", "human", "parcel"}},
		{ptr("tractor"), []string{"bike", "auto", "human", "parcel"}},
	}
	for _, tt := range tests {
		if got := EligibleRideTypes(tt.vehicle); !slices.Equal(got, tt.want) {
			t.Errorf("%v: got %v, want %v", tt.vehicle, got, tt.want)
		}
	}
}

func TestHeadingAligned(t *testing.T) {
	home := geo.Point{Lat: 12.90, Lng: 77.60}
	office := geo.Point{Lat: 13.05, Lng: 77.60} // due north

	t.Run("ride heading the same way fits", func(t *testing.T) {
		pickup := geo.Point{Lat: 12.92, Lng: 77.60}
		drop := geo.Point{Lat: 13.00, Lng: 77.60}
		if !headingAligned(home, pickup, drop, office) {
			t.Fatal("a ride along the driver's route should match")
		}
	})
	t.Run("ride heading the opposite way is rejected", func(t *testing.T) {
		pickup := geo.Point{Lat: 12.88, Lng: 77.60}
		drop := geo.Point{Lat: 12.60, Lng: 77.60}
		if headingAligned(home, pickup, drop, office) {
			t.Fatal("a ride going away from the destination must not match")
		}
	})
	t.Run("drop near the destination fits even when misaligned", func(t *testing.T) {
		pickup := geo.Point{Lat: 12.95, Lng: 77.40}
		drop := geo.Point{Lat: 13.04, Lng: 77.61}
		if !headingAligned(home, pickup, drop, office) {
			t.Fatal("a drop within 10 km of the destination should match")
		}
	})
}

func TestScorePrefersCloserAndVerifiedDrivers(t *testing.T) {
	near, far := score(1, nil), score(5, nil)
	if near <= far {
		t.Fatalf("closer driver must score higher: %v vs %v", near, far)
	}
	verified := 80.0
	if score(2, &verified) <= score(2, nil) {
		t.Fatal("a verification score should raise the ranking")
	}
}
