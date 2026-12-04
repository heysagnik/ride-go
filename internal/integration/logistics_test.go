package integration

import (
	"bytes"
	"context"
	"crypto/ed25519"
	"crypto/rand"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/go-chi/chi/v5"
	"github.com/google/uuid"
	"github.com/omni/ride/internal/logistics"
	"github.com/omni/ride/internal/ondc"
	"github.com/omni/ride/internal/platform/config"
	"github.com/omni/ride/internal/platform/httpx"
	"github.com/omni/ride/internal/platform/maps"
)

const adminKey = "test-admin-key-0123456789-abcdefghij"

func TestLogisticsQuoteAndBook(t *testing.T) {
	skipShort(t)
	e := shared
	ctx := context.Background()

	pub, priv, _ := ed25519.GenerateKey(rand.Reader)
	registry, buyerPriv := newLogisticsRegistry(pub)
	defer registry.Close()

	// Noon in India, so the test does not depend on when it runs.
	offset := time.Until(time.Date(time.Now().Year(), time.Now().Month(), time.Now().Day(), 6, 30, 0, 0, time.UTC))
	now := func() time.Time { return time.Now().Add(offset) }

	callbacks := make(chan map[string]any, 16)
	buyer := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		raw, _ := io.ReadAll(r.Body)
		auth, err := ondc.ParseAuthorization(r.Header.Get("Authorization"))
		if err != nil || ondc.VerifySignature(auth, raw, pub, now(), time.Minute) != nil {
			w.WriteHeader(http.StatusUnauthorized)
			return
		}
		var body map[string]any
		_ = json.Unmarshal(raw, &body)
		callbacks <- body
	}))
	defer buyer.Close()

	// ONDC's network observability API: everything we exchange is logged there, without personal details.
	observed := make(chan map[string]any, 64)
	observability := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var body map[string]any
		if r.Header.Get("Authorization") != "Bearer no-token" || json.NewDecoder(r.Body).Decode(&body) != nil {
			w.WriteHeader(http.StatusUnauthorized)
			return
		}
		select { // never hold up the server once the test has seen enough
		case observed <- body:
		default:
		}
		_, _ = w.Write([]byte(`{"message":"Successful"}`))
	}))
	defer observability.Close()
	buyerKeys, err := ondc.NewKeys(bapID, bapKeyID, base64.StdEncoding.EncodeToString(buyerPriv),
		base64.StdEncoding.EncodeToString(buyerPriv.Public().(ed25519.PublicKey)))
	if err != nil {
		t.Fatal(err)
	}

	svc, err := logistics.New(logistics.Deps{
		Config: config.Logistics{
			Enabled: true, SubscriberID: "lsp.omni.test", SubscriberURL: "https://ride.test/logistics", UniqueKeyID: "log-uk",
			SigningPrivateKey: base64.StdEncoding.EncodeToString(priv), SigningPublicKey: base64.StdEncoding.EncodeToString(pub),
			RegistryURL: registry.URL, BaseFee: 30, BaseKm: 2, PerKm: 8, TaxPercent: 18, ReturnPercent: 50,
			MaxWeightKg: 10, MaxDistanceKm: 8, OpenHour: 9, CloseHour: 21,
			AdminToken: adminKey, NOURL: observability.URL, NOToken: "no-token",
		},
		Pool: e.pool, Maps: maps.New("", nil), Queue: e.queue, Now: now, AppURL: "https://ride.test",
	})
	if err != nil {
		t.Fatal(err)
	}
	router := chi.NewRouter()
	router.Route("/logistics", svc.Mount)
	router.Route("/admin/complaints", svc.MountComplaints)
	var riderUser string
	riderAPI := chi.NewRouter()
	riderAPI.Use(func(next http.Handler) http.Handler {
		return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			next.ServeHTTP(w, r.WithContext(httpx.WithUser(r.Context(), httpx.User{ID: riderUser, Role: "driver", IsVerified: true})))
		})
	})
	riderAPI.Route("/api/delivery", svc.MountRider)

	rider := e.seedUser(t, "driver", true)
	if _, err := e.pool.Exec(ctx, `UPDATE driver_profiles SET vehicle_type = 'bike' WHERE id = $1`, rider.ProfileID); err != nil {
		t.Fatal(err)
	}
	e.goOnline(t, rider, 12.9260, 77.5940)
	defer func() {
		_, _ = e.pool.Exec(context.Background(), `DELETE FROM driver_availability WHERE driver_id = $1`, rider.ProfileID)
	}()

	txn := uuid.NewString()
	call := func(action string, message any) {
		t.Helper()
		raw, _ := json.Marshal(map[string]any{"context": map[string]any{
			"domain": "ONDC:LOG10", "country": "IND", "city": "std:080", "action": action, "core_version": "1.2.5",
			"bap_id": bapID, "bap_uri": buyer.URL, "transaction_id": txn, "message_id": uuid.NewString(),
			"timestamp": now().UTC().Format("2006-01-02T15:04:05.000Z"), "ttl": "PT30S",
		}, "message": message})
		req := httptest.NewRequest("POST", "/logistics/"+action, bytes.NewReader(raw))
		req.Header.Set("Authorization", buyerKeys.AuthorizationHeader(raw, now(), 5*time.Minute))
		rec := httptest.NewRecorder()
		router.ServeHTTP(rec, req)
		if rec.Code != 200 {
			t.Fatalf("%s: %d %s", action, rec.Code, rec.Body.String())
		}
	}
	expect := func() map[string]any {
		t.Helper()
		select {
		case body := <-callbacks:
			return body
		case <-time.After(15 * time.Second):
			t.Fatal("no callback")
			return nil
		}
	}

	pickup := map[string]any{"location": map[string]any{"gps": "12.9250,77.5938"}}
	drop := map[string]any{"location": map[string]any{"gps": "12.9063,77.5857"}}
	search := func(weight float64, end map[string]any) {
		call("search", map[string]any{"intent": map[string]any{
			"category":                  map[string]string{"id": "Immediate Delivery"},
			"fulfillment":               map[string]any{"type": "Delivery", "start": pickup, "end": end},
			"@ondc/org/payload_details": map[string]any{"weight": map[string]any{"unit": "kilogram", "value": weight}},
		}})
	}

	search(25, drop)
	search(1, map[string]any{"location": map[string]any{"gps": "13.0500,77.5900"}})
	select {
	case body := <-callbacks:
		t.Fatalf("unserviceable searches must not be answered: %v", body)
	case <-time.After(3 * time.Second):
	}

	search(1, drop)
	seen := map[string]map[string]any{}
	for deadline := time.After(15 * time.Second); len(seen) < 4; {
		select {
		case body := <-observed:
			seen[body["type"].(string)] = body
		case <-deadline:
			t.Fatalf("network observability got only %v", seen)
		}
	}
	for _, typ := range []string{"search", "search_response", "on_search", "on_search_response"} {
		if seen[typ] == nil {
			t.Fatalf("network observability is missing %s: %v", typ, seen)
		}
	}
	if ack := seen["search_response"]["data"].(map[string]any)["message"].(map[string]any)["ack"].(map[string]any)["status"]; ack != "ACK" {
		t.Fatalf("our ACK should be logged: %v", seen["search_response"])
	}
	catalog := expect()["message"].(map[string]any)["catalog"].(map[string]any)
	provider := catalog["bpp/providers"].([]any)[0].(map[string]any)
	price := provider["items"].([]any)[0].(map[string]any)["price"].(map[string]any)["value"].(string)

	fulfillments := []any{map[string]any{"id": "1", "type": "Delivery", "start": pickup, "end": drop}}
	items := []any{map[string]any{"id": "I1", "fulfillment_id": "1"}}
	call("init", map[string]any{"order": map[string]any{"provider": map[string]string{"id": "P1"}, "items": items, "fulfillments": fulfillments}})
	initialised := expect()["message"].(map[string]any)["order"].(map[string]any)
	if list := initialised["tags"].([]any)[0].(map[string]any)["list"].([]any); len(list) != 1 || list[0].(map[string]any)["code"] != "static_terms" {
		t.Fatalf("on_init may only carry static terms: %v", list)
	}
	quote := initialised["quote"].(map[string]any)
	if got := quote["price"].(map[string]any)["value"]; got != price {
		t.Fatalf("init price %v differs from search %v", got, price)
	}

	orderID := "LO-" + uuid.NewString()
	confirm := func(total string) map[string]any {
		call("confirm", map[string]any{"order": map[string]any{
			"id": orderID, "state": "Created", "items": items,
			"quote": map[string]any{"price": map[string]string{"currency": "INR", "value": total}},
			"fulfillments": []any{map[string]any{"id": "1", "type": "Delivery", "start": pickup, "end": drop,
				"tags": []any{map[string]any{"code": "state", "list": []any{map[string]string{"code": "ready_to_ship", "value": "no"}}}}}},
		}})
		return expect()
	}
	if wrong := confirm("1.00"); wrong["error"] == nil {
		t.Fatalf("a changed price must be refused: %v", wrong)
	}
	for range 2 {
		order := confirm(price)["message"].(map[string]any)["order"].(map[string]any)
		if order["state"] != "Accepted" {
			t.Fatalf("confirm: %v", order)
		}
	}
	var n int
	if err := e.pool.QueryRow(ctx, `SELECT count(*) FROM logistics_orders WHERE bap_id = $1 AND order_id = $2`, bapID, orderID).Scan(&n); err != nil || n != 1 {
		t.Fatalf("repeated confirm must keep one order: %d %v", n, err)
	}

	// ---- fulfilment -------------------------------------------------------

	riderUser = rider.ID
	var deliveryID, token string
	if err := e.pool.QueryRow(ctx, `SELECT id::text, track_token FROM logistics_orders WHERE bap_id = $1 AND order_id = $2`, bapID, orderID).
		Scan(&deliveryID, &token); err != nil {
		t.Fatal(err)
	}
	api := func(method, path, body string, want int) map[string]any {
		t.Helper()
		rec := httptest.NewRecorder()
		riderAPI.ServeHTTP(rec, httptest.NewRequest(method, "/api/delivery"+path, bytes.NewBufferString(body)))
		if rec.Code != want {
			t.Fatalf("%s %s: %d %s", method, path, rec.Code, rec.Body.String())
		}
		var out map[string]any
		_ = json.Unmarshal(rec.Body.Bytes(), &out)
		return out
	}
	// callback waits for the next callback of an action, skipping others.
	callback := func(action string) map[string]any {
		t.Helper()
		for {
			if body := expect(); body["context"].(map[string]any)["action"] == action {
				return body
			}
		}
	}
	until := func(action, state string) map[string]any {
		t.Helper()
		for {
			order := callback(action)["message"].(map[string]any)["order"].(map[string]any)
			first := order["fulfillments"].([]any)[0].(map[string]any)
			if first["state"].(map[string]any)["descriptor"].(map[string]any)["code"] == state {
				return order
			}
		}
	}
	move := func(state, code string, want int) {
		t.Helper()
		api("POST", "/jobs/"+deliveryID+"/state", `{"state":"`+state+`","code":"`+code+`"}`, want)
	}

	if list := api("GET", "/jobs", "", 200); len(list["available"].([]any)) == 0 {
		t.Fatalf("the rider should see the job: %v", list)
	}
	owed := func(order map[string]any) string {
		return order["quote"].(map[string]any)["price"].(map[string]any)["value"].(string)
	}

	// A released job is not offered back to the rider who gave it up.
	api("POST", "/jobs/"+deliveryID+"/accept", "", 200)
	api("POST", "/jobs/"+deliveryID+"/release", "", 200)
	api("POST", "/jobs/"+deliveryID+"/accept", "", 409)
	if list := api("GET", "/jobs", "", 200); len(list["available"].([]any)) != 0 {
		t.Fatalf("released job offered again: %v", list)
	}
	if _, err := e.pool.Exec(ctx, `UPDATE logistics_orders SET released_by = '{}' WHERE id = $1`, deliveryID); err != nil {
		t.Fatal(err)
	}
	api("POST", "/jobs/"+deliveryID+"/accept", "", 200)
	api("POST", "/jobs/"+deliveryID+"/accept", "", 409)
	assigned := until("on_status", "Agent-assigned")
	if assigned["fulfillments"].([]any)[0].(map[string]any)["agent"] == nil {
		t.Fatalf("the buyer should learn the rider: %v", assigned)
	}

	call("update", map[string]any{"update_target": "fulfillment", "order": map[string]any{"id": orderID, "fulfillments": []any{map[string]any{
		"id": "1", "start": map[string]any{"instructions": map[string]string{"code": "5", "short_desc": "1234"}},
		"end":  map[string]any{"instructions": map[string]string{"code": "5", "short_desc": "9876"}},
		"tags": []any{map[string]any{"code": "state", "list": []any{map[string]string{"code": "ready_to_ship", "value": "yes"}}}},
	}}}})
	updated := until("on_update", "Agent-assigned")
	for _, entry := range updated["fulfillments"].([]any) {
		tags, _ := entry.(map[string]any)["tags"].([]any)
		for _, tag := range tags {
			if code := tag.(map[string]any)["code"]; code == "state" || code == "rider_check" {
				t.Fatalf("on_update may not carry the %v tag", code)
			}
		}
	}

	move("Order-delivered", "9876", 400)
	move("At-pickup", "", 200)
	move("Order-picked-up", "0000", 400)
	move("Order-picked-up", "1234", 200)
	move("Out-for-delivery", "", 200)

	call("track", map[string]any{"order_id": orderID})
	tracking := callback("on_track")["message"].(map[string]any)["tracking"].(map[string]any)
	if tracking["status"] != "active" || tracking["url"] != "https://ride.test/track/"+token {
		t.Fatalf("tracking: %v", tracking)
	}
	if res := e.do("GET", "/api/safety/share-trip/"+token, "", nil); res.Status != 200 || res.JSON(t)["driver"] == nil {
		t.Fatalf("tracking page data: %d %s", res.Status, res.Body)
	}

	move("At-delivery", "", 200)
	move("Order-delivered", "9876", 200)
	done := until("on_status", "Order-delivered")
	if done["state"] != "Completed" || done["payment"].(map[string]any)["status"] == nil {
		t.Fatalf("delivered order: %v", done)
	}
	if done["items"].([]any)[0].(map[string]any)["time"] == nil {
		t.Fatalf("items need a delivery time: %v", done["items"])
	}
	forward := done["fulfillments"].([]any)[0].(map[string]any)
	for _, end := range []string{"start", "end"} {
		if forward[end].(map[string]any)["time"].(map[string]any)["timestamp"] == nil {
			t.Fatalf("%s timestamp missing: %v", end, forward[end])
		}
	}
	if res := e.do("GET", "/api/safety/share-trip/"+token, "", nil); res.JSON(t)["driver"] != nil {
		t.Fatalf("the rider must be hidden once delivered: %s", res.Body)
	}
	call("cancel", map[string]any{"order_id": orderID, "cancellation_reason_id": "001"})
	if body := callback("on_cancel"); body["error"] == nil {
		t.Fatalf("a delivered order cannot be cancelled: %v", body)
	}

	// Cancelling after pickup sends the goods back.
	orderID = "LO-" + uuid.NewString()
	if order := confirm(price)["message"].(map[string]any)["order"].(map[string]any); order["state"] != "Accepted" {
		t.Fatalf("second order: %v", order)
	}
	if err := e.pool.QueryRow(ctx, `SELECT id::text FROM logistics_orders WHERE bap_id = $1 AND order_id = $2`, bapID, orderID).Scan(&deliveryID); err != nil {
		t.Fatal(err)
	}
	api("POST", "/jobs/"+deliveryID+"/accept", "", 200)
	move("At-pickup", "", 200)
	move("Order-picked-up", "", 200)
	call("cancel", map[string]any{"order_id": orderID, "cancellation_reason_id": "001"})
	cancelled := until("on_cancel", "RTO")
	// Fee 30 or more, plus half of it again for the return.
	legs := cancelled["fulfillments"].([]any)
	if legs[1].(map[string]any)["start"] == nil || legs[0].(map[string]any)["tags"] == nil {
		t.Fatalf("return needs its start time and event tag: %v", legs)
	}
	fee, _ := strconv.ParseFloat(price, 64)
	if want := fmt.Sprintf("%.2f", fee*1.5); owed(cancelled) != want {
		t.Fatalf("cancelled after pickup should owe %s, got %s", want, owed(cancelled))
	}
	// The order stays open while the goods travel back to the sender.
	if cancelled["state"] != "In-progress" || len(cancelled["fulfillments"].([]any)) != 2 {
		t.Fatalf("return to origin: %v", cancelled)
	}
	move("RTO-Delivered", "", 200)
	until("on_status", "RTO")

	// A rider who cannot deliver starts the return, and the buyer gets a cancellation.
	orderID = "LO-" + uuid.NewString()
	confirm(price)
	if err := e.pool.QueryRow(ctx, `SELECT id::text FROM logistics_orders WHERE bap_id = $1 AND order_id = $2`, bapID, orderID).Scan(&deliveryID); err != nil {
		t.Fatal(err)
	}
	api("POST", "/jobs/"+deliveryID+"/accept", "", 200)
	move("At-pickup", "", 200)
	move("Order-picked-up", "", 200)
	move("Out-for-delivery", "", 200)
	move("RTO-Initiated", "", 200)
	failed := until("on_cancel", "RTO")
	if failed["cancellation"] == nil || failed["state"] != "In-progress" {
		t.Fatalf("undeliverable order: %v", failed)
	}
	if reason := failed["cancellation"].(map[string]any)["reason"].(map[string]any)["id"]; reason != "126" {
		t.Fatalf("buyer not found is reason 126, got %v", reason)
	}
	move("RTO-Disposed", "", 400)
	move("RTO-Delivered", "", 200)
	until("on_status", "RTO")

	// A parcel the buyer does not want back is disposed of, with no return charge.
	orderID = "LO-" + uuid.NewString()
	confirm(price)
	// Replies are sent a moment after the request, so the order may not be stored yet.
	for deadline := time.Now().Add(10 * time.Second); ; time.Sleep(100 * time.Millisecond) {
		err := e.pool.QueryRow(ctx, `UPDATE logistics_orders SET return_to_origin = false WHERE bap_id = $1 AND order_id = $2 RETURNING id::text`,
			bapID, orderID).Scan(&deliveryID)
		if err == nil {
			break
		}
		if time.Now().After(deadline) {
			t.Fatal(err)
		}
	}
	api("POST", "/jobs/"+deliveryID+"/accept", "", 200)
	move("At-pickup", "", 200)
	move("Order-picked-up", "", 200)
	move("Out-for-delivery", "", 200)
	move("RTO-Initiated", "", 200)
	if disposal := until("on_cancel", "RTO"); owed(disposal) != price {
		t.Fatalf("no return charge without a return: %s, fee %s", owed(disposal), price)
	}
	move("RTO-Delivered", "", 400)
	move("RTO-Disposed", "", 200)
	until("on_status", "RTO")
	api("GET", "/jobs", "", 200)

	// ---- complaints -------------------------------------------------------

	issueID := "ISSUE-" + uuid.NewString()
	complaint := func(id, order, status string, actions ...string) map[string]any {
		list := []any{}
		for _, a := range actions {
			list = append(list, map[string]any{"id": a, "descriptor": map[string]string{"code": "OPEN"}, "action_by": "NP1"})
		}
		return map[string]any{"issue": map[string]any{
			"id": id, "status": status, "level": "ISSUE", "descriptor": map[string]string{"code": "FLM01"},
			"refs":    []any{map[string]string{"ref_type": "ORDER", "ref_id": order}, map[string]string{"ref_type": "FULFILLMENT", "ref_id": "1"}},
			"actors":  []any{map[string]string{"id": "NP1", "type": "INTERFACING_NP"}},
			"actions": list,
		}}
	}
	answer := func() map[string]any {
		return callback("on_issue")
	}
	call("issue", complaint(issueID, orderID, "OPEN", "A1"))
	first := answer()["message"].(map[string]any)["issue"].(map[string]any)
	trail := first["actions"].([]any)
	if first["status"] != "PROCESSING" || len(trail) != 2 || first["respondent_ids"] == nil {
		t.Fatalf("acknowledgement: %v", first)
	}

	// The next step keeps the earlier trail and is acknowledged once.
	call("issue", complaint(issueID, orderID, "OPEN", "A1", "A2"))
	if next := answer()["message"].(map[string]any)["issue"].(map[string]any); len(next["actions"].([]any)) != 4 {
		t.Fatalf("trail: %v", next["actions"])
	}
	call("issue", complaint(issueID, orderID, "CLOSED", "A1", "A2", "A3"))
	// Closing is not answered, so wait for the record itself.
	for deadline := time.Now().Add(10 * time.Second); ; time.Sleep(50 * time.Millisecond) {
		var status string
		if err := e.pool.QueryRow(ctx, `SELECT status FROM igm_issues WHERE issue_id = $1`, issueID).Scan(&status); err != nil {
			t.Fatal(err)
		}
		if status == "CLOSED" {
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("complaint was not closed")
		}
	}
	call("issue_status", map[string]any{"issue_id": issueID})
	if got := callback("on_issue_status")["message"].(map[string]any)["issue"].(map[string]any); got["status"] != "CLOSED" {
		t.Fatalf("status: %v", got)
	}
	call("issue_status", map[string]any{"issue_id": "nope"})
	if body := callback("on_issue_status"); body["error"].(map[string]any)["code"] != "IGM005" {
		t.Fatalf("unknown issue: %v", body)
	}
	own := txn
	txn = uuid.NewString()
	call("issue", complaint("ISSUE-"+uuid.NewString(), "no-such-order", "OPEN", "A1"))
	if body := answer(); body["error"].(map[string]any)["code"] != "IGM002" {
		t.Fatalf("unknown order: %v", body)
	}
	txn = own
	// Placeholder ids within the order's own transaction still find it.
	placeholder := "ISSUE-" + uuid.NewString()
	call("issue", complaint(placeholder, "O1", "CLOSED", "A1"))
	// Closing is not answered: wait until it is recorded before opening the next complaint.
	for deadline := time.Now().Add(10 * time.Second); ; time.Sleep(50 * time.Millisecond) {
		var status string
		err := e.pool.QueryRow(ctx, `SELECT status FROM igm_issues WHERE issue_id = $1`, placeholder).Scan(&status)
		if err == nil && status == "CLOSED" {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("placeholder complaint was not closed: %q %v", status, err)
		}
	}

	// ---- working a complaint ----------------------------------------------

	second := "ISSUE-" + uuid.NewString()
	step := func(status string, last map[string]any, earlier ...string) {
		body := complaint(second, orderID, status, earlier...)
		fields := body["issue"].(map[string]any)
		fields["actions"] = append(fields["actions"].([]any), last)
		call("issue", body)
	}
	entry := func(id, code, ref string) map[string]any {
		return map[string]any{"id": id, "ref_id": ref, "descriptor": map[string]string{"code": code}, "action_by": "NP1"}
	}
	desk := func(method, path, key, body string) (int, map[string]any) {
		req := httptest.NewRequest(method, "/admin/complaints/api"+path, strings.NewReader(body))
		req.Header.Set("Authorization", "Bearer "+key)
		rec := httptest.NewRecorder()
		router.ServeHTTP(rec, req)
		var out map[string]any
		_ = json.Unmarshal(rec.Body.Bytes(), &out)
		return rec.Code, out
	}
	sent := func(action string) map[string]any {
		t.Helper()
		body := callback(action)
		message, ok := body["message"].(map[string]any)
		if !ok {
			t.Fatalf("%s carried no message: %v", action, body)
		}
		return message
	}
	latest := func(issue map[string]any) string {
		all := issue["actions"].([]any)
		return all[len(all)-1].(map[string]any)["descriptor"].(map[string]any)["code"].(string)
	}

	step("OPEN", entry("B1", "OPEN", ""))
	sent("on_issue")
	if code, _ := desk("GET", "/", "wrong", ""); code != 401 {
		t.Fatalf("desk without the key: %d", code)
	}
	var ref string
	_, listed := desk("GET", "/", adminKey, "")
	for _, c := range listed["complaints"].([]any) {
		if row := c.(map[string]any); row["issueId"] == second {
			ref = row["ref"].(string)
		}
	}
	if code, detail := desk("GET", "/"+ref, adminKey, ""); code != 200 || detail["delivery"] == nil {
		t.Fatalf("detail: %d %v", code, detail)
	}

	if code, out := desk("POST", "/"+ref+"/request-info", adminKey, `{"question":"Please send a photo"}`); code != 200 {
		t.Fatalf("request info: %d %v", code, out)
	}
	if got := sent("on_issue")["issue"].(map[string]any); latest(got) != "INFO_REQUESTED" {
		t.Fatalf("question: %v", got)
	}
	// A buyer may retell our steps under its own ids and name us its own way; neither is taken over.
	echo := complaint(second, orderID, "PROCESSING", "B1")
	fields := echo["issue"].(map[string]any)
	fields["actors"] = append(fields["actors"].([]any),
		map[string]string{"id": "NP2", "type": "COUNTERPARTY_NP"}, map[string]string{"id": "NP2-GRO", "type": "COUNTERPARTY_NP_GRO"})
	fields["actions"] = append(fields["actions"].([]any),
		map[string]any{"id": "echoed", "action_by": "NP2", "descriptor": map[string]string{"code": "INFO_REQUESTED"}},
		entry("B2", "INFO_PROVIDED", ""))
	call("issue", echo)
	got := sent("on_issue")["issue"].(map[string]any)
	if latest(got) != "PROCESSING" {
		t.Fatalf("after information: %v", got)
	}
	if raw, _ := json.Marshal(got); strings.Contains(string(raw), "NP2") || strings.Contains(string(raw), "echoed") {
		t.Fatalf("their account of us was taken over: %s", raw)
	}

	if code, _ := desk("POST", "/"+ref+"/propose", adminKey, `{"options":[{"code":"REFUND","note":"too much","refundAmount":100000}]}`); code != 400 {
		t.Fatalf("a refund above the total was accepted: %d", code)
	}
	if code, out := desk("POST", "/"+ref+"/propose", adminKey,
		`{"options":[{"code":"REFUND","note":"fee back","refundAmount":10},{"code":"NO_ACTION","note":"on time"}]}`); code != 200 {
		t.Fatalf("propose: %d %v", code, out)
	}
	offer := sent("on_issue")["issue"].(map[string]any)
	options := offer["resolutions"].([]any)
	if latest(offer) != "RESOLUTION_PROPOSED" || len(options) != 3 {
		t.Fatalf("offer: %v", offer)
	}
	chosen := options[1].(map[string]any)["id"].(string)
	step("PROCESSING", entry("B3", "RESOLUTION_ACCEPTED", chosen), "B1", "B2")
	if got := sent("on_issue")["issue"].(map[string]any); got["status"] != "RESOLVED" || latest(got) != "RESOLVED" {
		t.Fatalf("acceptance: %v", got)
	}
	if code, _ := desk("POST", "/"+ref+"/resolve", adminKey, `{"note":"again"}`); code != 409 {
		t.Fatalf("a resolved complaint was resolved again: %d", code)
	}
	step("CLOSED", entry("B4", "CLOSED", ""), "B1", "B2", "B3")
	order := sent("on_update")["order"].(map[string]any)
	tags, _ := json.Marshal(order["tags"])
	if !strings.Contains(string(tags), "igm_request") || !strings.Contains(string(tags), second) {
		t.Fatalf("order update: %s", tags)
	}

	// Nothing to change on the order when all we offered was no action, whatever id the buyer names.
	third := "ISSUE-" + uuid.NewString()
	raise := func(status string, actions ...map[string]any) {
		body := complaint(third, orderID, status)
		fields := body["issue"].(map[string]any)
		fields["descriptor"] = map[string]string{"code": "FLM02"}
		for _, a := range actions {
			fields["actions"] = append(fields["actions"].([]any), a)
		}
		call("issue", body)
	}
	raise("OPEN", entry("C1", "OPEN", ""))
	sent("on_issue")
	_, listed = desk("GET", "/", adminKey, "")
	for _, c := range listed["complaints"].([]any) {
		if row := c.(map[string]any); row["issueId"] == third {
			ref = row["ref"].(string)
		}
	}
	if code, out := desk("POST", "/"+ref+"/propose", adminKey, `{"options":[{"code":"NO_ACTION","note":"on time"}]}`); code != 200 {
		t.Fatalf("propose no action: %d %v", code, out)
	}
	sent("on_issue")
	raise("PROCESSING", entry("C2", "RESOLUTION_ACCEPTED", "R2"))
	sent("on_issue")
	raise("CLOSED", entry("C3", "CLOSED", ""))
	select {
	case body := <-callbacks:
		t.Fatalf("closing a no-action complaint sent %v", body["context"])
	case <-time.After(3 * time.Second):
	}

	// ---- two deliveries on one trip ----------------------------------------

	if _, err := e.pool.Exec(ctx, `UPDATE logistics_orders SET state = 'Cancelled' WHERE driver_id = $1 OR (driver_id IS NULL AND bap_id = $2)`,
		rider.ProfileID, bapID); err != nil {
		t.Fatal(err)
	}
	book := func() string {
		t.Helper()
		orderID = "LO-" + uuid.NewString()
		confirm(price)
		var id string
		if err := e.pool.QueryRow(ctx, `SELECT id::text FROM logistics_orders WHERE bap_id = $1 AND order_id = $2`, bapID, orderID).Scan(&id); err != nil {
			t.Fatal(err)
		}
		return id
	}
	one, two, three := book(), book(), book()
	api("POST", "/jobs/"+one+"/accept", "", 200)
	offered := api("GET", "/jobs", "", 200)["available"].([]any)
	if len(offered) == 0 || offered[0].(map[string]any)["extraKm"] == nil {
		t.Fatalf("a job on the same route should be offered with what it adds: %v", offered)
	}
	api("POST", "/jobs/"+two+"/accept", "", 200)
	board := api("GET", "/jobs", "", 200)
	if len(board["jobs"].([]any)) != 2 || len(board["stops"].([]any)) != 4 || board["active"] == nil || len(board["available"].([]any)) != 0 {
		t.Fatalf("two-delivery trip: %v", board)
	}
	api("POST", "/jobs/"+three+"/accept", "", 409)
}

func newLogisticsRegistry(participant ed25519.PublicKey) (*httptest.Server, ed25519.PrivateKey) {
	pub, priv, _ := ed25519.GenerateKey(rand.Reader)
	return httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		raw, _ := io.ReadAll(r.Body)
		auth, err := ondc.ParseAuthorization(r.Header.Get("Authorization"))
		if err != nil || ondc.VerifySignature(auth, raw, participant, time.Now(), 24*time.Hour) != nil {
			w.WriteHeader(http.StatusUnauthorized)
			return
		}
		_ = json.NewEncoder(w).Encode([]map[string]string{{
			"subscriber_id": bapID, "ukId": bapKeyID, "type": "BAP", "status": "SUBSCRIBED",
			"signing_public_key": base64.StdEncoding.EncodeToString(pub),
		}})
	})), priv
}

// The registry reads this page to confirm we own the domain: the portal's request id, signed with our key.
func TestLogisticsSiteVerificationIsSigned(t *testing.T) {
	pub, priv, _ := ed25519.GenerateKey(rand.Reader)
	svc, err := logistics.New(logistics.Deps{
		Config: config.Logistics{
			Enabled: true, SubscriberID: "lsp.omni.test", SubscriberURL: "https://ride.test/logistics", UniqueKeyID: "log-uk",
			SigningPrivateKey: base64.StdEncoding.EncodeToString(priv), SigningPublicKey: base64.StdEncoding.EncodeToString(pub),
			RegistryURL: "https://registry.test", SiteRequestID: "req-123",
		},
		Pool: shared.pool, Maps: maps.New("", nil), Queue: shared.queue,
	})
	if err != nil {
		t.Fatal(err)
	}
	rec := httptest.NewRecorder()
	svc.SiteVerification(rec, httptest.NewRequest("GET", "/ondc-site-verification.html", nil))
	body := rec.Body.String()
	start := strings.Index(body, `content="`) + len(`content="`)
	sig, err := base64.StdEncoding.DecodeString(body[start : start+strings.Index(body[start:], `"`)])
	if rec.Code != 200 || err != nil || !ed25519.Verify(pub, []byte("req-123"), sig) {
		t.Fatalf("site verification must carry the request id signed with our key: %d %s", rec.Code, body)
	}
}
