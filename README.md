# lazybus

A lazygit-style terminal UI for **Azure Service Bus** dead-letter queues, built for the on-call moment: open the dead-letter queue, look at the first message, fix it, put it back.

![lazybus: browse a DLQ, edit a property, resubmit, next message](docs/demo.gif)

Why another Service Bus tool: the existing ones are a desktop app (Service Bus Explorer) or the Azure portal, and neither fits a terminal over SSH at 3 a.m. lazybus does one job, **DLQ Repair**: it moves a dead-lettered message back to its queue (or to the parent topic of its subscription), optionally with edited properties or body, without the dead-letter markers, and it never holds a lock on a message outside that one call. Browsing is peek-only.

**Status:** v0.6.0 is released (2026-12-26; [releases](https://github.com/samuelstrom93/lazybus/releases)). See [`CHANGELOG.md`](CHANGELOG.md), [`docs/spec.md`](docs/spec.md) for the design and [`GLOSSARY.md`](GLOSSARY.md) for the vocabulary.

## Install

With Go 1.26 or newer:

```sh
go install github.com/samuelstrom93/lazybus/cmd/lazybus@latest
```

Or download a release archive (Linux and macOS, amd64 and arm64) from [GitHub Releases](https://github.com/samuelstrom93/lazybus/releases), check it against `checksums.txt`, and put `lazybus` on your `PATH`. The binaries are static (no cgo).

```sh
lazybus --version
```

## Quick start

```sh
lazybus --demo                                           # built-in demo data, no Azure

az login
lazybus                                                  # discover namespaces from az login
lazybus --namespace sb-prod-weu                          # one namespace, az login credential, no discovery
lazybus --connection-string 'Endpoint=sb://…;SharedAccessKeyName=…;SharedAccessKey=…'
lazybus --emulator                                       # local emulator, ports 5672 / 5300
lazybus --read-only --namespace sb-prod-weu              # browse and peek only
lazybus --connection-string "$CS" --entity orders --entity order-events/billing
                                                         # only these entities: no Manage rights needed
```

In lazybus, press `?` for the keybindings and `q` to quit. In the demo: `2` focuses Entities, `j`/`k` and `enter` open `orders`, `3` focuses its dead-letter messages, `r` resubmits the selected message and `y` confirms.

| Flag | Meaning |
|---|---|
| `--namespace <fqdn>` | Open this namespace with the Azure CLI credential (`az login`) and skip discovery. A bare name gets `.servicebus.windows.net` appended. |
| `--connection-string <cs>` | Open the namespace of a SAS connection string. Also read from `LAZYBUS_CONNECTION_STRING`; the flag wins. |
| `--emulator` | Open the local Service Bus emulator on `localhost` with its development connection string. |
| `--emulator-amqp-port <n>` | Emulator AMQP port (default 5672). |
| `--emulator-admin-port <n>` | Emulator admin HTTP port (default 5300). Also used for a `--connection-string` with `UseDevelopmentEmulator=true`. |
| `--entity <path>` | Open this entity instead of listing the namespace's entities, which needs Manage rights: a queue name, or `topic/subscription`. Repeatable. Needs exactly one of `--connection-string`, `--namespace` or `--emulator`; skips discovery. |
| `--export-days <n>` | Remove export and delete-backup files older than `n` days at start (default 30, `0` keeps them). Also read from `LAZYBUS_EXPORT_DAYS`; the flag wins. See [Export](#how-long-exports-are-kept). |
| `--read-only` | Disable every state-changing key (`r`, `c`, `D`). Picking, Load All (`L`), export (`w`), and Pending Edits still work. |
| `--demo` | Run against built-in demo data. |
| `--version` | Print the version and exit. |
| `--help` | Print usage and examples. |

### Permissions

Discovered namespaces and `--namespace` open with the Azure CLI credential, so your account needs a Service Bus data-plane role on them: **Azure Service Bus Data Owner** covers listing, peeking and resubmitting. Listing a namespace's entities needs **Manage** rights; without them (for example a SAS rule with Listen and Send) the Entities panel says `HTTP 401: the credential lacks Manage rights or is invalid; without Manage, open entities with --entity <queue|topic/subscription>` (Azure answers a missing Manage right and a wrong key the same way). With `--entity` lazybus opens those entities without listing: peek needs Listen, resubmit Listen and Send. Their counts show `?` when the credential can't read them. A resubmit can't read the target either, so it assumes duplicate detection and gives the copy a new MessageId by default (the confirm popup says so; `m` keeps the original), and it can't count a topic's subscriptions. A rejected credential shows as `unauthorized` in the panel and the log.

### Discovery

Without `--namespace`, `--entity` or `--demo`, lazybus discovers namespaces with the Azure CLI credential: it lists the enabled subscriptions you can read, then each subscription's Service Bus namespaces (four at a time). A subscription shows `loading <name>…` until its list arrives; one that fails shows `<name>: error`, with the error in the log, and the others still load. `--connection-string` and `--emulator` add their namespace on top of the discovered ones and open first; a discovered namespace never opens until you press `enter` on it. With Namespaces focused, the main pane shows the selected namespace's subscription, resource group, SKU, location and auth. A Basic-tier namespace has no topics: its queues list, and the topics error goes to the log.

Entities show their active and dead-letter counts (`act 120 DLQ 37`; the active count gives way when the paths need the room). On the emulator they show `?`: its admin API does not report runtime counts.

### Messages

The Messages panel peeks messages, 50 at a time, on two tabs: **DLQ** and **Active** (`tab` switches when Messages is focused). Moving onto the last row loads the next 50, and `L` sequentially loads up to 1,000 messages on either tab (with live `/` filtering, `esc` to cancel while keeping loaded pages, and manual scroll-paging past the cap). On a partitioned entity messages come in enqueue order across partitions, not by sequence number; paging still returns each message once. The Active tab shows the subject instead of the dead-letter reason and is read-only for broker changes (picking and `w` export still work). On a sessionful entity it says so instead of listing: peeking active messages needs a session lock, which lazybus does not take; the DLQ tab works. The DLQ of an entity with `ForwardDeadLetteredMessagesTo` can't be peeked (Azure refuses with `amqp:not-allowed`); it is always empty, since its dead letters go to the forward target.

Every broker call times out after 30 s (a resubmit and its pre-check, which are several calls each, after 2 min); errors show in the panel and the log.

## Keys

### Navigation

| Key | Where | Action |
|---|---|---|
| `1` `2` `3` / `0` | anywhere | Focus Namespaces, Entities, Messages / the main pane. |
| `j` `k` / `enter` | a panel | Move / open the selected namespace or entity. |
| `h` `l` | anywhere | Previous / next panel. On Namespaces and Entities, `l` also opens the selected row, like `Enter`. |
| `g` `G` / `ctrl-d` `ctrl-u` | a list | Top, bottom / half page down, up. |
| `[` `]` `ö` `ä` | anywhere | Previous / next main-pane tab: Body, Properties, System. `ö` and `ä` (Swedish layout) do the same. |
| `/` | a side panel | Filter the list as you type: a case-insensitive match on the visible columns. The filter shows in the panel title. `enter` keeps it and returns to the list; `esc` (while typing, or on the panel) clears it. It is dropped when the list changes source (another namespace, entity or tab). |
| `/` | main pane | Search the shown tab as you type, ignoring case; the main pane title shows `/term 2/5`. `enter` keeps the term, `esc` clears it. `n` / `N` go to the next / previous matching line (wrapping); on Properties and System the cursor goes to that row. The term stays across messages and tabs, so you can look up the same field in message after message; `esc` on the main pane clears it before it leaves the pane. |
| `:` | anywhere | Jump to an entity of the open namespace by fuzzy name; `enter` opens its DLQ. |
| `s` | Entities | Sort by path, or by DLQ count (largest first; `?` counts last). |
| `R` | the focused panel | Refresh: Namespaces discovers again, Entities lists again (with counts), Messages and the main pane peek again from the start. The cursor keeps its entity, or its message row index (pages load again up to it). |
| `L` | Messages | Load All: sequentially peek up to 1,000 messages on DLQ or Active (and `--read-only`) with live progress and live `/` filtering; `esc` cancels keeping loaded pages, and manual scroll-paging continues past 1,000. |
| `y` | main pane tabs, Namespaces | Copy the body (Body tab), the selected property's value (Properties) or field (System); on Namespaces, the FQDN. `j`/`k` move the row cursor on Properties and System when the main pane is focused. |
| `Y` | anywhere | Copy the selected message's MessageId. |
| `ctrl-r` | anywhere | Recent entities, newest first. `enter` opens one: its namespace opens in Entities and the entity's DLQ in Messages. It works for a namespace this run can reach (discovered, or given with a flag); a SAS or emulator entry from an earlier run says to start lazybus with `--connection-string` or `--emulator`, since lazybus never stores the connection string. The list (20 entries) is kept in `$XDG_STATE_HOME/lazybus/recent.json` (default `~/.local/state/lazybus/recent.json`, mode 0600) with the FQDN, name, auth label and entity path only; `--demo` keeps nothing. |
| `+` | anywhere | Zoom: the main pane takes the full width (the Log stays), and gets focus. `+` again, or `1` `2` `3` `h`, returns to the normal layout. |
| `?` / `q` | anywhere | Keybindings menu (searchable) / quit (asks for a second `q` while SendUncertain or CleanupPending rows are open). |

The status bar confirms each copy (`copied …`). Copy uses OSC 52, so it reaches your local clipboard over SSH when the terminal supports it. Inside tmux, lazybus runs `tmux load-buffer -w -`, which works with tmux's default settings (tmux 3.2 or newer) and sets the tmux buffer too; if that fails it falls back to an OSC 52 sequence wrapped for tmux passthrough, which needs `set -g allow-passthrough on`. The body is copied as stored (raw bytes, not the pretty-printed view); with a pending body edit, `y` copies the pending body the tab shows.

### Resubmit, Delete and Export

| Key | Where | Action |
|---|---|---|
| `r` | Messages, main pane (DLQ tab) | Resubmit the selected or picked DLQ message(s): pre-checks, then opens a confirm popup. |
| `D` | Messages, main pane (DLQ tab) | Permanently delete the selected or picked DLQ message(s) via peek-lock scan + complete, writing a mandatory `.jsonl` backup first. |
| `w` | Messages, main pane (DLQ & Active) | Export picked message(s) (or the selected message) as `.jsonl` to `$XDG_STATE_HOME/lazybus/exports/` (works in `--read-only`). |
| `y` | confirm popup | Confirm. Only `y` confirms; `enter` does nothing here. (Outside a popup `y` copies.) |
| `n` / `esc` | confirm popup | Cancel. When mandatory warnings overflow a short screen, `j`/`k`/`↑`/`↓`/`G` scroll and `y` is enabled once the bottom is visible; every other key is ignored. |
| `m` | resubmit popup | Toggle the copy's MessageId between the original and a new one. |
| `c` | Messages, main pane | Finish Cleanup on a CleanupPending row (confirm popup; nothing is sent). |
| `space` | Messages (DLQ & Active) | Pick the row for bulk resubmit, delete, or export (● in the list), or unpick it (works in `--read-only`). |
| `v` | Messages (DLQ & Active) | Pick a range: the rows from here to the cursor. `v` or `space` again keeps it, `esc` cancels it. |
| `A` | Messages (DLQ & Active) | On DLQ, pick/unpick every visible loaded row (filter applies) with the selected row's DeadLetterReason; on Active, pick/unpick all visible loaded rows. |
| `esc` | "checking…" popup | Cancel the check that runs before a confirm popup; nothing has changed. |
| `esc` | Messages | Cancel Load All if running, else cancel range, clear picks, or clear filter (in that order). |

After a successful resubmit or delete the cursor stays on the same row, which now holds the next message, so `r y r y …` works down the list. `--read-only` disables `r`, `c`, and `D`. The Active tab allows picking and `w` export, but refuses `r`, `c`, `D`, and edit keys. During resubmit, delete, or cleanup, `ctrl-c` waits and SIGHUP is held until the call (or active chunk) returns. A deferred SIGTERM reports the outcome on stderr. Exit code 1 includes failed, uncertain, unconfirmed, or unattempted items.

SendUncertain and CleanupPending live in memory only. After a restart the row looks like any dead-letter message, and another `r` can create a duplicate. So `q` with such rows open warns first (`q` again quits), and on an orderly exit lazybus prints them to stderr: outcome, source and sequence number, target and MessageId. Check the queue or matching subscriptions and consumer records for that MessageId before resubmitting. An empty queue alone cannot establish whether the send was accepted.

### Bulk resubmit, delete and export

- **Multi-chunk bulk (`r` and `D`):** any number of picked DLQ messages run automatically in sequential chunks after one confirmation — up to **50** messages per Resubmit chunk and **75** per Delete chunk, sized from real-namespace lock-headroom measurements ([`docs/spike-bulk-sizing.md`](docs/spike-bulk-sizing.md)). Selections above one chunk use a guard-only pre-check (zero per-message peeks before confirm), show a DeadLetterReason summary and a 10-row capped preview in the confirm popup, display live chunk progress while running, and stop cleanly between chunks on `esc` or a quit signal (`q`, `ctrl-c`, `SIGTERM`, `SIGHUP`). Each message keeps its own Pending Edits on resubmit; `m` sets the MessageId mode for the whole run. On any partial stop, finished rows (`Resubmitted`, `Deleted`, `NotFound` gone) are unpicked while failed or unattempted rows remain picked for retry. Bulk resubmit still refuses picked `SendUncertain` or `CleanupPending` rows (resolve them on their own first); bulk delete allows them with explicit confirm warnings.
- **Delete (`D`):** uses peek-lock scan + complete on DLQ only (never `ReceiveAndDelete`). Before touching the broker, lazybus writes one mandatory `.jsonl` backup file containing all selected original broker messages (never Pending Edits) and aborts with zero broker calls if backup writing fails. The confirm popup warns explicitly for `Unsupported`, `SendUncertain`, `CleanupPending`, and Pending Edits rows (edits are discarded on delete). Execution stops on the first `CompleteFailed` or `LockLost` and leaves remaining rows picked.
- **Export (`w`):** writes picked rows in list order (or the selected row) as self-contained JSON Lines (`.jsonl`) records carrying namespace, entity, sub-queue, envelope fields, typed properties, and UTF-8 or base64 bodies to `$XDG_STATE_HOME/lazybus/exports/` (default `~/.local/state/lazybus/exports/`, mode `0700`/`0600`, [removed after 30 days](#how-long-exports-are-kept)). Always exports original peeked broker messages, never Pending Edits.

### How long exports are kept

Exports and delete backups hold whole messages in plain text, and a backup can be the only copy of a deleted message. lazybus removes them when it starts and they are more than 30 days old. To change that, set the number of days in your shell profile, or pass `--export-days <n>` every time; `0` keeps them until you remove them yourself:

```sh
export LAZYBUS_EXPORT_DAYS=90
```

To keep one file, move it out of the directory or put something before its name (`keep-orders-….jsonl`). lazybus removes only files it wrote itself, still under the name it gave them, and logs how many it removed. `--demo` removes nothing.

### Edit before resubmit

Edits are made on the DLQ tab and kept as **Pending Edits** of that message until you resubmit it. The copy carries them; the dead-lettered message itself is never changed. On the Active tab the edit keys are refused.

| Key | Where | Action |
|---|---|---|
| `e` | Properties tab | Edit the selected property (the popup is prefilled). |
| `a` | Properties tab | Add a property. |
| `e` | Messages | Add a property to the selected message. |
| `d` | Properties tab | Remove the selected property from the copy; `d` again keeps it. |
| `e` | System tab | Edit Subject or ContentType (the rows marked ✎). An empty value leaves the field unset on the copy. |
| `E` | Messages, Body tab | Edit the body in `$VISUAL`, then `$EDITOR`, then `vi`. |
| `x` | Messages, main pane | Discard all Pending Edits of the selected message (confirm with `y`). |
| `enter` / `tab` / `esc` | property popup | Save / next field (`shift+tab` previous) / cancel. On the Type field `←` `→` pick the type. |

The property popup has Key, Type and Value. Types are String, Int (32-bit), Long (64-bit), Double, Bool (`true`/`false`), Guid and DateTime (RFC 3339, e.g. `2026-09-18T22:15:00Z`); the copy sends each with its AMQP type. A new key starts as String; an existing key keeps its type unless you pick another. An invalid value keeps the popup open with the error. `DeadLetterReason` and `DeadLetterErrorDescription` are never edited: they are removed on resubmit anyway.

Pending Edits show inline: `*` changed (with the old value), `+` added, `−` removed; the Body tab says `(edited)`, and the options bar shows `✎ N edited msg(s)` (messages with Pending Edits).

The body goes to a temp file (mode 0600, in the system temp directory, removed afterwards). A JSON body (by ContentType, or because it parses as JSON) opens pretty-printed, and the copy is sent with the bytes as you saved them, not re-compacted. If you save JSON that does not parse, it is kept as the Pending Edit and flagged in the Body tab and the confirm popup. `E` again opens the pending body. Saving the file unchanged adds no edit; one trailing newline added by the editor is dropped.

Pending Edits live in memory only: **they are lost when lazybus quits.** A resubmit that does not go through (LockLost, SendFailed, SendUncertain) keeps them for the retry, and so does CleanupPending; they are dropped when the message is Resubmitted, cleaned up, or found gone by the pre-check. On a SendUncertain or CleanupPending row they can no longer be changed or discarded: a SendUncertain retry reuses the MessageId, so it must send exactly what the first attempt sent.

## Safety model

- **No held locks.** Browsing and export (`w`) are peek-only, which never locks a message and never changes it. lazybus takes locks only inside a resubmit or delete call (never `ReceiveAndDelete`), and attempts to settle them before closing its receiver. A failed abandon is logged and a lock may remain until expiry.
- **A resubmit has two steps.** lazybus sends the copy, then completes the original after the send is acknowledged. A lost reply can leave either step unconfirmed.
- **Read-only mode.** `--read-only` turns off `r`, `c`, and `D`, the only keys that change broker state.

A resubmit runs these steps:

1. **Pre-check.** Peek the message by its sequence number, without a lock. If it is gone, the row is removed and nothing is touched. A message whose AMQP body is not a single data section (an AMQP value or sequence body) or whose message-id or correlation-id is not a string is refused, because the copy would lose data.
2. **Confirm.** The popup lists the source and target (a queue's DLQ goes back to that queue; a subscription's DLQ goes to its parent topic), the body, every Pending Edit as a diff, the dead-letter markers that are removed, the MessageId, the scan cost and target warnings: a topic delivers only to subscriptions whose rules match (no match means the copy is dropped), and a topic with no subscriptions is refused. It defaults to cancel.
3. **By-sequence scan.** Service Bus cannot receive one message by sequence number, so lazybus opens a peek-lock receiver for this one call and receives the DLQ until it finds the message. The messages ahead of it, and the rest of the batch it arrived in, stay locked until the scan ends; then all are abandoned at once. **That is the cost of the scan:** for the length of the call (about a second) those messages are invisible to other DLQ receivers. Their DeliveryCount does not change: a dead-letter queue does not count deliveries (verified on a Standard namespace and the emulator; Premium not checked). The scan locks at most the row's position plus 50 messages and stops well before the first lock expires. Before closing the receiver it waits 500 ms, so messages already on their way back over the link are released too, not left locked until their lock expires (measured on Azure: without the wait, 3 of 15 abandoned messages stayed locked).
4. **Send, then complete.** The copy keeps the body, application properties (with their types) and the copied system fields, with the message's Pending Edits applied; `DeadLetterReason` and `DeadLetterErrorDescription` are removed. On a target with duplicate detection the copy gets a new MessageId by default (`m` toggles), because a copy with the original id inside the detection window is dropped as a duplicate while the original is still deleted: the message would be lost.

Every outcome is shown in the status bar, and every broker call that changes state goes to the log:

| Outcome | Meaning | Row |
|---|---|---|
| Resubmitted | The target acknowledged the send and the DLQ acknowledged completion. Duplicate detection and topic filters still apply. | Removed. |
| NotFound | The message was already gone (pre-check), or the scan stopped before reaching it; nothing sent. | Removed when gone; kept when the scan stopped, since it may still be in the DLQ. |
| LockLost | The lock or call budget ran out before the send or cleanup completion. | Kept. Retry resubmit with `r` or cleanup with `c`. |
| SendFailed | This attempt definitely sent no copy, for example because preparing the message failed. | Kept; `r` retries. |
| SendUncertain | Acceptance is unknown. The SDK can recover a link and retry internally. Even a final rejection can follow an accepted transfer. lazybus leaves the original uncompleted. | Amber. `r` is allowed after you check the target; the retry reuses the same MessageId. Duplicates are possible when detection is off or its window has expired. |
| CleanupPending | Send accepted. The completion reply was inconclusive and the original may already be gone. | Red. `r` is blocked; **Finish Cleanup** (`c`) checks for the original and removes it if found. Cleanup sends nothing. |
| Deleted | DLQ Delete (`D`) completed the original after writing the upfront `.jsonl` backup; nothing was sent. | Removed. |
| CompleteFailed | DLQ Delete (`D`) failed to complete the message with a broker error other than `LockLost`. | Kept, and still picked if it was (no permanent mark); `D` retries. |

A message that Azure auto-forwarded from another entity's dead letters (`ForwardDeadLetteredMessagesTo`) carries `DeadLetterSource`; lazybus still resubmits it to the entity you opened, not to the source.

## Development

Install the git hooks once per clone:

```sh
./scripts/install-hooks.sh
```

- `pre-commit`: `gofmt -l .` must be empty, `go vet ./...`.
- `pre-push`: `go test ./...` (unit tests and golden screens), `staticcheck ./...` if installed, the complexity gate (golangci-lint with gocognit and gocyclo at 20, see [`docs/complexity.md`](docs/complexity.md)), `go build ./...`. Skipped for a push that only changes `benchmarks/release/` (the snapshot commit of a release).

`go test ./...` includes architecture tests (`internal/archtest`) for the package layering. It also runs property tests (`TestProperty*`, with [rapid](https://pkg.go.dev/pgregory.net/rapid)) of the rules for resubmit, delete, cleanup, Pending Edits, export removal and keys in a too small window. Mutation testing (`scripts/mutation.sh`, [`docs/mutation-testing.md`](docs/mutation-testing.md)) and a CRAP report (`scripts/crap.sh`, [`docs/crap-report.md`](docs/crap-report.md)) run on demand only. Coding agents: see [`AGENTS.md`](AGENTS.md).

Golden screens live in `internal/ui/testdata/*.golden`. Regenerate them after an intended UI change and inspect the diff before committing:

```sh
go test ./internal/ui -update
```

Render all goldens into one HTML page:

```sh
go run ./tools/gallery -out <dir>
```

### Local Service Bus emulator

`emulator/` holds a Docker Compose setup for the Azure Service Bus emulator with lazybus' test entities. It maps the emulator to non-default host ports so it can run next to another emulator: AMQP on **5682**, admin/health HTTP on **5310**.

```sh
cd emulator && cp .env.example .env && docker compose up -d
```

Seed it with dead-lettered messages (JSON and plain-text bodies with typed application properties in `orders/$DLQ` and `order-events/billing/$DLQ`, one message in `orders-dedup/$DLQ` (a queue with duplicate detection), plus the subscription-less topic `empty-topic`), then open it:

```sh
go run ./tools/seed          # drains the seeded DLQs first; -reset=false appends
go run ./cmd/lazybus --emulator --emulator-amqp-port 5682 --emulator-admin-port 5310
```

The seeder refuses connection strings without `UseDevelopmentEmulator=true`. Runtime entities such as `empty-topic` vanish when the emulator restarts; rerun the seeder.

### End-to-end tests

Neither suite runs in the hooks. Run them by hand.

Emulator (against the running emulator; it seeds it first; ports override with `LAZYBUS_EMULATOR_AMQP_PORT` / `LAZYBUS_EMULATOR_ADMIN_PORT`):

```sh
go test -tags emulator ./...
```

Real namespace (skipped unless `LAZYBUS_AZURE_NAMESPACE` is set):

```sh
az login
LAZYBUS_AZURE_NAMESPACE=<ns>.servicebus.windows.net go test -tags azure ./...
```

It uses the Azure CLI credential, which needs Azure Service Bus Data Owner on the namespace. It creates the entities it needs when they are missing (all named `lazybus-e2e-*`, kept between runs), drains them, and touches nothing else. It also sets the SAS rules `lazybus-e2e-listen` and `lazybus-e2e-listen-send` on `lazybus-e2e-q`, one at a time, with random keys that are never stored. What it verifies, with numbers, is in [`docs/spike-s-1.md`](docs/spike-s-1.md) (S4 section). It also deletes messages with `D` through the UI and checks the backup file, on a queue and, on Standard, on a subscription.

The test reads the namespace's tier (`LAZYBUS_AZURE_SKU=Basic|Standard` overrides it). A Basic namespace has queues only, so there the test creates no topic, duplicate-detection queue or forwarding queues, and skips the subtests that need them (`needs Standard: topics`, `duplicate detection`, `dead-letter forwarding`). On Standard everything runs; that takes about 2 minutes.

The standing test namespace is Basic, to avoid the Standard base fee. Before a release, run the full suite on a temporary Standard namespace:

```sh
./scripts/e2e-standard.sh        # arguments go to go test, e.g. -v
```

It creates `sb-lazybus-e2e-<random>` (Standard, billed per hour while it exists), gives the signed-in user Azure Service Bus Data Owner on it, waits until the role works, runs `go test -tags azure -count=1 ./...` against it and always deletes the namespace on exit, also after a failure or ctrl-c. It prints the namespace name first, so a leaked one can be found. Subscription, resource group, location and name default to `lazybus-dev`, `rg-lazybus-test`, `westeurope` and a random name; override them with `LAZYBUS_E2E_SUBSCRIPTION`, `LAZYBUS_E2E_RESOURCE_GROUP`, `LAZYBUS_E2E_LOCATION` and `LAZYBUS_E2E_NAMESPACE`.

### Standing test namespace on Standard (optional)

Optional, and never run for you: not by `go test`, CI, the hooks or the release script. The standing test namespace stays Basic; `scripts/e2e-standard.sh` above covers the pre-release run. If longer integration work needs topics or sessions on the standing namespace itself, switch it by hand and switch it back when done (Standard is billed per hour until then):

```sh
./scripts/test-namespace.sh status
./scripts/test-namespace.sh up      # Basic -> Standard
./scripts/test-namespace.sh down    # Standard -> Basic
```

`up` and `down` print their plan and ask before changing anything; `--dry-run` stops after the plan, `--yes` skips the question. Both can be rerun.

- `up` changes the SKU, creates the demo entities that need Standard when they are missing (topic `lazybus-events` with subscription `lazybus-billing`, session queue `lazybus-sessions`) and restores their messages from the newest backup (`--from <file>` picks another), dead-lettered ones back into the DLQ with their reason and description. It restores only into an entity it just created or that holds no message at all, so `lazybus-orders`, which lives on both tiers, is refilled only if it was emptied. If a restore stops half-way, empty that entity before running `up` again.
- `down` backs up the messages of the demo entities, deletes the Standard-only entities (the two demo ones, and `lazybus-e2e-topic`, `lazybus-e2e-dedup`, `lazybus-e2e-dlfwd`, `lazybus-e2e-dlsink`, which the E2E test recreates on Standard), caps every queue's default TTL at `P14D` and changes the SKU. It deletes nothing if the backup fails (a message whose body is not UTF-8 text fails it), and refuses to start if the namespace holds a Standard-only entity it does not know.

Backups are JSON files (mode 0600) in `$XDG_STATE_HOME/lazybus/testns/` (default `~/.local/state/lazybus/testns/`). They are for demo data: bodies are kept as text, application properties keep only their JSON type (a whole number comes back as int64, any other number as a double, a timestamp as a string), and system properties such as TimeToLive are not kept. Namespace, subscription and resource group default to `sb-lazybus-test-81abd072`, `lazybus-dev` and `rg-lazybus-test`; override them with `LAZYBUS_TESTNS_NAMESPACE`, `LAZYBUS_TESTNS_SUBSCRIPTION` and `LAZYBUS_TESTNS_RESOURCE_GROUP`. The tool is `tools/testns`; it needs `az` logged in with rights to update the namespace and Azure Service Bus Data Owner on it.

### Release check

```sh
goreleaser check
goreleaser release --snapshot --clean   # builds the archives into dist/, publishes nothing
vhs docs/demo.tape                      # re-records docs/demo.gif from --demo
./scripts/release.sh vX.Y.Z --dry-run   # measures and compares the release benchmarks, tags nothing
```

A release is an annotated `vX.Y.Z` tag on `origin/main`, made by `./scripts/release.sh vX.Y.Z` on framen; the tag runs `.github/workflows/release.yml`, which gates on the benchmark snapshot and publishes the GitHub release. Merging to main ships nothing. Details, benchmarks and thresholds: [`docs/releasing.md`](docs/releasing.md).

## License

Dual-licensed under either of [MIT](LICENSE-MIT) or [Apache-2.0](LICENSE-APACHE), at your option.
