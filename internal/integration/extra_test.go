package integration

import (
	"context"
	"encoding/json"
	"errors"
	"testing"

	"github.com/google/uuid"
	"time"

	"github.com/omni/ride/internal/matching"
	"github.com/omni/ride/internal/platform/jobs"
)

func TestSyncProfileCreatesSessionAndDriverProfile(t *testing.T) {
	skipShort(t)
	e := shared

	if res := e.do("POST", "/api/auth/sync-profile", "", map[string]any{}); res.Status != 401 {
		t.Fatalf("missing token: %d", res.Status)
	}
	if res := e.do("POST", "/api/auth/sync-profile", "bogus", map[string]any{}); res.Status != 401 {
		t.Fatalf("invalid token: %d", res.Status)
	}

	res := e.do("POST", "/api/auth/sync-profile", "fb|firebase-uid-1|asha@test.dev", map[string]any{
		"role": "driver", "fullName": "Asha Driver", "fcmToken": "fcm-token-1",
	})
	if res.Status != 200 {
		t.Fatalf("sync-profile: %d %s", res.Status, res.Body)
	}
	body := res.JSON(t)
	if body["role"] != "driver" || body["isNewUser"] != false || body["isKycStarted"] != false || body["isVerified"] != false {
		t.Fatalf("sync-profile body: %v", body)
	}
	session := body["sessionToken"].(string)

	me := e.do("GET", "/api/auth/me", session, nil).JSON(t)
	profile := me["profile"].(map[string]any)
	if me["role"] != "driver" || profile["userId"] != "firebase-uid-1" || profile["referralCode"] == nil {
		t.Fatalf("/me: %v", me)
	}

	again := e.do("POST", "/api/auth/sync-profile", "fb|firebase-uid-1|asha@test.dev", map[string]any{"role": "driver"}).JSON(t)
	if again["isNewUser"] != false {
		t.Fatalf("a second login without a name should keep the stored one: %v", again)
	}

	var active bool
	if err := e.pool.QueryRow(context.Background(), `SELECT is_active FROM device_tokens WHERE token = 'fcm-token-1'`).Scan(&active); err != nil || !active {
		t.Fatalf("fcm token should be stored: %v", err)
	}
}

// One Google account used in both apps is a driver in one and a customer in the other.
func TestEachSignInKeepsItsOwnRole(t *testing.T) {
	skipShort(t)
	e := shared
	ctx := context.Background()
	uid := "firebase-both-" + uuid.NewString()
	signIn := func(role string) string {
		t.Helper()
		res := e.do("POST", "/api/auth/sync-profile", "fb|"+uid+"|"+uid+"@test.dev", map[string]any{"role": role, "fullName": "Both Apps"})
		if res.Status != 200 || res.JSON(t)["role"] != role {
			t.Fatalf("sign in as %s: %d %s", role, res.Status, res.Body)
		}
		return res.JSON(t)["sessionToken"].(string)
	}
	roleOf := func(token string) any {
		t.Helper()
		return e.do("GET", "/api/auth/me", token, nil).JSON(t)["role"]
	}

	driver := signIn("driver")
	customer := signIn("customer")
	if roleOf(driver) != "driver" || roleOf(customer) != "customer" {
		t.Fatalf("roles: driver app %v, customer app %v", roleOf(driver), roleOf(customer))
	}
	var account string
	if err := e.pool.QueryRow(ctx, `SELECT role FROM users WHERE id = $1`, uid).Scan(&account); err != nil || account != "driver" {
		t.Fatalf("a driver account must not be demoted: %q %v", account, err)
	}
	if res := e.do("GET", "/api/customer/profile", customer, nil); res.Status != 200 || res.JSON(t)["role"] != "customer" {
		t.Fatalf("customer profile: %d %s", res.Status, res.Body)
	}
	if res := e.do("GET", "/api/availability/status", customer, nil); res.Status != 403 {
		t.Fatalf("a customer sign-in must not reach driver routes: %d", res.Status)
	}
	if res := e.do("GET", "/api/availability/status", driver, nil); res.Status != 200 {
		t.Fatalf("the driver app stays a driver: %d %s", res.Status, res.Body)
	}
	renewed := e.do("POST", "/api/auth/refresh", customer, nil)
	if renewed.Status != 200 || roleOf(renewed.JSON(t)["sessionToken"].(string)) != "customer" {
		t.Fatalf("a refreshed session keeps its role: %d %s", renewed.Status, renewed.Body)
	}

	// An older session with no role of its own keeps the account's role when the other app signs in.
	only := "firebase-old-" + uuid.NewString()
	first := e.do("POST", "/api/auth/sync-profile", "fb|"+only+"|"+only+"@test.dev", map[string]any{"role": "customer"}).JSON(t)["sessionToken"].(string)
	if _, err := e.pool.Exec(ctx, `UPDATE sessions SET role = NULL WHERE user_id = $1`, only); err != nil {
		t.Fatal(err)
	}
	e.do("POST", "/api/auth/sync-profile", "fb|"+only+"|"+only+"@test.dev", map[string]any{"role": "driver"})
	var pinned int
	if err := e.pool.QueryRow(ctx, `SELECT count(*) FROM sessions WHERE token = $1 AND role = 'customer'`, first).Scan(&pinned); err != nil || pinned != 1 {
		t.Fatalf("the earlier customer session should stay one: %d %v", pinned, err)
	}
}

func TestCouponsAreAppliedOnceAndValidated(t *testing.T) {
	skipShort(t)
	e := shared
	ctx := context.Background()
	if _, err := e.pool.Exec(ctx, `
		INSERT INTO offers (code, title, discount_type, discount_value, max_discount, min_fare, usage_limit)
		VALUES ('SAVE10', 'Ten percent', 'pct', 10, 20, 50, 5)`); err != nil {
		t.Fatal(err)
	}
	customer := e.seedUser(t, "customer", true)

	listed := e.do("GET", "/api/ride/offers", customer.Token, nil).JSON(t)["offers"].([]any)
	found := false
	for _, o := range listed {
		found = found || o.(map[string]any)["code"] == "SAVE10"
	}
	if !found {
		t.Fatalf("offer should be listed: %v", listed)
	}

	valid := e.do("POST", "/api/ride/validate-coupon", customer.Token, map[string]any{"code": " save10 ", "fare": 100})
	if valid.Status != 200 || valid.JSON(t)["discount"].(float64) != 10 || valid.JSON(t)["finalFare"].(float64) != 90 {
		t.Fatalf("validate: %d %s", valid.Status, valid.Body)
	}
	if res := e.do("POST", "/api/ride/validate-coupon", customer.Token, map[string]any{"code": "SAVE10", "fare": 30}); res.Status != 400 {
		t.Fatalf("below min fare: %d", res.Status)
	}
	if res := e.do("POST", "/api/ride/validate-coupon", customer.Token, map[string]any{"code": "NOPE", "fare": 100}); res.Status != 404 {
		t.Fatalf("unknown code: %d", res.Status)
	}

	body := rideRequestBody("")
	body["couponCode"] = "SAVE10"
	first := e.do("POST", "/api/ride/request", customer.Token, body).JSON(t)
	rideID := first["rideId"].(string)

	var original, stored float64
	_ = e.pool.QueryRow(ctx, `SELECT (fare_breakdown->>'originalFare')::float8, estimated_fare::float8 FROM rides WHERE id = $1`, rideID).Scan(&original, &stored)
	if stored >= original || original-stored > 20 {
		t.Fatalf("a 10%% discount capped at 20 should apply: original %v stored %v", original, stored)
	}
	var uses int
	_ = e.pool.QueryRow(ctx, `SELECT usage_count FROM offers WHERE code = 'SAVE10'`).Scan(&uses)
	if uses != 1 {
		t.Fatalf("usage_count: %d", uses)
	}

	if res := e.do("POST", "/api/ride/"+rideID+"/cancel", customer.Token, map[string]any{}); res.Status != 200 {
		t.Fatalf("cancel: %d", res.Status)
	}
	second := e.do("POST", "/api/ride/request", customer.Token, body).JSON(t)
	var discount float64
	_ = e.pool.QueryRow(ctx, `SELECT (fare_breakdown->>'discount')::float8 FROM rides WHERE id = $1`, second["rideId"]).Scan(&discount)
	if discount != 0 {
		t.Fatalf("a coupon cannot be used twice by one customer, discount was %v", discount)
	}
}

func TestMatchingFallsBackToPostgresWithoutRedis(t *testing.T) {
	skipShort(t)
	e := shared
	ctx := context.Background()
	driver := e.seedUser(t, "driver", true)
	far := e.seedUser(t, "driver", true)

	for _, d := range []struct {
		id       string
		lat, lng float64
	}{{driver.ProfileID, pickupLat + 0.003, pickupLng}, {far.ProfileID, pickupLat + 0.5, pickupLng}} {
		if _, err := e.pool.Exec(ctx, `
			INSERT INTO driver_availability (driver_id, is_online, latitude, longitude) VALUES ($1, true, $2::numeric, $3::numeric)`,
			d.id, d.lat, d.lng); err != nil {
			t.Fatal(err)
		}
	}

	svc := matching.New(e.pool, nil, e.maps, e.notifier, jobs.New(e.pool))
	req := matching.Request{
		CustomerID: "c",
		Pickup:     matching.Place{Lat: pickupLat, Lng: pickupLng, Address: "a"},
		Drop:       matching.Place{Lat: dropLat, Lng: dropLng, Address: "b"},
		RideType:   "auto",
	}
	drivers, err := svc.FindDrivers(ctx, req)
	if err != nil {
		t.Fatal(err)
	}
	ids := map[string]bool{}
	for _, d := range drivers {
		ids[d.DriverID] = true
	}
	if !ids[driver.ProfileID] || ids[far.ProfileID] {
		t.Fatalf("only the nearby driver should match, got %v", drivers)
	}
}

func TestRetryMatchingAndStaleSweep(t *testing.T) {
	skipShort(t)
	e := shared
	ctx := context.Background()
	customer := e.seedUser(t, "customer", true)
	driver := e.seedUser(t, "driver", true)

	rideID := e.do("POST", "/api/ride/request", customer.Token, rideRequestBody("")).JSON(t)["rideId"].(string)
	e.goOnline(t, driver, pickupLat, pickupLng)

	res := e.do("POST", "/api/ride/"+rideID+"/retry-matching", customer.Token, nil)
	if res.Status != 200 || res.JSON(t)["driversNotified"].(float64) < 1 {
		t.Fatalf("retry-matching: %d %s", res.Status, res.Body)
	}
	if res := e.do("POST", "/api/ride/"+rideID+"/retry-matching", e.seedUser(t, "customer", true).Token, nil); res.Status != 404 {
		t.Fatalf("someone else's ride: %d", res.Status)
	}

	if _, err := e.pool.Exec(ctx, `UPDATE rides SET created_at = now() - interval '10 minutes' WHERE id = $1`, rideID); err != nil {
		t.Fatal(err)
	}
	if _, err := e.rides.SweepStale(ctx); err != nil {
		t.Fatal(err)
	}
	var status string
	_ = e.pool.QueryRow(ctx, `SELECT status FROM rides WHERE id = $1`, rideID).Scan(&status)
	if status != "stale" {
		t.Fatalf("an unclaimed ride older than five minutes should go stale, got %s", status)
	}
}

func TestJobsRetryWithBackoff(t *testing.T) {
	skipShort(t)
	e := shared
	ctx := context.Background()

	var calls int
	e.queue.Register("test_flaky", func(context.Context, json.RawMessage) error {
		calls++
		if calls == 1 {
			return errors.New("transient failure")
		}
		return nil
	})
	if err := e.queue.Enqueue(ctx, "test_flaky", map[string]string{"k": "v"}, jobs.Options{MaxAttempts: 3}); err != nil {
		t.Fatal(err)
	}

	var id int64
	eventually(t, "first failure recorded", 5*time.Second, func() bool {
		err := e.pool.QueryRow(ctx,
			`SELECT id FROM jobs WHERE kind = 'test_flaky' AND status = 'pending' AND attempts = 1 ORDER BY id DESC LIMIT 1`).Scan(&id)
		return err == nil
	})
	var attempts int
	var lastError *string
	var runAt time.Time
	_ = e.pool.QueryRow(ctx, `SELECT attempts, last_error, run_at FROM jobs WHERE id = $1`, id).Scan(&attempts, &lastError, &runAt)
	if attempts != 1 || lastError == nil || !runAt.After(time.Now()) {
		t.Fatalf("failed job should be rescheduled: attempts=%d err=%v runAt=%v", attempts, lastError, runAt)
	}

	if _, err := e.pool.Exec(ctx, `UPDATE jobs SET run_at = now() WHERE id = $1`, id); err != nil {
		t.Fatal(err)
	}
	eventually(t, "retry to succeed", 5*time.Second, func() bool {
		var status string
		_ = e.pool.QueryRow(ctx, `SELECT status FROM jobs WHERE id = $1`, id).Scan(&status)
		return status == "done"
	})
}

func TestAdminApprovalAppliesImmediately(t *testing.T) {
	skipShort(t)
	e := shared
	admin := e.seedUser(t, "admin", true)
	driver := e.seedUser(t, "driver", false)
	location := map[string]any{"isOnline": true, "location": map[string]float64{"lat": pickupLat, "lng": pickupLng}}

	if res := e.do("POST", "/api/availability/toggle", driver.Token, location); res.Status != 403 {
		t.Fatalf("pending driver: %d", res.Status)
	}
	if res := e.do("POST", "/api/onboard/admin/approve/"+driver.ID, driver.Token, map[string]any{"approved": true}); res.Status != 403 {
		t.Fatalf("a driver must not approve themselves: %d", res.Status)
	}
	if res := e.do("POST", "/api/onboard/admin/approve/"+driver.ID, admin.Token, map[string]any{"approved": true}); res.Status != 200 {
		t.Fatalf("approve: %d %s", res.Status, res.Body)
	}
	if res := e.do("POST", "/api/availability/toggle", driver.Token, location); res.Status != 200 {
		t.Fatalf("approval should apply without waiting for the session cache: %d %s", res.Status, res.Body)
	}
	if res := e.do("POST", "/api/onboard/admin/approve/missing-user", admin.Token, map[string]any{"approved": false}); res.Status != 404 {
		t.Fatalf("unknown driver: %d", res.Status)
	}
}

func TestRoutePlanningEndpointsWithoutExternalServices(t *testing.T) {
	skipShort(t)
	e := shared
	driver := e.seedUser(t, "driver", true)
	pending := e.seedUser(t, "driver", false)

	screens := map[string]any{"screens": []map[string]any{{"id": "s1", "lines": []string{"Deliver To", "12 MG Road", "560001"}}}}
	if res := e.do("POST", "/api/routes/analyze", pending.Token, screens); res.Status != 403 {
		t.Fatalf("unverified driver: %d", res.Status)
	}
	if res := e.do("POST", "/api/routes/analyze", driver.Token, screens); res.Status != 503 {
		t.Fatalf("parser not configured: %d %s", res.Status, res.Body)
	}
	if res := e.do("POST", "/api/routes/analyze", driver.Token, map[string]any{"screens": []any{}}); res.Status != 400 {
		t.Fatalf("empty screens: %d", res.Status)
	}

	matrix := e.do("POST", "/api/routes/matrix", driver.Token, map[string]any{
		"points": []map[string]float64{{"lat": 12.97, "lng": 77.59}, {"lat": 12.95, "lng": 77.61}},
		"start":  map[string]float64{"lat": 12.98, "lng": 77.58},
	}).JSON(t)
	between := matrix["between"].([]any)
	if len(matrix["fromStart"].([]any)) != 2 || len(between) != 2 || between[0].([]any)[0].(float64) != 0 || between[0].([]any)[1].(float64) <= 0 {
		t.Fatalf("matrix: %v", matrix)
	}

	resolved := e.do("POST", "/api/routes/resolve", driver.Token, map[string]any{"address": "12 MG Road, Bengaluru 560001"}).JSON(t)
	if resolved["navigateTo"] == "" {
		t.Fatalf("resolve should fall back to the address text: %v", resolved)
	}

	if res := e.do("GET", "/api/availability/location-suggestion?query=ab", driver.Token, nil); res.Status != 400 {
		t.Fatalf("short query: %d", res.Status)
	}
	if res := e.do("GET", "/api/availability/location-suggestion?query=indiranagar", driver.Token, nil); res.Status != 200 {
		t.Fatalf("suggestions: %d", res.Status)
	}
}

func TestKYCEndpoints(t *testing.T) {
	skipShort(t)
	e := shared
	driver := e.seedUser(t, "driver", false)
	if res := e.do("GET", "/api/onboard/status", driver.Token, nil); res.Status != 200 {
		t.Fatalf("status: %d", res.Status)
	}
	if res := e.do("POST", "/api/onboard/submit", driver.Token, nil); res.Status != 200 {
		t.Fatalf("submit: %d", res.Status)
	}
	if res := e.do("POST", "/api/onboard/personal-details", driver.Token, map[string]any{}); res.Status != 410 {
		t.Fatalf("retired step: %d", res.Status)
	}
	if res := e.do("POST", "/api/onboard/upload-document", driver.Token, nil); res.Status != 400 {
		t.Fatalf("upload without a file: %d", res.Status)
	}
}

func TestNotificationTokensAndCustomerProfile(t *testing.T) {
	skipShort(t)
	e := shared
	customer := e.seedUser(t, "customer", true)

	if res := e.do("POST", "/api/notification/token", customer.Token, map[string]any{"token": "tok-abc", "platform": "ios"}); res.Status != 200 {
		t.Fatalf("register token: %d", res.Status)
	}
	if res := e.do("DELETE", "/api/notification/token", customer.Token, map[string]any{"token": "tok-abc"}); res.Status != 200 {
		t.Fatalf("unregister token: %d", res.Status)
	}
	if res := e.do("POST", "/api/customer/profile", customer.Token, map[string]any{"fullName": "A"}); res.Status != 400 {
		t.Fatalf("short name: %d", res.Status)
	}
	if res := e.do("POST", "/api/customer/profile", customer.Token, map[string]any{"fullName": "Asha Rao", "phone": "+919800000009"}); res.Status != 200 {
		t.Fatalf("update profile: %d", res.Status)
	}
	got := e.do("GET", "/api/customer/profile", customer.Token, nil).JSON(t)
	if got["fullName"] != "Asha Rao" || got["phone"] != "+919800000009" {
		t.Fatalf("profile: %v", got)
	}
	if res := e.do("GET", "/api/app/version?app=driver", "", nil); res.Status != 200 {
		t.Fatalf("version: %d", res.Status)
	}
	if res := e.do("GET", "/api/health", "", nil); res.Status != 200 {
		t.Fatalf("health: %d", res.Status)
	}
}
