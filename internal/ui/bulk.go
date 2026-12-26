package ui

import (
	"cmp"
	"fmt"
	"slices"
	"strings"

	"charm.land/bubbles/v2/key"
	tea "charm.land/bubbletea/v2"

	"github.com/samuelstrom93/lazybus/internal/bus"
)

// confirmPreviewLimit caps the Messages preview list in bulk Resubmit and
// Delete confirm popups so large selections stay readable.
const confirmPreviewLimit = 10

func chunkCount(n, size int) int {
	if n <= 0 || size <= 0 {
		return 0
	}
	return (n + size - 1) / size
}

// reasonSummary groups msgs by DeadLetterReason, sorted by descending count
// then ascending reason name, e.g. "MaxDeliveryCountExceeded (180), ValidationError (120)".
func reasonSummary(msgs []bus.Message) string {
	type reasonCount struct {
		name  string
		count int
	}
	counts := map[string]int{}
	for _, msg := range msgs {
		counts[orDash(msg.DeadLetterReason)]++
	}
	rows := make([]reasonCount, 0, len(counts))
	for name, count := range counts {
		rows = append(rows, reasonCount{name: name, count: count})
	}
	slices.SortFunc(rows, func(a, b reasonCount) int {
		if c := cmp.Compare(b.count, a.count); c != 0 {
			return c
		}
		return cmp.Compare(a.name, b.name)
	})
	parts := make([]string, len(rows))
	for i, r := range rows {
		parts[i] = fmt.Sprintf("%s (%d)", r.name, r.count)
	}
	return strings.Join(parts, ", ")
}

func localMessageMap(msgs []bus.Message) map[int64]bus.Message {
	bySeq := make(map[int64]bus.Message, len(msgs))
	for _, msg := range msgs {
		bySeq[msg.SequenceNumber] = msg
	}
	return bySeq
}

func (m Model) allIndexOrKeep(seq int64, fallback int) int {
	for i, msg := range m.messages.all {
		if msg.SequenceNumber == seq {
			return i
		}
	}
	return fallback
}

func multiChunkBusy(verb string, total, chunkIdx, totalChunks, done int, stopAfterChunk bool) busyState {
	footer := "esc stops after this chunk"
	if stopAfterChunk {
		footer = fmt.Sprintf("stopping after chunk %d/%d…", chunkIdx+1, totalChunks)
	}
	return busyState{
		text:    fmt.Sprintf("%s %d messages (chunk %d/%d · %d/%d done)", verb, total, chunkIdx+1, totalChunks, done, total),
		changes: true,
		footer:  footer,
	}
}

func (m Model) inMultiChunk() bool {
	return (m.batchRun.active && len(m.batchRun.chunks) > 1) ||
		(m.deleteRun.active && len(m.deleteRun.chunks) > 1)
}

// handleBusyKey: esc cancels a pre-check or stops a multi-chunk run after the
// current chunk, q and ctrl-c defer a quit there; a single call ignores all keys.
func (m Model) handleBusyKey(msg tea.KeyPressMsg) (Model, tea.Cmd) {
	if !m.busy.changes {
		if key.Matches(msg, keys.Back) {
			m.cancelPlan()
		}
		return m, nil
	}
	if !m.inMultiChunk() {
		return m, nil
	}
	switch {
	case key.Matches(msg, keys.Back):
		if m.batchRun.active && !m.batchRun.stopAfterChunk {
			m.batchRun.stopAfterChunk = true
			m.busy = m.batchRun.busyState()
		}
		if m.deleteRun.active && !m.deleteRun.stopAfterChunk {
			m.deleteRun.stopAfterChunk = true
			m.busy = m.deleteRun.busyState()
		}
	case key.Matches(msg, keys.ForceQuit):
		if m.quitAfterCall == nil {
			m.quitAfterCall = tea.Interrupt
			m.setStatus(statusWarn, "quit after the current chunk finishes")
		}
	case key.Matches(msg, keys.Quit):
		if m.quitAfterCall == nil {
			m.quitAfterCall = tea.Quit
			m.setStatus(statusWarn, "quit after the current chunk finishes")
		}
	}
	return m, nil
}
