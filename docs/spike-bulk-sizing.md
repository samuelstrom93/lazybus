# Bulk sizing measurement — findings

Date 2026-11-30, framen. Measured against a real Azure Service Bus namespace through the production `bus.Service` + `azure.Backend` code path (`internal/bus/azure/measure_bulk_test.go`, opt-in behind `-tags azure` and `LAZYBUS_MEASURE_BULK=1`).

- Namespace: `sb-lazybus-test-81abd072.servicebus.windows.net` (Basic tier, `westeurope`, subscription `lazybus-dev`), az CLI credential with Azure Service Bus Data Owner.
- Queue: `lazybus-e2e-q` (`LockDuration=PT30S`, `DefaultMessageTimeToLive=P14D`, drained before and after every subtest).
- SDK: `github.com/Azure/azure-sdk-for-go/sdk/messaging/azservicebus v1.10.0`, `azcore v1.23.2`, `github.com/Azure/go-amqp v1.4.0`. Go `1.27.4` (`linux/amd64`).
- Payload: ~1 KB JSON body (`940`-byte padding + envelope) and 5 typed application properties (`string`, `int32`, `int64`, `bool`, `string`).
- Reproduce:
  ```bash
  LAZYBUS_AZURE_NAMESPACE=sb-lazybus-test-81abd072.servicebus.windows.net \
    LAZYBUS_MEASURE_BULK=1 \
    go test -tags azure -v -timeout 10m -run TestMeasureBulkSizing ./internal/bus/azure
  ```

## Summary & recommendations

On a 30 s lock (`LockMargin = 10s`, usable lock window **20 s**), **settle (`Complete`) dominates wall time**, not `Send`, `scan`, or `abandon`. Every single run across all matrices achieved **0 `LockLost`, 0 `SendUncertain`, 0 `CleanupPending`, 0 `CompleteFailed`, and 0 `AbandonErrors`**.

| Constant / parameter | Current | Recommended | Evidence |
|---|---:|---:|---|
| `bus.MaxBatch` (Resubmit chunk) | `25` | **`50`** | Settles in **6.1 s** (`scan + settle = 6.6 s`), **13.9 s** headroom before `LockMargin` (**23.8 s** raw lock left). 2× current throughput; survives 2.5× slower links/larger payloads. (`75` sits at 9.8 s / 10.9 s headroom on a 20 ms RTT link — too close to `LockLost` on a 2× slower link.) |
| `bus.MaxDeleteBatch` (Delete chunk) | `25` | **`75`** | Settles in **6.0 s** (`scan + settle = 6.5 s`), **14.0 s** headroom before `LockMargin` (**24.0 s** raw lock left). Matches `MaxBatch = 50`'s exact safety margin (~33% of usable lock window) and is payload-size independent. (`100` sits at 10.1 s / 10.6 s headroom.) |
| `bus.ScanBatch` | `10` | **`10`** (keep) | At `N = 400`, `ScanBatch = 10` takes only **2.0–2.1 s** (`ScanBatch = 25` saves ~0.8–1.1 s out of 7–13 s total). Keeping `10` bounds single-repair over-locking to ≤ 9 siblings. |
| `azure.releaseGrace` | `500ms` | **`500ms`** (keep) | Back-to-back 2-chunk runs behind `N = 100` and `N = 200` (614 abandoned siblings across 4 runs) had **0 stranded locks** and **0 `NotFound`** on chunk 2. |

> **Current repo state**: `MaxBatch` and `MaxDeleteBatch` remain `25` in `internal/bus/` in this commit because `internal/ui/batch_test.go` (`TestBulkResubmitRefusesOverCap`) hardcodes picking 26 rows out of the 37 demo DLQ rows and asserts `"26 picked"`. The Slice 3 multi-chunk UI worker should bump `MaxBatch = 50` and `MaxDeleteBatch = 75` together with the UI chunking changes.

## 1. Baseline per-operation timings

Measured from framen (Europe) to `westeurope` (~20 ms AMQP RTT; observed `LockedUntil - firstReceiveEnd` = `29,954–29,983 ms`, confirming `PT30S` lock duration and negligible clock skew):

- **Cold warmup (1 message)**: `total=985ms`, `guard=22ms`, `precheck=21ms`, `scan=307ms`, `send1=457ms` (first-time AMQP sender link open on `sendClient`), `complete1=124ms`, `close=51ms`.
- **Steady-state per-call averages** (warm links):
  - `Peek(Max:1)` (`precheckItems`): **~20 ms/msg** (serial, runs before any lock is taken).
  - `Receive(10)` (`scan`): **~40–45 ms/batch** (~4.2 ms/msg scanned).
  - `Abandon` (`endScan`, concurrent goroutines): **51–328 ms total** for `50–400` messages (pipelined over the single AMQP receiver link).
  - `Send` (Resubmit copy, ~1 KB): **~32–36 ms/msg**.
  - `Complete` (DLQ original): **~84–94 ms/msg**.
  - `Close`: **~52 ms** with 0 abandons; **~553 ms** with ≥ 1 abandon (`releaseGrace = 500ms` + ~53 ms AMQP link close).

Key surprise: **`Complete` (~88 ms) is ~2.7× slower than `Send` (~33 ms)** on Azure Service Bus DLQs. Resubmit (`Send + Complete ≈ 120 ms/msg`) is therefore only ~1.33× slower per message than Delete (`Complete ≈ 90 ms/msg`), not 2× as a naive "2 RTTs vs 1 RTT" estimate predicts.

## 2. Matrix 1 — Resubmit chunk size at head (`N = 0`)

All runs: `ScanBatch = 10`, ~1 KB body + 5 properties, `Abandon = 0`, `Locked = C`. Outcomes across all four sizes: **`C/C` `Resubmitted`, 0 `LockLost`, 0 `SendUncertain`, 0 `CleanupPending`, 0 `SendFailed`, 0 `AbandonErrors`**.

| `C` | `t_total` | `t_precheck` | `t_scan` (`rx`) | `t_settle` (`send` / `comp`) | `t_close` | `scan + settle` | `minSendH` | `minCompH` | `minRaw` |
|---:|---:|---:|---:|---:|---:|---:|---:|---:|---:|
| 25 | 3,972 ms | 536 ms | 438 ms (3) | 2,923 ms (827 / 2,095) | 52 ms | 3,361 ms | 17,152 ms | 17,123 ms | 27,039 ms |
| **50** | **7,686 ms** | **999 ms** | **463 ms (5)** | **6,148 ms (1,609 / 4,536)** | **52 ms** | **6,611 ms** | **13,948 ms** | **13,910 ms** | **23,822 ms** |
| 75 | 11,363 ms | 1,532 ms | 581 ms (8) | 9,173 ms (2,727 / 6,440) | 52 ms | 9,754 ms | 10,901 ms | 10,873 ms | 20,790 ms |
| 100 | 15,010 ms | 2,366 ms | 882 ms (14) | 11,687 ms (3,311 / 8,370) | 51 ms | 12,569 ms | 8,386 ms | 8,354 ms | 18,280 ms |

*Headroom definitions*:
- `minSendH` = `min(LockedUntil - LockMargin - sendStart)` across all matched messages (exact `lockValid()` budget before `Send`).
- `minCompH` = `min(LockedUntil - LockMargin - completeStart)`.
- `minRaw` = `min(LockedUntil - completeEnd)` (true remaining broker lock after the final `Complete` finishes).

## 3. Matrix 2 — Delete chunk size at head (`N = 0`)

All runs: `ScanBatch = 10`, ~1 KB body + 5 properties, `Abandon = 0`, `Locked = C`. Outcomes across all five sizes: **`C/C` `Deleted`, 0 `LockLost`, 0 `CompleteFailed`, 0 `AbandonErrors`**. (`C = 75` was run as an immediate follow-up probe in the same session after `C = 100` landed 61 ms over 10 s.)

| `C` | `t_total` | `t_precheck` | `t_scan` (`rx`) | `t_settle` (`comp`) | `t_close` | `scan + settle` | `minCompH` | `minRaw` |
|---:|---:|---:|---:|---:|---:|---:|---:|---:|
| 25 | 3,094 ms | 502 ms | 393 ms (3) | 2,146 ms | 51 ms | 2,539 ms | 17,840 ms | 27,809 ms |
| 50 | 6,347 ms | 1,117 ms | 571 ms (5) | 4,605 ms | 52 ms | 5,176 ms | 15,386 ms | 25,355 ms |
| **75** | **8,078 ms** | **1,551 ms** | **467 ms (8)** | **6,005 ms** | **52 ms** | **6,472 ms** | **13,992 ms** | **23,962 ms** |
| 100 | 12,207 ms | 2,093 ms | 644 ms (10) | 9,417 ms | 52 ms | 10,061 ms | 10,572 ms | 20,541 ms |
| 150 | 18,258 ms | 3,043 ms | 1,128 ms (16) | 14,032 ms | 53 ms | 15,160 ms | 6,053 ms | 15,926 ms |

Notice how closely **Resubmit `C = 50`** (`scan + settle = 6.61 s`, `minCompH = 13.91 s`, `minRaw = 23.82 s`) and **Delete `C = 75`** (`scan + settle = 6.47 s`, `minCompH = 13.99 s`, `minRaw = 23.96 s`) align — within 82 ms of identical lock headroom (~70% of the 20 s usable window remaining).

## 4. Matrix 3 — Scan depth, concurrent abandons, and back-to-back chunks

### 4a. Resubmit (`C = 75`, `ScanBatch = 10`) behind `N` unpicked siblings

All runs: **75/75 `Resubmitted`, 0 `LockLost`, 0 `SendUncertain`, 0 `CleanupPending`, 0 `AbandonErrors`**.

| `N` | `Locked` | `t_total` | `t_precheck` | `t_scan` (`rx`) | `t_abandon` (`n`) | `t_settle` (`send` / `comp`) | `t_close` | `minSendH` | `minRaw` |
|---:|---:|---:|---:|---:|---:|---:|---:|---:|---:|
| 50 | 125 | 11,858 ms | 1,486 ms | 745 ms (13) | 51 ms (50) | 8,999 ms (2,503 / 6,492) | 553 ms | 11,074 ms | 20,917 ms |
| 100 | 175 | 12,235 ms | 1,519 ms | 969 ms (20) | 67 ms (100) | 9,103 ms (2,551 / 6,549) | 553 ms | 10,911 ms | 20,796 ms |
| 200 | 275 | 12,888 ms | 1,595 ms | 1,444 ms (31) | 89 ms (200) | 9,182 ms (2,578 / 6,599) | 554 ms | 10,837 ms | 20,691 ms |
| 400 | 475 | 13,287 ms | 1,545 ms | 2,022 ms (48) | 133 ms (400) | 9,004 ms (2,546 / 6,455) | 554 ms | 10,881 ms | 20,821 ms |

### 4b. Delete (`C = 50`, `ScanBatch = 10`) behind `N` unpicked siblings

All runs: **50/50 `Deleted`, 0 `LockLost`, 0 `CompleteFailed`, 0 `AbandonErrors`**.

| `N` | `Locked` | `t_total` | `t_precheck` | `t_scan` (`rx`) | `t_abandon` (`n`) | `t_settle` (`comp`) | `t_close` | `minCompH` | `minRaw` |
|---:|---:|---:|---:|---:|---:|---:|---:|---:|---:|
| 50 | 100 | 7,214 ms | 1,039 ms | 686 ms (11) | 51 ms (50) | 4,885 ms | 552 ms | 15,135 ms | 25,027 ms |
| 100 | 150 | 6,813 ms | 1,009 ms | 843 ms (15) | 102 ms (100) | 4,304 ms | 553 ms | 15,662 ms | 25,555 ms |
| 200 | 250 | 7,534 ms | 1,018 ms | 1,191 ms (25) | 84 ms (200) | 4,685 ms | 554 ms | 15,323 ms | 25,197 ms |
| 400 | 450 | 8,824 ms | 1,221 ms | 2,108 ms (45) | 131 ms (400) | 4,808 ms | 553 ms | 15,268 ms | 25,015 ms |

### 4c. Back-to-back 2-chunk runs behind `N` unpicked siblings (`releaseGrace = 500ms`)

Seeded `N + 2*C` messages. Chunk 1 targeted rows `[N .. N+C-1]`; immediately after `Close()` returned (which waited `releaseGrace = 500ms`), Chunk 2 targeted the next `C` messages (now at `[N .. N+C-1]`). Every run had **0 `NotFound`, 0 `LockLost`, 0 `AbandonErrors`**, and remaining DLQ count equal to exactly `N`.

| Run | Chunk | `Locked` | `t_total` | `t_scan` (`rx`) | `t_abandon` (`n`) | `t_settle` | `t_close` | `minHeadroom` | Outcome |
|---|---|---:|---:|---:|---:|---:|---:|---:|---|
| Resubmit `N=100, C=75` | 1 | 180 | 11,947 ms | 948 ms (18) | 56 ms (105) | 8,851 ms | 553 ms | 11,152 ms | 75/75 Resubmitted |
| Resubmit `N=100, C=75` | 2 | **175** | 11,963 ms | 949 ms (18) | 62 ms (100) | 8,778 ms | 610 ms | 11,153 ms | **75/75 Resubmitted**, 100 rem |
| Delete `N=100, C=50` | 1 | 150 | 6,414 ms | 813 ms (15) | 58 ms (100) | 3,948 ms | 552 ms | 15,994 ms | 50/50 Deleted |
| Delete `N=100, C=50` | 2 | **150** | 6,488 ms | 800 ms (15) | 56 ms (100) | 4,076 ms | 553 ms | 15,976 ms | **50/50 Deleted**, 100 rem |
| Resubmit `N=200, C=75` | 1 | 280 | 12,505 ms | 1,372 ms (28) | 234 ms (205) | 8,723 ms | 554 ms | 11,102 ms | 75/75 Resubmitted |
| Resubmit `N=200, C=75` | 2 | **275** | 12,916 ms | 1,313 ms (28) | 82 ms (200) | 9,362 ms | 553 ms | 10,568 ms | **75/75 Resubmitted**, 200 rem |
| Delete `N=200, C=50` | 1 | 254 | 7,691 ms | 1,299 ms (26) | 89 ms (204) | 4,742 ms | 554 ms | 15,257 ms | 50/50 Deleted |
| Delete `N=200, C=50` | 2 | **250** | 7,142 ms | 1,207 ms (25) | 80 ms (200) | 4,275 ms | 554 ms | 15,637 ms | **50/50 Deleted**, 200 rem |

Chunk 2 locked **exactly `N + C`** messages in all four tests, confirming every one of the 614 siblings abandoned by Chunk 1 was released cleanly inside the 500 ms `releaseGrace` window and immediately receivable by Chunk 2.

### 4d. `ScanBatch = 10` vs `25` at `N ∈ {200, 400}`

| Workload | `ScanBatch = 10` (`t_scan`, `rx`, `t_total`) | `ScanBatch = 25` (`t_scan`, `rx`, `t_total`) | Scan savings |
|---|---|---|---|
| Resubmit `N=200, C=75` | 1,444 ms (31 rx), total 12,888 ms | 727 ms (11 rx), total 12,376 ms | −717 ms (2.0× scan) |
| Resubmit `N=400, C=75` | 2,022 ms (48 rx), total 13,287 ms | 1,236 ms (20 rx), total 12,405 ms | −786 ms (1.6× scan) |
| Delete `N=200, C=50` | 1,191 ms (25 rx), total 7,534 ms | 687 ms (10 rx), total 6,615 ms | −504 ms (1.7× scan) |
| Delete `N=400, C=50` | 2,108 ms (45 rx), total 8,824 ms | 1,010 ms (18 rx), total 7,146 ms | −1,098 ms (2.1× scan) |

`ScanBatch = 25` roughly halves scan time at `N = 200–400`, saving ~0.5–1.1 s on 7–13 s calls, with no measurable effect on settle headroom. Because settle dominates wall time and `ScanBatch = 10` already scans `N = 400` in ~2 s while bounding single-message repair over-locking to ≤ 9 siblings, keeping `ScanBatch = 10` is the better default.

## 5. Lock headroom, abandon throttling & scan depth analysis

1. **Why deep `N` does not eat target lock headroom (until `st.deadline` aborts the scan)**:
   In `Matrix 3a` (`C = 75`), `minSendH` stayed flat at `10.8–11.1 s` from `N = 0` all the way to `N = 400`, even though `t_scan` grew from `0.58 s` to `2.02 s`. Each message gets its own `LockedUntil` when its receive batch arrives: targets behind `N` siblings are received at the *end* of the scan, so their locks are fresher than the first sibling's lock. The first sibling's lock (`st.deadline = first.LockedUntil - 10s`) only bounds `scan()` itself; once `scan()` finishes, all `N` siblings are abandoned in ~130 ms and only the targets' locks need to survive `t_abandon + t_settle`.
2. **Latency and payload sensitivity (why `50` / `75`, not `75` / `100`)**:
   These measurements ran from a wired host in Europe to `westeurope` (~20 ms RTT) with 1 KB bodies. A user on Wi-Fi, VPN, or cross-region (~50–80 ms RTT, ~2×–2.5× slower per-op settle), or resubmitting larger payloads (16–64 KB), scales `t_settle` roughly linearly:
   - **Resubmit `C = 50`**: 6.1 s baseline → ~12.3 s at 2× (~7.7 s headroom) → ~15.4 s at 2.5× (~4.6 s headroom). Safe.
   - **Resubmit `C = 75`**: 9.2 s baseline → ~18.4 s at 2× (on the edge of `LockLost` at 20 s) → **hits `LockLost` at 2.5×**.
   - **Delete `C = 75`**: 6.0 s baseline → ~12.0 s at 2× (~8.0 s headroom) → ~15.0 s at 2.5× (~5.0 s headroom), and `Complete` carries no body so payload size has no effect. Safe.
   - **Delete `C = 100`**: 9.4 s baseline → ~18.8 s at 2× (on the edge of `LockLost`) → **hits `LockLost` at 2.5×**.
3. **Concurrent abandons (`repair.go` `Service.abandon`)**:
   Launching up to 400 concurrent `AbandonMessage` calls produced **0 `AbandonErrors` and 0 throttling** across the entire suite (`51–328 ms` total). AMQP pipelines disposition frames over the single receiver link cleanly. Bounding goroutine concurrency (e.g. a 32–64 worker semaphore) is not urgently needed at `N ≤ 400`, though it remains cheap insurance if scan depths ever exceed `N > 1,000`.
4. **Safe scan depth guidance**:
   - **`N ≤ 400`**: Verified safe on 30 s locks (`t_scan ≈ 2.0 s`, `t_abandon ≈ 130 ms`, 0 errors).
   - **Practical ceiling on 30 s locks**: `scan()` stops when `now >= first_sibling.LockedUntil - 10s` (20 s budget). At ~4.5 ms/msg (same-region) to ~15–20 ms/msg (high-latency VPN/cross-region), keep filtered scan depths around **`N ≤ 1,000`** on 30 s locks. Note also that multi-chunk selections behind `N` unpicked siblings re-scan and re-abandon all `N` siblings on *every* chunk (unlike head-of-DLQ selections where chunk `k` removes the head so chunk `k+1` scans depth 0).
5. **Pre-check wall time**:
   `precheckItems` performs `C` serial `Peek(Max:1)` calls before opening the peek-lock receiver (`~1.0 s` for `C = 50`, `~1.5 s` for `C = 75`). It consumes zero lock time, so it never threatens `LockLost`, and only adds ~13–19% to total chunk wall clock. Optimizing it (e.g. bounded concurrent peeks or coalesced range peeks) is optional future polish, not a sizing bottleneck.
