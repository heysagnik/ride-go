package partner

import "github.com/omni/ride/internal/matching"

func toPlace(p placeIn) matching.Place {
	if p.Lat == nil || p.Lng == nil || p.Address == nil {
		return matching.Place{}
	}
	return matching.Place{Lat: *p.Lat, Lng: *p.Lng, Address: *p.Address}
}
