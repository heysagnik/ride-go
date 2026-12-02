package integration

import (
	"bytes"
	"context"
	"crypto/ed25519"
	"crypto/rand"
	"encoding/base64"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/go-chi/chi/v5"
	"github.com/google/uuid"
	"github.com/omni/ride/internal/logistics"
	"github.com/omni/ride/internal/ondc"
	"github.com/omni/ride/internal/platform/config"
	"github.com/omni/ride/internal/platform/maps"
)

// A buyer app reconciles what it owes us before paying: we agree where our figures match, and give ours where they don't.
func TestReconAgreesOrShowsTheDifference(t *testing.T) {
	skipShort(t)
	e := shared
	ctx := context.Background()

	pub, priv, _ := ed25519.GenerateKey(rand.Reader)
	registry, buyerPriv := newLogisticsRegistry(pub)
	defer registry.Close()
	answers := make(chan map[string]any, 4)
	buyer := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		raw, _ := io.ReadAll(r.Body)
		auth, err := ondc.ParseAuthorization(r.Header.Get("Authorization"))
		if err != nil || ondc.VerifySignature(auth, raw, pub, time.Now(), time.Minute) != nil {
			w.WriteHeader(http.StatusUnauthorized)
			return
		}
		var body map[string]any
		_ = json.Unmarshal(raw, &body)
		answers <- body
		_, _ = w.Write([]byte(`{"message":{"ack":{"status":"ACK"}}}`))
	}))
	defer buyer.Close()
	buyerKeys, err := ondc.NewKeys(bapID, bapKeyID, base64.StdEncoding.EncodeToString(buyerPriv),
		base64.StdEncoding.EncodeToString(buyerPriv.Public().(ed25519.PublicKey)))
	if err != nil {
		t.Fatal(err)
	}
	svc, err := logistics.New(logistics.Deps{
		Config: config.Logistics{
			Enabled: true, SubscriberID: "lsp.omni.test", SubscriberURL: "https://ride.test/logistics", UniqueKeyID: "log-uk",
			SigningPrivateKey: base64.StdEncoding.EncodeToString(priv), SigningPublicKey: base64.StdEncoding.EncodeToString(pub),
			RegistryURL: registry.URL,
		},
		Pool: e.pool, Maps: maps.New("", nil), Queue: e.queue, AppURL: "https://ride.test",
	})
	if err != nil {
		t.Fatal(err)
	}
	router := chi.NewRouter()
	router.Route("/rsf", svc.MountRSF)

	matching, short := "RO-"+uuid.NewString(), "RO-"+uuid.NewString()
	defer func() {
		_, _ = e.pool.Exec(context.Background(), `DELETE FROM logistics_orders WHERE order_id IN ($1, $2)`, matching, short)
	}()
	for _, o := range []struct {
		id  string
		fee float64
	}{{matching, 50}, {short, 40}} {
		if _, err := e.pool.Exec(ctx, `
			INSERT INTO logistics_orders (bap_id, bap_uri, order_id, transaction_id, city, state, fee, distance_km, pickup_lat, pickup_lng,
				drop_lat, drop_lng, track_token, document, delivered_at)
			VALUES ($1, $2, $3::text, $3::text, 'std:080', 'Order-delivered', $4, 3, 12.9, 77.5, 12.95, 77.6, $3::text, '{}', now())`,
			bapID, buyer.URL, o.id, o.fee); err != nil {
			t.Fatal(err)
		}
	}

	settlement := func(id, amount string) map[string]any {
		zero := map[string]string{"currency": "INR", "value": "0.00"}
		return map[string]any{"id": id, "payment_id": "P-" + id, "status": "PENDING", "amount": map[string]string{"currency": "INR", "value": amount},
			"commission": zero, "withholding_amount": zero, "tcs": zero, "tds": zero, "updated_at": time.Now().UTC().Format(time.RFC3339)}
	}
	order := func(id, amount string) map[string]any {
		return map[string]any{"id": id, "amount": map[string]string{"currency": "INR", "value": amount}, "settlements": []any{settlement("S-"+id, amount)}}
	}
	recon := map[string]any{
		"context": map[string]any{
			"domain": "ONDC:NTS10", "location": map[string]any{"country": map[string]string{"code": "IND"}, "city": map[string]string{"code": "*"}},
			"version": "2.0.0", "action": "recon", "bap_id": bapID, "bap_uri": buyer.URL, "bpp_id": "lsp.omni.test", "bpp_uri": "https://ride.test/rsf",
			"transaction_id": uuid.NewString(), "message_id": uuid.NewString(), "timestamp": time.Now().UTC().Format("2006-01-02T15:04:05.000Z"), "ttl": "P1D",
		},
		"message": map[string]any{"orders": []any{order(matching, "50.00"), order(short, "35.00")}},
	}
	send := func(recon map[string]any) map[string]any {
		t.Helper()
		ctxt := recon["context"].(map[string]any)
		ctxt["message_id"], ctxt["timestamp"] = uuid.NewString(), time.Now().UTC().Format("2006-01-02T15:04:05.000Z")
		raw, _ := json.Marshal(recon)
		req := httptest.NewRequest("POST", "/rsf/recon", bytes.NewReader(raw))
		req.Header.Set("Authorization", buyerKeys.AuthorizationHeader(raw, time.Now(), 5*time.Minute))
		rec := httptest.NewRecorder()
		router.ServeHTTP(rec, req)
		if rec.Code != 200 {
			t.Fatalf("recon: %d %s", rec.Code, rec.Body.String())
		}
		select {
		case reply := <-answers:
			return reply
		case <-time.After(15 * time.Second):
			t.Fatal("no on_recon")
			return nil
		}
	}
	reply := send(recon)
	c := reply["context"].(map[string]any)
	if c["action"] != "on_recon" || c["message_id"] != recon["context"].(map[string]any)["message_id"] || c["bpp_uri"] != recon["context"].(map[string]any)["bpp_uri"] {
		t.Fatalf("on_recon context must answer the recon: %v", c)
	}
	orders := reply["message"].(map[string]any)["orders"].([]any)
	byID := map[string]map[string]any{}
	for _, o := range orders {
		byID[o.(map[string]any)["id"].(string)] = o.(map[string]any)
	}
	agreed := byID[matching]
	first := agreed["settlements"].([]any)[0].(map[string]any)
	if agreed["recon_accord"] != true || first["due_date"] == nil {
		t.Fatalf("a matching order is agreed, with a due date: %v", agreed)
	}
	differs := byID[short]
	amount := differs["settlements"].([]any)[0].(map[string]any)["amount"].(map[string]any)
	if differs["recon_accord"] != false || differs["amount"].(map[string]any)["value"] != "40.00" || amount["value"] != "40.00" || amount["diff_value"] != "5.00" {
		t.Fatalf("a short order shows our figure and the difference: %v", differs)
	}

	// Version 2.1.0 names the settlement state per side and carries the order quote.
	v21 := order(matching, "50.00")
	st := v21["settlements"].([]any)[0].(map[string]any)
	delete(st, "status")
	st["receiver_status"], st["counterparty_id"] = "PENDING", "lsp.omni.test"
	delete(v21, "amount")
	v21["status"], v21["quote"] = "COMPLETED", map[string]any{"price": map[string]string{"currency": "INR", "value": "50.00"}}
	recon["context"].(map[string]any)["version"] = "2.1.0"
	recon["message"] = map[string]any{"orders": []any{v21}}
	got := send(recon)["message"].(map[string]any)["orders"].([]any)[0].(map[string]any)
	gs := got["settlements"].([]any)[0].(map[string]any)
	if got["recon_accord"] != true || gs["collector_status"] != "PENDING" || gs["due_date"] == nil || got["quote"] == nil {
		t.Fatalf("2.1.0 agreement keeps the quote and gives both statuses and a due date: %v", got)
	}

	// An order we have never seen is refused with 70030, not argued about.
	recon["context"].(map[string]any)["version"] = "2.0.0"
	recon["message"] = map[string]any{"orders": []any{order("RO-unknown-"+uuid.NewString(), "10.00")}}
	if unknown := send(recon); unknown["error"].(map[string]any)["code"] != "70030" || unknown["message"] != nil {
		t.Fatalf("an unknown order gets error 70030: %v", unknown)
	}
}
