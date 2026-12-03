package integration

import (
	"context"
	"crypto/ed25519"
	"crypto/rand"
	"encoding/base64"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/omni/ride/internal/logistics"
	"github.com/omni/ride/internal/platform/config"
	"github.com/omni/ride/internal/platform/jobs"
	"github.com/omni/ride/internal/platform/maps"
)

// The web admin asks for a complaint through the database; the delivery server answers in the same row.
func TestDeskRequestsAreAnsweredThroughTheDatabase(t *testing.T) {
	skipShort(t)
	e := shared
	ctx := context.Background()
	pub, priv, _ := ed25519.GenerateKey(rand.Reader)
	if _, err := logistics.New(logistics.Deps{
		Config: config.Logistics{
			Enabled: true, SubscriberID: "lsp.omni.test", SubscriberURL: "https://ride.test/logistics", UniqueKeyID: "log-uk",
			SigningPrivateKey: base64.StdEncoding.EncodeToString(priv), SigningPublicKey: base64.StdEncoding.EncodeToString(pub),
			RegistryURL: "https://registry.test",
		},
		Pool: e.pool, Maps: maps.New("", nil), Queue: e.queue,
	}); err != nil {
		t.Fatal(err)
	}

	order, issue := "DO-"+uuid.NewString(), "DI-"+uuid.NewString()
	defer func() {
		_, _ = e.pool.Exec(context.Background(), `DELETE FROM igm_issues WHERE issue_id = $1`, issue)
		_, _ = e.pool.Exec(context.Background(), `DELETE FROM logistics_orders WHERE order_id = $1`, order)
	}()
	var ref string
	err := e.pool.QueryRow(ctx, `
		WITH o AS (INSERT INTO logistics_orders (bap_id, bap_uri, order_id, transaction_id, city, state, fee, distance_km, pickup_lat, pickup_lng,
				drop_lat, drop_lng, track_token, document, delivered_at)
			VALUES ('desk.test', 'https://desk.test', $1, $1, 'std:080', 'Order-delivered', 40, 3, 12.9, 77.5, 12.95, 77.6, $1, '{}', now()) RETURNING id)
		INSERT INTO igm_issues (bap_id, issue_id, bap_uri, transaction_id, order_id, category, status, level, document, context)
		SELECT 'desk.test', $2, 'https://desk.test', $1, o.id, 'FULFILLMENT', 'OPEN', 'ISSUE',
			jsonb_build_object('id', $2::text, 'category', 'FULFILLMENT', 'description', jsonb_build_object('short_desc', 'Late')), '{}' FROM o
		RETURNING ref::text`, order, issue).Scan(&ref)
	if err != nil {
		t.Fatal(err)
	}

	ask := func(action, body string) (int, string) {
		t.Helper()
		var id string
		if err := e.pool.QueryRow(ctx, `INSERT INTO desk_requests (ref, action, body) VALUES ($1, $2, $3::jsonb) RETURNING id::text`, ref, action, body).Scan(&id); err != nil {
			t.Fatal(err)
		}
		if err := e.queue.Enqueue(ctx, "logistics_desk", map[string]string{"id": id}, jobs.Options{MaxAttempts: 3}); err != nil {
			t.Fatal(err)
		}
		for deadline := time.Now().Add(15 * time.Second); time.Now().Before(deadline); time.Sleep(100 * time.Millisecond) {
			var status string
			var code *int
			var result *string
			if err := e.pool.QueryRow(ctx, `SELECT status, http_status, result::text FROM desk_requests WHERE id = $1`, id).Scan(&status, &code, &result); err != nil {
				t.Fatal(err)
			}
			if status == "done" {
				return *code, *result
			}
		}
		t.Fatal("the desk request was not answered")
		return 0, ""
	}

	if code, body := ask("show", "{}"); code != 200 || !strings.Contains(body, issue) || !strings.Contains(body, order) {
		t.Fatalf("show: %d %s", code, body)
	}
	if code, body := ask("request-info", `{"question":""}`); code != 400 {
		t.Fatalf("an empty question is refused: %d %s", code, body)
	}
}
