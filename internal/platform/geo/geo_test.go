package geo

import (
	"math"
	"testing"
)

func near(t *testing.T, got, want, tol float64) {
	t.Helper()
	if math.Abs(got-want) > tol {
		t.Fatalf("got %v, want %v (±%v)", got, want, tol)
	}
}

func TestDistanceKm(t *testing.T) {
	bengaluru, chennai := Point{12.9716, 77.5946}, Point{13.0827, 80.2707}
	near(t, DistanceKm(bengaluru, chennai), 290, 5)
	near(t, DistanceKm(bengaluru, bengaluru), 0, 1e-9)
}

func TestBearingAndAngleDiff(t *testing.T) {
	origin := Point{0, 0}
	near(t, BearingDeg(origin, Point{1, 0}), 0, 0.01)
	near(t, BearingDeg(origin, Point{0, 1}), 90, 0.01)
	near(t, BearingDeg(origin, Point{-1, 0}), 180, 0.01)
	near(t, BearingDeg(origin, Point{0, -1}), 270, 0.01)

	near(t, AngleDiff(10, 350), 20, 1e-9)
	near(t, AngleDiff(0, 180), 180, 1e-9)
	near(t, AngleDiff(90, 90), 0, 1e-9)
}

func TestBoundingBoxContainsRadius(t *testing.T) {
	c := Point{12.97, 77.59}
	box := BoundingBox(c, 10)
	edge := Point{Lat: c.Lat, Lng: box.MaxLng}
	near(t, DistanceKm(c, edge), 10, 0.2)
	if box.MinLat >= c.Lat || box.MaxLat <= c.Lat {
		t.Fatal("box must surround the centre")
	}
}

func TestRoadEstimate(t *testing.T) {
	km, mins := RoadEstimate(Point{12.97, 77.59}, Point{12.93, 77.62})
	if km <= 0 || mins <= 0 {
		t.Fatalf("estimate: %v km %v min", km, mins)
	}
	if k0, m0 := RoadEstimate(Point{1, 1}, Point{1, 1}); k0 != 0 || m0 != 0 {
		t.Fatalf("same point: %v %v", k0, m0)
	}
}
