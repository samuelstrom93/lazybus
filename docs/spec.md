# lazybus v0.1 — spec

A lazygit-style terminal UI for **Azure Service Bus only**. Built for the on-call moment: open the dead-letter queue, look at the first message, fix it, put it back.

Status: ready for the build session. Section 12 answered from ServiceBusExplorer's source; conflicts with §2 confirmed with Samuel. Reviewed by oracle (Fable) 2026-10-03.

## 1. Why it exists (the wedge)

No existing terminal tool does all four in one move (prior-art check 2026-10-03: lazyaz, Quetty, service-bus-tui, CosX service-bus-explorer-tui, Net.Azure.ServiceBusConsole):

1. edit a dead-lettered message — application properties, Subject/ContentType, body in your own `$EDITOR`,
2. **move** it out of the dead-letter queue (no copy left behind),
3. strip the dead-letter markers from the outgoing copy,
4. in a lazygit-style UI made only for Service Bus.

That is **DLQ Repair** (see `GLOSSARY.md`). Everything in v0.1 serves it or the browsing that leads to it.

## 2. Principles (non-negotiable)

- **Never hold a lock outside one operation.** Browsing is peek only. A lock exists only inside a DLQ Repair or DLQ Delete call (never `ReceiveAndDelete`) and is released (complete/abandon) before the call returns. See ADR 0002.
- **Peek is real peek.** Never emulate peek with peek-lock + abandon (it locks the message, and on an active queue it bumps `DeliveryCount`).
- **Destructive = confirm.** Every action that changes broker state (`r`, `c`, `D`) opens a confirm popup that defaults to cancel: only `y` confirms. While a state-changing call runs, ctrl-c waits. SIGHUP is held and re-sent after the call. SIGTERM (and SIGINT when the input is not a terminal) reaches Bubble Tea's own handler as a quit; a message filter defers that quit until the outcome is logged, and the status line says "quit after the call finishes". Further SIGTERM/SIGINT during the call are held and dropped (Bubble Tea's handler stops after one). During a multi-chunk bulk run (§6.2–6.3), a deferred quit or signal stops after the current chunk finishes without launching remaining chunks, and all but SIGHUP build the exit report across executed chunks. After a deferred quit, lazybus prints the call's status line and log lines to stderr once the terminal is restored, and exits 1 when the outcome is SendFailed, SendUncertain, CleanupPending, CompleteFailed, LockLost, backup failure, or leaves items unattempted (0 for Resubmitted, Cleaned, Deleted, NotFound). SendUncertain and CleanupPending marks live in memory only, so `q` with marks open warns and quits on a second `q`, and on orderly exit lazybus prints the open marks (outcome, source, seq, target, MessageId) to stderr; they don't change the exit code.
- **`--read-only`** disables every key that changes broker state (`r`, `c`, `D`); the UI shows `READ-ONLY` in the status bar. Picking (`space`, `v`, `A`), Load All (`L`), Export (`w`), Pending Edits and `x` stay allowed: none of them touch broker state.
- **Transparency.** Every broker call that changes state is written to the command log with entity, sequence number and outcome.
- **State is visible.** After every action the screen shows the new state and the outcome; nothing happens silently. In a window under 60×16, where no popup fits, every key but `ctrl-c` is ignored.

## 3. Stack (decided, ADR 0001)

- Go (toolchain on framen: 1.27.1; `go.mod` targets the oldest Go the deps require).
- TUI: `charm.land/bubbletea/v2` (or `github.com/charmbracelet/bubbletea/v2` — use whatever path the current v2 release documents), `bubbles` (list, table, textinput, viewport, help, key), `lipgloss`. Golden tests with `teatest` (v2-compatible variant).
- Service Bus: `github.com/Azure/azure-sdk-for-go/sdk/messaging/azservicebus` v1.10.0 (data plane) + its `admin` package (entities + runtime counts); `github.com/Azure/go-amqp` v1.4.0 directly for `*amqp.Error` classification.
- Auth/discovery: `azidentity` (`AzureCLICredential` first), `armsubscriptions` + `armservicebus` for namespace discovery.
- Clipboard: OSC 52 escape sequence (works over SSH; Samuel runs it on framen over SSH from a MacBook).
- Module: `github.com/samuelstrom93/lazybus`. Binary: `lazybus`.

Check each dependency's current major version and docs (Context7 / pkg.go.dev) before use; don't code from memory.

## 4. Layout

```
┌ 1 Namespaces ─────────┐┌ Body │ Properties │ System ─────────────────────────────┐
│▸ sb-prod-weu          ││ {                                                      │
│  sb-test-weu          ││   "orderId": 1002,                                      │
├ 2 Entities ───────────┤│   "status": "pending"                                  │
│▸ orders        DLQ 37 ││ }                                                      │
│  invoices      DLQ  3 ││                                                        │
│  order-events/billing ││                                                        │
│                DLQ 12 ││                                                        │
├ 3 Messages  DLQ│Active┤│                                                        │
│▸  2  13:00 SchemaMis… ││                                                        │
│   3  14:00 MaxDelive… ││                                                        │
│   4  15:00 Downstrea… │├ Log ───────────────────────────────────────────────────┤
│                       ││ 13:02 resubmit orders/$DLQ seq 1 → orders  ok          │
└───────────────────────┘└────────────────────────────────────────────────────────┘
 r resubmit  e edit prop  E edit body  [ ] tab  / filter  : jump  ? help   READ-ONLY
```

- Left column: three numbered side panels. The focused one grows (lazygit "expandFocusedSidePanel").
- Right: main pane with tabs **Body / Properties / System**, always previewing the selected message. Below it a small **Log** (command log).
- Bottom: options bar with the keys valid in the current context, plus mode flags (`READ-ONLY`, pending-edit count). When it is too narrow, picking and navigation keys go first, then edit keys, then `w` and `D`: from 80 columns those two always show where they apply.
- Must render cleanly at 120×30 and degrade down to 80×24: list rows and box borders truncate with `…` and never wrap; the Body tab **wraps** long lines (it is content, not a box).

Panel contents:
1. **Namespaces** — discovered via ARM for the `az` login (all subscriptions the user can read), plus any `--connection-string`/`--emulator` entry. Shows name; subscription in the main pane when focused.
2. **Entities** — queues and topic subscriptions of the selected namespace (topics themselves hidden; they have no DLQ). Columns: path, active count, DLQ count (`act 120 DLQ 37`; `?` when runtime counts are unavailable, e.g. emulator or no Manage rights; 0 and `?` dimmed). The active column is dropped when the path would get under 12 cells (80×24), or when it would cut a path that fits without it; decided over all rows, so the columns stay aligned. After a repair that may have changed counts, refresh the entity list once for the operation. The `:` jump list shows both counts. Sorted by path; `s` toggles sort by DLQ count (desc).
3. **Messages** — panel tabs **DLQ │ Active** (`tab` when this panel is focused). Rows: sequence number, enqueued time (local), dead-letter reason (DLQ) or subject (Active), message id. Order = peek order (lowest sequence first; on a partitioned entity peek returns enqueue order across partitions, and paging by last sequence number + 1 still returns each message once — S4). Active tab on a sessionful entity shows "sessionful: active messages need a session lock (not in v0.1)" (plain-receiver peek fails with `amqp:not-allowed`; the DLQ works). Page of 50; the next page loads automatically when the cursor reaches the last row (lazygit commits behaviour), and `L` sequentially peeks up to 1,000 messages on either tab (§6.5).

Main pane tabs:
- **Body** — pretty-printed JSON when it parses, raw text otherwise; scrollable (viewport). Pending body edit shown with a `(edited)` marker.
- **Properties** — application properties: key, type, value. Dead-letter markers (`DeadLetterReason`, `DeadLetterErrorDescription`) shown dimmed with `✕ removed on resubmit`. Pending Property Edits shown inline: `*` changed (with old value), `+` added, `−` removed.
- **System** — MessageId, CorrelationId, Subject ✎, ContentType ✎, SessionId, PartitionKey, To, ReplyTo, TTL, DeliveryCount, EnqueuedTime, SequenceNumber, DeadLetterSource. ✎ = editable in repair.

## 5. Keymap

Rule: same letter = analogous action in every context; lowercase = common action, uppercase = heavier variant. Only the top context of the context stack receives keys, so text fields in popups never trigger commands.

| Scope | Key | Action |
|---|---|---|
| Global | `1` `2` `3` | focus side panel |
| | `0` | inspect (focus main pane) |
| | `h` `l` / `←` `→` | previous / next panel; on Namespaces and Entities, `l` also opens the selected row like `Enter` |
| | `j` `k` / `↓` `↑` | move |
| | `g` `G` | top / bottom |
| | `ctrl-d` `ctrl-u` | half page down / up |
| | `[` `]` | previous / next **main-pane tab** (Body / Properties / System) — works from any side panel (lazydocker convention) |
| | `/` | filter focused list (`esc` clears); on the main pane, search the shown tab (`n` / `N` next / previous matching line, wrapping; the term stays across messages and tabs; `esc` clears it) |
| | `:` | jump to entity by name (fuzzy, current namespace) |
| | `R` | refresh focused panel |
| | `y` | copy the selected thing: body (Body tab; the pending body when edited), value (Properties), field (System) — OSC 52 |
| | `Y` | copy MessageId |
| | `+` | zoom: the main pane takes the full width (Log kept) and gets focus; `+` again or focusing a side panel unzooms |
| | `ctrl-r` | recent entities popup (newest first, 20 kept); `enter` opens one that this run can reach (discovered or on the command line); a SAS or emulator entry from another run says which flag to pass |
| | `?` | searchable keybindings menu; `esc` clears the filter, then closes, `enter` closes; in `--read-only` it marks `r`, `c` and `D` as off |
| | `esc` | back / close popup |
| | `q` | quit (from root context; twice with SendUncertain or CleanupPending rows open) |
| Namespaces | `enter` | open → focus Entities |
| Entities | `enter` | open → focus Messages |
| | `s` | toggle sort path / DLQ count |
| Messages | `tab` | toggle DLQ / Active |
| | `enter` | inspect (focus main pane) |
| | `r` | resubmit selected or picked DLQ message(s) (DLQ Repair, §6 / §6.2) — confirm popup |
| | `D` | permanently delete selected or picked DLQ message(s) (§6.3) — confirm popup with mandatory `.jsonl` backup |
| | `w` | export picked message(s) or selected message to `.jsonl` (§6.4) — DLQ, Active, and `--read-only` |
| | `L` | load all up to 1,000 messages sequentially (50 per page) on DLQ or Active (§6.5) |
| | `E` | edit body in `$EDITOR` (`$VISUAL`, then `$EDITOR`, then `vi`) |
| | `e` | add a Property Edit (empty key) |
| | `x` | discard Pending Edits for this message (confirm if any) |
| | `c` | Finish Cleanup on a CleanupPending row (§6) — confirm popup |
| | `space` | pick / unpick the row for bulk resubmit, delete, or export (§6.2–6.4); works on DLQ, Active, and `--read-only` |
| | `v` | pick a range from here to the cursor; `v` / `space` keeps it, `esc` cancels (DLQ, Active, `--read-only`) |
| | `A` | on DLQ, pick/unpick every visible loaded row (filter applies) with the selected row's DeadLetterReason; on Active, pick/unpick all visible loaded rows |
| | `esc` | cancel Load All if running, else cancel the range, then clear the picks, then clear the filter |
| Main pane: Body | `E` | edit body in `$EDITOR` |
| Main pane: Properties | `e` | edit selected property (popup prefilled) |
| | `a` | add property |
| | `d` | mark selected property for removal (toggle) |
| Main pane: System | `e` | edit Subject / ContentType (only those rows) |
| Main pane (any tab) | `r` `c` `D` `w` `x` | same as in Messages (`r`, `c`, `D`, `x` DLQ-only; `w` on DLQ and Active) |
| Popups | `y` | confirm a destructive popup (`enter` does nothing there — §2 defaults to cancel; if mandatory warnings overflow a short screen, scroll keys `j`/`k`/`↑`/`↓`/`G` scroll and `y` waits until the bottom is visible); `enter` confirms non-destructive popups (Property Edit, filter, jump) |
| | `esc` / `n` | cancel; `esc` also cancels a running pre-check (during a multi-chunk bulk run in `CtxBusy`, `esc` requests a graceful stop after the current chunk finishes) |
| | `tab` | next field |

Edit, resubmit, cleanup, and delete keys only act on the DLQ tab; on Active they are refused in the status bar (`r`, `c`, and `D` are also disabled in `--read-only`). Picking (`space`, `v`, `A`), Load All (`L`), and Export (`w`) work on both DLQ and Active tabs and in `--read-only`. Options bar visibility follows the active context and mode (`D delete`, `w export`, `L load all`, and `space pick` hide when no entity/message is open; `r`/`c`/`D` hide on Active, in `--read-only` and without a selected message; edit keys hide on Active).

Property Edit popup: fields Key, Type (selector: String, Int, Long, Double, Bool, Guid, DateTime — String default for new keys; existing keys keep their type), Value. Validation inline; invalid value keeps the popup open with the error.

## 6. DLQ Repair — behaviour

Pending edits live per message in memory (lost on quit; the help says so). They are locked (no edit, no `x`) on SendUncertain and CleanupPending rows, so a retry under the same MessageId sends the same content. An empty Subject/ContentType leaves the field unset on the copy. A JSON body opens pretty-printed in the editor and is sent as saved; saving the unchanged pretty form is no edit (S3). Edits apply only to the DLQ tab; Active is read-only (needs locks, principle 1).

On `r`:
1. **Pre-check without a lock:** peek 1 message from sequence N on the DLQ. If the returned sequence number ≠ N → **NotFound** ("already gone"), zero messages touched.
Guard before any lock: refuse repair of a message whose AMQP body is not exactly one data section (AmqpValue / AmqpSequence / multiple sections) or whose message-id or correlation-id is not a string — the copy would lose data (status: "unsupported AMQP body or id; not repaired").
2. Confirm popup lists: source `entity/$DLQ seq N` → target, body (unchanged / edited, N lines, invalid-JSON flag), each Property Edit, Subject/ContentType changes, `markers removed: DeadLetterReason, DeadLetterErrorDescription`, MessageId (kept / new, see §6.1), the scan cost ("locks up to K messages ahead of it briefly; their DeliveryCount does not change"), and target warnings (§6.1). `[y/n]`.
3. Execute in one call, lock held only here:
   1. One peek-lock receiver per repair call, no prefetch, **closed before the call returns** (S2 review: an open link's leftover credits make the SDK receive-and-release messages after the call, i.e. a lock outside the operation). When the call abandoned messages, close waits 500 ms first so the SDK can release messages that come back on leftover credit; closing at once left them locked until expiry (emulator: 100 ms was enough; Azure Standard, S4: 0 ms stranded 3 of 15 and 100 ms 4 of 15, 500 ms none of 65). Receive in peek-lock, batches of 10, until sequence N is found. **Keep the locks on non-matching messages until the target is found or the scan limit is reached, then abandon all of them at once — including the rest of the batch after the match** — await every abandon, log abandon errors (never swallow them) (BusX #196; same as SBE, §12.2). Abandoning before the next receive puts the message back at the head and the scan never advances (S−1 spike). A failed abandon can leave a lock until expiry. Scan limit K = the row's index in the peeked list + one page, and the scan also stops before `LockedUntil` of the first held message minus the safety margin (10 s, used for every lock check in §6); exceeding either → **NotFound** (scan variant: the pre-check saw the message, so the row is kept with "not reached within the scan limit — may still be in the DLQ; R to refresh"). Sequence numbers are unique and immutable, so no MessageId check.
   2. Build the outgoing message: body (edited or original bytes), application properties = original − markers + Property Edits, Subject/ContentType (edited or original), MessageId (§6.1), and copy CorrelationId, SessionId, PartitionKey, To, ReplyTo, ReplyToSessionId, TimeToLive. Do not copy broker-owned fields. Strip only the application-property keys `DeadLetterReason` and `DeadLetterErrorDescription` (`DeadLetterSource` is a broker annotation and cannot be set). Copy application property values as-is to keep their types. SessionId must be copied: a sessionful target rejects a message without one (`amqp:not-allowed`).
   3. Check the lock locally (`LockedUntil` of the received message minus a safety margin; never of a peeked one). Expired → abandon → **LockLost** (no send or completion attempted).
   4. Send to the target (if the call's context has already expired: abandon → **LockLost**, nothing sent). Configurable send retries are disabled (`RetryOptions.MaxRetries` −1). azservicebus v1.10.0 can still recover a detached link and attempt another transfer.
      - **SendFailed** means this attempt definitely sent no copy. The Azure adapter can establish this for errors before calling `SendMessage`.
      - **SendUncertain** means acceptance is unknown. `SendMessage` returns only the final error, including rejections on a recovered link. Attempt to abandon the original and leave the row marked for an operator decision.
   5. Complete the original after an acknowledged send. An unconfirmed completion produces **CleanupPending**. The original may already be gone. Report the accepted send and the uncertainty about completion.
4. Outcome in status bar + log. Row handling:
   - **Resubmitted**: row and its Pending Edits removed; cursor moves to the next message and the main pane shows it, so `r y r y …` works through a queue.
   - **NotFound** (pre-check): row and its Pending Edits removed; cursor stays at that index. NotFound from the scan keeps the row (step 3.1).
   - **LockLost / SendFailed**: row kept with its Pending Edits; the user can retry. The status bar puts the conclusion first (`SendFailed: this attempt sent no copy to queue X (reason)`; likewise `SendUncertain (check target before retry): …` and `CleanupPending (c to check): …`) and shows a short reason (error kind + first informative sentence of the broker's description, ≤ 56 runes, e.g. `unauthorized: 'Send' claim(s) are required to perform…`); the full error is in the log. Same short form in the log summary of SendUncertain / CleanupPending.
   - **CleanupPending / SendUncertain**: row kept, marked red/amber with the outcome; Pending Edits kept.
   - On a **SendUncertain** row `r` is allowed again; its confirm popup adds a red line "the previous attempt may have delivered a copy — check the target first", and a retry reuses the previous attempt's MessageId to allow duplicate detection within the configured window. lazybus requires another confirmation.
   - On a **CleanupPending** row `r` is blocked (status bar: "send already accepted — press c to check the original"). `c` runs **Finish Cleanup**: pre-check, confirm popup (`entity/$DLQ seq N` will be removed; nothing is sent), the same by-sequence scan as step 3.1, then complete the match. Outcomes: Cleaned (row removed, cursor as Resubmitted), NotFound, LockLost. `--read-only` disables `c`. Added to the keymap for Messages and Main pane.

Target: the entity the user opened, not `DeadLetterSource` (set only on dead letters auto-forwarded by `ForwardDeadLetteredMessagesTo`; verified S4). Queue DLQ → that queue. Subscription DLQ → its parent topic (§12.1).

### 6.1 Guards (Curation, enforced in the service layer, not the UI)

- Repair only from a dead-letter path.
- Target must be a queue or a topic on the same namespace; a topic with zero subscriptions is rejected (the message would be dropped and the original deleted; verified in S−1: the send returns nil). Count subscriptions with `NewListSubscriptionsPager`, not runtime properties (they fail on the emulator).
- **Duplicate detection:** a message with a MessageId already seen inside the target's detection window is accepted and then discarded (documented Service Bus behaviour; verified in S−1: a same-MessageId repair within the window drops the copy and completes the original, so the message is lost with no error). When the target has `RequiresDuplicateDetection`, the repair uses a **new MessageId** by default and logs old → new; the confirm popup shows it and `m` toggles back to keeping the original id. Detect `RequiresDuplicateDetection` via `admin.GetQueue`/`GetTopic`.
- **No Manage rights:** a credential with Listen + Send can peek and repair but can't read the target (admin API `HTTP 401`). On an unauthorized target read only (any other error still stops the repair) the service continues with the target unknown: exists assumed; duplicate detection assumed **on**, so the default is a new MessageId (`m` still keeps the original) — a kept id the target has seen would be dropped while the original is completed (§2); the confirm popup says "duplicate detection unknown (no Manage rights): new MessageId by default". Subscription count unknown: the zero-subscription guard is skipped (a subscription DLQ's target is the parent topic of that subscription, so it has ≥ 1); the fan-out warning says "an unknown number of subscriptions".
- **Topic targets:** a topic delivers only to subscriptions whose rules match; if none match, the broker drops the copy and the original would still be completed. The confirm popup says so ("delivered only to subscriptions whose rules match; no match = dropped"). Showing the rules is v0.2.

### 6.2 Bulk resubmit and multi-chunk execution

`r` with picked rows repairs any number of picked DLQ messages of the open entity after one confirmation, executing automatically in sequential chunks of at most **`bus.MaxBatch = 50`** messages per broker call. Chunk sizes (`MaxBatch = 50` for Resubmit, `MaxDeleteBatch = 75` for Delete, keeping `ScanBatch = 10` and `releaseGrace = 500ms`) were sized from real-namespace measurements on 30 s locks so each chunk retains ~14 s of lock headroom before `LockMargin` (see `docs/spike-bulk-sizing.md`). Picks cover loaded rows of the open entity and sub-queue only and are cleared when another namespace, entity, or sub-queue opens. A picked `SendUncertain` or `CleanupPending` row is refused by bulk resubmit and must be resolved on its own (`r` / `c`).

1. **Pre-check and confirm:**
   - Small selections (`≤ MaxBatch`, i.e. ≤ 50): run `PlanBatch` (target/entity guards plus per-item peek pre-check). Already-gone rows are `NotFound` and leave the list; refused items (unsupported body/id, invalid edits) are unpicked, listed under `Skipped`, and logged.
   - Large selections (`> MaxBatch`): run `PlanBatchGuard` once — **zero per-message peeks before confirm**. Confirm items are built from already-loaded rows (filtering locally-known `Unsupported` or invalid `Edits.Validate()` into `Skipped`); each chunk runs its own per-item peek pre-check when executed.
   - Confirm popup shows source, target, markers, MessageId (`m` toggles it for the whole run), scan cost, and target warnings. Whenever more than 10 messages are selected (both Resubmit and Delete), the confirm popup adds the chunk count (e.g. `3 chunks of up to 50`), a `Reasons` summary grouped by `DeadLetterReason` (descending count, then reason name), and caps the `Messages` preview to the first 10 rows followed by `… and N more`.
2. **Sequential chunk execution:**
   - After `y`, chunks run sequentially via chained commands. Each chunk opens one peek-lock receiver, pre-checks its items, runs one by-sequence scan (limit K = highest item index + one page, recomputing every remaining item's `Index` against the current loaded list right before dispatching each chunk since completed rows shift subsequent rows forward), settles matches in list order with their own Pending Edits, and abandons non-matches and leftovers before closing.
   - While running, `CtxBusy` shows live chunk and item progress (e.g. `resubmitting 120 messages (chunk 2/3 · 50/120 done)`) and hints `esc stops after this chunk`.
   - **Graceful stop:** pressing `esc` during a multi-chunk run sets a stop-after-chunk flag without interrupting the in-flight chunk; when that chunk finishes, its results are applied, remaining chunks are not started, and the summary is logged. A deferred quit (`q`, `ctrl-c`, `SIGTERM`) similarly stops after the active chunk and writes the `ExitReport` across executed chunks (exiting 1 if any item failed or remained unattempted). `SIGHUP` also stops after the active chunk, but ends lazybus with the signal and no report: the terminal is gone.
   - **Stop on error:** a chunk stops at the first `SendUncertain` or `CleanupPending` (abandoning remaining locked matches as "not attempted") and halts any further chunks; a chunk-level broker error also halts remaining chunks. `NotFound` (gone or scan), `LockLost`, and `SendFailed` do not stop the batch.
3. **Post-run state & pick retention:**
   - Outcomes and row handling follow step 4 of §6 per message; entity counts refresh once when the run ends if any item changed state.
   - **Partial-stop pick retention** (both single- and multi-chunk, Resubmit and Delete): items that reached their end state (`Resubmitted`, `Deleted`, `NotFoundGone`) are unpicked and removed; failed or unattempted items (`SendFailed`, `LockLost`, `CompleteFailed`, `NotFoundScan`, `Skipped`, and all items in unstarted chunks) remain picked so the operator can inspect or retry. When every item succeeds, zero picks remain.
   - Status bar sums up the outcomes across all executed chunks (`Resubmit N → target: …`, plus stop reason when stopped early); the log records one line per message.

### 6.3 DLQ Delete (`D`)

`D` permanently deletes the selected or picked dead-letter message(s) from Messages or the main pane on the DLQ tab (disabled in `--read-only` and refused on Active). Deletion uses peek-lock scan + `Complete` (`bus.BatchDeleter`), never `ReceiveAndDelete` (ADR 0002), and executes in sequential chunks of at most **`bus.MaxDeleteBatch = 75`** messages (`docs/spike-bulk-sizing.md`).

1. **Pre-check and confirm:**
   - Small selections (`≤ MaxDeleteBatch`, i.e. ≤ 75): run `PlanDelete` (per-item peek pre-check; already-gone rows are dropped immediately as `NotFound` and unpicked).
   - Large selections (`> MaxDeleteBatch`): run `PlanDeleteGuard` once (sub-queue guard only, zero per-message peeks before confirm; each chunk pre-checks on execution).
   - `esc` cancels a running pre-check (here and in §6, §6.2); its late result is dropped.
   - Confirm popup shows Source, Count, message list (with chunk count, `DeadLetterReason` summary, and 10-row capped preview when `> 10`), skipped gone rows, mandatory `.jsonl` backup notice, scan cost, permanent-removal warning, and explicit warnings/notes for `Unsupported`, `SendUncertain`, `CleanupPending`, and Pending Edits rows — all of which are allowed to delete (Pending Edits are discarded on delete; `y` confirms, `enter`/`m` are ignored, `n`/`esc` cancel).
2. **Mandatory upfront `.jsonl` backup:**
   - Before chunk 1 opens any broker receiver, lazybus writes **one** `.jsonl` backup file containing **all** selected original broker messages (never Pending Edits) via `internal/export` (§6.4).
   - If writing the backup fails, the entire delete aborts immediately with **zero** broker calls.
   - The backup file path is logged once, after the outcomes, and referenced in the final status summary.
3. **Execution and outcomes:**
   - Each chunk opens one peek-lock receiver, runs one by-sequence scan (recomputing remaining item indices before each chunk), and calls `Complete` on each matched message in list order without sending anything.
   - **Deleted**: row, marks, and Pending Edits removed; unpicked; entity counts refresh once at the end of the run.
   - **NotFound**: `NotFoundGone` removes the row and unpicks; `NotFoundScan` keeps the row and pick. Both allow the chunk and subsequent chunks to continue.
   - **LockLost / CompleteFailed**: stops the chunk (remaining locked matches abandoned and reported as `Skipped`) and halts subsequent chunks. Failed and unattempted rows stay in the list, and picked ones stay picked, for idempotent retry, with no permanent mark added.
   - Multi-chunk progress, `esc` stop between chunks, deferred quit/signal handling, and partial-stop pick retention work the same as Bulk Resubmit (§6.2).

### 6.4 Export (`w`)

`w` exports picked messages in list order (committing an active `v` range first), or the message under the cursor when nothing is picked, from Messages or the main pane. It works on **both DLQ and Active** tabs and in **`--read-only`** mode, and never locks or modifies messages on the broker.

- **Original messages only:** export always writes the original peeked broker messages, never Pending Edits.
- **JSON Lines (`.jsonl`) format (`internal/export`):** one self-contained JSON object per line (`schemaVersion: 1`) carrying `namespace` (`fqdn`, `name`), `entity` (`path`, `kind`), `subQueue`, `exportedAt` (UTC), and `message` (sequence number, enqueued time, `messageId`, `correlationId`, `subject`, `contentType`, `sessionId`, `partitionKey`, `to`, `replyTo`, `replyToSessionId`, `timeToLive`, `deliveryCount`, `deadLetterReason`, `deadLetterErrorDescription`, `deadLetterSource`, optional `unsupported`, typed `properties` as `{key, type, value}`, `body`, and `bodyEncoding` = `"utf8"` for valid UTF-8 or `"base64"` for binary payloads).
- **Storage & permissions:** files are written atomically (temp file + sync + hard link) into `$XDG_STATE_HOME/lazybus/exports/` (default `~/.local/state/lazybus/exports/`), named `<sanitized-entity>-<UTC-timestamp>.jsonl` (`-1`, `-2`, … on same-second collisions). Directory mode `0700`, file mode `0600`. At start, except with `--demo`, lazybus removes export and backup files more than `--export-days` days old (`LAZYBUS_EXPORT_DAYS`; default 30, `0` = never). A file goes only if it is a regular file, its name has the format above, its first record gives that same entity and timestamp, and both the timestamp and the mtime are past the limit; leftover `.export-*.jsonl.tmp` files go by mtime. Everything else in the directory stays. Removals and failures are logged, and the export and delete statuses, the log and the delete popup say when the file is removed. Count and full file path are shown in the status bar and command log; when they do not fit, the directory is shortened to `…/` first, and in the log then the count and the start of a long file name, so its timestamp stays.

### 6.5 Load All (`L`)

`L` on Messages sequentially peeks pages (`bus.PageSize = 50`) on **both DLQ and Active** tabs (and in `--read-only`) up to a cap of **1,000 loaded messages**, stopping early when no more messages remain (`!more`) or on a broker error.

- Applies any active `/` filter live as each page arrives.
- Shows live loading progress while running (`loading… N / 1000 (esc cancels)`).
- Pressing `esc` while Load All is running cancels it cleanly, consuming `esc` (without clearing the filter or changing focus) and keeping all pages already loaded.
- Switching namespace, entity, or sub-queue, or pressing `R`, cancels any in-flight Load All and discards stale page responses.
- Reaching the 1,000-message cap while more messages exist reports a status notice (`loaded 1000 messages (cap reached)`) and leaves `more = true` so manual scroll-paging at the bottom of the list can still load additional pages past 1,000.

## 7. Auth and connection

- Default: `AzureCLICredential` (`az login`; azure-cli is installed on framen and Samuel logs in once with `az login --use-device-code`). Discovery lists namespaces across readable subscriptions; failures per subscription are shown in the log, not fatal.
- `--connection-string <cs>` or `LAZYBUS_CONNECTION_STRING`: one namespace entry from SAS.
- `--emulator`: shortcut for the local Service Bus emulator connection string (`UseDevelopmentEmulator=true`, `localhost`). Ports: `--emulator-amqp-port` (default 5672) and `--emulator-admin-port` (default 5300); lazybus' own compose in `emulator/` uses 5682 / 5310. The admin client needs an HTTP-only `azcore` transport (the SDK always uses https). Entity listing, properties and rules work; **runtime counts do not** (the emulator omits `CountDetails`; subscription runtime calls panic in SDK v1.10.0). With `--emulator`, never call the runtime-properties APIs; counts show `?`. Wrap all admin calls in `recover()`. `Get*` returns `(nil, nil)` for a missing entity. (S−1 spike.)
- `--namespace <fqdn>`: skip discovery, open that namespace with the az credential.
- Listing entities needs Manage rights (S4: a Listen-only rule gets `HTTP 401`; peek and send work). On an unauthorized listing the Entities panel says "HTTP 401: the credential lacks Manage rights or is invalid; without Manage, open entities with --entity <queue|topic/subscription>": Azure returns the same `InvalidSignature` body for a queue-scoped Listen+Send rule and for a wrong key (S4), so the hint names both.
- `--entity <path>` (repeatable): `queue` or `topic/subscription` (kind from the `/`; at most one `/`, both parts non-empty). Needs exactly one of `--connection-string` (incl. `LAZYBUS_CONNECTION_STRING`), `--namespace`, `--emulator`; else a flag error. That namespace's entity list is exactly these, nothing is listed, discovery is skipped (no az credential unless `--namespace`). Counts via `GetQueueRuntimeProperties` / `GetSubscriptionRuntimeProperties` per entity; any error → `?` (never called on the emulator).
- `--export-days <n>` or `LAZYBUS_EXPORT_DAYS`: whole days export files are kept, 0 to 36500 (§6.4); the flag wins, anything else is a flag error.
- No secrets written to disk in v0.1.

## 8. Architecture

```
cmd/lazybus/            main, flags
internal/bus/           service layer: Discovery, Entities, Peek, Repair, Delete (+ guards, outcomes)
internal/bus/azure/     Azure Service Bus SDK adapter
internal/bus/fake/      in-memory fake implementing the same interfaces (tests + `--demo`)
internal/export/        JSONL message export & pre-delete backup writer, removes old files (imports only `internal/bus`)
internal/recent/        recent entities persistence (`$XDG_STATE_HOME/lazybus/recent.json`)
internal/ui/            bubbletea root model, context stack, panels, popups, keymap, styles
internal/ui/testdata/   golden screens
tools/seed/             emulator seeder (go run ./tools/seed)
```

- The UI talks only to interfaces in `internal/bus` (plus `internal/recent` and `internal/export`, enforced by `internal/archtest`); Azure SDK types never leak into `internal/ui`.
- All broker calls run as `tea.Cmd` and return messages; the UI never blocks. Spinners/“loading…” in panel titles.
- One **context stack**: side panels, main pane, popups, `?` menu, filter, `:` jump. Top context owns keys; `esc` pops.
- `--demo` runs against the fake backend with seeded data (lets anyone try it, and powers golden tests).

## 9. Quality gate

- `.githooks/pre-commit`: `gofmt -l` (fail on diff), `go vet ./...`.
- `.githooks/pre-push` (main + tags): `go test ./...` (unit + goldens), `staticcheck` if installed, `go build ./...`. Emulator E2E excluded (`go test -tags emulator ./...` by hand; documented in README). Skipped for a push that only changes `benchmarks/release/` (`docs/releasing.md`).
- `scripts/install-hooks.sh` sets `core.hooksPath`.
- Golden screens at 120×30 for every state listed in the slice acceptance; `go test ./internal/ui -update` regenerates. Inspect changed goldens before committing.
- After each slice: render all goldens into one HTML page under `~/artifacts/scratch/<date>-lazybus-<slice>/index.html` (same style as the BusX slice 1 gallery) and send it with `to-macbook`; if the MacBook is offline, print the URL and continue (all gallery links go in the final report).
- `staticcheck` is installed on framen and runs in pre-push.
- Conventional Commits, direct to main behind the gate.

## 10. Slices

Each slice ends green on the gate, with goldens inspected and the gallery sent.

- **S−1 — emulator spike (≤ 1 hour, throwaway).** Against the emulator with the Go SDK: peek from sequence on a DLQ, receive + abandon, send, complete, duplicate-detection drop with the same MessageId, DLQ of a sessionful queue with a plain receiver, and the Go admin client on port 5300. Write the findings into `docs/spike-s-1.md`; adjust the spec where an assumption fails. Not merged as code.
- **S0 — skeleton.** Repo hygiene (README stub, LICENSE-MIT + LICENSE-APACHE, `.gitignore`, hooks, go.mod). Root model, Context Stack, three side panels + main pane + log + options bar, focus keys, `[`/`]` tabs, `?` menu, `q`, `--demo` with fake data. Goldens: initial, each panel focused, each main tab, `?` open, 80×24.
- **S1a — on-call browse.** `--connection-string`, `--namespace` (az CLI credential), `--emulator`; entities with DLQ counts; DLQ peek with auto-paging; Body (wrapping) / Properties / System tabs; loading and error states. `tools/seed` puts JSON + non-JSON messages with typed application properties into DLQs of a queue and a subscription on the emulator. `tools/seed` also creates `empty-topic` at runtime via admin (the emulator config cannot hold a topic without subscriptions; runtime entities vanish on restart). Emulator E2E: entity listing with `?` counts; peek DLQ → correct properties shown. E2E timeouts ≥ 30 s per operation; don't loop abandons (emulator throttles).
- **S2 — resubmit.** DLQ Repair with zero edits: pre-check, confirm popup, the §6 algorithm, all outcomes (Resubmitted, NotFound, LockLost, SendFailed, SendUncertain, CleanupPending) with their row handling, jump-to-next, guards incl. duplicate detection and topic warning, `--read-only`. Unit tests on the fake for every outcome; emulator E2E: seed → resubmit → DLQ count −1, target got the message without markers. **After S2 lazybus is usable on-call.**
- **S1b — navigation.** ARM discovery across subscriptions (lazy per subscription; failures to the log), Active tab, `/` filter, `:` jump, `s` sort, `y`/`Y` OSC 52, `R`.
- **S3 — edits.** First: Property Edit popup with types and validation, add/remove, Subject/ContentType, pending-edit markers, confirm diff, `x`. Then: body via `$EDITOR` (`tea.ExecProcess`; for a JSON content type, invalid JSON is kept as the pending edit but flagged in the Body tab and the confirm popup, and `E` re-opens it). Emulator E2E: edit prop + body → target message carries the edits.
- **S4 — release prep.** README (what/why, install, keys, safety model incl. the lock cost of the by-sequence scan, screenshot or VHS GIF), `goreleaser` config for linux/darwin amd64/arm64 (GitHub release archives + `go install`; no Homebrew tap in v0.1), checked with `goreleaser check` and `goreleaser release --snapshot --clean` only, `go install` path works, `CHANGELOG.md`, README GIF made with `vhs` against `--demo`. Real-namespace E2E (`go test -tags azure ./...`) against the test namespace `sb-lazybus-test-81abd072.servicebus.windows.net` (subscription `lazybus-dev`, resource group `rg-lazybus-test`, westeurope; Samuel has Azure Service Bus Data Owner on it; kept after v0.1 for integration tests; Standard at S4, downgraded to Basic on 2026-11-10, so it now has queues only and the test skips what needs Standard — full coverage runs on a temporary Standard namespace with `scripts/e2e-standard.sh` before a release), verifying the S−1 gaps: DLQ-abandon DeliveryCount effect, `DeadLetterSource`, auth errors, runtime counts, partitioned-entity peek order; README and confirm wording follow the result. **Stop before tagging or publishing a release; Samuel approves v0.1.0.** Results: docs/spike-s-1.md, section "S4 real-namespace verification".

Order: S−1 → S0 → S1a → S2 → S1b → S3 → S4.

## 11. Out of scope

Send/compose, schedule, import, destructive purge (without peek-lock + backup), bulk actions across entities or unloaded pages, sessions-aware receive, receive mode / any held lock, Windows, saved config/keybinding remap (lazybus writes only `$XDG_STATE_HOME/lazybus/recent.json` — mode `0600`, FQDN/name/auth label/entity path only, never a connection string or key, skipped with `--demo` — and explicit/pre-delete exports under `$XDG_STATE_HOME/lazybus/exports/` in mode `0700`/`0600`), themes, transactions (Go SDK lacks them; revisit if it adds them or CleanupPending shows up in practice), device-code auth. Export (`w`), peek-lock DLQ Delete (`D`), Load All (`L`), and multi-chunk bulk execution were added after v0.1 (§6.2–6.5).

## 12. Open questions — answered from ServiceBusExplorer

Samuel's rule (2026-10-03): do what Paolo Salvatori's ServiceBusExplorer (SBE) does, unless it conflicts with §2. Source read: SBE `master` @ `b07ef0d` (2026-09-29), static reading. All SBE DLQ resubmit paths (queue + subscription, "Repair and Resubmit" and batch "Resubmit") end in `MessageForm.btnSubmit_Click` → `DeadLetterMessageHandler.MoveMessages`; legacy `Microsoft.ServiceBus.Messaging` code only (the `Azure.Messaging.ServiceBus` code has no resubmit).

1. **Subscription DLQ target.** SBE: the user picks a queue or topic in "Select a target Queue or Topic"; for a subscription source the parent topic is preselected and subscriptions are never offered as targets, so the copy fans out to every subscription whose rules match ([MessageForm.cs#L372-L388](https://github.com/paolosalvatori/ServiceBusExplorer/blob/b07ef0d66c0ea193ae690030b7be70f0b9766675/src/ServiceBusExplorer/Forms/MessageForm.cs#L372-L388), [#L628-L632](https://github.com/paolosalvatori/ServiceBusExplorer/blob/b07ef0d66c0ea193ae690030b7be70f0b9766675/src/ServiceBusExplorer/Forms/MessageForm.cs#L628-L632), [SelectEntityForm.cs#L160-L216](https://github.com/paolosalvatori/ServiceBusExplorer/blob/b07ef0d66c0ea193ae690030b7be70f0b9766675/src/ServiceBusExplorer/Forms/SelectEntityForm.cs#L160-L216)). The original is completed only when "Remove message from DLQ" is ticked, which is **off by default** — default is copy-and-leave ([MessageForm.Designer.cs#L421-L429](https://github.com/paolosalvatori/ServiceBusExplorer/blob/b07ef0d66c0ea193ae690030b7be70f0b9766675/src/ServiceBusExplorer/Forms/MessageForm.Designer.cs#L421-L429), [MessageForm.cs#L514-L565](https://github.com/paolosalvatori/ServiceBusExplorer/blob/b07ef0d66c0ea193ae690030b7be70f0b9766675/src/ServiceBusExplorer/Forms/MessageForm.cs#L514-L565)).
   **lazybus:** option (a) — send to the parent topic; confirm shows "fans out to N subscriptions; delivered only where rules match". Completion is attempted after an acknowledged send (DLQ Repair = move); SBE's copy-and-leave default is not adopted (conflicts with §1/§2; Samuel confirmed 2026-10-03).
2. **Scan cost.** SBE: no receive-by-sequence; it receives the DLQ in PeekLock and scans until the sequence number matches, sends, then completes the match (abandon + rethrow on error). Non-matching messages are **held locked until the scan ends** and abandoned together in `finally`; the scan stops on a null receive or at `LockDuration − 3 s`, no message-count limit ([DeadLetterMessageHandler.cs#L188-L296](https://github.com/paolosalvatori/ServiceBusExplorer/blob/b07ef0d66c0ea193ae690030b7be70f0b9766675/src/Common/Helpers/DeadLetterMessageHandler.cs#L188-L296), [#L347-L359](https://github.com/paolosalvatori/ServiceBusExplorer/blob/b07ef0d66c0ea193ae690030b7be70f0b9766675/src/Common/Helpers/DeadLetterMessageHandler.cs#L347-L359)). Scanned messages are locked for the scan; on a DLQ their DeliveryCount does not change (verified S4). No lock is held while the user edits (the grid is peeked).
   **lazybus:** same as SBE — by-sequence PeekLock scan, non-matches held only for the scan and then all abandoned (incl. post-match siblings, BusX #196), plus a scan limit K. The scan's cost is the locks: the messages ahead of the target are invisible to other DLQ receivers for the length of the call. A DLQ abandon does not change DeliveryCount (emulator, S−1; Azure Standard, S4; Premium not checked); an active-queue abandon does. Correction: Samuel first confirmed "abandon immediately" (2026-10-03), but the S−1 spike showed it never finds the target — an abandoned message returns to the head of the queue. Holding the locks inside the one call is allowed by §2 / ADR 0002.
3. **MessageId.** SBE: keeps the original MessageId by default; "Generate new MessageId" (off by default) sets a new GUID ([ServiceBusHelper.cs#L2427](https://github.com/paolosalvatori/ServiceBusExplorer/blob/b07ef0d66c0ea193ae690030b7be70f0b9766675/src/Common/Helpers/ServiceBusHelper.cs#L2427), [MessageForm.Designer.cs#L411-L420](https://github.com/paolosalvatori/ServiceBusExplorer/blob/b07ef0d66c0ea193ae690030b7be70f0b9766675/src/ServiceBusExplorer/Forms/MessageForm.Designer.cs#L411-L420)). No duplicate-detection handling: with "Remove from DLQ" ticked, a same-id copy dropped by the target's detection window still completes the original, so the message is lost. SBE strips `DeadLetterReason`, `DeadLetterErrorDescription`, `NServiceBus.Transport.Recovery` from edited properties ([Constants.cs#L91](https://github.com/paolosalvatori/ServiceBusExplorer/blob/b07ef0d66c0ea193ae690030b7be70f0b9766675/src/Common/Helpers/Constants.cs#L91)); copies Label, ContentType, CorrelationId, SessionId, To, ReplyTo, ReplyToSessionId, TimeToLive and all application properties ([ServiceBusHelper.cs#L2407-L2469](https://github.com/paolosalvatori/ServiceBusExplorer/blob/b07ef0d66c0ea193ae690030b7be70f0b9766675/src/Common/Helpers/ServiceBusHelper.cs#L2407-L2469)).
   **lazybus:** keep the original MessageId by default, as SBE; `m` toggles a new one. Exception (Samuel confirmed 2026-10-03): on a target with `RequiresDuplicateDetection`, default to a new MessageId (§6.1), because keeping it can silently drop the copy and then delete the original.

Decided without asking: `--namespace` first and ARM discovery of all subscriptions in S1b; page size 50 with manual refresh; repo `samuelstrom93/lazybus`, binary `lazybus`.

## 13. Carried-over knowledge from BusX

- DLQ Repair semantics and outcome names (BusX ADR 0028.1, 0031, `GLOSSARY.md`).
- No held locks (BusX ADR 0041).
- Resubmit Target rules incl. rejecting topics without subscriptions (BusX ADR 0040).
- By-sequence search must abandon siblings at once (BusX #196).
- On-call flows from Samuel: peek the first DLQ message, sometimes Active; resubmit easily; edit application properties (most often) or message properties.
