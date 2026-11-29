package routeplan

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"net/url"
	"strings"
	"sync"

	"github.com/omni/ride/internal/platform/geo"
	"github.com/omni/ride/internal/platform/maps"
)

const (
	maxElements  = 100
	maxDimension = 25
	roadRatio    = 1.3
	cityKmh      = 25.0
)

type Matrix struct {
	FromStart    []float64   `json:"fromStart"`
	Between      [][]float64 `json:"between"`
	TrafficAware bool        `json:"trafficAware"`
	Problem      string      `json:"problem,omitempty"`
}

func estimateSeconds(a, b geo.Point) float64 {
	return geo.DistanceKm(a, b) * roadRatio / cityKmh * 3600
}

func formatPoints(ps []geo.Point) string {
	parts := make([]string, len(ps))
	for i, p := range ps {
		parts[i] = fmt.Sprintf("%v,%v", p.Lat, p.Lng)
	}
	return strings.Join(parts, "|")
}

type matrixReply struct {
	Status string `json:"status"`
	Rows   []struct {
		Elements []struct {
			Status            string                   `json:"status"`
			Duration          struct{ Value float64 }  `json:"duration"`
			DurationInTraffic *struct{ Value float64 } `json:"duration_in_traffic"`
		} `json:"elements"`
	} `json:"rows"`
}

type rowsResult struct {
	seconds [][]*float64
	traffic bool
}

func requestRows(ctx context.Context, m *maps.Client, origins, destinations []geo.Point) (*rowsResult, error) {
	var reply matrixReply
	if err := m.GetJSON(ctx, "/distancematrix/json", url.Values{
		"origins": {formatPoints(origins)}, "destinations": {formatPoints(destinations)},
		"mode": {"driving"}, "departure_time": {"now"},
	}, &reply); err != nil {
		return nil, err
	}
	if reply.Status != "OK" || reply.Rows == nil {
		return nil, fmt.Errorf("distance matrix %s", reply.Status)
	}

	res := &rowsResult{traffic: true}
	for _, row := range reply.Rows {
		out := make([]*float64, len(row.Elements))
		for j, el := range row.Elements {
			if el.Status != "OK" {
				continue
			}
			v := el.Duration.Value
			if el.DurationInTraffic != nil {
				v = el.DurationInTraffic.Value
			} else {
				res.traffic = false
			}
			out[j] = &v
		}
		res.seconds = append(res.seconds, out)
	}
	return res, nil
}

// DriveMatrix returns live driving times between stops. With startOnly it fetches just the rider-to-stop row,
// which is all a re-plan needs after the rider has moved.
func DriveMatrix(ctx context.Context, m *maps.Client, points []geo.Point, start *geo.Point, startOnly bool) Matrix {
	var origins []geo.Point
	if start != nil {
		origins = append(origins, *start)
	}
	if !startOnly {
		origins = append(origins, points...)
	}
	if len(origins) == 0 || len(points) == 0 {
		return Matrix{}
	}

	rowsPerRequest := max(1, min(maxDimension, maxElements/len(points)))
	var chunks [][]geo.Point
	for i := 0; i < len(origins); i += rowsPerRequest {
		chunks = append(chunks, origins[i:min(i+rowsPerRequest, len(origins))])
	}

	parts := make([]*rowsResult, len(chunks))
	errs := make([]error, len(chunks))
	var wg sync.WaitGroup
	for i, chunk := range chunks {
		wg.Go(func() { parts[i], errs[i] = requestRows(ctx, m, chunk, points) })
	}
	wg.Wait()

	var rows [][]*float64
	traffic := true
	problem := ""
	failed := 0
	for i := range parts {
		if errs[i] != nil {
			problem, failed = errs[i].Error(), i
			break
		}
		rows = append(rows, parts[i].seconds...)
		traffic = traffic && parts[i].traffic
	}
	if problem != "" {
		if !errors.Is(errs[failed], maps.ErrNotConfigured) {
			slog.Error("distance matrix failed, estimating", "problem", problem)
		}
		rows, traffic = nil, false
	}

	at := func(row, col int) float64 {
		if row < len(rows) && col < len(rows[row]) && rows[row][col] != nil {
			return *rows[row][col]
		}
		return estimateSeconds(origins[row], points[col])
	}
	offset := 0
	if start != nil && !startOnly {
		offset = 1
	}

	out := Matrix{TrafficAware: traffic, Problem: problem}
	if start != nil {
		out.FromStart = make([]float64, len(points))
		for j := range points {
			out.FromStart[j] = at(0, j)
		}
	}
	if !startOnly {
		out.Between = make([][]float64, len(points))
		for i := range points {
			out.Between[i] = make([]float64, len(points))
			for j := range points {
				if i != j {
					out.Between[i][j] = at(i+offset, j)
				}
			}
		}
	}
	return out
}
