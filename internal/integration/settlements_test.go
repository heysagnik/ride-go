package integration

import (
	"context"
	"crypto/ed25519"
	"crypto/rand"
	"encoding/base64"
	"encoding/json"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/go-chi/chi/v5"
	"github.com/google/uuid"
	"github.com/omni/ride/internal/logistics"
	"github.com/omni/ride/internal/platform/config"
	"github.com/omni/ride/internal/platform/maps"
)

// Finished deliveries become money lines: what the buyer app owes, and what each rider is owed the next day.
func TestSettlementsTrackWhatIsOwedAndPaid(t *testing.T) {
	skipShort(t)
	e := shared
	ctx := context.Background()

	pub, priv, _ := ed25519.GenerateKey(rand.Reader)
	svc, err := logistics.New(logistics.Deps{
		Config: config.Logistics{
			Enabled: true, SubscriberID: "lsp.omni.test", SubscriberURL: "https://ride.test/logistics", UniqueKeyID: "log-uk",
			SigningPrivateKey: base64.StdEncoding.EncodeToString(priv), SigningPublicKey: base64.StdEncoding.EncodeToString(pub),
			RegistryURL: "https://registry.test", AdminToken: adminKey, PlatformFeePercent: 10,
		},
		Pool: e.pool, Maps: maps.New("", nil), Queue: e.queue, AppURL: "https://ride.test",
	})
	if err != nil {
		t.Fatal(err)
	}
	router := chi.NewRouter()
	router.Route("/admin/settlements", svc.MountSettlements)

	call := func(method, path, key, body string) (int, string) {
		req := httptest.NewRequest(method, "/admin/settlements/api"+path, strings.NewReader(body))
		if key != "" {
			req.Header.Set("Authorization", "Bearer "+key)
		}
		rec := httptest.NewRecorder()
		router.ServeHTTP(rec, req)
		return rec.Code, rec.Body.String()
	}
	if code, _ := call("GET", "/summary", "", ""); code != 401 {
		t.Fatalf("the money desk needs the admin key: %d", code)
	}

	rider := e.seedUser(t, "driver", true)
	buyer := "=settle-" + uuid.NewString()[:8] // starts like a spreadsheet formula on purpose
	defer func() {
		_, _ = e.pool.Exec(context.Background(), `DELETE FROM logistics_settlements WHERE bap_id = $1`, buyer)
		_, _ = e.pool.Exec(context.Background(), `DELETE FROM logistics_orders WHERE bap_id = $1`, buyer)
	}()
	add := func(state string, fee float64, charge any, daysAgo int) {
		t.Helper()
		_, err := e.pool.Exec(ctx, `
			INSERT INTO logistics_orders (bap_id, bap_uri, order_id, transaction_id, city, state, driver_id, fee, distance_km,
				pickup_lat, pickup_lng, drop_lat, drop_lng, track_token, document, cancel_charge,
				delivered_at, updated_at)
			VALUES ($1, 'https://buyer.test', $2::text, $2::text, 'std:080', $3::varchar, $4, $5, 3, 12.9, 77.5, 12.95, 77.6, $2, '{}', $6::numeric,
				CASE WHEN $3::varchar = 'Order-delivered' THEN now() - make_interval(days => $7) END, now() - make_interval(days => $7))`,
			buyer, uuid.NewString(), state, rider.ProfileID, fee, charge, daysAgo)
		if err != nil {
			t.Fatal(err)
		}
	}
	add("Order-delivered", 50, nil, 3) // owed to the rider already
	add("Cancelled", 30, 30.0, 3)      // cancelled after assignment: the charge is owed
	add("Cancelled", 30, 0.0, 3)       // cancelled free: no money moves
	add("Order-delivered", 40, nil, 0) // finished today: the rider is paid tomorrow

	_, body := call("GET", "/payouts", adminKey, "")
	var due struct {
		Payouts []struct {
			DriverID string  `json:"driverId"`
			Orders   int     `json:"orders"`
			Amount   float64 `json:"amount"`
		} `json:"payouts"`
		Today string `json:"today"`
	}
	if err := json.Unmarshal([]byte(body), &due); err != nil {
		t.Fatal(err, body)
	}
	found := false
	for _, p := range due.Payouts {
		if p.DriverID == rider.ProfileID {
			found = true
			if p.Orders != 2 || p.Amount != 72 {
				t.Fatalf("rider is owed 2 orders and ₹72 (90%% of 50 and 30), got %d and %.2f", p.Orders, p.Amount)
			}
		}
	}
	if !found {
		t.Fatalf("rider should be on the payout list: %s", body)
	}

	if code, _ := call("POST", "/payouts/pay", adminKey, `{"driverId":"`+rider.ProfileID+`","upTo":"`+due.Today+`"}`); code != 400 {
		t.Fatalf("a payment needs its bank reference: %d", code)
	}
	if code, _ := call("POST", "/payouts/pay", adminKey, `{"driverId":"`+rider.ProfileID+`","upTo":"2999-01-01","reference":"UTR1"}`); code != 400 {
		t.Fatalf("a payment cannot cover days that have not happened: %d", code)
	}
	pay := `{"driverId":"` + rider.ProfileID + `","upTo":"` + due.Today + `","reference":"UTR100"}`
	_, paid := call("POST", "/payouts/pay", adminKey, pay)
	if !strings.Contains(paid, `"orders":2`) || !strings.Contains(paid, `"amount":72`) {
		t.Fatalf("paid: %s", paid)
	}
	if _, again := call("POST", "/payouts/pay", adminKey, pay); !strings.Contains(again, `"orders":0`) {
		t.Fatalf("the same orders must not be paid twice: %s", again)
	}

	_, owed := call("GET", "/receivables", adminKey, "")
	if !strings.Contains(owed, `"amount":120`) { // 50 + 30 + 40
		t.Fatalf("the buyer app owes 120: %s", owed)
	}
	recv, _ := json.Marshal(map[string]string{"bapId": buyer, "upTo": due.Today, "reference": "UTR200"})
	if _, got := call("POST", "/receivables/receive", adminKey, string(recv)); !strings.Contains(got, `"orders":3`) || !strings.Contains(got, `"amount":120`) {
		t.Fatalf("received: %s", got)
	}

	code, csvBody := call("GET", "/orders.csv", adminKey, "")
	if code != 200 || !strings.Contains(csvBody, "'"+buyer) || strings.Contains(csvBody, ","+buyer+",") {
		t.Fatalf("a buyer name that looks like a formula must be neutralised in the CSV: %d", code)
	}
	if !strings.Contains(csvBody, "UTR100") || !strings.Contains(csvBody, "UTR200") {
		t.Fatalf("the CSV should carry both bank references")
	}
}
