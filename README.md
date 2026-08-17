# evbattery

A self-contained Go HTTP backend that supports cross-regional collaboration in
the European automotive industry's electrification transition. It coordinates
three roles — vehicle manufacturers (OEMs), battery/component suppliers, and
subsidy agencies/industry associations — around two shared, capacity-constrained
resources: **production capacity** and **subsidy funds**.

Both resources use strict first-come-first-served allocation under concurrent
access: an OEM booking and a subsidy application atomically deduct remaining
quota, and when quota is insufficient the request is queued on a waitlist and
promoted automatically when quota is released. Subsidy applications flow through
a five-stage pipeline (submit → primary review → secondary review → disbursement
→ filing); rejection at any review stage releases quota and allows correction
and resubmission. Disbursements are retried with back-off and, after repeated
failure, refund the quota, preserve the application for handler review and raise
a notification — so funds are never double-paid and capacity never double-held.
Background tasks reconcile filings, flag overdue bookings and recover stuck
disbursement jobs.

## Architecture

The service is split into production packages mapping to the required layers:

| Package | Role |
| --- | --- |
| `internal/domain` | Entities, status enums, validation and sentinel errors |
| `internal/store` | Concurrency-safe in-memory state with JSON snapshot/restore |
| `internal/capacity` | Capacity reporting, FCFS booking + waitlist, fulfil/cancel |
| `internal/subsidy` | Subsidy pools, application workflow, disbursement job lifecycle |
| `internal/worker` | Disbursement processor (retry/recovery) and reconciler |
| `internal/api` | HTTP handlers and routing |
| `cmd/server` | Wiring, background loops and graceful shutdown |

All shared-resource deductions happen inside a single `store.Mutate` call
(holding the write lock), so concurrent reservations never over-allocate.
Idempotency keys prevent duplicate bookings/applications on client retries.

## Build & run (local)

Requirements: Go 1.26.

```bash
go build ./...
go run ./cmd/server
# evbattery platform listening on :57548
```

### Configuration (environment variables)

| Variable | Default | Description |
| --- | --- | --- |
| `EVBATTERY_ADDR` | `:57548` | Listen address |
| `EVBATTERY_SNAPSHOT_PATH` | _(empty)_ | If set, state is persisted to this JSON path and restored on startup |
| `EVBATTERY_DISBURSE_INTERVAL` | `2s` | Disbursement processor tick interval |
| `EVBATTERY_RECONCILE_INTERVAL` | `10s` | Reconciler tick interval |

## Docker

The Dockerfile is a multi-stage build (`golang:1.26-bookworm` → `scratch`),
builds a static binary, exposes port 57548 and runs as a non-root user. It
supports `amd64` and `arm64` via the `TARGETOS`/`TARGETARCH` build args.

```bash
docker build -t evbattery:0.1.0 .
docker run --rm -p 57548:57548 evbattery:0.1.0
```

Cross-build for both architectures with buildx:

```bash
docker buildx build --platform linux/amd64,linux/arm64 -t evbattery:0.1.0 .
```

To enable durable state across restarts, mount a volume and set the snapshot
path (the process creates the directory):

```bash
docker run --rm -p 57548:57548 -v evbattery-data:/data \
  -e EVBATTERY_SNAPSHOT_PATH=/data/state.json evbattery:0.1.0
```

## HTTP API

All request/response bodies are JSON. Non-2xx responses are
`{"error":"..."}`; not-found is `404`, invalid state transitions/insufficient
quota are `409`, malformed bodies are `400`.

### Health

- `GET /healthz` → `{"status":"ok"}`

### Capacity (suppliers & OEMs)

- `POST /api/capacities` — supplier reports quarterly capacity
  - in: `{"supplier_id":"SUP-A","quarter":"2026Q3","total_units":1000}`
  - out: `201` with the capacity pool
- `GET /api/capacities/{supplierID}/{quarter}` — pool snapshot
  - out: `{"total_units":1000,"reserved_units":300,"consumed_units":0,"available":700,"waitlist_len":0,...}`
- `POST /api/bookings` — OEM reserves units
  - in: `{"oem_id":"OEM-1","supplier_id":"SUP-A","quarter":"2026Q3","units":300,"idempotency_key":"k1"}`
  - out: `201` with the booking (`status` = `confirmed` or `waitlisted`)
- `GET /api/bookings/{id}` — booking detail
- `POST /api/bookings/{id}/cancel` — release a confirmed/waitlisted booking
- `POST /api/bookings/{id}/fulfill` — mark a confirmed booking delivered

### Subsidy (agencies & applicants)

- `POST /api/pools` — create a subsidy pool
  - in: `{"name":"Green Fund","total_amount":1000000}`
- `GET /api/pools/{id}` — pool snapshot
- `POST /api/applications` — submit an application (reserves or waitlists quota)
  - in: `{"applicant_id":"OEM-1","pool_id":"POOL-1","amount":100000,"idempotency_key":"k1"}`
- `GET /api/applications/{id}` — application detail incl. history
- `POST /api/applications/{id}/primary/approve`
- `POST /api/applications/{id}/primary/reject` — in: `{"reason":"missing certificate"}`
- `POST /api/applications/{id}/secondary/approve` — enters disbursement
- `POST /api/applications/{id}/secondary/reject` — in: `{"reason":"..."}`
- `POST /api/applications/{id}/resubmit` — corrected rejected application re-enters the pipeline
- `POST /api/applications/{id}/redisburse` — re-attempt disbursement after `needs_review`
- `POST /api/applications/{id}/cancel` — release reserved quota

### Operations

- `POST /api/admin/disburse` — run one disbursement processing pass → `{"processed":N}`
- `POST /api/admin/reconcile` — run one reconciliation pass → `{"findings":N}`
- `GET /api/notifications` — alerts (failed disbursements, overdue bookings)
- `GET /api/disbursements` — successful payout ledger

### End-to-end example

```bash
# supplier reports capacity
curl -s -XPOST localhost:57548/api/capacities \
  -d '{"supplier_id":"SUP-A","quarter":"2026Q3","total_units":1000}'

# OEM books capacity
curl -s -XPOST localhost:57548/api/bookings \
  -d '{"oem_id":"OEM-1","supplier_id":"SUP-A","quarter":"2026Q3","units":300,"idempotency_key":"k1"}'

# agency creates a subsidy pool and an applicant applies
curl -s -XPOST localhost:57548/api/pools -d '{"name":"Green Fund","total_amount":1000000}'
curl -s -XPOST localhost:57548/api/applications \
  -d '{"applicant_id":"OEM-1","pool_id":"POOL-1","amount":100000,"idempotency_key":"a1"}'

# review pipeline + payout
curl -s -XPOST localhost:57548/api/applications/APP-1/primary/approve
curl -s -XPOST localhost:57548/api/applications/APP-1/secondary/approve
curl -s -XPOST localhost:57548/api/admin/disburse
curl -s -XPOST localhost:57548/api/admin/reconcile
```

## Testing

```bash
go test -timeout=120s -count=1 ./...
```

Tests are self-contained (no external services) and cover:

- **Normal paths** — booking, submission, full approval→disbursement→filing.
- **Error paths** — missing pool, invalid transitions, re-fulfil, bad request
  bodies, not-found.
- **State transitions** — application history, rejection with reason, resubmit,
  cancel.
- **Concurrency** — 50–100 goroutines booking/applying against one shared pool
  with zero over-allocation; race-detector clean.
- **Failure recovery** — disbursement retry-then-success, exhaustion → refund +
  `needs_review` + notification, re-disbursement, and stuck-job recovery; plus
  snapshot/restore round-trip.

## State flow reference

```
Application:  submitted -> primary_reviewed -> secondary_reviewed -> disbursing -> disbursed -> filed
                 |                |                                    |     ^            ^
                 v                v                                    v     |            |
              rejected <------- (reason)                          needs_review └─ redisburse
                 |                                                     (quota refunded)
                 v
            resubmit (re-reserve quota)

Capacity booking:  waitlisted -> confirmed -> fulfilled
                      |             |
                      v             v
                   (promoted)    cancelled (release -> promote waitlist, strict FCFS)
```
