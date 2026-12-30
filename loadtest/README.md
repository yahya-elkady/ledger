# Ledger API load test

Run on 2026-12-29 against the full Docker Compose stack, with Stripe and Plaid mocked.
One run each before and after the fix, so expect some variation between runs.

## After the duplicate-charge fix

Same test on the `fix/duplicate-charges` branch. Raw output is in `results/`; the earlier
run is in `results/before-fix/`.

| Same-key replay, 10 simultaneous copies per key | Before | After |
|---|---|---|
| Keys tested | 1,819 | 1,868 |
| Extra charges at the processor | 16,371 | **0** |
| Most charges for one key | 10 | **1** |
| Later retries returning the original payment | 9 of 1,819 | **1,868 of 1,868** |

| Scenario | Req/s | p50 | p95 | p99 | Errors |
|---|---|---|---|---|---|
| Create payment, instant processor | 3,391 | 14.0 ms | 20.4 ms | 26.1 ms | 0% |
| Create payment, 100 ms processor | 457 | 106.0 ms | 114.0 ms | 218.1 ms | 0% |
| Read one payment | 11,941 | 3.7 ms | 7.4 ms | 10.3 ms | 0% |
| List payments | 181 | 269.6 ms | 381.7 ms | 453.3 ms | 0% |
| Same-key replay | 1,027 | 1.6 ms | 105.6 ms | 107.1 ms | 81.8% (all 409) |

The replay 409s are now intended: duplicates sent while the first request is running are
told to retry shortly. Speed is about the same, except that p99 for creates with the
100 ms processor rose from 149 to 218 ms. With one run each, that could be noise or a real
cost. More RAM was also free for this run (3.8 GB against 1.6 GB).

Unit tests: 131 pass. Integration tests: 7 pass.

**Everything below describes the code before the fix.**

## Results before the fix

50 virtual users, each sending its next request when the last one finishes.

| Scenario | Req/s | p50 | p95 | p99 | Errors |
|---|---|---|---|---|---|
| Create payment, instant processor | 3,026 | 15.3 ms | 24.4 ms | 34.4 ms | 0% |
| Create payment, 100 ms processor | 453 | 106.9 ms | 116.5 ms | 149.0 ms | 0% |
| Read one payment | 10,657 | 4.0 ms | 8.7 ms | 12.8 ms | 0% |
| List payments (20 per page, about 121,000 stored) | 172 | 277.7 ms | 423.3 ms | 581.7 ms | 0% |
| Same-key replay (10 users x 10 copies, 100 ms processor) | 1,000 | 105.8 ms | 110.2 ms | 115.3 ms | **90.9%** (all 409) |

- No 5xx responses or dropped connections. Across the whole run, 5.1% of requests failed, all of them replay 409s.
- 453 req/s with the 100 ms processor is not the API's limit: 50 users waiting 100 ms each can't exceed about 500.
- k6, the mock and the API shared one machine, so real capacity on separate machines may differ.

## Duplicate payments: no duplicate rows, but duplicate charges

1,819 keys, 10 simultaneous identical requests each, then one later retry per key.

| | Expected | Actual |
|---|---|---|
| Payment rows for these keys | 1,819 | 1,819 |
| Charges at the processor | 1,819 | **18,190** (16,371 extra) |
| Later retries returning the original payment | 1,819 | **9** (1,810 got a cached 409) |

Across the whole run: 122,649 rows, 122,649 distinct keys, 139,020 processor charges.

- `internal/api/middleware/idempotency.go` looks up the key, runs the handler, then
  saves the response. Nothing reserves the key first, so every copy reaches Stripe.
- The database's unique key rejects the extra rows only after the money has moved.
- Losing requests usually cache their 409 before the winner caches its 201. Retries then
  get that 409 for 24 hours, so the client never learns that the payment succeeded.
- `internal/processor/stripe/charges.go` doesn't pass the idempotency key on, and the
  SDK creates a random one per call, so Stripe can't deduplicate either. The mock doesn't
  deduplicate; real Stripe would see different keys and charge each one.

## Tests

| Suite | Tests | Result |
|---|---|---|
| Unit | 122 (plus 102 subtests) | All pass |
| Integration | 6 | All pass |

Without Docker the integration suite skips everything but still prints `ok`. Its
idempotency test sends requests one after another, so it can't catch the bug above.

## Bottlenecks

Measured:

1. **Listing payments.** Each query took 143 ms on average in Postgres and used 11 of 12
   CPU threads. The query plan reads and sorts the whole table for one page, because no index
   covers `merchant_id, mode, created_at, id`. It gets slower as payments accumulate.
2. **Processor time inside the request.** Adding 100 ms at the processor added about 92 ms to the
   median. Plaid makes two calls.
3. **CPU when creating payments.** With an instant processor, the API used about 3.4 threads and
   Postgres 2.3. The charge insert averaged 0.30 ms and the audit insert 0.09 ms.

From reading the code, not measured:

4. Status updates from processor webhooks search `processor_charge_id`, which has no index.
5. Outbound webhooks are sent one at a time. One slow endpoint (30 s timeout) delays all merchants.
6. The rate limiter stores an entry for every request in the last 60 s, which grows with traffic.
7. Compose sets `ENV=development`, which uses the slower console log format.
8. `idx_charges_idempotency_key` duplicates the unique constraint's index and slows inserts.

## Other bugs found

- **`docker compose up` fails on a fresh clone.** The `migrate` script in `docker-compose.yml` is a
  plain string, which Compose splits into words. It exits with code 127 and creates no tables, so
  the API never starts. The test overlay works around this; the original file is unchanged.
- **The Compose file doesn't pass Stripe, Plaid or rate-limit settings** to the API, so values for
  them in `.env` are ignored.

From reading the code, not tested:

- The app's retry loop makes a new Stripe call with a new key. If Stripe charged the
  card but the response was lost, the retry charges again. (Fixed for charges; refunds, payouts
  and subscriptions still don't send a key to Stripe or Plaid.)
- `idempotency_key` is unique across all merchants, so two merchants using the same key
  collide: the second is charged but gets a 409 and no saved row.
- Concurrent refunds read the remaining amount before calling the processor, without a lock.


## Setup

- **Machine:** AMD Ryzen 5 5600X (6 cores / 12 threads), 16 GB RAM (1.6 GB free at the start),
  Crucial MX500 1 TB SATA SSD, Windows 11 Home 10.0.26300.
- **Docker:** Desktop with engine 29.10.2, 12 CPUs and 7.7 GB RAM available to containers.
- **Isolation:** the mock answers as `api.stripe.com` and `*.plaid.com` over TLS on a Docker
  network with no internet route, checked before each run. The app's code is unchanged.
- **Test-only settings:** test-key rate limit raised to 100,000,000 per minute, and Postgres
  statement statistics turned on.

## Run it again

With Docker Desktop running, from the repo root (about 4 minutes):

`powershell -ExecutionPolicy Bypass -File loadtest\run.ps1`

| File | Purpose |
|---|---|
| `run.ps1` | Starts the stack, checks isolation, runs k6, checks the database, cleans up, runs integration tests |
| `docker-compose.loadtest.yml` | Test-only settings |
| `mock/` | Stand-in for Stripe and Plaid; counts processor charges per idempotency key |
| `k6/ledger.js` | Create, read, list and concurrent-replay scenarios |
| `verify.sql` | Duplicate checks, slowest statements, list query plan |
| `race/` | In-process duplicate-charge check, no Docker needed |
| `results/` | Raw output |
