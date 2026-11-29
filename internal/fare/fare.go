package fare

import (
	"context"
	"fmt"
	"log/slog"
	"math"
	"time"

	"github.com/omni/ride/internal/platform/cache"
	"github.com/omni/ride/internal/platform/db"
	"github.com/omni/ride/internal/platform/geo"
	"github.com/omni/ride/internal/platform/maps"
)

type Rate struct {
	Base, PerKm, PerMin, MinFare float64
}

var RideTypes = []string{"bike", "auto", "parcel", "human"}

var rateCard = map[string]Rate{
	"bike":   {Base: 15, PerKm: 5, MinFare: 20},
	"auto":   {Base: 40, PerKm: 10, MinFare: 50},
	"parcel": {Base: 15, PerKm: 7, MinFare: 25},
	"human":  {Base: 15, PerKm: 5, MinFare: 20},
}

func ValidRideType(t string) bool {
	_, ok := rateCard[t]
	return ok
}

type Breakdown struct {
	Base            float64 `json:"base"`
	Distance        float64 `json:"distance"`
	Time            float64 `json:"time"`
	SurgeMultiplier float64 `json:"surgeMultiplier"`
	SurgeAmount     float64 `json:"surgeAmount"`
	SurgeReason     string  `json:"surgeReason"`
}

type Estimate struct {
	EstimatedFare float64   `json:"estimatedFare"`
	DistanceKm    float64   `json:"distanceKm"`
	DurationMin   float64   `json:"durationMin"`
	Breakdown     Breakdown `json:"breakdown"`
}

// Compute applies a rate card to a route and surge multiplier. Unknown ride types price as bike.
func Compute(rideType string, distanceKm, durationMin, surge float64, surgeReason string) Estimate {
	rate, ok := rateCard[rideType]
	if !ok {
		rate = rateCard["bike"]
	}
	distanceCost := distanceKm * rate.PerKm
	timeCost := durationMin * rate.PerMin
	baseFare := rate.Base + distanceCost + timeCost
	total := math.Max(baseFare*surge, rate.MinFare)

	return Estimate{
		EstimatedFare: math.Round(total),
		DistanceKm:    distanceKm,
		DurationMin:   durationMin,
		Breakdown: Breakdown{
			Base:            rate.Base,
			Distance:        math.Round(distanceCost),
			Time:            math.Round(timeCost),
			SurgeMultiplier: surge,
			SurgeAmount:     math.Round(baseFare * (surge - 1)),
			SurgeReason:     surgeReason,
		},
	}
}

type Surge struct {
	Multiplier float64 `json:"multiplier"`
	Reason     string  `json:"reason"`
}

// ComputeSurge derives the multiplier from nearby demand and supply and the local hour (0-23).
func ComputeSurge(drivers, demand, hour int) Surge {
	s := Surge{Multiplier: 1.0, Reason: "Normal rates"}

	if drivers > 0 {
		ratio := float64(demand) / float64(drivers)
		if ratio > 1.2 {
			m := 1.0 + (ratio-1.2)*0.5
			s.Multiplier = math.Min(2.5, math.Round(m*10)/10)
			s.Reason = fmt.Sprintf("High demand in your area (Demand/Supply ratio: %.1fx)", ratio)
		}
	} else if demand > 0 {
		s.Multiplier = 1.5
		s.Reason = "High demand with no available drivers nearby"
	}

	if (hour >= 22 || hour <= 6) && s.Multiplier < 1.2 {
		s.Multiplier = 1.2
		s.Reason = "Night-time standard rates"
	}
	return s
}

const (
	surgeGridDeg   = 0.05
	surgeCacheTTL  = 30 * time.Second
	surgeRadiusKm  = 5.0
	surgeWindowMin = 15
)

var istZone = time.FixedZone("IST", 5*3600+1800)

type Service struct {
	pool  *db.Pool
	cache *cache.Cache
	maps  *maps.Client
}

func New(pool *db.Pool, c *cache.Cache, m *maps.Client) *Service {
	return &Service{pool: pool, cache: c, maps: m}
}

func surgeKey(p geo.Point) string {
	return fmt.Sprintf("surge:%d:%d", int(math.Floor(p.Lng/surgeGridDeg)), int(math.Floor(p.Lat/surgeGridDeg)))
}

func (s *Service) Surge(ctx context.Context, pickup geo.Point) Surge {
	surge, _ := cache.GetOrSet(ctx, s.cache, surgeKey(pickup), surgeCacheTTL, func() (Surge, error) {
		return s.computeSurge(ctx, pickup), nil
	})
	return surge
}

const haversineSQL = `6371 * acos(least(1.0, greatest(-1.0,
	cos(radians($1)) * cos(radians(%[1]s::double precision)) *
	cos(radians(%[2]s::double precision) - radians($2)) +
	sin(radians($1)) * sin(radians(%[1]s::double precision))))) <= $3`

func (s *Service) computeSurge(ctx context.Context, pickup geo.Point) Surge {
	window := time.Now().Add(-surgeWindowMin * time.Minute)

	var drivers, demand int
	err := s.pool.QueryRow(ctx,
		`SELECT count(*)::int FROM driver_availability
		 WHERE is_online = true AND updated_at >= $4 AND `+fmt.Sprintf(haversineSQL, "latitude", "longitude"),
		pickup.Lat, pickup.Lng, surgeRadiusKm, window).Scan(&drivers)
	if err == nil {
		err = s.pool.QueryRow(ctx,
			`SELECT count(*)::int FROM rides
			 WHERE status = 'searching' AND created_at >= $4 AND `+fmt.Sprintf(haversineSQL, "pickup_lat", "pickup_lng"),
			pickup.Lat, pickup.Lng, surgeRadiusKm, window).Scan(&demand)
	}
	if err != nil {
		slog.Error("surge calculation failed, using 1.0x", "err", err)
		return Surge{Multiplier: 1.0, Reason: "Normal rates (Pricing service fallback)"}
	}
	return ComputeSurge(drivers, demand, time.Now().In(istZone).Hour())
}

func (s *Service) Calculate(ctx context.Context, pickup, drop geo.Point, rideType string) Estimate {
	route := s.maps.Route(ctx, pickup, drop)
	surge := s.Surge(ctx, pickup)
	return Compute(rideType, route.DistanceKm, route.DurationMin, surge.Multiplier, surge.Reason)
}
