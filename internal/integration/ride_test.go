package integration

import (
	"context"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/omni/ride/migrations"

	"github.com/omni/ride/internal/platform/migrate"
)

func TestMigrationsAreIdempotent(t *testing.T) {
	skipShort(t)
	if err := migrate.Up(context.Background(), shared.pool, migrations.FS); err != nil {
		t.Fatalf("second migration run: %v", err)
	}
}

func TestFullRideLifecycle(t *testing.T) {
	skipShort(t)
	e := shared
	customer := e.seedUser(t, "customer", true)
	driver := e.seedUser(t, "driver", true)
	e.goOnline(t, driver, pickupLat+0.002, pickupLng+0.002)

	req := e.do("POST", "/api/ride/request", customer.Token, rideRequestBody(""))
	if req.Status != 202 {
		t.Fatalf("request ride: %d %s", req.Status, req.Body)
	}
	created := req.JSON(t)
	rideID := created["rideId"].(string)
	if created["status"] != "searching" || created["estimatedFare"].(float64) < 50 {
		t.Fatalf("unexpected create result: %v", created)
	}

	eventually(t, "driver offer", 10*time.Second, func() bool {
		var n int
		_ = e.pool.QueryRow(context.Background(),
			`SELECT count(*) FROM matching_queue WHERE ride_id = $1 AND driver_id = $2 AND is_active`, rideID, driver.ProfileID).Scan(&n)
		return n == 1
	})

	polled := e.do("GET", "/api/match/requests", driver.Token, nil).JSON(t)
	var seen map[string]any
	for _, r := range polled["rides"].([]any) {
		if r.(map[string]any)["id"] == rideID {
			seen = r.(map[string]any)
		}
	}
	if seen == nil {
		t.Fatalf("driver should see the ride when polling, got %v", polled)
	}
	if _, leaked := seen["otpCode"]; leaked {
		t.Fatal("polled ride must never expose otpCode")
	}

	if res := e.do("POST", "/api/match/respond", driver.Token, map[string]any{"rideId": rideID, "response": "accepted"}); res.Status != 200 {
		t.Fatalf("accept offer: %d %s", res.Status, res.Body)
	}
	e.rides.Wait()

	active := e.do("GET", "/api/ride/active", customer.Token, nil).JSON(t)
	ride := active["ride"].(map[string]any)
	if active["hasActiveRide"] != true || ride["status"] != "driver_en_route" {
		t.Fatalf("customer active ride: %v", active)
	}
	if ride["driver"].(map[string]any)["id"] != driver.ProfileID {
		t.Fatalf("customer should see the assigned driver: %v", ride["driver"])
	}
	if _, isNumber := ride["pickupLat"].(float64); !isNumber {
		t.Fatalf("/active returns numeric coordinates, got %T", ride["pickupLat"])
	}

	t.Run("cannot skip to completion", func(t *testing.T) {
		res := e.do("POST", "/api/ride/status", driver.Token, map[string]any{"rideId": rideID, "status": "ride_completed"})
		if res.Status != 400 {
			t.Fatalf("jumping to ride_completed must fail, got %d %s", res.Status, res.Body)
		}
	})

	if res := e.do("POST", "/api/ride/status", driver.Token, map[string]any{"rideId": rideID, "status": "driver_arrived"}); res.Status != 200 {
		t.Fatalf("arrive: %d %s", res.Status, res.Body)
	}

	var otp string
	if err := e.pool.QueryRow(context.Background(), `SELECT otp_code FROM rides WHERE id = $1`, rideID).Scan(&otp); err != nil || len(otp) != 4 {
		t.Fatalf("an OTP should have been issued: %q %v", otp, err)
	}

	t.Run("OTP", func(t *testing.T) {
		wrong := "0000"
		if otp == wrong {
			wrong = "1111"
		}
		if res := e.do("POST", "/api/ride/verify-otp", driver.Token, map[string]any{"rideId": rideID, "otp": wrong}); res.Status != 400 {
			t.Fatalf("wrong OTP must be rejected, got %d", res.Status)
		}
		if res := e.do("POST", "/api/ride/verify-otp", driver.Token, map[string]any{"rideId": rideID, "otp": otp}); res.Status != 200 {
			t.Fatalf("correct OTP must start the ride: %d %s", res.Status, res.Body)
		}
		if res := e.do("POST", "/api/ride/verify-otp", driver.Token, map[string]any{"rideId": rideID, "otp": otp}); res.Status != 400 {
			t.Fatalf("an OTP can only be used once, got %d", res.Status)
		}
	})

	t.Run("OTP is not exposed on the ride", func(t *testing.T) {
		got := e.do("GET", "/api/ride/"+rideID, customer.Token, nil).JSON(t)
		if _, leaked := got["otpCode"]; leaked {
			t.Fatal("GET /ride/:id must not expose otpCode")
		}
	})

	t.Run("driver location feeds tracking", func(t *testing.T) {
		res := e.do("POST", "/api/availability/location", driver.Token, map[string]any{"lat": 12.95, "lng": 77.6, "speedKmh": 31})
		if res.Status != 200 {
			t.Fatalf("location ping: %d %s", res.Status, res.Body)
		}
		eventually(t, "trail row", 3*time.Second, func() bool {
			var n int
			_ = e.pool.QueryRow(context.Background(), `SELECT count(*) FROM driver_location_history WHERE ride_id = $1`, rideID).Scan(&n)
			return n == 1
		})
		track := e.do("GET", "/api/ride/"+rideID+"/track", customer.Token, nil).JSON(t)
		loc := track["driverLocation"].(map[string]any)
		if loc["lat"].(float64) != 12.95 || track["rideStatus"] != "ride_started" {
			t.Fatalf("track: %v", track)
		}
		if res := e.do("GET", "/api/ride/"+rideID+"/eta", customer.Token, nil); res.Status != 200 {
			t.Fatalf("eta: %d %s", res.Status, res.Body)
		}
	})

	if res := e.do("POST", "/api/ride/status", driver.Token, map[string]any{"rideId": rideID, "status": "ride_completed"}); res.Status != 200 {
		t.Fatalf("complete: %d %s", res.Status, res.Body)
	}

	var payments int
	_ = e.pool.QueryRow(context.Background(), `SELECT count(*) FROM ride_payments WHERE ride_id = $1`, rideID).Scan(&payments)
	if payments != 1 {
		t.Fatalf("completing a ride records a payment, got %d", payments)
	}

	var online bool
	_ = e.pool.QueryRow(context.Background(), `SELECT is_online FROM driver_profiles WHERE id = $1`, driver.ProfileID).Scan(&online)
	if !online {
		t.Fatal("driver should be back online after completing a ride")
	}

	t.Run("rating", func(t *testing.T) {
		if res := e.do("POST", "/api/ride/"+rideID+"/rate", customer.Token, map[string]any{"rating": 5, "comment": "great"}); res.Status != 200 {
			t.Fatalf("rate: %d %s", res.Status, res.Body)
		}
		if res := e.do("POST", "/api/ride/"+rideID+"/rate", customer.Token, map[string]any{"rating": 4}); res.Status != 400 {
			t.Fatalf("second rating must be refused, got %d", res.Status)
		}
		card := e.do("GET", "/api/ride/driver/"+driver.ProfileID, customer.Token, nil).JSON(t)
		if card["rating"].(float64) != 5 || card["ratingCount"].(float64) != 1 {
			t.Fatalf("driver card: %v", card)
		}
	})

	t.Run("history and earnings", func(t *testing.T) {
		var history []map[string]any
		e.do("GET", "/api/ride/history", customer.Token, nil).Into(t, &history)
		if len(history) != 1 || history[0]["status"] != "ride_completed" {
			t.Fatalf("history: %v", history)
		}
		earnings := e.do("GET", "/api/availability/earnings", driver.Token, nil).JSON(t)
		if earnings["totalRides"].(float64) != 1 || earnings["totalEarnings"].(float64) < 50 {
			t.Fatalf("earnings: %v", earnings)
		}
	})
}

func TestIdempotentRequestAndConflict(t *testing.T) {
	skipShort(t)
	e := shared
	customer := e.seedUser(t, "customer", true)

	first := e.do("POST", "/api/ride/request", customer.Token, rideRequestBody("idem-key-0001"))
	if first.Status != 202 {
		t.Fatalf("first request: %d %s", first.Status, first.Body)
	}
	replay := e.do("POST", "/api/ride/request", customer.Token, rideRequestBody("idem-key-0001"))
	if replay.Status != 200 || replay.JSON(t)["idempotentReplay"] != true || replay.JSON(t)["rideId"] != first.JSON(t)["rideId"] {
		t.Fatalf("replay: %d %s", replay.Status, replay.Body)
	}

	conflict := e.do("POST", "/api/ride/request", customer.Token, rideRequestBody("another-key-02"))
	if conflict.Status != 409 || conflict.JSON(t)["rideId"] != first.JSON(t)["rideId"] {
		t.Fatalf("second active ride must conflict: %d %s", conflict.Status, conflict.Body)
	}
}

func TestOnlyOneDriverWinsTheRide(t *testing.T) {
	skipShort(t)
	e := shared
	customer := e.seedUser(t, "customer", true)
	rideID := e.do("POST", "/api/ride/request", customer.Token, rideRequestBody("")).JSON(t)["rideId"].(string)

	const drivers = 8
	var wins atomic.Int32
	var wg sync.WaitGroup
	for range drivers {
		d := e.seedUser(t, "driver", true)
		wg.Add(1)
		go func() {
			defer wg.Done()
			res := e.do("POST", "/api/match/accept", d.Token, map[string]any{"rideId": rideID})
			switch res.Status {
			case 200:
				wins.Add(1)
			case 409:
			default:
				t.Errorf("unexpected status %d: %s", res.Status, res.Body)
			}
		}()
	}
	wg.Wait()
	e.rides.Wait()

	if wins.Load() != 1 {
		t.Fatalf("exactly one driver should win the ride, got %d", wins.Load())
	}
}

func TestUnverifiedDriverCannotAcceptOrGoOnline(t *testing.T) {
	skipShort(t)
	e := shared
	customer := e.seedUser(t, "customer", true)
	pending := e.seedUser(t, "driver", false)
	rideID := e.do("POST", "/api/ride/request", customer.Token, rideRequestBody("")).JSON(t)["rideId"].(string)

	if res := e.do("POST", "/api/match/accept", pending.Token, map[string]any{"rideId": rideID}); res.Status != 403 {
		t.Fatalf("unverified accept: %d %s", res.Status, res.Body)
	}
	toggle := e.do("POST", "/api/availability/toggle", pending.Token, map[string]any{
		"isOnline": true, "location": map[string]float64{"lat": pickupLat, "lng": pickupLng},
	})
	if toggle.Status != 403 {
		t.Fatalf("unverified toggle: %d %s", toggle.Status, toggle.Body)
	}
}

func TestCancelIsIdempotentAndFreesTheDriver(t *testing.T) {
	skipShort(t)
	e := shared
	customer := e.seedUser(t, "customer", true)
	driver := e.seedUser(t, "driver", true)
	e.goOnline(t, driver, pickupLat, pickupLng)

	rideID := e.do("POST", "/api/ride/request", customer.Token, rideRequestBody("")).JSON(t)["rideId"].(string)
	if res := e.do("POST", "/api/match/accept", driver.Token, map[string]any{"rideId": rideID}); res.Status != 200 {
		t.Fatalf("accept: %d %s", res.Status, res.Body)
	}
	e.rides.Wait()

	body := map[string]any{"reason": "changed my mind", "idempotencyKey": "cancel-key-01"}
	if res := e.do("POST", "/api/ride/"+rideID+"/cancel", customer.Token, body); res.Status != 200 {
		t.Fatalf("cancel: %d %s", res.Status, res.Body)
	}
	replay := e.do("POST", "/api/ride/"+rideID+"/cancel", customer.Token, body)
	if replay.Status != 200 || replay.JSON(t)["idempotentReplay"] != true {
		t.Fatalf("cancel replay: %d %s", replay.Status, replay.Body)
	}
	if res := e.do("POST", "/api/ride/"+rideID+"/cancel", customer.Token, map[string]any{"reason": "again"}); res.Status != 400 {
		t.Fatalf("cancelling a finalized ride must fail, got %d", res.Status)
	}

	var online bool
	_ = e.pool.QueryRow(context.Background(), `SELECT is_online FROM driver_profiles WHERE id = $1`, driver.ProfileID).Scan(&online)
	if !online {
		t.Fatal("driver should be online again after the customer cancels")
	}

	stranger := e.seedUser(t, "customer", true)
	if res := e.do("GET", "/api/ride/"+rideID, stranger.Token, nil); res.Status != 403 {
		t.Fatalf("a stranger must not read the ride, got %d", res.Status)
	}
}

func TestAuthRules(t *testing.T) {
	skipShort(t)
	e := shared
	customer := e.seedUser(t, "customer", true)

	if res := e.do("GET", "/api/ride/active", "", nil); res.Status != 401 {
		t.Fatalf("missing token: %d", res.Status)
	}
	if res := e.do("GET", "/api/ride/active", "not-a-session", nil); res.Status != 401 {
		t.Fatalf("bad token: %d", res.Status)
	}
	if res := e.do("POST", "/api/ride/status", customer.Token, map[string]any{}); res.Status != 403 {
		t.Fatalf("customer on a driver route: %d", res.Status)
	}
	if res := e.do("POST", "/api/match/match", customer.Token, map[string]any{}); res.Status != 403 {
		t.Fatalf("/match/match must not be open to customers: %d", res.Status)
	}

	refreshed := e.do("POST", "/api/auth/refresh", customer.Token, nil).JSON(t)["sessionToken"].(string)
	if res := e.do("GET", "/api/auth/me", refreshed, nil); res.Status != 200 {
		t.Fatalf("new session: %d", res.Status)
	}
	if res := e.do("GET", "/api/auth/me", customer.Token, nil); res.Status != 401 {
		t.Fatalf("refresh must revoke the previous session, got %d", res.Status)
	}
	if res := e.do("POST", "/api/auth/logout", refreshed, nil); res.Status != 200 {
		t.Fatalf("logout: %d", res.Status)
	}
	if res := e.do("GET", "/api/auth/me", refreshed, nil); res.Status != 401 {
		t.Fatalf("logout must revoke the session, got %d", res.Status)
	}
}

func TestValidationErrorsKeepTheZodShape(t *testing.T) {
	skipShort(t)
	e := shared
	customer := e.seedUser(t, "customer", true)
	res := e.do("POST", "/api/ride/request", customer.Token, map[string]any{"rideType": "spaceship"})
	if res.Status != 400 {
		t.Fatalf("status %d", res.Status)
	}
	body := res.JSON(t)
	details, ok := body["details"].([]any)
	if body["error"] != "Validation Error" || !ok || len(details) == 0 {
		t.Fatalf("validation body: %v", body)
	}
}

func TestOnboardingFlow(t *testing.T) {
	skipShort(t)
	e := shared
	driver := e.seedUser(t, "driver", false)

	state := e.do("GET", "/api/onboarding", driver.Token, nil).JSON(t)
	if state["completed"] != false || state["nextStep"] != "driver-details" {
		t.Fatalf("initial onboarding state: %v", state)
	}

	res := e.do("PATCH", "/api/onboarding", driver.Token, map[string]any{
		"phone": "98765 43210", "driverId": "ka01 2011-0012345", "vehicleType": "bike",
		"bankAccountNumber": "1234 5678 9012", "bankIfsc": "hdfc0001234",
	})
	if res.Status != 200 {
		t.Fatalf("patch: %d %s", res.Status, res.Body)
	}
	done := res.JSON(t)
	data := done["data"].(map[string]any)
	if done["completed"] != true || data["phone"] != "+919876543210" || data["driverId"] != "KA0120110012345" || data["bankIfsc"] != "HDFC0001234" {
		t.Fatalf("normalised onboarding: %v", done)
	}

	if res := e.do("PATCH", "/api/onboarding", driver.Token, map[string]any{"unknownField": "x"}); res.Status != 400 {
		t.Fatalf("unknown fields must be rejected, got %d", res.Status)
	}
	if res := e.do("PATCH", "/api/onboarding", driver.Token, map[string]any{"phone": "123"}); res.Status != 400 {
		t.Fatalf("bad phone must be rejected, got %d", res.Status)
	}
}

func TestReferralAndLeaderboard(t *testing.T) {
	skipShort(t)
	e := shared
	referrer := e.seedUser(t, "driver", true)
	referee := e.seedUser(t, "driver", true)

	var code string
	_ = e.pool.QueryRow(context.Background(), `SELECT referral_code FROM driver_profiles WHERE id = $1`, referrer.ProfileID).Scan(&code)

	if res := e.do("PATCH", "/api/onboarding", referee.Token, map[string]any{"referralCode": code}); res.Status != 200 {
		t.Fatalf("redeem: %d %s", res.Status, res.Body)
	}
	if res := e.do("PATCH", "/api/onboarding", referee.Token, map[string]any{"referralCode": "ZZZZZZZZ"}); res.Status != 400 {
		t.Fatalf("unknown code: %d", res.Status)
	}
	if res := e.do("PATCH", "/api/onboarding", referrer.Token, map[string]any{"referralCode": "ZZZZZZZZ"}); res.Status != 400 {
		t.Fatalf("invalid code for referrer: %d", res.Status)
	}

	_, err := e.pool.Exec(context.Background(),
		`INSERT INTO driver_daily_earnings (driver_id, earning_date, amount) VALUES ($1, current_date, 400), ($2, current_date, 900)`,
		referee.ProfileID, referrer.ProfileID)
	if err != nil {
		t.Fatal(err)
	}

	summary := e.do("GET", "/api/referral", referrer.Token, nil).JSON(t)
	if summary["referralCount"].(float64) != 1 || summary["refereeEarnings"].(float64) != 400 || summary["rewardEarned"].(float64) != 20 {
		t.Fatalf("referral summary: %v", summary)
	}

	board := e.do("GET", "/api/leaderboard", referee.Token, nil).JSON(t)
	you := board["you"].(map[string]any)
	if you["rank"].(float64) < 2 || you["behindBy"] == nil {
		t.Fatalf("leaderboard standing: %v", board)
	}
}

func TestSafetyEndpoints(t *testing.T) {
	skipShort(t)
	e := shared
	customer := e.seedUser(t, "customer", true)

	added := e.do("POST", "/api/safety/contacts", customer.Token, map[string]any{"name": "Mum", "phone": "+919800000001", "relationship": "family"})
	if added.Status != 201 {
		t.Fatalf("add contact: %d %s", added.Status, added.Body)
	}
	contactID := added.JSON(t)["contact"].(map[string]any)["id"].(string)

	if res := e.do("POST", "/api/safety/sos", customer.Token, map[string]any{"location": map[string]float64{"lat": 12.9, "lng": 77.6}}); res.Status != 200 {
		t.Fatalf("sos: %d %s", res.Status, res.Body)
	}

	rideID := e.do("POST", "/api/ride/request", customer.Token, rideRequestBody("")).JSON(t)["rideId"].(string)
	share := e.do("POST", "/api/safety/share-trip", customer.Token, map[string]any{"rideId": rideID})
	if share.Status != 200 {
		t.Fatalf("share: %d %s", share.Status, share.Body)
	}
	token := share.JSON(t)["token"].(string)

	public := e.do("GET", "/api/safety/share-trip/"+token, "", nil)
	if public.Status != 200 || public.JSON(t)["rideId"] != rideID {
		t.Fatalf("public share link: %d %s", public.Status, public.Body)
	}
	if res := e.do("GET", "/api/safety/share-trip/bogus", "", nil); res.Status != 404 {
		t.Fatalf("bogus share token: %d", res.Status)
	}

	if res := e.do("DELETE", "/api/safety/contacts/"+contactID, customer.Token, nil); res.Status != 200 {
		t.Fatalf("delete contact: %d", res.Status)
	}
	list := e.do("GET", "/api/safety/contacts", customer.Token, nil).JSON(t)["contacts"].([]any)
	if len(list) != 0 {
		t.Fatalf("contact should be gone: %v", list)
	}
}

func TestRealtimeTokens(t *testing.T) {
	skipShort(t)
	e := shared
	customer := e.seedUser(t, "customer", true)
	stranger := e.seedUser(t, "customer", true)
	rideID := e.do("POST", "/api/ride/request", customer.Token, rideRequestBody("")).JSON(t)["rideId"].(string)

	if res := e.do("POST", "/api/realtime/token", customer.Token, nil); res.Status != 200 || res.JSON(t)["token"] == "" {
		t.Fatalf("connection token: %d %s", res.Status, res.Body)
	}
	own := e.do("POST", "/api/realtime/subscription-token", customer.Token, map[string]any{"channel": "ride:" + rideID})
	if own.Status != 200 {
		t.Fatalf("own ride channel: %d %s", own.Status, own.Body)
	}
	for _, channel := range []string{"ride:" + rideID, "user:" + customer.ID + ":sos", "driver:" + customer.ID + ":offers", "admin:all"} {
		res := e.do("POST", "/api/realtime/subscription-token", stranger.Token, map[string]any{"channel": channel})
		if res.Status != 403 {
			t.Fatalf("stranger subscribing to %s: %d", channel, res.Status)
		}
	}
}

func TestCronEndpointsNeedTheSecret(t *testing.T) {
	skipShort(t)
	e := shared
	if res := e.do("POST", "/api/availability/cleanup", "", nil); res.Status != 401 {
		t.Fatalf("no secret: %d", res.Status)
	}
	if res := e.do("POST", "/api/availability/cleanup", "wrong", nil); res.Status != 401 {
		t.Fatalf("wrong secret: %d", res.Status)
	}
	if res := e.do("POST", "/api/availability/cleanup", "cron-secret", nil); res.Status != 200 {
		t.Fatalf("right secret: %d %s", res.Status, res.Body)
	}
}
