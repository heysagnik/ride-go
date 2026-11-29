package integration

import (
	"context"
	"strings"
	"testing"
)

func TestTrackingLink(t *testing.T) {
	skipShort(t)
	e := shared
	customer := e.seedUser(t, "customer", true)
	driver := e.seedUser(t, "driver", true)

	var rideID string
	if err := e.pool.QueryRow(context.Background(), `
		INSERT INTO rides (customer_id, driver_id, pickup_address, drop_address, pickup_lat, pickup_lng, drop_lat, drop_lng, status, otp_code)
		VALUES ($1, $2, 'MG Road', 'Koramangala', 12.9716, 77.5946, 12.9352, 77.6245, 'driver_en_route', '4321') RETURNING id::text`,
		customer.ID, driver.ProfileID).Scan(&rideID); err != nil {
		t.Fatal(err)
	}
	if _, err := e.pool.Exec(context.Background(),
		`INSERT INTO driver_location_history (driver_id, ride_id, lat, lng) VALUES ($1, $2, 12.96, 77.6)`, driver.ProfileID, rideID); err != nil {
		t.Fatal(err)
	}
	share := e.do("POST", "/api/safety/share-trip", customer.Token, map[string]any{"rideId": rideID})
	if share.Status != 200 {
		t.Fatalf("share: %d %s", share.Status, share.Body)
	}
	token := share.JSON(t)["token"].(string)

	page := e.do("GET", "/track/"+token, "", nil)
	if page.Status != 200 || !strings.Contains(string(page.Body), "/api/safety/share-trip/") {
		t.Fatalf("tracking page: %d", page.Status)
	}

	live := e.do("GET", "/api/safety/share-trip/"+token, "", nil)
	body := live.JSON(t)
	if live.Status != 200 || body["driver"] == nil || body["driverLocation"] == nil || body["pickup"] == nil {
		t.Fatalf("live ride: %d %s", live.Status, live.Body)
	}
	for _, secret := range []string{"4321", customer.ID} {
		if strings.Contains(string(live.Body), secret) {
			t.Fatalf("share response leaks %q: %s", secret, live.Body)
		}
	}

	if _, err := e.pool.Exec(context.Background(), `UPDATE rides SET status = 'ride_completed' WHERE id = $1`, rideID); err != nil {
		t.Fatal(err)
	}
	done := e.do("GET", "/api/safety/share-trip/"+token, "", nil).JSON(t)
	if done["driver"] != nil || done["driverLocation"] != nil {
		t.Fatalf("the driver must be hidden after the ride: %v", done)
	}
}
