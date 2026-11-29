# Migrating from the Node backend

## Compatibility

Endpoint paths, request bodies, response shapes, status codes and error formats follow the Node backend (`Ride-backend/docs/ARCHITECTURE.md`), so the current apps work unchanged. Both services use the same database.

The Node-only endpoint `POST /api/internal/jobs/dispatch-matching` (QStash callback) is gone; dispatch runs on the Postgres job queue.

## Intentional behaviour changes

These fix defects listed in section 5 of the Node architecture doc. Each is a deliberate change, so check the apps against them.

| Change | Node | Go |
|---|---|---|
| Ride status transitions | Driver could set any status from any state, including completing a ride without OTP | `driver_en_route` (no-op), `driver_arrived` only from en route, `ride_completed` only from started; otherwise 400 |
| OTP verification | Worked in any state | Only while `driver_arrived` |
| Accept / respond | No verification check | 403 until the driver is approved |
| `POST /match/match` | Any signed-in user | Admin only |
| Onboarding uploads and submit | Any role | Driver role only |
| `POST /auth/refresh` | Old token stayed valid 30 days | Old token revoked |
| `POST /auth/logout` | Missing | Revokes the session |
| Admin approval | Applied after up to 30 s | Session cache invalidated immediately |
| `GET /match/requests` | Marked old rides stale as a side effect | Read only; a job sweeps stale rides every minute |
| `rating` in `/ride/active` | Always 4.8 | Real average, 0 until rated |
| Driver position | Never updated after going online | `POST /api/availability/location` (apps must call it) |
| Driver back online after a ride | Database only | Redis geo index too |
| Night surge hour | Server-local time | India Standard Time |
| Share-token errors | 500 | 404 / 403 |
| Matching with no drivers | Customer had to retry | Two automatic retries, 30 s apart |
| Earnings | Sum of `estimated_fare` | `final_fare` when present (set to the fare at completion) |

New fields are additive: `/ride/:id/track` adds `channel`; the public share link adds a `realtime` object with scoped tokens.

## What apps must change

1. **Driver app**: send `POST /api/availability/location` while online and during rides. Without it, tracking is as stale as before.
2. **Both apps** (when ready to leave Ably): fetch `POST /api/realtime/token`, connect to Centrifugo, and fetch `POST /api/realtime/subscription-token` per channel. Until then the backend keeps publishing to Ably when `ABLY_API_KEY` is set. After adoption, raise `minVersion` in `/api/app/version` and drop the key.
3. Storage: KYC uploads go to S3-compatible storage instead of Uploadthing; existing document URLs keep working.

## Cutover plan

1. Deploy Go next to Node with the same `DATABASE_URL`. Startup applies the additive migrations (new tables and one nullable column; no existing table is rewritten).
2. Route read-mostly paths first through the proxy (`/api/app`, `/api/auth/me`, `/api/ride/fare-estimate`, `/api/ride/offers`, `/api/customer`), watching error rates.
3. Move the ride loop (`/api/ride`, `/api/match`, `/api/availability`) in one step. **Do not split it:** Node and Go would both dispatch matching, and Node's in-process fallback would race Go's job queue.
4. Move the rest, then repoint cron to the Go endpoints (or let the built-in scheduler run) and retire Node.

Keep Node's `sessions` valid: Go reads the same table and token format, so signed-in users stay signed in across the switch.

## Not done

- No automated contract tests against the Node API. Shapes were ported by reading the code; run both backends against the same requests before shifting traffic.
- No load test. The location ingest path is the capacity driver (each online driver pings every few seconds); size Redis and Centrifugo for it.
- Firebase, FCM, Google Maps, S3 and the live Centrifugo/Ably services were not exercised here (the tests use fakes or the no-credential fallbacks). `deploy/centrifugo.json` targets Centrifugo v6; check it with `centrifugo checkconfig`.
