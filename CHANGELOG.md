# Changelog

All notable changes to lazybus are listed here. The format follows [Keep a Changelog](https://keepachangelog.com/en/1.1.0/), and versions follow [Semantic Versioning](https://semver.org/).

## [Unreleased]

## [0.6.0] - 2026-12-26

### Changed

- **Export files and delete backups are now removed after 30 days**, at the first start after that (not with `--demo`). This includes files written by earlier versions. `--export-days <n>` or `LAZYBUS_EXPORT_DAYS` changes the limit, and `0` keeps them until you remove them. Only files lazybus wrote are removed; to keep one, move it or put something before its name. The delete popup and the export and backup messages say when the file goes.
- `esc` cancels the check that runs before a resubmit, cleanup or delete popup opens, so a broker that does not answer no longer blocks the screen for up to two minutes.

### Fixed

- In a window smaller than 60×16, where lazybus can't show its panels or popups, every key but `ctrl-c` is now ignored. Before, `D` `y` or `r` `y` there deleted or resubmitted without showing the confirm popup.
- The file name of an export or delete backup stays visible on narrow screens: the status bar and the log shorten the directory first, and the log names the backup after the outcomes. A long name keeps its end, with the timestamp, in the log.
- `r`, `c`, `space`, `v` and `A` say that no message is selected instead of doing nothing, and the options bar no longer offers `r` then.
- The Entities title shows the filter once while you type it.
- A stopped delete says "remaining items stay picked" only when rows are picked.
- The `?` menu says that `esc` clears the filter first and that `enter` closes the menu, and with `--read-only` it marks `r`, `c` and `D` as off.
- The options bar shows `D delete` and `w export` at 80 columns; navigation and edit keys give way first and stay in the `?` menu.
- `lazybus --help` now says that `--read-only` also disables DLQ Delete (`D`).

## [0.5.0] - 2026-12-05

### Added

- **Export (`w`)**: export picked messages (or the selected message) as JSON Lines (`.jsonl`) from Messages or the main pane on both DLQ and Active tabs, including in `--read-only`. Always writes the original peeked broker messages (never Pending Edits) with self-contained namespace/entity/sub-queue metadata, envelope fields, typed application properties, and UTF-8 or base64 bodies to `$XDG_STATE_HOME/lazybus/exports/` (default `~/.local/state/lazybus/exports/`, directory mode `0700`, file mode `0600`, no automatic pruning).
- **DLQ Delete (`D`)**: permanently delete the selected or picked dead-letter messages from Messages or the main pane via peek-lock scan and complete (no `ReceiveAndDelete`; disabled in `--read-only` and on the Active tab). Writes a mandatory upfront `.jsonl` backup of the original broker messages before touching the broker and aborts with zero broker calls if backup writing fails. The confirm popup warns explicitly for `Unsupported`, `SendUncertain`, `CleanupPending`, and Pending Edits rows (all allowed to delete); execution stops on the first `CompleteFailed` or `LockLost`.
- **Load All (`L`)**: sequentially peek up to 1,000 messages (50 per page) on both DLQ and Active tabs (and in `--read-only`) with live progress, live `/` filtering as pages arrive, `esc` cancellation keeping already-loaded pages, and manual scroll-paging past the 1,000-message cap.

### Changed

- Picking (`space`, `v`, `A`) is now available on the Active tab and in `--read-only` mode (for export); on Active, `A` selects or unselects all visible loaded rows. `r`, `c`, and `D` remain blocked on Active and in `--read-only`.
- Bulk Resubmit (`r`) and DLQ Delete (`D`) now run any number of picked messages automatically in sequential chunks after one confirmation (`MaxBatch = 50` for Resubmit, `MaxDeleteBatch = 75` for Delete, sized from real-namespace measurements in `docs/spike-bulk-sizing.md`). Large selections (`> 50` for Resubmit, `> 75` for Delete) use a guard-only confirm pre-check (no per-message peeks before confirm) with a `DeadLetterReason` summary and a 10-row capped preview, show live chunk progress while running, stop gracefully between chunks on `esc` or quit/signals (`q`, `ctrl-c`, `SIGTERM`, `SIGHUP`), and keep failed or unattempted rows picked after partial stops while unpicking completed rows.

## [0.4.0] - 2026-11-25

### Changed

- Modal popups now own the green focus border while the background panel dims and keeps `▸` on its active row, blanking the full popup area so no stray lines peek above or below the frame.
- All popups (Keybindings, Jump, Recent, Edit, Confirm) use unified cyan-key bottom borders and leave the options bar clear; Keybindings shows a `start–end/total` scroll indicator and avoids dangling section headers.
- Selected `SendUncertain` and `CleanupPending` rows keep amber and red selection highlights; outcome banners bold their leading label; `SendUncertain` log entries render in amber; confirm-popup property diffs use `+` green, `−` red, and `*` yellow.
- `stSelected` sets an explicit bright foreground and `stDim` uses terminal faint (`SGR 2`) instead of ANSI colour 8, improving contrast on light and Solarized themes.
- Narrow (`80×24`) and long-content polish: entity paths middle-truncate to preserve the `/subscription` suffix, `Messages` drops the time column (and abbreviates long sequence numbers on marked rows) so `CleanupPending`/`SendUncertain` stay unclipped, `Messages` title prioritizes picks and `/filter` on narrow screens, `Properties` computes regular-property and dead-letter-marker key widths independently, namespace detail labels adapt so FQDNs stay on one line, filtered list titles show `shown/total` counts, and the pending-edits badge reads `✎ N edited msg(s)`.
- Shortened options-bar labels (`enter inspect`, `tab DLQ/Active`, `e set prop`), omitted `[ ] details` on Namespaces, and hid blocked edit/resubmit keys when a marked row or ineligible picked batch is active.

### Fixed

- Bulk confirm popups now collapse long `Skipped` lists and scroll with `y` gated until all mandatory warnings are visible, preventing delivery warnings from being cut off at `80×24`; refused rows are also unpicked during bulk pre-check so the picked count matches `Resubmit N message(s)`.

## [0.3.1] - 2026-11-22

### Added

- Development only, opt-in: `scripts/test-namespace.sh up|down|status` switches the standing test namespace between Basic and Standard for integration work that needs topics or sessions. `down` backs up the demo messages before it deletes the Standard-only entities, `up` recreates the demo entities and restores the messages. Nothing runs it automatically.

### Changed

- The real-namespace end-to-end tests (`go test -tags azure ./...`) read the namespace's tier and, on a Basic namespace (queues only), skip the checks that need Standard: topics, duplicate detection and dead-letter forwarding. The standing test namespace is now Basic; `scripts/e2e-standard.sh` runs the full suite on a temporary Standard namespace and deletes it afterwards, for use before a release.

### Fixed

- DLQ repair now reports an accepted send and an unconfirmed completion separately. Finish Cleanup checks the original without sending again. An Azure SDK send error keeps the row marked for an uncertain retry, even if the last attempt returned a rejection.
- Queue and subscription counts refresh after a repair that may have changed them. An accepted send can be dropped by duplicate detection or routed by topic filters.

## [0.3.0] - 2026-11-08

### Changed

- A dead-lettered message shows its DeadLetterReason and DeadLetterErrorDescription, wrapped (up to six lines), above every main pane tab, not only dimmed and cut at the bottom of Properties; the Properties tab shows the marker values in plain colour.
- The main pane title names the message (`orders/$DLQ seq 2 · ord-4002`); on a narrow screen the MessageId gives way first, then the entity path and any search term are cut so `seq N` stays.
- The Messages panel keeps the full DeadLetterReason or Subject and drops the MessageId column when there is no room for both.
- A focused side panel takes only the rows its items need; the rows left over show more of the other panels, Messages first.
- Popups are at most 72 columns wide and stay inside the main pane, between its title and the Log, so the side panels and the log stay in view; the main pane is blanked around them, so no text under a popup shows beside its frame. Below 80 columns they use the whole screen.
- The confirm popup shows at most six lines of one long Pending Edit, then "… N more lines".
- The options bar shows `[ ] details` for the main pane tabs (`ö ä` stay in `?`), drops `space pick` before the navigation keys on a narrow screen, leaves out keys a popup already lists, and says `working…` while a call runs.

### Fixed

- Bulk resubmit texts say "1 message", not "1 messages".

## [0.2.0] - 2026-11-02

### Added

- `space`, `v` (range) and `A` (same DeadLetterReason) pick DLQ messages, and `r` resubmits up to 25 of them in one call: one confirm popup, one scan, then each message with its own Pending Edits. It stops at the first SendUncertain or CleanupPending; the status bar sums up the outcomes and the log has one line per message.
- `/` on the main pane searches the Body, Properties or System tab as you type; `n` and `N` go to the next and previous matching line, wrapping around, and the matches are highlighted. The term stays across messages and tabs; `esc` clears it.
- `ctrl-r` lists the entities you opened last (20, newest first, kept in `$XDG_STATE_HOME/lazybus/recent.json`) and `enter` reopens one. Only the namespace's FQDN, name, auth label and entity path are stored, never a connection string or key, so a SAS or emulator entry from an earlier run says which flag to start lazybus with. Nothing is kept with `--demo`.
- `q` with SendUncertain or CleanupPending rows open warns first (`q` again quits), and every exit prints those rows to stderr, since they are lost on quit and a resubmit after a restart would send a second copy.
- `+` zooms the main pane to the full width, for long bodies; `+` again, or focusing a side panel, returns to the normal layout.

### Changed

- A transient send rejection (server-busy, resource-limit-exceeded, entity-disabled) is now SendUncertain, not SendFailed: after a dropped link the SDK retries once, and the first attempt may have delivered the copy.

## [0.1.1] - 2026-10-19

### Added

- `ö` and `ä` switch main-pane tabs like `[` and `]`, for Swedish keyboard layouts where those need AltGr.

### Fixed

- `l` and `→` on Namespaces and Entities open the selected row like `Enter` when it is not the one already open, instead of showing the previous row's content.
- The resubmit confirm popup always shows the MessageId line and the target warnings, also when long edits fill it.
- A refresh that was in flight during a resubmit no longer brings the resubmitted message back into the list.
- "quit after the call finishes" shows while the call runs, not only after it.
- `y` on the Body tab copies the edited body when there is one.
- `R` on Messages keeps the cursor row when it is past the first page.
- `e` and `enter` on a property with a null value no longer turn it into the string `"null"`.
- An unchanged body with CRLF line endings is no longer counted as a Pending Edit.
- The edit popup keeps the cursor visible on lines with wide characters.
- The body's temporary file is removed when lazybus exits while the editor is open.
- A resubmit refuses a message whose AMQP correlation-id is not a string (uuid, ulong or binary), instead of sending the copy without it.
- A resubmit sends the copy with SDK retries off, so `SendFailed (nothing changed)` no longer hides an earlier attempt that may have delivered a copy. The SDK still makes one quick link-recovery retry after a link error: in the rare case where the link detaches after the broker accepted the copy, a SendFailed can still follow a delivered copy. A failure while the send link attaches or authorizes shows as SendUncertain, although nothing was sent.
- The command log shows each failed abandon once, instead of repeating earlier ones after the send.
- The entity-listing hint for an HTTP 401/403 says the credential lacks Manage rights or is invalid, since Azure answers both the same way; before, a wrong key was reported as a missing Manage right only.
- The Active tab says "sessionful" only when the entity requires sessions; other `amqp:not-allowed` refusals show the broker's reason.
- After a SIGINT signal (`kill -INT` while the input is not a terminal) that waited for a resubmit or cleanup, lazybus exits 0 when the outcome is Resubmitted, Cleaned or NotFound, without a "program was interrupted" line.
- `--help` says that discovery also runs with `--connection-string` and `--emulator`, which add their namespace on top.

## [0.1.0] - 2026-10-10

The first release.

### Added

- Terminal UI for Azure Service Bus in the lazygit layout: Namespaces, Entities and Messages panels, a main pane with Body, Properties and System tabs, a command log, an options bar with the keys that work right now, and a searchable `?` keybindings menu.
- Namespace discovery from `az login` across every subscription you can read, one subscription at a time; a failing subscription goes to the log and the rest still load. `--namespace` opens one namespace without discovery, `--connection-string` (or `LAZYBUS_CONNECTION_STRING`) opens a namespace by SAS connection string, `--emulator` opens the local Service Bus emulator, `--demo` runs on built-in demo data.
- Queues and topic subscriptions with their dead-letter and active counts (`?` on the emulator, which has no runtime counts); `s` sorts by dead-letter count.
- Dead-letter and active messages by peek, which never locks a message: 50 per page, the next page loads when the cursor reaches the last row. `/` filters a list, `:` jumps to an entity by name, `R` refreshes, `y` and `Y` copy over OSC 52 (also inside tmux and over SSH).
- DLQ Repair (`r`): moves a dead-lettered message back to its queue, or to the parent topic of its subscription, without the dead-letter markers. A pre-check, a confirm popup that defaults to cancel, a by-sequence scan whose locks last only for the call, and distinct outcomes: Resubmitted, NotFound, LockLost, SendFailed, SendUncertain and CleanupPending. Finish Cleanup (`c`) removes the original of a CleanupPending message.
- A SendFailed status shows a short reason (for example `unauthorized: 'Send' claim(s) are required to perform…`); the full error is in the log.
- A SIGTERM (`kill`) while a resubmit or cleanup runs quits only after its outcome is logged, prints that outcome to stderr, and exits 1 when the message did not get through.
- Repair guards: only from a dead-letter queue, only to an existing queue or topic, never to a topic without subscriptions; a new MessageId by default when the target has duplicate detection (`m` toggles); messages whose AMQP body or message-id the copy can't carry are refused.
- Pending Edits before a resubmit: typed application properties (String, Int, Long, Double, Bool, Guid, DateTime; add, change, remove), Subject, ContentType, and the body in `$VISUAL` or `$EDITOR`. `x` discards them. They live in memory only.
- `--read-only` turns off every key that changes broker state (`r`, `c`).
- `--entity <queue|topic/subscription>` (repeatable) opens those entities without listing the namespace, which needs Manage rights: a Listen and Send credential can peek and resubmit. Without Manage rights a listing error says so, and a resubmit assumes the target has duplicate detection (new MessageId by default; the confirm popup says so).
- The Entities panel and the `:` jump list show the active count next to the dead-letter count.
- `--version` and a `--help` with examples.
- Release archives for Linux and macOS (amd64 and arm64), built with GoReleaser.
- Tag-driven releases: `scripts/release.sh vX.Y.Z` measures the release benchmarks (startup, a 10,000-message DLQ, repair, binary size), compares them with the previous release and tags `origin/main`; the tag runs a GitHub workflow that refuses a material regression and publishes the release with the benchmark report.
- Emulator end-to-end tests (`go test -tags emulator ./...`) and real-namespace end-to-end tests (`go test -tags azure ./...`).

[Unreleased]: https://github.com/samuelstrom93/lazybus/compare/v0.6.0...HEAD
[0.6.0]: https://github.com/samuelstrom93/lazybus/compare/v0.5.0...v0.6.0
[0.5.0]: https://github.com/samuelstrom93/lazybus/compare/v0.4.0...v0.5.0
[0.4.0]: https://github.com/samuelstrom93/lazybus/compare/v0.3.1...v0.4.0
[0.3.1]: https://github.com/samuelstrom93/lazybus/compare/v0.3.0...v0.3.1
[0.3.0]: https://github.com/samuelstrom93/lazybus/compare/v0.2.0...v0.3.0
[0.2.0]: https://github.com/samuelstrom93/lazybus/compare/v0.1.1...v0.2.0
[0.1.1]: https://github.com/samuelstrom93/lazybus/compare/v0.1.0...v0.1.1
[0.1.0]: https://github.com/samuelstrom93/lazybus/releases/tag/v0.1.0
