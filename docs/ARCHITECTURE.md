# Architecture

One Go binary (modular monolith) plus Centrifugo and Redis. Postgres is the source of truth.

```
Customer / driver apps ──HTTPS──►  Go API (chi)  ◄──HTTPS──  ONDC buyer apps
        │                              │   ▲
        └──WebSocket──► Centrifugo ◄───┘   └── jobs, schedulers (same binary, APP_ROLE=worker)
                            │
                        Redis (presence, rate limits, caches, Centrifugo engine)      Postgres
```

## Layout

```
cmd/api                 main: config, wiring, graceful shutdown, subcommands
internal/platform/      config, db, cache (Redis), httpx, maps, firebase, realtime, jobs, migrate, storage, geo, breaker
internal/auth           sessions, Firebase sign-in, middleware
internal/rides          lifecycle, queries, HTTP handlers (ride + match routes)
internal/matching       driver search, offers, dispatch job
internal/fare           rate card, surge
internal/availability   go online/offline, location ingest, earnings, cleanup
internal/presence       Redis geo index of online drivers
internal/onboarding     driver onboarding, KYC documents, admin approval
internal/{coupons,referral,leaderboard,safety,notify}
internal/partner        API-key partner API and signed webhooks
internal/routeplan      delivery-screenshot reader, geocoding, drive-time matrix
internal/ondc           ONDC seller app (see ONDC.md)
internal/server         router and small handlers
migrations/             embedded SQL, applied in order under an advisory lock
```

Packages depend downward only. `rides` publishes lifecycle events to an `EventSink` interface, which `partner` (webhooks) and `ondc` (on_status) implement, so `rides` never imports either.

## Request pipeline

`Recoverer` → security headers → CORS → request log → global rate limit (60 req / 10 s per IP, Redis sliding window, fails open) → router.

| Mount | Auth |
|---|---|
| `/api/health`, `/api/app/version` | none |
| `/api/auth/sync-profile` | Firebase ID token |
| `/api/safety/share-trip/{token}` (GET) | none |
| `/api/availability/cleanup`, `/location-history-cleanup` | `Bearer CRON_SECRET` |
| `/api/partner/*` | partner API key |
| `/ondc/*` | ONDC request signature |
| everything else under `/api` | session token |

## Ride lifecycle

```
searching ─(accept)─► driver_en_route ─(arrived)─► driver_arrived ─(OTP)─► ride_started ─► ride_completed
    ├─► stale (unclaimed 5 min, swept by a job)                                  
    └─► cancelled (from any non-final state)
```

Transitions are enforced in SQL: each update is conditional on the current status, so an illegal move touches zero rows and returns 400. The first driver to accept wins through `UPDATE … WHERE status = 'searching'`; `uq_rides_driver_one_active` stops a driver holding two rides.

1. `POST /api/ride/request` computes the fare, inserts the ride (and redeems a coupon in the same transaction), enqueues a `dispatch_matching` job, and returns 202.
2. The job searches drivers (Redis `GEOSEARCH`, Postgres bounding box as fallback), applies the heading filter and vehicle eligibility, records one `matching_queue` offer per driver, and delivers each offer by Centrifugo (`driver:{id}:offers`) and FCM. With no drivers it retries twice, 30 s apart.
3. Accept, arrive (server issues a 4-digit OTP, sent by FCM only), verify OTP, complete. Completion records a `ride_payments` row and puts the driver back online.

## Jobs

`jobs` is a Postgres table claimed with `FOR UPDATE SKIP LOCKED`, so any number of workers can run. Failures back off exponentially (5 s doubling to 15 min) and go `dead` after `max_attempts`. Jobs stuck `running` for five minutes are reclaimed. Used for matching dispatch, partner webhooks, and ONDC processing and callbacks.

Scheduled tasks (single-flight per task through Postgres advisory locks): stale-ride sweep (1 min), ghost-driver cleanup (5 min), location-history retention (daily), session and finished-job pruning (daily). The cron HTTP endpoints remain for external schedulers.

## Realtime

Centrifugo carries realtime; the API never holds WebSockets. Clients get tokens from the API:

| Endpoint | Returns |
|---|---|
| `POST /api/realtime/token` | Connection JWT (10 min), refresh before expiry |
| `POST /api/realtime/subscription-token` `{channel}` | Subscription JWT, issued only if the user may subscribe |

| Channel | Published by | Subscribers |
|---|---|---|
| `ride:{rideId}` | `driver_assigned`, `status_update`, `otp_issued`, `ride_cancelled`, `driver_location` | the ride's customer and driver |
| `user:{userId}:sos` | `sos_triggered` | that user |
| `driver:{driverId}:offers` | `ride_request` | that driver |

Messages are `{"event": "<name>", "data": {…}}`. OTPs never travel on channels. A public share link returns scoped tokens for a viewer, valid for the link's lifetime.

**Driver location.** Drivers send `POST /api/availability/location {lat,lng,speedKmh}` every few seconds. The server refreshes the Redis geo index, updates `driver_availability` (at most every 10 s per driver), and during a ride appends to `driver_location_history` (every 3 s) and publishes `driver_location` on the ride channel. The Node backend had no such write path, so tracking, ETA and share links used a stale position.

Ably receives the same events while older app builds still listen there; leave `ABLY_API_KEY` empty to stop.

## Data

The Go service reads and writes the existing Drizzle tables. `migrations/0001_baseline.sql` is `CREATE … IF NOT EXISTS` for all of them, so a fresh database works and an existing one is untouched. `0002_runtime.sql` adds `jobs`, `ride_payments`, `ride_status_log`, `rides.final_fare` and the `ondc_*` tables. Migrations are tracked in `go_migrations`, separate from Drizzle's journal.

JSON shapes match the Node API, including its quirks: decimals are strings on ride rows and numbers on `/ride/active`, and a ride's `driverId` is the driver profile id.
