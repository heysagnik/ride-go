package logistics

import (
	"testing"

	"github.com/omni/ride/internal/platform/geo"
)

var (
	jayanagar  = geo.Point{Lat: 12.9250, Lng: 77.5938}
	jpNagar    = geo.Point{Lat: 12.9063, Lng: 77.5857}
	nearPickup = geo.Point{Lat: 12.9240, Lng: 77.5935}
	nearDrop   = geo.Point{Lat: 12.9075, Lng: 77.5862}
	farAway    = geo.Point{Lat: 12.9352, Lng: 77.6245} // Koramangala
)

func job(id, state string, pickup, drop geo.Point) openJob {
	return openJob{id: id, state: state, pickup: pickup, drop: drop, toOrigin: true}
}

func TestOnlyDeliveriesOnTheWayFit(t *testing.T) {
	held := []openJob{job("a", stateAssigned, jayanagar, jpNagar)}
	if extra, ok := takes(&jayanagar, held, nearPickup, nearDrop); !ok || extra.km > maxDetourKm || extra.minutes > maxDelayMin {
		t.Fatalf("same route refused: %v %v", extra, ok)
	}
	if _, ok := takes(&jayanagar, held, nearPickup, farAway); ok {
		t.Fatal("a drop across town was accepted")
	}
	held[0].state = statePickedUp
	if _, ok := takes(&jayanagar, held, nearPickup, nearDrop); ok {
		t.Fatal("a second job after collection")
	}
	two := []openJob{job("a", stateAssigned, jayanagar, jpNagar), job("b", stateAssigned, nearPickup, nearDrop)}
	if _, ok := takes(&jayanagar, two, nearPickup, nearDrop); ok {
		t.Fatal("a third job")
	}
	if _, ok := takes(nil, nil, farAway, jpNagar); !ok {
		t.Fatal("an idle rider takes any job")
	}
}

func TestPlanCollectsBeforeDelivering(t *testing.T) {
	order := func(open ...openJob) (got string) {
		for _, s := range plan(&jayanagar, open) {
			got += s.JobID + ":" + s.Kind + " "
		}
		return got
	}
	a, b := job("a", stateAssigned, jayanagar, jpNagar), job("b", stateAssigned, nearPickup, nearDrop)
	if got := order(a, b); got != "a:pickup b:pickup b:drop a:drop " {
		t.Fatalf("plan: %s", got)
	}
	// Standing at the second pickup keeps it first.
	b.state = stateAtPickup
	if got := order(a, b); got[:9] != "b:pickup " {
		t.Fatalf("reached stop moved: %s", got)
	}
	a.state, b.state = stateReturning, statePickedUp
	if got := order(a, b); got != "a:return b:drop " && got != "b:drop a:return " {
		t.Fatalf("return: %s", got)
	}
}
