package integration

import (
	"bytes"
	"crypto/ed25519"
	"crypto/rand"
	"encoding/base64"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/omni/ride/internal/ondc"
	"github.com/omni/ride/internal/partner"
)

const (
	bapID    = "bap.test"
	bapKeyID = "bap-uk"
)

func newRegistry(participant ed25519.PublicKey) (*httptest.Server, ed25519.PrivateKey) {
	pub, priv, _ := ed25519.GenerateKey(rand.Reader)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		raw, _ := io.ReadAll(r.Body)
		auth, err := ondc.ParseAuthorization(r.Header.Get("Authorization"))
		if err != nil || ondc.VerifySignature(auth, raw, participant, time.Now(), time.Minute) != nil {
			w.WriteHeader(http.StatusUnauthorized)
			return
		}
		var q map[string]string
		_ = json.Unmarshal(raw, &q)
		if r.URL.Path != "/v2.0/lookup" || q["subscriber_id"] != bapID || q["domain"] != "ONDC:TRV10" {
			_ = json.NewEncoder(w).Encode([]any{})
			return
		}
		_ = json.NewEncoder(w).Encode([]map[string]string{{
			"subscriber_id": bapID, "ukId": bapKeyID, "type": "BAP", "status": "SUBSCRIBED",
			"signing_public_key": base64.StdEncoding.EncodeToString(pub),
			"valid_from":         time.Now().Add(-time.Hour).Format(time.RFC3339),
			"valid_until":        time.Now().Add(24 * time.Hour).Format(time.RFC3339),
		}})
	}))
	return srv, priv
}

func TestPartnerAPI(t *testing.T) {
	skipShort(t)
	e := shared
	driver := e.seedUser(t, "driver", true)
	e.goOnline(t, driver, pickupLat, pickupLng)

	partnerDo := func(method, path string, body any, key string) response {
		return e.do(method, path, key, body)
	}

	if res := partnerDo("GET", "/api/partner/fare-estimate?pickupLat=12.97&pickupLng=77.59&dropLat=12.93&dropLng=77.62", nil, ""); res.Status != 401 {
		t.Fatalf("no key: %d", res.Status)
	}
	if res := partnerDo("GET", "/api/partner/fare-estimate?pickupLat=12.97&pickupLng=77.59&dropLat=12.93&dropLng=77.62", nil, "wrong"); res.Status != 401 {
		t.Fatalf("wrong key: %d", res.Status)
	}
	quote := partnerDo("GET", "/api/partner/fare-estimate?pickupLat=12.97&pickupLng=77.59&dropLat=12.93&dropLng=77.62", nil, "kirana-secret")
	if quote.Status != 200 || quote.JSON(t)["estimatedFare"].(float64) <= 0 {
		t.Fatalf("fare estimate: %d %s", quote.Status, quote.Body)
	}

	create := partnerDo("POST", "/api/partner/rides", map[string]any{
		"externalUserId": "shop-17", "rideType": "parcel", "idempotencyKey": "kirana-order-1",
		"pickup": map[string]any{"lat": pickupLat, "lng": pickupLng, "address": "Shop"},
		"drop":   map[string]any{"lat": dropLat, "lng": dropLng, "address": "Customer"},
	}, "kirana-secret")
	if create.Status != 202 {
		t.Fatalf("create: %d %s", create.Status, create.Body)
	}
	rideID := create.JSON(t)["rideId"].(string)

	second := partnerDo("POST", "/api/partner/rides", map[string]any{
		"externalUserId": "shop-17", "rideType": "parcel",
		"pickup": map[string]any{"lat": pickupLat, "lng": pickupLng, "address": "Shop"},
		"drop":   map[string]any{"lat": dropLat, "lng": dropLng, "address": "Another"},
	}, "kirana-secret")
	if second.Status != 202 {
		t.Fatalf("partner customers may have several rides at once: %d %s", second.Status, second.Body)
	}

	created := waitHook(t, e, "ride_created", rideID)
	if got := partner.Sign("whsec", created.Body); got != created.Signature {
		t.Fatalf("webhook signature mismatch: %s != %s", got, created.Signature)
	}

	if res := partnerDo("GET", "/api/partner/rides/"+rideID+"?externalUserId=someone-else", nil, "kirana-secret"); res.Status != 404 {
		t.Fatalf("another end user's ride must be hidden: %d", res.Status)
	}
	own := partnerDo("GET", "/api/partner/rides/"+rideID+"?externalUserId=shop-17", nil, "kirana-secret")
	if own.Status != 200 {
		t.Fatalf("get own ride: %d %s", own.Status, own.Body)
	}
	if _, leaked := own.JSON(t)["otpCode"]; leaked {
		t.Fatal("partner ride must not expose otpCode")
	}

	if res := e.do("POST", "/api/match/accept", driver.Token, map[string]any{"rideId": rideID}); res.Status != 200 {
		t.Fatalf("accept: %d %s", res.Status, res.Body)
	}
	e.rides.Wait()
	assigned := waitHook(t, e, "driver_assigned", rideID)
	var payload struct {
		Data map[string]any `json:"data"`
	}
	_ = json.Unmarshal(assigned.Body, &payload)
	if payload.Data["driverName"] == nil || payload.Data["vehiclePlateNumber"] == nil {
		t.Fatalf("driver_assigned should carry driver details: %v", payload.Data)
	}

	cancel := partnerDo("POST", "/api/partner/rides/"+rideID+"/cancel", map[string]any{"externalUserId": "shop-17", "reason": "no longer needed"}, "kirana-secret")
	if cancel.Status != 200 {
		t.Fatalf("cancel: %d %s", cancel.Status, cancel.Body)
	}
	waitHook(t, e, "ride_cancelled", rideID)
}

func waitHook(t *testing.T, e *env, event, rideID string) hookEvent {
	t.Helper()
	deadline := time.After(10 * time.Second)
	for {
		select {
		case h := <-e.partnerHooks.events:
			var parsed struct {
				Event  string `json:"event"`
				RideID string `json:"rideId"`
			}
			if json.Unmarshal(h.Body, &parsed) == nil && parsed.Event == event && parsed.RideID == rideID {
				return h
			}
		case <-deadline:
			t.Fatalf("timed out waiting for webhook %s for ride %s", event, rideID)
		}
	}
}

// ---- ONDC ------------------------------------------------------------------

type callback struct {
	Action string
	Body   []byte
	Auth   string
}

type buyerApp struct {
	t      *testing.T
	e      *env
	keys   *ondc.Keys
	server *httptest.Server

	mu        sync.Mutex
	callbacks []callback
	txn       string
}

func newBuyerApp(t *testing.T, e *env) *buyerApp {
	t.Helper()
	b := &buyerApp{t: t, e: e, txn: uuid.NewString()}

	priv := e.ondcKeys
	keys, err := ondc.NewKeys(bapID, bapKeyID,
		base64.StdEncoding.EncodeToString(priv), base64.StdEncoding.EncodeToString(priv.Public().(ed25519.PublicKey)))
	if err != nil {
		t.Fatal(err)
	}
	b.keys = keys

	b.server = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, _ := io.ReadAll(r.Body)
		b.mu.Lock()
		b.callbacks = append(b.callbacks, callback{Action: strings.TrimPrefix(r.URL.Path, "/"), Body: body, Auth: r.Header.Get("Authorization")})
		b.mu.Unlock()
		_ = json.NewEncoder(w).Encode(map[string]any{"message": map[string]any{"ack": map[string]string{"status": "ACK"}}})
	}))
	t.Cleanup(b.server.Close)
	return b
}

func (b *buyerApp) context(action, message string) map[string]any {
	return map[string]any{
		"domain": "ONDC:TRV10", "action": action, "version": "2.0.0",
		"location": map[string]any{"city": map[string]string{"code": "std:080"}, "country": map[string]string{"code": "IND"}},
		"bap_id":   bapID, "bap_uri": b.server.URL, "bpp_id": "bpp.omni.test", "bpp_uri": "https://ride.test/ondc",
		"transaction_id": b.txn, "message_id": message, "timestamp": time.Now().UTC().Format("2006-01-02T15:04:05.000Z"), "ttl": "PT30S",
	}
}

func (b *buyerApp) call(action string, message any) response {
	return b.callWith(action, uuid.NewString(), message, nil)
}

func (b *buyerApp) callWith(action, messageID string, message any, tamper func([]byte) []byte) response {
	raw, _ := json.Marshal(map[string]any{"context": b.context(action, messageID), "message": message})
	signed := raw
	if tamper != nil {
		raw = tamper(raw)
	}
	req := httptest.NewRequest("POST", "/ondc/"+action, bytes.NewReader(raw))
	req.RemoteAddr = "10.1.1.1:1"
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Authorization", b.keys.AuthorizationHeader(signed, time.Now(), 5*time.Minute))
	rec := httptest.NewRecorder()
	b.e.handler.ServeHTTP(rec, req)
	return response{Status: rec.Code, Body: rec.Body.Bytes()}
}

func (b *buyerApp) expect(action string) map[string]any {
	b.t.Helper()
	deadline := time.Now().Add(10 * time.Second)
	for time.Now().Before(deadline) {
		b.mu.Lock()
		for i, c := range b.callbacks {
			if c.Action == action {
				b.callbacks = append(b.callbacks[:i], b.callbacks[i+1:]...)
				b.mu.Unlock()
				b.verifyCallback(c)
				var out map[string]any
				_ = json.Unmarshal(c.Body, &out)
				return out
			}
		}
		b.mu.Unlock()
		time.Sleep(40 * time.Millisecond)
	}
	b.t.Fatalf("no %s callback arrived", action)
	return nil
}

// expectStatus waits for an on_status whose fulfillment carries the given state code.
func (b *buyerApp) expectStatus(code string) map[string]any {
	b.t.Helper()
	for range 10 {
		body := b.expect("on_status")
		order := body["message"].(map[string]any)["order"].(map[string]any)
		f := order["fulfillments"].([]any)[0].(map[string]any)
		if state, ok := f["state"].(map[string]any); ok && state["descriptor"].(map[string]any)["code"] == code {
			return order
		}
	}
	b.t.Fatalf("no on_status with fulfillment state %s", code)
	return nil
}

func (b *buyerApp) verifyCallback(c callback) {
	b.t.Helper()
	auth, err := ondc.ParseAuthorization(c.Auth)
	if err != nil {
		b.t.Fatalf("%s callback has no valid Authorization: %v", c.Action, err)
	}
	if auth.SubscriberID != "bpp.omni.test" || auth.UniqueKeyID != "uk-1" {
		b.t.Fatalf("%s callback signed by %s|%s", c.Action, auth.SubscriberID, auth.UniqueKeyID)
	}
	pub, _ := ondc.ParsePublicKey(b.e.cfg.ONDC.SigningPublicKey)
	if err := ondc.VerifySignature(auth, c.Body, pub, time.Now(), time.Minute); err != nil {
		b.t.Fatalf("%s callback signature does not verify: %v", c.Action, err)
	}
}

func orderStops() []map[string]any {
	return []map[string]any{
		{"type": "START", "location": map[string]string{"gps": "12.9716,77.5946", "address": "MG Road"}},
		{"type": "END", "location": map[string]string{"gps": "12.9352,77.6245", "address": "Koramangala"}},
	}
}

func orderMessage(item string, extra map[string]any) map[string]any {
	order := map[string]any{
		"provider":     map[string]string{"id": "bpp.omni.test"},
		"items":        []map[string]any{{"id": item}},
		"fulfillments": []map[string]any{{"id": "f-" + strings.TrimPrefix(item, "ride-"), "stops": orderStops()}},
	}
	for k, v := range extra {
		order[k] = v
	}
	return map[string]any{"order": order}
}

func TestONDCBookingFlow(t *testing.T) {
	skipShort(t)
	e := shared
	driver := e.seedUser(t, "driver", true)
	e.goOnline(t, driver, pickupLat+0.001, pickupLng+0.001)
	bap := newBuyerApp(t, e)

	ackOf := func(res response) string {
		t.Helper()
		body := res.JSON(t)
		return body["message"].(map[string]any)["ack"].(map[string]any)["status"].(string)
	}

	t.Run("rejects an invalid signature", func(t *testing.T) {
		res := bap.callWith("search", uuid.NewString(), map[string]any{"intent": map[string]any{}},
			func(raw []byte) []byte {
				return bytes.Replace(raw, []byte(`"message":{`), []byte(`"message":{"injected":true,`), 1)
			})
		if res.Status != 401 {
			t.Fatalf("a tampered body must not be accepted: %d %s", res.Status, res.Body)
		}
	})

	t.Run("rejects an unknown sender", func(t *testing.T) {
		raw, _ := json.Marshal(map[string]any{"context": bap.context("search", uuid.NewString()), "message": map[string]any{}})
		_, stranger, _ := ed25519.GenerateKey(rand.Reader)
		keys, _ := ondc.NewKeys(bapID, bapKeyID, base64.StdEncoding.EncodeToString(stranger),
			base64.StdEncoding.EncodeToString(stranger.Public().(ed25519.PublicKey)))
		req := httptest.NewRequest("POST", "/ondc/search", bytes.NewReader(raw))
		req.Header.Set("Authorization", keys.AuthorizationHeader(raw, time.Now(), time.Minute))
		rec := httptest.NewRecorder()
		e.handler.ServeHTTP(rec, req)
		if rec.Code != 401 {
			t.Fatalf("signature by the wrong key must be refused, got %d %s", rec.Code, rec.Body.String())
		}
	})

	searchID := uuid.NewString()
	res := bap.callWith("search", searchID, map[string]any{"intent": map[string]any{"fulfillment": map[string]any{"stops": orderStops()}}}, nil)
	if res.Status != 200 || ackOf(res) != "ACK" {
		t.Fatalf("search: %d %s", res.Status, res.Body)
	}
	catalog := bap.expect("on_search")["message"].(map[string]any)["catalog"].(map[string]any)
	providers := catalog["providers"].([]any)
	if len(providers) != 1 {
		t.Fatalf("catalog should list this provider: %v", catalog)
	}
	items := providers[0].(map[string]any)["items"].([]any)
	if len(items) != 1 || items[0].(map[string]any)["id"] != "ride-auto" {
		t.Fatalf("only the auto driver's ride type should be offered: %v", items)
	}

	t.Run("a replayed message is acknowledged but not processed twice", func(t *testing.T) {
		replay := bap.callWith("search", searchID, map[string]any{"intent": map[string]any{"fulfillment": map[string]any{"stops": orderStops()}}}, nil)
		if replay.Status != 200 || ackOf(replay) != "ACK" {
			t.Fatalf("replay: %d %s", replay.Status, replay.Body)
		}
		time.Sleep(400 * time.Millisecond)
		bap.mu.Lock()
		defer bap.mu.Unlock()
		for _, c := range bap.callbacks {
			if c.Action == "on_search" {
				t.Fatal("a replayed search must not trigger a second on_search")
			}
		}
	})

	if res := bap.call("select", orderMessage("ride-auto", nil)); res.Status != 200 {
		t.Fatalf("select: %d %s", res.Status, res.Body)
	}
	selected := bap.expect("on_select")["message"].(map[string]any)["order"].(map[string]any)
	quote := selected["quote"].(map[string]any)
	price := quote["price"].(map[string]any)["value"].(string)
	if quote["id"] == "" || price == "" || len(quote["breakup"].([]any)) < 2 {
		t.Fatalf("on_select quote: %v", quote)
	}

	if res := bap.call("init", orderMessage("ride-auto", nil)); res.Status != 200 {
		t.Fatalf("init: %d %s", res.Status, res.Body)
	}
	initOrder := bap.expect("on_init")["message"].(map[string]any)["order"].(map[string]any)
	if len(initOrder["payments"].([]any)) != 1 {
		t.Fatalf("on_init payments: %v", initOrder)
	}

	customer := map[string]any{"person": map[string]string{"name": "Asha Rao"}, "contact": map[string]string{"phone": "+919811112222"}}
	confirmMsg := orderMessage("ride-auto", nil)
	confirmMsg["order"].(map[string]any)["fulfillments"].([]map[string]any)[0]["customer"] = customer
	if res := bap.call("confirm", confirmMsg); res.Status != 200 {
		t.Fatalf("confirm: %d %s", res.Status, res.Body)
	}
	confirmBody := bap.expect("on_confirm")
	if confirmBody["message"] == nil {
		t.Fatalf("on_confirm returned an error: %v", confirmBody["error"])
	}
	confirmed := confirmBody["message"].(map[string]any)["order"].(map[string]any)
	orderID := confirmed["id"].(string)
	if confirmed["status"] != "ACTIVE" || orderID == "" {
		t.Fatalf("on_confirm order: %v", confirmed)
	}
	if got := confirmed["quote"].(map[string]any)["price"].(map[string]any)["value"]; got != price {
		t.Fatalf("the quoted price must be honoured: %v != %s", got, price)
	}

	var fare string
	var name *string
	if err := e.pool.QueryRow(t.Context(),
		`SELECT r.estimated_fare::text, u.full_name FROM rides r JOIN users u ON u.id = r.customer_id WHERE r.id = $1`, orderID).Scan(&fare, &name); err != nil {
		t.Fatalf("ride created for ONDC order: %v", err)
	}
	if name == nil || *name != "Asha Rao" {
		t.Fatalf("buyer name should be stored for the driver: %v", name)
	}

	t.Run("confirm without a live quote is rejected with an error callback", func(t *testing.T) {
		other := newBuyerApp(t, e)
		if res := other.call("confirm", orderMessage("ride-auto", nil)); res.Status != 200 {
			t.Fatalf("confirm: %d %s", res.Status, res.Body)
		}
		body := other.expect("on_confirm")
		if body["error"] == nil || body["message"] != nil {
			t.Fatalf("expected an error callback, got %v", body)
		}
	})

	if res := e.do("POST", "/api/match/accept", driver.Token, map[string]any{"rideId": orderID}); res.Status != 200 {
		t.Fatalf("driver accept: %d %s", res.Status, res.Body)
	}
	e.rides.Wait()
	assigned := bap.expectStatus("RIDE_ASSIGNED")
	if assigned["fulfillments"].([]any)[0].(map[string]any)["agent"] == nil {
		t.Fatalf("assigned order should name the driver: %v", assigned)
	}

	if res := bap.call("status", map[string]any{"order_id": orderID}); res.Status != 200 {
		t.Fatalf("status: %d", res.Status)
	}
	polled := bap.expect("on_status")["message"].(map[string]any)["order"].(map[string]any)
	if polled["status"] != "ACTIVE" {
		t.Fatalf("polled status: %v", polled)
	}
	if res := bap.call("status", map[string]any{"order_id": "does-not-exist"}); res.Status != 200 {
		t.Fatalf("status of unknown order is still ACKed: %d", res.Status)
	}
	if body := bap.expect("on_status"); body["error"] == nil {
		t.Fatalf("unknown order must yield an error callback: %v", body)
	}

	if res := e.do("POST", "/api/ride/status", driver.Token, map[string]any{"rideId": orderID, "status": "driver_arrived"}); res.Status != 200 {
		t.Fatalf("arrive: %d %s", res.Status, res.Body)
	}
	arrived := bap.expectStatus("RIDE_ARRIVED_PICKUP")
	auth := arrived["fulfillments"].([]any)[0].(map[string]any)["stops"].([]any)[0].(map[string]any)["authorization"].(map[string]any)
	otp, _ := auth["token"].(string)
	if auth["type"] != "OTP" || len(otp) != 4 {
		t.Fatalf("the buyer app needs the OTP to show the rider: %v", auth)
	}

	if res := e.do("POST", "/api/ride/verify-otp", driver.Token, map[string]any{"rideId": orderID, "otp": otp}); res.Status != 200 {
		t.Fatalf("verify otp: %d %s", res.Status, res.Body)
	}
	bap.expectStatus("RIDE_STARTED")

	if res := bap.call("track", map[string]any{"order_id": orderID}); res.Status != 200 {
		t.Fatalf("track: %d", res.Status)
	}
	tracking := bap.expect("on_track")["message"].(map[string]any)["tracking"].(map[string]any)
	if tracking["status"] != "active" || !strings.HasPrefix(tracking["url"].(string), "https://ride.test/track/") {
		t.Fatalf("tracking: %v", tracking)
	}

	if res := e.do("POST", "/api/ride/status", driver.Token, map[string]any{"rideId": orderID, "status": "ride_completed"}); res.Status != 200 {
		t.Fatalf("complete: %d %s", res.Status, res.Body)
	}
	done := bap.expectStatus("RIDE_ENDED")
	if done["status"] != "COMPLETE" {
		t.Fatalf("completed order: %v", done)
	}

	if res := bap.call("rating", map[string]any{"ratings": []map[string]string{{"id": orderID, "value": "5"}}}); res.Status != 200 {
		t.Fatalf("rating: %d", res.Status)
	}
	if body := bap.expect("on_rating"); body["error"] != nil || body["message"].(map[string]any)["rating_ack"] != true {
		t.Fatalf("on_rating: %v", body)
	}
}

func TestONDCCancellation(t *testing.T) {
	skipShort(t)
	e := shared
	driver := e.seedUser(t, "driver", true)
	e.goOnline(t, driver, pickupLat, pickupLng)
	bap := newBuyerApp(t, e)

	bap.call("select", orderMessage("ride-auto", nil))
	bap.expect("on_select")
	bap.call("confirm", orderMessage("ride-auto", nil))
	orderID := bap.expect("on_confirm")["message"].(map[string]any)["order"].(map[string]any)["id"].(string)

	if res := bap.call("cancel", map[string]any{"order_id": orderID, "cancellation_reason_id": "buyer-changed-mind"}); res.Status != 200 {
		t.Fatalf("cancel: %d %s", res.Status, res.Body)
	}
	cancelled := bap.expect("on_cancel")["message"].(map[string]any)["order"].(map[string]any)
	if cancelled["status"] != "CANCELLED" || cancelled["cancellation"].(map[string]any)["cancelled_by"] != "CONSUMER" {
		t.Fatalf("on_cancel order: %v", cancelled)
	}
}
