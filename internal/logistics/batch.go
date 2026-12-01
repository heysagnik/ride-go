package logistics

import (
	"context"
	"math"

	"github.com/jackc/pgx/v5"
	"github.com/omni/ride/internal/platform/geo"
)

// Batching: a rider heading to a pickup may add one more delivery that lies on the way.
const (
	maxJobs      = 2
	maxDetourKm  = 1.5
	maxDelayMin  = 10.0
	roadFactor   = 1.3  // road distance over straight line
	bikeSpeedKmh = 20.0 // city average
	stopMinutes  = 3.0  // time spent at each extra stop
)

const (
	stopPickup = "pickup"
	stopDrop   = "drop"
	stopReturn = "return"
)

type openJob struct {
	id, state    string
	pickup, drop geo.Point
	toOrigin     bool
}

type tripStop struct {
	JobID string `json:"jobId"`
	Kind  string `json:"kind"`
	at    geo.Point
}

type detour struct {
	km      float64
	minutes float64
}

func roadKm(a, b geo.Point) float64 { return geo.DistanceKm(a, b) * roadFactor }

// A second job is only offered before the first is collected.
func canTakeMore(open []openJob) bool {
	return len(open) < maxJobs && (len(open) == 0 || open[0].state == stateAssigned || open[0].state == stateAtPickup)
}

// fits reports what adding a delivery costs the one already held, and whether that is within the limits.
// from is where the rider is; when unknown the trip is measured from the first pickup.
func fits(from *geo.Point, current openJob, pickup, drop geo.Point) (detour, bool) {
	start := current.pickup
	if from != nil && current.state == stateAssigned {
		start = *from
	}
	base := roadKm(start, current.pickup) + roadKm(current.pickup, current.drop)

	a, b, c, d := current.pickup, current.drop, pickup, drop
	// Every order that collects the new parcel before the first one is dropped.
	routes := [][]geo.Point{{a, c, b, d}, {a, c, d, b}}
	if current.state != stateAtPickup {
		routes = append(routes, []geo.Point{c, a, b, d}, []geo.Point{c, a, d, b})
	}

	var best detour
	found := false
	for _, route := range routes {
		total, toFirstDrop, extraStops := 0.0, 0.0, 0
		at, reached := start, false
		for _, next := range route {
			total += roadKm(at, next)
			if !reached {
				if next == b {
					toFirstDrop, reached = total, true
				} else if next == c || next == d {
					extraStops++
				}
			}
			at = next
		}
		extra := detour{km: math.Max(0, total-base), minutes: math.Max(0, toFirstDrop-base)/bikeSpeedKmh*60 + float64(extraStops)*stopMinutes}
		if extra.km <= maxDetourKm && extra.minutes <= maxDelayMin && (!found || extra.km < best.km) {
			best, found = extra, true
		}
	}
	best.km, best.minutes = math.Round(best.km*10)/10, math.Ceil(best.minutes)
	return best, found
}

// remaining lists the stops a job still needs, in the order they must happen.
func remaining(j openJob) []tripStop {
	switch j.state {
	case stateAssigned, stateAtPickup:
		return []tripStop{{j.id, stopPickup, j.pickup}, {j.id, stopDrop, j.drop}}
	case stateReturning:
		if j.toOrigin {
			return []tripStop{{j.id, stopReturn, j.pickup}}
		}
		return []tripStop{{j.id, stopDrop, j.drop}}
	default:
		return []tripStop{{j.id, stopDrop, j.drop}}
	}
}

// plan orders the remaining stops by the shortest ride. A stop the rider has reached or set off for stays first.
func plan(from *geo.Point, open []openJob) []tripStop {
	queues := make([][]tripStop, 0, len(open))
	committed := -1
	for _, j := range open {
		if stops := remaining(j); len(stops) > 0 {
			if committed < 0 && (j.state == stateAtPickup || j.state == stateOutForDelivery || j.state == stateAtDelivery) {
				committed = len(queues)
			}
			queues = append(queues, stops)
		}
	}

	var best []tripStop
	bestKm := math.Inf(1)
	var walk func(at *geo.Point, done []tripStop, left [][]tripStop, km float64)
	walk = func(at *geo.Point, done []tripStop, left [][]tripStop, km float64) {
		finished := true
		for i, q := range left {
			if len(q) == 0 {
				continue
			}
			finished = false
			if len(done) == 0 && committed >= 0 && i != committed {
				continue
			}
			next := q[0]
			step := 0.0
			if at != nil {
				step = geo.DistanceKm(*at, next.at)
			}
			rest := append([][]tripStop(nil), left...)
			rest[i] = q[1:]
			walk(&next.at, append(append([]tripStop(nil), done...), next), rest, km+step)
		}
		if finished && km < bestKm {
			best, bestKm = done, km
		}
	}
	walk(from, nil, queues, 0)
	return best
}

type querier interface {
	Query(ctx context.Context, sql string, args ...any) (pgx.Rows, error)
}

// openJobs returns a rider's unfinished deliveries, oldest first.
func openJobs(ctx context.Context, db querier, driverID string) ([]openJob, error) {
	rows, err := db.Query(ctx, `
		SELECT id::text, state, pickup_lat::float8, pickup_lng::float8, drop_lat::float8, drop_lng::float8, return_to_origin
		FROM logistics_orders WHERE driver_id = $1 AND state NOT IN ($2, $3, $4, $5) ORDER BY created_at`,
		driverID, stateDelivered, stateCancelled, stateReturned, stateDisposed)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var list []openJob
	for rows.Next() {
		var j openJob
		if err := rows.Scan(&j.id, &j.state, &j.pickup.Lat, &j.pickup.Lng, &j.drop.Lat, &j.drop.Lng, &j.toOrigin); err != nil {
			return nil, err
		}
		list = append(list, j)
	}
	return list, rows.Err()
}

// takes reports whether a rider holding these jobs can add the delivery.
func takes(from *geo.Point, open []openJob, pickup, drop geo.Point) (detour, bool) {
	if !canTakeMore(open) {
		return detour{}, false
	}
	if len(open) == 0 {
		return detour{}, true
	}
	return fits(from, open[0], pickup, drop)
}
