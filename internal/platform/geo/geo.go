package geo

import "math"

const earthRadiusKm = 6371.0

type Point struct {
	Lat float64 `json:"lat"`
	Lng float64 `json:"lng"`
}

func rad(d float64) float64 { return d * math.Pi / 180 }

func DistanceKm(a, b Point) float64 {
	dLat := rad(b.Lat - a.Lat)
	dLng := rad(b.Lng - a.Lng)
	h := math.Sin(dLat/2)*math.Sin(dLat/2) +
		math.Cos(rad(a.Lat))*math.Cos(rad(b.Lat))*math.Sin(dLng/2)*math.Sin(dLng/2)
	return earthRadiusKm * 2 * math.Atan2(math.Sqrt(h), math.Sqrt(1-h))
}

func BearingDeg(from, to Point) float64 {
	dLng := rad(to.Lng - from.Lng)
	lat1, lat2 := rad(from.Lat), rad(to.Lat)
	y := math.Sin(dLng) * math.Cos(lat2)
	x := math.Cos(lat1)*math.Sin(lat2) - math.Sin(lat1)*math.Cos(lat2)*math.Cos(dLng)
	return math.Mod(math.Atan2(y, x)*180/math.Pi+360, 360)
}

func AngleDiff(a, b float64) float64 {
	d := math.Mod(math.Abs(a-b), 360)
	if d > 180 {
		return 360 - d
	}
	return d
}

type BBox struct {
	MinLat, MaxLat, MinLng, MaxLng float64
}

const kmPerDegree = 111.32

func BoundingBox(center Point, radiusKm float64) BBox {
	dLat := radiusKm / kmPerDegree
	cosLat := math.Max(0.000001, math.Cos(rad(center.Lat)))
	dLng := radiusKm / (kmPerDegree * cosLat)
	return BBox{
		MinLat: center.Lat - dLat,
		MaxLat: center.Lat + dLat,
		MinLng: center.Lng - dLng,
		MaxLng: center.Lng + dLng,
	}
}

// RoadEstimate approximates driving distance and time from a straight line when no routing API is available.
func RoadEstimate(a, b Point) (distanceKm float64, durationMin float64) {
	distanceKm = math.Round(DistanceKm(a, b)*1.3*100) / 100
	durationMin = math.Round(distanceKm / 25 * 60)
	return distanceKm, durationMin
}
