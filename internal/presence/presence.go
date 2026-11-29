package presence

import (
	"context"
	"encoding/json"
	"log/slog"
	"time"

	"github.com/omni/ride/internal/platform/cache"
	"github.com/redis/go-redis/v9"
)

const (
	geoKey = "drivers:geo"
	ttl    = 90 * time.Second
)

type Presence struct {
	VehicleType        *string  `json:"vehicleType"`
	AvailableForHuman  bool     `json:"availableForHuman"`
	AvailableForParcel bool     `json:"availableForParcel"`
	HeadingLat         *float64 `json:"headingLat"`
	HeadingLng         *float64 `json:"headingLng"`
}

type Nearby struct {
	DriverID   string
	Lat, Lng   float64
	DistanceKm float64
	Presence   Presence
}

type Store struct {
	cache *cache.Cache
}

func New(c *cache.Cache) *Store { return &Store{cache: c} }

func key(driverID string) string { return "driver:" + driverID }

func (s *Store) SetOnline(ctx context.Context, driverID string, lat, lng float64, p Presence) {
	if !s.cache.Enabled() {
		return
	}
	raw, err := json.Marshal(p)
	if err != nil {
		return
	}
	pipe := s.cache.Client().Pipeline()
	pipe.GeoAdd(ctx, geoKey, &redis.GeoLocation{Name: driverID, Latitude: lat, Longitude: lng})
	pipe.Set(ctx, key(driverID), raw, ttl)
	if _, err := pipe.Exec(ctx); err != nil {
		slog.Warn("write driver presence", "driver", driverID, "err", err)
	}
}

func (s *Store) SetOffline(ctx context.Context, driverID string) {
	if !s.cache.Enabled() {
		return
	}
	pipe := s.cache.Client().Pipeline()
	pipe.ZRem(ctx, geoKey, driverID)
	pipe.Del(ctx, key(driverID))
	if _, err := pipe.Exec(ctx); err != nil {
		slog.Warn("remove driver presence", "driver", driverID, "err", err)
	}
}

// Touch moves an online driver and renews their presence. It reports whether the driver was online.
func (s *Store) Touch(ctx context.Context, driverID string, lat, lng float64) bool {
	if !s.cache.Enabled() {
		return false
	}
	renewed, err := s.cache.Client().Expire(ctx, key(driverID), ttl).Result()
	if err != nil || !renewed {
		return false
	}
	if err := s.cache.GeoAdd(ctx, geoKey, driverID, lat, lng); err != nil {
		slog.Warn("update driver position", "driver", driverID, "err", err)
	}
	return true
}

// Nearby returns online drivers around a point. Members whose presence expired are pruned as they are found.
func (s *Store) Nearby(ctx context.Context, lat, lng, radiusKm float64, limit int) ([]Nearby, error) {
	results, err := s.cache.GeoSearch(ctx, geoKey, lat, lng, radiusKm, limit)
	if err != nil || len(results) == 0 {
		return nil, err
	}

	keys := make([]string, len(results))
	for i, r := range results {
		keys[i] = key(r.Member)
	}
	values, err := s.cache.Client().MGet(ctx, keys...).Result()
	if err != nil {
		return nil, err
	}

	var out []Nearby
	var ghosts []string
	for i, r := range results {
		raw, ok := values[i].(string)
		var p Presence
		if !ok || json.Unmarshal([]byte(raw), &p) != nil {
			ghosts = append(ghosts, r.Member)
			continue
		}
		out = append(out, Nearby{DriverID: r.Member, Lat: r.Lat, Lng: r.Lng, DistanceKm: r.DistanceKm, Presence: p})
	}
	if len(ghosts) > 0 {
		if err := s.cache.ZRem(ctx, geoKey, ghosts...); err != nil {
			slog.Warn("prune ghost drivers", "err", err)
		}
	}
	return out, nil
}
