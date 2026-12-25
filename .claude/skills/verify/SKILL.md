---
name: verify
description: 'Check a change to lazybus by running the built app and trying to break it. Use before shipping any change to what the app does, but not for docs or tests alone.'
---

Run everything from the repo root, against `--demo` or the fake backend (`internal/bus/fake`) only, never a real namespace.

1. Build: `go build -o lazybus ./cmd/lazybus`.
2. Start it on a tmux server of its own, with scratch state so exports and delete backups stay out of `~/.local/state`. Pick a name no other run has, such as `lazybus-verify-4821`, and use it in every command: `tmux -L <name> new-session -d -x 140 -y 40 "env XDG_STATE_HOME=$(mktemp -d) ./lazybus --demo"`. Drive it with `tmux -L <name> send-keys` and read it with `tmux -L <name> capture-pane -p`. `2`, `jjj`, `Enter` opens the dead letters of `orders`; `?` lists the keys. Finish with `tmux -L <name> kill-server`.
3. Try to break your change: do the next natural thing before a call has ended, press `esc`, switch entity, do it again, pick many messages, shrink the window (`tmux -L <name> resize-window -x 80 -y 24`), add `--read-only`. The demo broker never fails: for a lost lock, an uncertain send or a slow call, write a scratch test with `SetFault` in `internal/bus/fake`, and delete it afterwards.
4. Use a multi-agent workflow to attack the change only when it affects something the app sends or writes for real (resubmit, delete, cleanup, export), or spans several separate areas.
5. Repeat anything that breaks in a fresh run, and on the commit before your change.
6. Say what you ran and what it showed, and what the demo could not show. If it didn't build or start, give the error.
