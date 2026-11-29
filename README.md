# Ride backend (Go)

Go rewrite of the Ride customer and driver API, with Centrifugo for realtime and an ONDC seller-app (BPP) integration for receiving mobility orders.

It runs against the same Postgres database as the Node backend, so the two can run side by side while traffic moves over. See [docs/MIGRATION.md](docs/MIGRATION.md).

| Doc | Contents |
|---|---|
| [docs/ARCHITECTURE.md](docs/ARCHITECTURE.md) | Layout, request flow, ride lifecycle, jobs, realtime channels |
| [docs/ONDC.md](docs/ONDC.md) | How ride orders arrive from the ONDC network, onboarding, and what still needs certification |
| [docs/MIGRATION.md](docs/MIGRATION.md) | Behaviour differences from the Node backend and the cutover plan |

## Run it

```bash
cp .env.example .env          # set DATABASE_URL at minimum
docker compose up db redis centrifugo -d
make run                      # applies migrations, then serves on :3000
```

Everything except `DATABASE_URL` is optional in development. Without Redis, presence falls back to Postgres. Without a Maps key, fares use straight-line estimates. Without Firebase credentials, push is logged and sign-in is disabled.

| Command | Does |
|---|---|
| `go run ./cmd/api serve` | HTTP API and background worker (`APP_ROLE=all\|api\|worker`) |
| `go run ./cmd/api migrate` | Apply embedded SQL migrations and exit |
| `go run ./cmd/api ondc-site-verification <request_id>` | Print the signed value for the ONDC site-verification page |
| `make test` | Unit and integration tests |
| `make test-short` | Unit tests only |

## Tests

```bash
go test -short ./...      # unit tests, no downloads
go test ./...             # adds the integration suite
```

The integration suite in `internal/integration` starts a real Postgres (downloaded once by `embedded-postgres`) and an in-memory Redis, then drives the HTTP API end to end: the full ride lifecycle, concurrent accepts, idempotency, auth and session rules, onboarding, referrals, coupons, safety, the partner API with signed webhooks, the job queue, and the complete ONDC booking flow against a fake buyer app and registry.

## Configuration

All settings are environment variables; see [.env.example](.env.example). `DATABASE_URL` is the only required one. Set `DB_POOLED=true` behind PgBouncer in transaction mode (Neon pooled URLs).

## Deploy

`Dockerfile` builds a static binary. `render.yaml` runs it as a single process (`APP_ROLE=all`). Split into an `api` service and a `worker` service with `APP_ROLE` when you need to scale them separately. Centrifugo and Redis run as separate services; `docker-compose.yml` shows the wiring and `deploy/centrifugo.json` holds the channel namespaces.
