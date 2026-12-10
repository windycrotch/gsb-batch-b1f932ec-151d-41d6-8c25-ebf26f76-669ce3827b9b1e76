# Reliability Verification Report

- Generated: 2026-12-11T02:53:01+08:00
- Go: go1.27.4 | Platform: windows/amd64
- **Overall result: PASS** — all invariants hold.

## 50 identical payment callbacks [PASS]

Scenario id: `01-concurrent-callbacks` | Duration: 128ms

50 concurrent identical POST /webhook/payment calls produced 50 HTTP 200 responses, 1 transaction row(s) for PAY-CONC-0001, 1 distinct transaction id(s) in responses; order #1 is PAID with 1 CAS win(s). 49 losers were arbitrated by the durable inbox and returned the winner's transaction. 10 sequential replays plus a conflicting payment.failed callback changed neither the ledger nor the order.

### Observable metrics

| Metric | Value | Unit |
|---|---:|---|
| concurrent_callbacks | 50 | requests |
| http_200 | 50 | responses |
| transaction_rows | 1 | rows |
| distinct_response_tx | 1 | ids |
| relay_cas_wins | 1 | transitions |
| duplicate_counted | 60 | callbacks |
| shutdown_elapsed_ms | 0 | ms |

### Invariant checks

| Check | Result | Detail |
|---|---|---|
| all 50 HTTP callbacks returned 200 | ✅ | 200 responses=50, failures=0 |
| exactly one transaction row for payment_id | ✅ | rows with payment_id=PAY-CONC-0001: 1 (total tx rows=1) |
| all responses reference the same transaction | ✅ | distinct transaction ids in responses: 1 |
| inbox ledger reached DONE | ✅ | inbox status=DONE result_ref=PAY-CONC-0001 |
| order transitioned PENDING -> PAID exactly once | ✅ | order status=PAID, relay CAS wins=1, relay calls=1 |
| duplicate callbacks counted by metrics | ✅ | metrics duplicates=49 (processed=1) |
| 10 replays + conflicting Failed callback keep one tx and PAID | ✅ | tx=1, order=PAID, relay wins=1, conflict HTTP status=200 |
| graceful shutdown drained workers within 5s | ✅ | drained=true elapsed=0s timedOut=false active=0 |

### Observable output

```
wall scenario duration: 125ms
```

## 50 identical product events [PASS]

Scenario id: `02-concurrent-product-events` | Duration: 54ms

50 identical product_created events collapsed to 1 durable task and 1 provider registration (channel id dodo-P-CONC-PROD, price 12995 cents); 50 additional concurrent idempotent replay applies left the channel and local table at exactly one row each with a single provider create call.

### Observable metrics

| Metric | Value | Unit |
|---|---:|---|
| concurrent_events | 50 | events |
| task_rows | 1 | rows |
| channel_products | 1 | products |
| local_rows | 1 | rows |
| provider_create_calls | 1 | calls |
| concurrent_replay_applies | 50 | applies |
| shutdown_elapsed_ms | 0 | ms |

### Invariant checks

| Check | Result | Detail |
|---|---|---|
| exactly one durable compensation task | ✅ | task rows=1 status=DONE attempts=0 |
| ingress dedup: only one enqueue created a row | ✅ | Enqueue returned created=true 1 times |
| payment channel has exactly one product | ✅ | channel product present=true id=dodo-P-CONC-PROD price=12995; active channel products=1 |
| local product table has exactly one row | ✅ | local rows for P-CONC-PROD=1 |
| provider create invoked exactly once | ✅ | create calls=1 |
| 50 concurrent replay applies all succeed | ✅ | replay errors=0 |
| concurrent replays create no duplicate channel product | ✅ | active channel products=1, create calls=1 |
| concurrent replays leave one local row | ✅ | local rows=1; handler invocations added=50 |
| graceful shutdown within 5s | ✅ | drained=true elapsed=0s |

### Observable output

```
wall scenario duration: 48ms
```

## failed product events + replay convergence [PASS]

Scenario id: `03-compensation-replay` | Duration: 215ms

A flaky channel failed the first two create attempts and the durable retry loop converged; a delete against a down channel was persisted as FAILED after 3 attempts instead of being dropped; after the channel was repaired an explicit replay converged channel archive + local deletion, and repeated replays (including DONE tasks) never created duplicate products. Update events converge price state idempotently.

### Observable metrics

| Metric | Value | Unit |
|---|---:|---|
| flaky_create_attempts | 2 | attempts |
| tasks_done | 4 | tasks |
| tasks_failed_then_replayed | 1 | tasks |
| replay_resets | 3 | tasks |
| retries | 4 | attempts |
| reconcile_in_sync | 1 | bool |
| shutdown_elapsed_ms | 0 | ms |

### Invariant checks

| Check | Result | Detail |
|---|---|---|
| transient failures retried; task DONE with attempts>=2 | ✅ | attempts=2 last_error="" |
| channel + local consistent after auto-retry | ✅ | reconcile=&{InSync:true LocalCount:1 ChannelActive:1 MissingInChannel:[] MissingInLocal:[] PriceMismatch:[]} |
| delete failure is persisted as FAILED (not dropped) | ✅ | waited_failed=true status=FAILED attempts=3 err="channel archive product P-FLAKY: fake payment channel is unavailable" |
| failed delete left channel and local at last-known-good state | ✅ | channel_active=true local_rows=1 archive_calls_while_down=0 |
| after replay: product archived in channel and removed locally | ✅ | channel_active_present=false local_rows=0 reconcile=&{InSync:true LocalCount:0 ChannelActive:0 MissingInChannel:[] MissingInLocal:[] PriceMismatch:[]} replay_reset=1 |
| repeated replay produces no duplicate product | ✅ | channel entries for P-FLAKY=1 (archived=true), archive calls=2 |
| update converges price=2500 cents in channel and local; replay stable | ✅ | channel before/after=2500/2500 local before/after=2500/2500 rows=1 |
| final reconciliation in sync | ✅ | reconcile=&{InSync:true LocalCount:1 ChannelActive:1 MissingInChannel:[] MissingInLocal:[] PriceMismatch:[]} task_counts=map[DONE:4] metrics={Received:4 Processed:6 Duplicates:0 Failed:5 Retried:4 Replayed:3 Recovered:0 Published:0 DrainWaited:0} |
| shutdown within 5s | ✅ | drained=true elapsed=0s |

### Observable output

```
flaky create: 2 attempts, final price=8999, create calls=1
flaky create attempts=2; delete attempts=3; replay counters={Received:4 Processed:6 Duplicates:0 Failed:5 Retried:4 Replayed:3 Recovered:0 Published:0 DrainWaited:0}
final task status counts: map[DONE:4]
final reconciliation: &{InSync:true LocalCount:1 ChannelActive:1 MissingInChannel:[] MissingInLocal:[] PriceMismatch:[]}
wall scenario duration: 195ms
```

## order P95 under channel congestion [PASS]

Scenario id: `04-order-latency` | Duration: 6.014s

With the event channel stalled, 300 order requests completed with P95=1.02ms (SLA 200ms); up to 276 events sat durably in the outbox. After unstalling, all 350 purchase events were delivered exactly (outbox DONE=350). A direct blocking send to the same kind of congested channel measured P95=221.267ms, confirming why the outbox moves the channel off the request path.

### Observable metrics

| Metric | Value | Unit |
|---|---:|---|
| new_api_p50_ms | 0.505 | ms |
| new_api_p95_ms | 1.019 | ms |
| new_api_p99_ms | 30.537 | ms |
| new_api_mean_ms | 1.170 | ms |
| orders_measured | 300 | orders |
| peak_outbox_backlog | 276 | events |
| events_delivered_after_recovery | 350 | events |
| legacy_blocking_p95_ms | 221.266 | ms |
| shutdown_elapsed_ms | 0 | ms |

### Invariant checks

| Check | Result | Detail |
|---|---|---|
| order API P95 < 200ms under channel congestion | ✅ | P95=1.02ms (P50=505µs P99=30.538ms mean=1.171ms, n=300) |
| congestion backlog persisted in outbox (API not blocked) | ✅ | peak pending+processing outbox rows=276 |
| all purchase events delivered after congestion clears (no loss) | ✅ | bus interaction deliveries=350 expected=350; outbox DONE=350 counts=map[DONE:350] |
| blocking-send anti-pattern exceeds 200ms P95 (contrast) | ✅ | legacy blocking-send P95=221.267ms |
| shutdown within 5s | ✅ | drained=true elapsed=0s |

### Observable output

```
new order API latency under stall: count=300 p50=505µs p95=1.02ms p99=30.538ms mean=1.171ms max-sample-reservoir
peak durable outbox backlog while channel stalled: 276
blocking-send baseline latency: p50=220.407ms p95=221.267ms p99=221.557ms
wall scenario duration: 5.792s
```

## graceful shutdown + restart recovery [PASS]

Scenario id: `05-shutdown-restart` | Duration: 1.617s

At shutdown 40 product tasks and 20 order outbox rows were all durable; shutdown returned in 252ms with in-flight handlers drained and unfinished rows left PENDING. Restarting on the same files recovered every task/event: 40 products converged identically in channel and local store, and order events were split 4 accepted before exit + 16 redelivered after restart = 20 total with no loss. A hard-crash leftover (RUNNING/PROCESSING with expired lease) was reclaimed at startup and applied exactly once.

### Observable metrics

| Metric | Value | Unit |
|---|---:|---|
| product_events_durable_at_shutdown | 40 | events |
| order_events_durable_at_shutdown | 20 | events |
| shutdown_v1_elapsed_ms | 251 | ms |
| products_converged_after_restart | 40 | products |
| order_events_delivered_v1 | 4 | events |
| order_events_recovered_v2 | 16 | events |
| stale_claims_recovered | 2 | claims |
| shutdown_v2_elapsed_ms | 0 | ms |
| wall_scenario_ms | 1590 | ms |

### Invariant checks

| Check | Result | Detail |
|---|---|---|
| workers claimed in-flight work before shutdown | ✅ | tasks=map[PENDING:24 RUNNING:16] outbox=map[PROCESSING:20] |
| shutdown returns within the 5s budget | ✅ | measured=252ms report_elapsed=251.5648ms drained=true timed_out=false |
| all received product events are durable at shutdown | ✅ | task rows=40 expected=40 |
| all order outbox events are durable at shutdown | ✅ | outbox rows=20 expected=20 |
| unfinished work remains persisted (PENDING/RUNNING/PROCESSING) | ✅ | tasks pending/running=36/0; outbox pending/processing=16/0 |
| in-flight handlers drained cleanly (no timeout) | ✅ | drained=true timedOut=false active=0 |
| restart recovers all 40 product tasks to DONE | ✅ | task counts=map[DONE:40] |
| restart delivers all 20 order outbox events to DONE | ✅ | outbox counts=map[DONE:20] |
| channel and local product state converge after restart | ✅ | reconcile=&{InSync:true LocalCount:40 ChannelActive:40 MissingInChannel:[] MissingInLocal:[] PriceMismatch:[]} local P-SD rows=40 channel P-SD products=40 |
| no order event lost across restart (v1 accepted + v2 recovered = 20) | ✅ | bus deliveries v1=4 v2=16 (v2 topic count=16) |
| bulk replay after restart creates no duplicates | ✅ | local=40 channel=40 |
| v2 shutdown within 5s | ✅ | drained=true elapsed=0s |
| expired RUNNING task recovered and applied once | ✅ | task_done=true local=1 channel_ok=true recovered_counter=2 |
| expired PROCESSING outbox event recovered and delivered once | ✅ | crash outbox deliveries=1 |
| v3 shutdown within 5s | ✅ | drained=true elapsed=0s |

### Observable output

```
v1 shutdown report: {Elapsed:251.5648ms Drained:true TimedOut:false ActiveAtReturn:0} (measured wall 252ms)
v1 tasks at shutdown: map[DONE:4 PENDING:36] (total 40)
v1 outbox at shutdown: map[DONE:4 PENDING:16] (total 20); bus accepted in v1=4
restart task counts: map[DONE:40]
restart outbox counts: map[DONE:20]
reconcile after restart: &{InSync:true LocalCount:40 ChannelActive:40 MissingInChannel:[] MissingInLocal:[] PriceMismatch:[]}
wall scenario duration: 1.59s
```

