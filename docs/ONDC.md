# ONDC integration

The backend acts as a **seller app (BPP)** on the ONDC mobility network (`ONDC:TRV10`, ride hailing). Buyer apps (BAPs) discover your drivers, quote, and book rides through you.

## Status: what is and is not verified

Implemented and tested end to end against a fake buyer app and registry (`internal/integration/partner_ondc_test.go`): request signing and verification, replay protection, every inbound action, asynchronous callbacks, unsolicited `on_status`, the subscribe challenge, quote pinning, and ride creation from `confirm`.

**Not verified against ONDC.** I could not reach ONDC's staging network or its log-validation tooling, so payload conformance is unproven. Protocol constants (error codes, fulfillment state codes, vehicle categories, tag names) are in one file, `internal/ondc/beckn.go`, because they will need adjusting when you run ONDC's validator. Expect that iteration before certification. Settlement and the issue and grievance (IGM) flows are not implemented.

## Flow

```
BAP ──POST /ondc/{action}──►  verify signature → dedupe message_id → record → ACK (200)
                                              └─► job ─► build on_{action} ─► sign ─► POST {bap_uri}/on_{action}
```

| Request | Answer | What it does |
|---|---|---|
| `search` | `on_search` | Catalogue of ride types that have a driver within 5 km, priced for the route |
| `select` | `on_select` | Quote with breakup; stored for 5 minutes in `ondc_quotes` |
| `init` | `on_init` | Echo of the quote plus payment terms (collected by BPP, on fulfilment) |
| `confirm` | `on_confirm` | Creates a ride at the **quoted price**; the order id is the ride id |
| `status` | `on_status` | Current order and fulfilment state; includes the OTP while the driver waits at pickup |
| `track` | `on_track` | Live tracking URL and driver position |
| `cancel` | `on_cancel` | Cancels as the customer |
| `update`, `support`, `rating` | `on_*` | Current order; support URL; stores the rating |

Ride events also push **unsolicited `on_status`** to the buyer app: driver assigned, en route, arrived (with OTP), started, completed, cancelled.

Failures are answered as `on_*` with an `error` object rather than dropped, for example an expired quote at `confirm`.

## Security

- Inbound: `Authorization: Signature keyId="subscriber|ukId|ed25519", created, expires, signature`. The digest is BLAKE2b-512 of the raw body. The sender's key is looked up in the ONDC registry by `subscriber_id` and `ukId` (cached 10 minutes) and must be `SUBSCRIBED` and in its validity window. `context.bap_id` must match the signing subscriber.
- Requests older than their TTL, addressed to another `bpp_id`, or in another domain are rejected before any work is queued.
- A `(bap_id, message_id, action)` is processed once. Replays are ACKed and ignored.
- Outbound callbacks are signed with your key. 5xx and 429 responses are retried with backoff; every request and response is kept in `ondc_messages` for audit and certification logs.

## Data

| Table | Purpose |
|---|---|
| `ondc_transactions` | One row per `(transaction_id, bap_id)` with the buyer's callback URI |
| `ondc_messages` | Audit log of inbound and outbound messages, signature result, HTTP status |
| `ondc_quotes` | Quotes returned at `select`, pinned until expiry |
| `ondc_ride_links` | Order ↔ ride link with the quote and buyer details |

Network riders are provisioned as customers with `external_source = 'ondc'`, like partner users, so they may have several rides open and never collide with app users. The buyer's name and phone are stored for the driver.

## Going live

1. **Register** as a seller app with ONDC and choose the mobility domain. You get a `subscriber_id`.
2. **Generate keys**: an ed25519 signing pair and an X25519 encryption pair. Set `ONDC_SIGNING_*`, `ONDC_ENCRYPTION_*`, `ONDC_UNIQUE_KEY_ID`. Set `ONDC_NETWORK_ENCRYPTION_PUBLIC_KEY` to the registry's public key for the environment.
3. **Serve** `ONDC_SUBSCRIBER_URL` (for example `https://api.example.com/ondc`) over HTTPS. The registry calls `{url}/on_subscribe`; the backend answers the challenge itself.
4. **Site verification.** Run `go run ./cmd/api ondc-site-verification <request_id>` with the request id from the subscribe call, put the output in `ONDC_SITE_VERIFICATION`, and the page is served at `/ondc-site-verification.html`.
5. Set `ONDC_ENABLED=true`, start on **pre-production** (`ONDC_REGISTRY_URL=https://preprod.registry.ondc.org`, host only; lookups are signed calls to `/v2.0/lookup`), and run ONDC's log validator against `ondc_messages`. Fix whatever it flags in `beckn.go` and `handlers.go`.
6. Move to production after certification.

## Open items before production

- Validate every payload against the current TRV10 spec and certification tooling.
- Payments: collection is cash on fulfilment and `final_fare` equals the quote. Settlement terms, `on_update` for payment status, and reconciliation are not built.
- IGM (issues and grievances) is not built and is mandatory for production.
- Buyer-initiated `update` (for example ride bump or destination change) only returns the current order.
- Ride types offered: `auto` and `bike` (`offeredRideTypes`). Add vehicle categories as you launch them.
