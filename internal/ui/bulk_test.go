package ui

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"

	tea "charm.land/bubbletea/v2"

	"github.com/samuelstrom93/lazybus/internal/bus"
	"github.com/samuelstrom93/lazybus/internal/bus/fake"
)

// spyBackend wraps *fake.Backend to record calls, chunk sizes, and row indices
// without changing real broker behavior.
type spyBackend struct {
	*fake.Backend

	mu              sync.Mutex
	peeks           int
	planBatch       int
	planBatchGuard  int
	planDelete      int
	planDeleteGuard int
	repairBatches   []bus.BatchRequest
	deleteBatches   []bus.DeleteRequest
	onDeleteBatch   func(bus.DeleteRequest)
}

func newSpyBackend(opts ...fake.Option) *spyBackend {
	return &spyBackend{Backend: fake.New(opts...)}
}

func (s *spyBackend) resetCounts() {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.peeks = 0
	s.planBatch = 0
	s.planBatchGuard = 0
	s.planDelete = 0
	s.planDeleteGuard = 0
	s.repairBatches = nil
	s.deleteBatches = nil
}

func (s *spyBackend) Peek(ctx context.Context, req bus.PeekRequest) ([]bus.Message, error) {
	s.mu.Lock()
	s.peeks++
	s.mu.Unlock()
	return s.Backend.Peek(ctx, req)
}

func (s *spyBackend) PlanBatch(ctx context.Context, req bus.BatchRequest) (bus.BatchPlan, error) {
	s.mu.Lock()
	s.planBatch++
	s.mu.Unlock()
	return s.Backend.PlanBatch(ctx, req)
}

func (s *spyBackend) PlanBatchGuard(ctx context.Context, ns bus.Namespace, entity bus.Entity, sub bus.SubQueue, maxIndex int) (bus.RepairPlan, error) {
	s.mu.Lock()
	s.planBatchGuard++
	s.mu.Unlock()
	return s.Backend.PlanBatchGuard(ctx, ns, entity, sub, maxIndex)
}

func (s *spyBackend) RepairBatch(ctx context.Context, req bus.BatchRequest) (bus.BatchResult, error) {
	s.mu.Lock()
	s.repairBatches = append(s.repairBatches, req)
	s.mu.Unlock()
	return s.Backend.RepairBatch(ctx, req)
}

func (s *spyBackend) PlanDelete(ctx context.Context, req bus.DeleteRequest) (bus.DeletePlan, error) {
	s.mu.Lock()
	s.planDelete++
	s.mu.Unlock()
	return s.Backend.PlanDelete(ctx, req)
}

func (s *spyBackend) PlanDeleteGuard(ctx context.Context, ns bus.Namespace, entity bus.Entity, sub bus.SubQueue, maxIndex int) (bus.DeletePlan, error) {
	s.mu.Lock()
	s.planDeleteGuard++
	s.mu.Unlock()
	return s.Backend.PlanDeleteGuard(ctx, ns, entity, sub, maxIndex)
}

func (s *spyBackend) DeleteBatch(ctx context.Context, req bus.DeleteRequest) (bus.DeleteResult, error) {
	s.mu.Lock()
	s.deleteBatches = append(s.deleteBatches, req)
	cb := s.onDeleteBatch
	s.mu.Unlock()
	if cb != nil {
		cb(req)
	}
	return s.Backend.DeleteBatch(ctx, req)
}

// openOrdersWith opens orders/$DLQ on be with optional Options tweak.
func openOrdersWith(t *testing.T, be bus.Backend, tweak func(*Options)) Model {
	t.Helper()
	opts := testOptions()
	if tweak != nil {
		tweak(&opts)
	}
	m := New(be, opts)
	m = run(t, m, tea.WindowSizeMsg{Width: 120, Height: 30})
	m = runCmd(t, m, m.Init())
	return keysIn(t, m, "2", "j", "j", "j", "enter")
}

// firstBatchMsg runs the first non-spinner command in a tea.BatchMsg (or the
// single cmd itself), returning its resulting tea.Msg without advancing Model.
func firstChunkMsg(t *testing.T, cmd tea.Cmd) tea.Msg {
	t.Helper()
	if cmd == nil {
		t.Fatal("expected non-nil cmd")
	}
	msg := cmd()
	if batch, ok := msg.(tea.BatchMsg); ok {
		for _, c := range batch {
			if c != nil {
				return c()
			}
		}
		t.Fatal("empty tea.BatchMsg")
	}
	return msg
}

// --- Load All (L) tests -----------------------------------------------------

func TestLoadAllDLQActiveAndReadOnly(t *testing.T) {
	be := newSpyBackend(fake.WithDeadLetters("sb-prod-weu", "orders", 125))
	m := openOrdersWith(t, be, func(o *Options) { o.ReadOnly = true })
	if len(m.messages.all) != bus.PageSize || !m.messages.more {
		t.Fatalf("initial page: len=%d more=%v", len(m.messages.all), m.messages.more)
	}
	// L loads all 125 DLQ messages even in --read-only.
	m = keysIn(t, m, "L")
	if len(m.messages.all) != 125 || m.messages.more || m.loadAll {
		t.Fatalf("after DLQ L: len=%d more=%v loadAll=%v", len(m.messages.all), m.messages.more, m.loadAll)
	}
	if m.status.level != statusOK || m.status.text != "loaded all 125 messages" {
		t.Fatalf("DLQ L status = (%v, %q)", m.status.level, m.status.text)
	}
	// Pressing L again does zero peeks and reports already loaded.
	be.resetCounts()
	m = keysIn(t, m, "L")
	if be.peeks != 0 || m.status.text != "all 125 messages already loaded" {
		t.Fatalf("repeat L: peeks=%d status=%q", be.peeks, m.status.text)
	}

	// Switch to Active (orders has 120 Active messages in demo data): L works on Active too!
	m = keysIn(t, m, "tab")
	if len(m.messages.all) != bus.PageSize || !m.messages.more {
		t.Fatalf("Active initial: len=%d more=%v", len(m.messages.all), m.messages.more)
	}
	m = keysIn(t, m, "L")
	if len(m.messages.all) != 120 || m.messages.more || m.loadAll {
		t.Fatalf("after Active L: len=%d more=%v loadAll=%v", len(m.messages.all), m.messages.more, m.loadAll)
	}
	if m.status.level != statusOK || m.status.text != "loaded all 120 messages" {
		t.Fatalf("Active L status = (%v, %q)", m.status.level, m.status.text)
	}

	// Empty list (order-events/shipping DLQ has 0 messages): no extra peeks.
	m = keysIn(t, m, "2", "k", "enter")
	be.resetCounts()
	m = keysIn(t, m, "L")
	if be.peeks != 0 || m.status.text != "no messages to load" {
		t.Fatalf("empty L: peeks=%d status=%q", be.peeks, m.status.text)
	}
}

func TestLoadAllCapAndManualScrollPastCap(t *testing.T) {
	be := newSpyBackend(fake.WithDeadLetters("sb-prod-weu", "orders", 1100))
	m := openOrdersWith(t, be, nil)
	m = keysIn(t, m, "L")
	if len(m.messages.all) != loadAllCap {
		t.Fatalf("loaded %d, want cap %d", len(m.messages.all), loadAllCap)
	}
	if !m.messages.more || m.loadAll {
		t.Fatalf("at cap: more=%v (want true), loadAll=%v (want false)", m.messages.more, m.loadAll)
	}
	if m.status.text != "loaded 1000 messages (cap reached)" {
		t.Fatalf("cap status = %q", m.status.text)
	}

	// Pressing L again at cap stays at cap with zero peeks.
	be.resetCounts()
	m = keysIn(t, m, "L")
	if be.peeks != 0 || m.status.text != "loaded 1000 messages (cap reached)" {
		t.Fatalf("repeat L at cap: peeks=%d status=%q", be.peeks, m.status.text)
	}

	// Manual scroll to the bottom (G) still loads page 21 (1001..1050).
	m = keysIn(t, m, "G")
	if len(m.messages.all) != 1050 {
		t.Fatalf("manual scroll past cap loaded %d, want 1050", len(m.messages.all))
	}
}

func TestLoadAllEscCancelKeepsLoadedFilterAndFocus(t *testing.T) {
	be := newSpyBackend(fake.WithDeadLetters("sb-prod-weu", "orders", 250))
	m := openOrdersWith(t, be, nil)
	// Apply an active / filter before starting Load All.
	m = typeText(t, keysIn(t, m, "/"), "SchemaMismatch")
	m = keysIn(t, m, "enter")
	initialMatches := len(m.messages.items)
	if m.messages.filter != "SchemaMismatch" || initialMatches == 0 {
		t.Fatalf("filter setup: filter=%q matches=%d", m.messages.filter, initialMatches)
	}

	// Start L: get page 2 cmd without running it to completion yet.
	next, cmd1 := m.Update(press("L"))
	m = next.(Model)
	if !m.loadAll {
		t.Fatal("expected loadAll active after L")
	}
	// Deliver page 2 (rows 51..100); page 3 cmd is returned and now in flight.
	next, cmd2 := m.Update(firstChunkMsg(t, cmd1))
	m = next.(Model)
	if len(m.messages.all) != 100 || !m.loadAll {
		t.Fatalf("after page 2: len=%d loadAll=%v", len(m.messages.all), m.loadAll)
	}
	// Active / filter applied live as page 2 arrived.
	if len(m.messages.items) <= initialMatches {
		t.Fatalf("filter did not apply live: before=%d after=%d", initialMatches, len(m.messages.items))
	}
	// Live progress visible in status bar and panel header (compact form when /filter is also shown).
	screen := screenText(m)
	if !strings.Contains(screen, "loading… 100 / 1000 (esc cancels)") || !strings.Contains(screen, "100/1000…") {
		t.Fatalf("expected live load-all progress in view:\n%s", screen)
	}

	// Press esc: cancels Load All, keeps 100 loaded rows, keeps / filter, keeps focus on CtxMessages.
	m = keysIn(t, m, "esc")
	if m.loadAll || m.messages.loading {
		t.Fatalf("esc did not cancel loadAll: loadAll=%v loading=%v", m.loadAll, m.messages.loading)
	}
	if len(m.messages.all) != 100 {
		t.Fatalf("esc dropped loaded pages: len=%d, want 100", len(m.messages.all))
	}
	if m.messages.filter != "SchemaMismatch" || m.stack.Top() != CtxMessages {
		t.Fatalf("esc cleared filter or popped focus: filter=%q top=%v", m.messages.filter, m.stack.Top())
	}
	if !strings.Contains(m.status.text, "load all canceled (100 loaded)") {
		t.Fatalf("cancel status = %q", m.status.text)
	}

	// Stale in-flight page 3 response arriving after cancel is discarded.
	next, _ = m.Update(firstChunkMsg(t, cmd2))
	m = next.(Model)
	if len(m.messages.all) != 100 || m.loadAll {
		t.Fatalf("stale page was not discarded after esc: len=%d loadAll=%v", len(m.messages.all), m.loadAll)
	}
}

func TestLoadAllStalePageDiscardedOnSwitchAndRefresh(t *testing.T) {
	t.Run("subqueue switch", func(t *testing.T) {
		be := newSpyBackend(fake.WithDeadLetters("sb-prod-weu", "orders", 200))
		m := openOrdersWith(t, be, nil)
		next, staleCmd := m.Update(press("L"))
		m = next.(Model)
		// Switch to Active while DLQ Load All page is in flight.
		m = keysIn(t, m, "tab")
		if m.loadAll || m.subQueue != bus.Active {
			t.Fatalf("tab did not cancel loadAll: loadAll=%v sub=%v", m.loadAll, m.subQueue)
		}
		activeCountBefore := len(m.messages.all)
		next, _ = m.Update(firstChunkMsg(t, staleCmd))
		m = next.(Model)
		if len(m.messages.all) != activeCountBefore || m.loadAll {
			t.Fatalf("stale DLQ page corrupted Active list: len=%d want %d", len(m.messages.all), activeCountBefore)
		}
	})

	t.Run("refresh R cancels loadAll", func(t *testing.T) {
		be := newSpyBackend(fake.WithDeadLetters("sb-prod-weu", "orders", 200))
		m := openOrdersWith(t, be, nil)
		next, staleCmd := m.Update(press("L"))
		m = next.(Model)
		m = keysIn(t, m, "R")
		if m.loadAll || len(m.messages.all) != bus.PageSize {
			t.Fatalf("R did not cancel loadAll: loadAll=%v len=%d", m.loadAll, len(m.messages.all))
		}
		next, _ = m.Update(firstChunkMsg(t, staleCmd))
		m = next.(Model)
		if len(m.messages.all) != bus.PageSize || m.loadAll {
			t.Fatalf("stale page survived R: len=%d loadAll=%v", len(m.messages.all), m.loadAll)
		}
	})

	t.Run("broker error stops keeping loaded pages", func(t *testing.T) {
		be := newSpyBackend(fake.WithDeadLetters("sb-prod-weu", "orders", 200))
		m := openOrdersWith(t, be, nil)
		next, cmd1 := m.Update(press("L"))
		m = next.(Model)
		next, cmd2 := m.Update(firstChunkMsg(t, cmd1))
		m = next.(Model)
		if len(m.messages.all) != 100 {
			t.Fatalf("setup len=%d", len(m.messages.all))
		}
		be.SetFault(fake.OpPeek, fake.Fault{Err: errors.New("broker unavailable")})
		next, _ = m.Update(firstChunkMsg(t, cmd2))
		m = next.(Model)
		if m.loadAll || len(m.messages.all) != 100 {
			t.Fatalf("error did not stop cleanly: loadAll=%v len=%d", m.loadAll, len(m.messages.all))
		}
		if m.status.level != statusErr || !strings.Contains(m.status.text, "load all stopped at 100") {
			t.Fatalf("error status = (%v, %q)", m.status.level, m.status.text)
		}
	})
}

// --- Multi-chunk Resubmit (>50) tests ---------------------------------------

func TestMultiChunkResubmitConfirmAndExecution(t *testing.T) {
	be := newSpyBackend(fake.WithDeadLetters("sb-prod-weu", "orders", 120))
	m := openOrdersWith(t, be, nil)
	m = keysIn(t, m, "L")
	if len(m.messages.all) != 120 {
		t.Fatalf("loaded %d, want 120", len(m.messages.all))
	}
	// Pick all 120 loaded rows.
	m = keysIn(t, m, "v", "G", "v")
	if len(m.pickedSeqs()) != 120 {
		t.Fatalf("picked %d, want 120", len(m.pickedSeqs()))
	}

	be.resetCounts()
	entityReads := 0
	be.SetFault(fake.OpEntities, fake.Fault{Hook: func() { entityReads++ }})

	// Press r: guard-only pre-check (PlanBatchGuard ONCE, 0 PlanBatch, 0 Peek).
	m = keysIn(t, m, "r")
	if m.stack.Top() != CtxConfirm || m.confirm.kind != confirmBatch || len(m.confirm.batch.Items) != 120 {
		t.Fatalf("confirm: top=%v kind=%v items=%d", m.stack.Top(), m.confirm.kind, len(m.confirm.batch.Items))
	}
	if be.planBatchGuard != 1 || be.planBatch != 0 || be.peeks != 0 {
		t.Fatalf("pre-check calls: guard=%d planBatch=%d peeks=%d (want 1, 0, 0)", be.planBatchGuard, be.planBatch, be.peeks)
	}

	// Confirm popup shows Chunks, sorted Reasons, and 10-row capped Messages preview.
	if got, want := reasonSummary(m.messages.all), "SchemaMismatch (48), DownstreamTimeout (24), MaxDeliveryCountExceeded (24), PoisonMessage (24)"; got != want {
		t.Fatalf("reasonSummary = %q, want %q", got, want)
	}
	confirmText := stripBoxes(m.View().Content)
	if strings.Contains(confirmText, "Skipped") {
		t.Fatalf("confirm should not show Skipped when 0 items skipped:\n%s", screenText(m))
	}
	for _, want := range []string{
		"Resubmit 120 messages",
		"3 chunks of up to 50",
		"Reasons",
		"SchemaMismatch (48), DownstreamTimeout (24),",
		"MaxDeliveryCountExceeded (24), PoisonMessage (24)",
		"… and 110 more",
		"Markers",
		"MessageId",
		"m new MessageIds",
	} {
		if !strings.Contains(confirmText, want) {
			t.Errorf("confirm missing %q:\n%s", want, screenText(m))
		}
	}

	// Confirm with y and step chunk by chunk to inspect busy progress.
	next, cmd1 := m.Update(press("y"))
	m = next.(Model)
	if m.stack.Top() != CtxBusy {
		t.Fatalf("expected CtxBusy, got %v", m.stack.Top())
	}
	if s := screenText(m); !strings.Contains(s, "resubmitting 120 messages (chunk 1/3 · 0/120 done)") || !strings.Contains(s, "esc stops after this chunk") {
		t.Fatalf("chunk 1 busy screen:\n%s", s)
	}

	next, cmd2 := m.Update(firstChunkMsg(t, cmd1))
	m = next.(Model)
	if m.stack.Top() != CtxBusy {
		t.Fatalf("expected CtxBusy during chunk 2, got %v", m.stack.Top())
	}
	if s := screenText(m); !strings.Contains(s, "resubmitting 120 messages (chunk 2/3 · 50/120 done)") {
		t.Fatalf("chunk 2 busy screen:\n%s", s)
	}

	next, cmd3 := m.Update(firstChunkMsg(t, cmd2))
	m = next.(Model)
	if s := screenText(m); !strings.Contains(s, "resubmitting 120 messages (chunk 3/3 · 100/120 done)") {
		t.Fatalf("chunk 3 busy screen:\n%s", s)
	}

	// Finish chunk 3 and run trailing refresh cmd.
	m = runCmd(t, m, cmd3)
	if !m.stack.AtRoot() || len(m.messages.all) != 0 || len(m.pickedSeqs()) != 0 {
		t.Fatalf("after 3 chunks: top=%v rows=%d picks=%d", m.stack.Top(), len(m.messages.all), len(m.pickedSeqs()))
	}
	if m.status.level != statusOK || m.status.text != "Resubmit 120 → queue orders: 120 Resubmitted" {
		t.Fatalf("final status = (%v, %q)", m.status.level, m.status.text)
	}
	if entityReads != 1 || dlqCount(m, "orders") != 0 {
		t.Fatalf("entityReads=%d dlq=%d (want 1, 0)", entityReads, dlqCount(m, "orders"))
	}
	if hasLog(m, "not attempted") {
		t.Fatalf("completed run should not log not attempted: %+v", m.log)
	}

	// Verify chunk sizes [50, 50, 20] and recomputed indices starting at 0 each chunk.
	if len(be.repairBatches) != 3 {
		t.Fatalf("RepairBatch calls = %d, want 3", len(be.repairBatches))
	}
	wantSizes := []int{50, 50, 20}
	for ci, req := range be.repairBatches {
		if len(req.Items) != wantSizes[ci] {
			t.Fatalf("chunk %d len=%d, want %d", ci+1, len(req.Items), wantSizes[ci])
		}
		for i, it := range req.Items {
			if it.Index != i {
				t.Fatalf("chunk %d item %d Index=%d, want recomputed %d", ci+1, i, it.Index, i)
			}
		}
	}
}

func TestMultiChunkResubmitLocalGuardFiltersUnsupportedAndInvalidEdits(t *testing.T) {
	be := newSpyBackend(fake.WithDeadLetters("sb-prod-weu", "orders", 60))
	m := openOrdersWith(t, be, nil)
	m = keysIn(t, m, "L")
	seqs := make([]int64, len(m.messages.all))
	for i, msg := range m.messages.all {
		seqs[i] = msg.SequenceNumber
	}
	// Mark 3 rows unsupported directly on the loaded messages (simulating peek metadata)
	// and give 1 row an invalid Pending Edit.
	m.messages.all[0].Unsupported = "AmqpValue body"
	m.messages.all[1].Unsupported = "AmqpValue body"
	m.messages.all[2].Unsupported = "AmqpValue body"
	k, _ := m.markKeyOf(seqs[3])
	m.setEdits(k, bus.Edits{Properties: []bus.PropertyEdit{{Key: bus.MarkerDeadLetterReason, Remove: true}}})

	m = keysIn(t, m, "v", "G", "v")
	be.resetCounts()
	m = keysIn(t, m, "r")
	if be.planBatchGuard != 1 || be.peeks != 0 {
		t.Fatalf("guard=%d peeks=%d, want 1, 0", be.planBatchGuard, be.peeks)
	}
	if m.stack.Top() != CtxConfirm || len(m.confirm.batch.Items) != 56 {
		t.Fatalf("top=%v ready=%d, want CtxConfirm with 56", m.stack.Top(), len(m.confirm.batch.Items))
	}
	if len(m.pickedSeqs()) != 56 {
		t.Fatalf("refused items should be unpicked: picks=%d, want 56", len(m.pickedSeqs()))
	}
	if text := stripBoxes(m.View().Content); !strings.Contains(text, "Skipped") || !strings.Contains(text, "unsupported AMQP body") {
		t.Fatalf("expected skipped unsupported rows in confirm:\n%s", screenText(m))
	}
}

func TestMultiChunkResubmitEscStopsAfterChunk1KeepingPicks(t *testing.T) {
	be := newSpyBackend(fake.WithDeadLetters("sb-prod-weu", "orders", 120))
	m := openOrdersWith(t, be, nil)
	m = keysIn(t, m, "L", "v", "G", "v", "r")
	next, cmd1 := m.Update(press("y"))
	m = next.(Model)

	// Press esc during chunk 1: sets stopAfterChunk without cancelling chunk 1.
	next, c := m.Update(press("esc"))
	m = next.(Model)
	if c != nil || m.stack.Top() != CtxBusy || !m.batchRun.stopAfterChunk {
		t.Fatalf("esc in busy: cmd=%v top=%v stopAfterChunk=%v", c != nil, m.stack.Top(), m.batchRun.stopAfterChunk)
	}
	if s := screenText(m); !strings.Contains(s, "stopping after chunk 1/3…") {
		t.Fatalf("expected stopping footer:\n%s", s)
	}

	// Chunk 1 finishes -> stops cleanly, does NOT launch chunk 2.
	m = runCmd(t, m, cmd1)
	if !m.stack.AtRoot() || len(be.repairBatches) != 1 {
		t.Fatalf("after esc stop: top=%v RepairBatch calls=%d (want 1)", m.stack.Top(), len(be.repairBatches))
	}
	if len(m.messages.all) != 70 || len(m.pickedSeqs()) != 70 {
		t.Fatalf("after esc stop: rows=%d picks=%d (want 70, 70)", len(m.messages.all), len(m.pickedSeqs()))
	}
	if m.status.level != statusWarn || !strings.Contains(m.status.text, "50 Resubmitted, 70 not attempted") || !strings.Contains(m.status.text, "stopped after chunk 1/3") {
		t.Fatalf("esc stop status = (%v, %q)", m.status.level, m.status.text)
	}
}

func TestMultiChunkResubmitHaltsOnSendUncertainAndCleanupPending(t *testing.T) {
	for _, tc := range []struct {
		name      string
		op        fake.Op
		wantState bus.Outcome
	}{
		{"SendUncertain", fake.OpSend, bus.SendUncertain},
		{"CleanupPending", fake.OpComplete, bus.CleanupPending},
	} {
		t.Run(tc.name, func(t *testing.T) {
			be := newSpyBackend(fake.WithDeadLetters("sb-prod-weu", "orders", 120))
			m := openOrdersWith(t, be, nil)
			m = keysIn(t, m, "L", "v", "G", "v")
			seqs := m.pickedSeqs()
			// Fault item index 2 (3rd item of chunk 1).
			be.SetFault(tc.op, fake.Fault{Err: context.DeadlineExceeded, Seq: seqs[2]})
			m = keysIn(t, m, "r", "y")

			// Only chunk 1 executed; chunks 2 and 3 never ran.
			if len(be.repairBatches) != 1 {
				t.Fatalf("RepairBatch calls = %d, want 1", len(be.repairBatches))
			}
			// First 2 items succeeded and were removed & unpicked; remaining 118 stay in list & picked.
			if len(m.messages.all) != 118 || len(m.pickedSeqs()) != 118 {
				t.Fatalf("rows=%d picks=%d, want 118, 118", len(m.messages.all), len(m.pickedSeqs()))
			}
			if mk, ok := m.markOf(seqs[2]); !ok || mk.outcome != tc.wantState {
				t.Fatalf("mark = (%+v, %v), want %v", mk, ok, tc.wantState)
			}
			if !strings.Contains(m.status.text, "2 Resubmitted") || !strings.Contains(m.status.text, "117 not attempted") {
				t.Fatalf("status = %q", m.status.text)
			}
		})
	}
}

func TestSingleChunkResubmitPartialStopKeepsFailedPicked(t *testing.T) {
	be := newSpyBackend()
	m := openOrdersWith(t, be, nil)
	m = keysIn(t, m, "v", "j", "j", "v")
	seqs := m.pickedSeqs()
	be.SetFault(fake.OpSend, fake.Fault{
		Err:      &bus.Error{Kind: bus.ErrNotAllowed, Msg: "rejected"},
		Definite: true,
		Seq:      seqs[1],
	})
	m = keysIn(t, m, "r", "y")
	// seqs[0] and seqs[2] succeeded and were unpicked; seqs[1] (SendFailed) stays picked.
	if got := m.pickedSeqs(); len(got) != 1 || got[0] != seqs[1] {
		t.Fatalf("picks after partial SendFailed = %v, want [%d]", got, seqs[1])
	}
}

func TestMultiChunkResubmitDeferredQuitStopsAfterActiveChunk(t *testing.T) {
	be := newSpyBackend(fake.WithDeadLetters("sb-prod-weu", "orders", 120))
	m := openOrdersWith(t, be, nil)
	m = keysIn(t, m, "L", "v", "G", "v", "r")
	next, cmd1 := m.Update(press("y"))
	m = next.(Model)
	// Complete chunk 1 normally -> chunk 2 starts.
	next, cmd2 := m.Update(firstChunkMsg(t, cmd1))
	m = next.(Model)
	// Signal arrives during chunk 2.
	m = run(t, m, Filter(m, tea.QuitMsg{}))
	if m.status.text != "quit after the current chunk finishes" {
		t.Fatalf("deferred quit status = %q", m.status.text)
	}
	// Chunk 2 finishes -> chunk 3 MUST NOT run, quits cleanly with full ExitReport.
	next, quit := m.Update(firstChunkMsg(t, cmd2))
	final := next.(Model)
	if len(be.repairBatches) != 2 {
		t.Fatalf("RepairBatch calls = %d, want 2", len(be.repairBatches))
	}
	if quit == nil || quit() != (tea.QuitMsg{}) {
		t.Fatal("expected tea.QuitMsg after active chunk finished")
	}
	report, failed := final.ExitReport()
	if !failed {
		t.Fatalf("expected failed=true when 20 items left unattempted; report:\n%s", report)
	}
	if !strings.Contains(report, "100 Resubmitted, 20 not attempted") || !strings.Contains(report, "stopped after chunk 2/3 (quit requested)") {
		t.Fatalf("ExitReport missing multi-chunk totals or stop reason:\n%s", report)
	}
	// Report log includes lines from both chunk 1 and chunk 2.
	if strings.Count(report, "→ orders  Resubmitted") != 100 {
		t.Fatalf("ExitReport should include all 100 chunk 1+2 outcomes, got %d:\n%s",
			strings.Count(report, "→ orders  Resubmitted"), report)
	}
}

// --- Multi-chunk Delete (>75) tests -----------------------------------------

func TestMultiChunkDeleteConfirmSingleUpfrontBackupAndExecution(t *testing.T) {
	dir := t.TempDir()
	be := newSpyBackend(fake.WithDeadLetters("sb-prod-weu", "orders", 160))
	m := openOrdersWith(t, be, func(o *Options) { o.ExportDir = dir })
	m = keysIn(t, m, "L")
	if len(m.messages.all) != 160 {
		t.Fatalf("loaded %d, want 160", len(m.messages.all))
	}

	// Mark 2 messages Unsupported (allowed to delete with warning) and add
	// Pending Edits to 2 messages (backup must save original broker messages!).
	origBody0 := string(m.messages.all[0].Body)
	m.messages.all[1].Unsupported = "AmqpSequence body"
	m.messages.all[2].Unsupported = "AmqpSequence body"
	k0, _ := m.markKeyOf(m.messages.all[0].SequenceNumber)
	m.setEdits(k0, bus.Edits{BodyEdited: true, Body: []byte(`{"edited":true}`)})

	m = keysIn(t, m, "v", "G", "v")
	if len(m.pickedSeqs()) != 160 {
		t.Fatalf("picked %d, want 160", len(m.pickedSeqs()))
	}

	be.resetCounts()
	entityReads := 0
	be.SetFault(fake.OpEntities, fake.Fault{Hook: func() { entityReads++ }})

	// Press D: guard-only pre-check (PlanDeleteGuard ONCE, 0 PlanDelete, 0 Peek).
	m = keysIn(t, m, "D")
	if m.stack.Top() != CtxConfirm || m.confirm.kind != confirmDelete || len(m.confirm.del.Items) != 160 {
		t.Fatalf("confirm: top=%v kind=%v items=%d", m.stack.Top(), m.confirm.kind, len(m.confirm.del.Items))
	}
	if be.planDeleteGuard != 1 || be.planDelete != 0 || be.peeks != 0 {
		t.Fatalf("pre-check calls: guard=%d planDelete=%d peeks=%d (want 1, 0, 0)", be.planDeleteGuard, be.planDelete, be.peeks)
	}

	// Check tall screen shows full 10-row preview + "… and 150 more", and 120x30 trims accurately.
	tall := resized(t, m, 120, 42)
	tallText := stripBoxes(tall.View().Content)
	if strings.Contains(tallText, "Skipped") {
		t.Fatalf("delete confirm should not show Skipped when 0 items gone:\n%s", screenText(tall))
	}
	for _, want := range []string{
		"Delete 160 messages",
		"3 chunks of up to 75",
		"Reasons",
		"SchemaMismatch (64), DownstreamTimeout (32),",
		"MaxDeliveryCountExceeded (32), PoisonMessage (32)",
		"… and 150 more",
		"writes a .jsonl backup before deleting",
		"2 messages unsupported",
		"1 message with Pending Edits",
	} {
		if !strings.Contains(tallText, want) {
			t.Errorf("delete confirm (120x42) missing %q:\n%s", want, screenText(tall))
		}
	}
	if text := stripBoxes(m.View().Content); !strings.Contains(text, "… 154 more lines") {
		t.Errorf("delete confirm (120x30) missing accurate cut count:\n%s", screenText(m))
	}

	// Verify backup file already exists with ALL 160 records BEFORE chunk 1 DeleteBatch runs!
	backupSeenBeforeChunk1 := false
	be.onDeleteBatch = func(req bus.DeleteRequest) {
		if len(be.deleteBatches) == 1 {
			entries, err := os.ReadDir(dir)
			if err == nil && len(entries) == 1 {
				raw, err := os.ReadFile(filepath.Join(dir, entries[0].Name()))
				if err == nil && len(strings.Split(strings.TrimSpace(string(raw)), "\n")) == 160 {
					backupSeenBeforeChunk1 = true
				}
			}
		}
	}

	// Step through chunks 1, 2, 3 and inspect busy progress.
	next, cmd1 := m.Update(press("y"))
	m = next.(Model)
	if s := screenText(m); !strings.Contains(s, "deleting 160 messages (chunk 1/3 · 0/160 done)") || !strings.Contains(s, "esc stops after this chunk") {
		t.Fatalf("chunk 1 busy:\n%s", s)
	}
	next, cmd2 := m.Update(firstChunkMsg(t, cmd1))
	m = next.(Model)
	if s := screenText(m); !strings.Contains(s, "deleting 160 messages (chunk 2/3 · 75/160 done)") {
		t.Fatalf("chunk 2 busy:\n%s", s)
	}
	next, cmd3 := m.Update(firstChunkMsg(t, cmd2))
	m = next.(Model)
	if s := screenText(m); !strings.Contains(s, "deleting 160 messages (chunk 3/3 · 150/160 done)") {
		t.Fatalf("chunk 3 busy:\n%s", s)
	}
	m = runCmd(t, m, cmd3)

	if !backupSeenBeforeChunk1 {
		t.Fatal("single 160-message .jsonl backup was not written before chunk 1 DeleteBatch")
	}
	// Exactly ONE backup file exists, with original broker body (never Pending Edits).
	entries, err := os.ReadDir(dir)
	if err != nil || len(entries) != 1 {
		t.Fatalf("expected 1 backup file, got %d (err=%v)", len(entries), err)
	}
	raw, err := os.ReadFile(filepath.Join(dir, entries[0].Name()))
	if err != nil {
		t.Fatal(err)
	}
	lines := strings.Split(strings.TrimSpace(string(raw)), "\n")
	if len(lines) != 160 {
		t.Fatalf("backup lines = %d, want 160", len(lines))
	}
	var rec struct {
		Message struct {
			Body string `json:"body"`
		} `json:"message"`
	}
	if err := json.Unmarshal([]byte(lines[0]), &rec); err != nil {
		t.Fatal(err)
	}
	if rec.Message.Body != origBody0 {
		t.Fatalf("backup wrote edited body %q, want original %q", rec.Message.Body, origBody0)
	}

	// Backup logged ONCE and referenced in final status.
	backupLogs := 0
	for _, e := range m.log {
		if strings.Contains(e.text, "backup 160 messages →") {
			backupLogs++
		}
	}
	if backupLogs != 1 {
		t.Fatalf("backup log entries = %d, want 1", backupLogs)
	}
	if m.status.level != statusOK || !strings.Contains(m.status.text, "Delete 160 of orders/$DLQ: 160 Deleted") || !strings.Contains(m.status.text, "(backup → ") {
		t.Fatalf("final status = (%v, %q)", m.status.level, m.status.text)
	}
	if len(m.messages.all) != 0 || len(m.pickedSeqs()) != 0 || entityReads != 1 || dlqCount(m, "orders") != 0 {
		t.Fatalf("final state: rows=%d picks=%d reads=%d dlq=%d", len(m.messages.all), len(m.pickedSeqs()), entityReads, dlqCount(m, "orders"))
	}
	if hasLog(m, "not attempted") {
		t.Fatalf("completed delete run should not log not attempted: %+v", m.log)
	}

	// Verify chunk sizes [75, 75, 10] and recomputed indices starting at 0 each chunk.
	if len(be.deleteBatches) != 3 {
		t.Fatalf("DeleteBatch calls = %d, want 3", len(be.deleteBatches))
	}
	wantSizes := []int{75, 75, 10}
	for ci, req := range be.deleteBatches {
		if len(req.Items) != wantSizes[ci] {
			t.Fatalf("chunk %d len=%d, want %d", ci+1, len(req.Items), wantSizes[ci])
		}
		for i, it := range req.Items {
			if it.Index != i {
				t.Fatalf("chunk %d item %d Index=%d, want recomputed %d", ci+1, i, it.Index, i)
			}
		}
	}
}

func TestMultiChunkDeleteBackupFailureAbortsWithZeroBrokerCalls(t *testing.T) {
	blocker := filepath.Join(t.TempDir(), "not-a-dir")
	if err := os.WriteFile(blocker, []byte("x"), 0o600); err != nil {
		t.Fatal(err)
	}
	be := newSpyBackend(fake.WithDeadLetters("sb-prod-weu", "orders", 160))
	m := openOrdersWith(t, be, func(o *Options) { o.ExportDir = blocker })
	m = keysIn(t, m, "L", "v", "G", "v", "D", "y")
	if len(be.deleteBatches) != 0 || len(m.messages.all) != 160 || len(m.pickedSeqs()) != 160 {
		t.Fatalf("backup failure should abort with 0 broker calls: batches=%d rows=%d picks=%d",
			len(be.deleteBatches), len(m.messages.all), len(m.pickedSeqs()))
	}
	if m.status.level != statusErr || !strings.Contains(m.status.text, "aborted: backup failed") {
		t.Fatalf("status = (%v, %q)", m.status.level, m.status.text)
	}
}

func TestMultiChunkDeleteEscStopsAfterChunk1KeepingPicks(t *testing.T) {
	dir := t.TempDir()
	be := newSpyBackend(fake.WithDeadLetters("sb-prod-weu", "orders", 160))
	m := openOrdersWith(t, be, func(o *Options) { o.ExportDir = dir })
	m = keysIn(t, m, "L", "v", "G", "v", "D")
	next, cmd1 := m.Update(press("y"))
	m = next.(Model)

	next, c := m.Update(press("esc"))
	m = next.(Model)
	if c != nil || m.stack.Top() != CtxBusy || !m.deleteRun.stopAfterChunk {
		t.Fatalf("esc in delete busy: cmd=%v top=%v stop=%v", c != nil, m.stack.Top(), m.deleteRun.stopAfterChunk)
	}
	if s := screenText(m); !strings.Contains(s, "stopping after chunk 1/3…") {
		t.Fatalf("expected stopping footer:\n%s", s)
	}

	m = runCmd(t, m, cmd1)
	if !m.stack.AtRoot() || len(be.deleteBatches) != 1 {
		t.Fatalf("after esc: top=%v DeleteBatch calls=%d (want 1)", m.stack.Top(), len(be.deleteBatches))
	}
	if len(m.messages.all) != 85 || len(m.pickedSeqs()) != 85 {
		t.Fatalf("rows=%d picks=%d, want 85, 85", len(m.messages.all), len(m.pickedSeqs()))
	}
	if m.status.level != statusWarn || !strings.Contains(m.status.text, "75 Deleted, 85 not attempted") ||
		!strings.Contains(m.status.text, "stopped after chunk 1/3; remaining items stay picked (D to retry)") ||
		!strings.Contains(m.status.text, "(backup → ") {
		t.Fatalf("status = (%v, %q)", m.status.level, m.status.text)
	}
}

func TestMultiChunkDeleteHaltsOnCompleteFailedAndLockLost(t *testing.T) {
	for _, tc := range []struct {
		name string
		err  error
		want string
	}{
		{"CompleteFailed", errors.New("link detached"), "1 CompleteFailed"},
		{"LockLost", &bus.Error{Kind: bus.ErrLockLost, Msg: "lock expired"}, "1 LockLost"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			dir := t.TempDir()
			be := newSpyBackend(fake.WithDeadLetters("sb-prod-weu", "orders", 160))
			m := openOrdersWith(t, be, func(o *Options) { o.ExportDir = dir })
			m = keysIn(t, m, "L", "v", "G", "v")
			seqs := m.pickedSeqs()
			be.SetFault(fake.OpComplete, fake.Fault{Err: tc.err, Seq: seqs[2]})
			m = keysIn(t, m, "D", "y")

			if len(be.deleteBatches) != 1 {
				t.Fatalf("DeleteBatch calls = %d, want 1", len(be.deleteBatches))
			}
			// 2 Deleted & unpicked; 158 remain in list & picked.
			if len(m.messages.all) != 158 || len(m.pickedSeqs()) != 158 {
				t.Fatalf("rows=%d picks=%d, want 158, 158", len(m.messages.all), len(m.pickedSeqs()))
			}
			if !strings.Contains(m.status.text, "2 Deleted") || !strings.Contains(m.status.text, tc.want) || !strings.Contains(m.status.text, "157 not attempted") {
				t.Fatalf("status = %q", m.status.text)
			}
		})
	}
}

func TestMultiChunkDeleteNotFoundContinuesAcrossChunks(t *testing.T) {
	dir := t.TempDir()
	be := newSpyBackend(fake.WithDeadLetters("sb-prod-weu", "orders", 160))
	m := openOrdersWith(t, be, func(o *Options) { o.ExportDir = dir })
	m = keysIn(t, m, "L", "v", "G", "v")
	seqs := m.pickedSeqs()
	// Remove one message in chunk 1 and one in chunk 2 out of band BEFORE executing.
	if _, err := be.Backend.DeleteBatch(context.Background(), bus.DeleteRequest{
		Namespace: *m.openNS, Entity: *m.openEntity, SubQueue: bus.DeadLetter,
		Items: []bus.DeleteItem{{SequenceNumber: seqs[5], Index: 5}, {SequenceNumber: seqs[80], Index: 80}},
	}); err != nil {
		t.Fatalf("out-of-band delete: %v", err)
	}

	m = keysIn(t, m, "D", "y")
	if len(be.deleteBatches) != 3 {
		t.Fatalf("NotFound must not stop chunks: DeleteBatch calls = %d, want 3", len(be.deleteBatches))
	}
	if len(m.messages.all) != 0 || len(m.pickedSeqs()) != 0 {
		t.Fatalf("rows=%d picks=%d, want 0, 0", len(m.messages.all), len(m.pickedSeqs()))
	}
	if !strings.Contains(m.status.text, "158 Deleted, 2 NotFound") {
		t.Fatalf("status = %q", m.status.text)
	}
}

func TestMultiChunkDeleteDeferredQuitStopsAfterActiveChunk(t *testing.T) {
	dir := t.TempDir()
	be := newSpyBackend(fake.WithDeadLetters("sb-prod-weu", "orders", 160))
	m := openOrdersWith(t, be, func(o *Options) { o.ExportDir = dir })
	m = keysIn(t, m, "L", "v", "G", "v", "D")
	next, cmd1 := m.Update(press("y"))
	m = next.(Model)

	// Send deferred quit during chunk 1 (also exercises ctrl+c path on multi-chunk).
	next, c := m.Update(tea.KeyPressMsg{Code: 'c', Mod: tea.ModCtrl})
	m = next.(Model)
	if c != nil || m.quitAfterCall == nil {
		t.Fatalf("ctrl-c during multi-chunk should defer quit: cmd=%v quitAfterCall=%v", c != nil, m.quitAfterCall != nil)
	}
	next, quit := m.Update(firstChunkMsg(t, cmd1))
	final := next.(Model)
	if len(be.deleteBatches) != 1 {
		t.Fatalf("DeleteBatch calls = %d, want 1", len(be.deleteBatches))
	}
	if quit == nil || quit() != (tea.InterruptMsg{}) {
		t.Fatal("expected tea.InterruptMsg after chunk 1 finished")
	}
	report, failed := final.ExitReport()
	if !failed {
		t.Fatalf("expected failed=true when 85 items unattempted; report:\n%s", report)
	}
	if !strings.Contains(report, "75 Deleted, 85 not attempted") ||
		!strings.Contains(report, "stopped after chunk 1/3 (quit requested)") ||
		!strings.Contains(report, "backup 160 messages →") {
		t.Fatalf("ExitReport missing totals, stop reason, or backup log:\n%s", report)
	}
}

func TestBulkBoundariesChunkErrorsAndExactPreviewLimit(t *testing.T) {
	t.Run("exact 10 messages shows no Reasons or cap line", func(t *testing.T) {
		be := newSpyBackend()
		m := openOrdersWith(t, be, nil)
		m = keysIn(t, m, "v")
		for range confirmPreviewLimit - 1 {
			m = keysIn(t, m, "j")
		}
		m = keysIn(t, m, "v")
		// Resubmit 10: no Reasons, no "… and", single-chunk busy footer.
		mr := keysIn(t, m, "r")
		rt := stripBoxes(mr.View().Content)
		if strings.Contains(rt, "Reasons") || strings.Contains(rt, "… and") || strings.Contains(rt, "Chunks") {
			t.Fatalf("10-msg resubmit confirm should not show Reasons/cap/Chunks:\n%s", screenText(mr))
		}
		next, _ := mr.Update(press("y"))
		if bs := screenText(next.(Model)); !strings.Contains(bs, "locks are released before this returns") || strings.Contains(bs, "chunk 1/") {
			t.Fatalf("single-chunk resubmit busy should use standard footer:\n%s", bs)
		}
		// Delete 10: no Reasons, no "… and", no Chunks, single-chunk busy footer.
		md := keysIn(t, m, "D")
		dt := stripBoxes(md.View().Content)
		if strings.Contains(dt, "Reasons") || strings.Contains(dt, "… and") || strings.Contains(dt, "Chunks") {
			t.Fatalf("10-msg delete confirm should not show Reasons/cap/Chunks:\n%s", screenText(md))
		}
		next, _ = md.Update(press("y"))
		if bs := screenText(next.(Model)); !strings.Contains(bs, "locks are released before this returns") || strings.Contains(bs, "chunk 1/") {
			t.Fatalf("single-chunk delete busy should use standard footer:\n%s", bs)
		}
	})

	t.Run("exact MaxBatch and MaxDeleteBatch use PlanBatch/PlanDelete and exact multiples split cleanly", func(t *testing.T) {
		be := newSpyBackend(fake.WithDeadLetters("sb-prod-weu", "orders", 150))
		m := openOrdersWith(t, be, func(o *Options) { o.ExportDir = t.TempDir() })
		m = keysIn(t, m, "L")

		// Exact MaxBatch (50) uses PlanBatch (not PlanBatchGuard).
		m50 := keysIn(t, m, "v")
		for range bus.MaxBatch - 1 {
			m50 = keysIn(t, m50, "j")
		}
		be.resetCounts()
		m50 = keysIn(t, m50, "v", "r")
		if be.planBatch != 1 || be.planBatchGuard != 0 {
			t.Fatalf("exact MaxBatch: planBatch=%d guard=%d (want 1, 0)", be.planBatch, be.planBatchGuard)
		}
		if len(splitBatchItems(m50.confirm.batch.Items, bus.MaxBatch)) != 1 {
			t.Fatalf("exact MaxBatch split into %d chunks, want 1", len(splitBatchItems(m50.confirm.batch.Items, bus.MaxBatch)))
		}

		// Exact MaxDeleteBatch (75) uses PlanDelete (not PlanDeleteGuard) and shows no Chunks.
		m75 := keysIn(t, m, "v")
		for range bus.MaxDeleteBatch - 1 {
			m75 = keysIn(t, m75, "j")
		}
		be.resetCounts()
		m75 = keysIn(t, m75, "v", "D")
		if be.planDelete != 1 || be.planDeleteGuard != 0 {
			t.Fatalf("exact MaxDeleteBatch: planDelete=%d guard=%d (want 1, 0)", be.planDelete, be.planDeleteGuard)
		}
		if strings.Contains(stripBoxes(m75.View().Content), "Chunks") {
			t.Fatalf("exact MaxDeleteBatch confirm should not show Chunks:\n%s", screenText(m75))
		}
		if len(splitDeleteItems(m75.confirm.del.Items, bus.MaxDeleteBatch)) != 1 {
			t.Fatalf("exact MaxDeleteBatch split into %d chunks, want 1", len(splitDeleteItems(m75.confirm.del.Items, bus.MaxDeleteBatch)))
		}
	})

	t.Run("chunk 2 error reports partial counts and keeps unattempted picked", func(t *testing.T) {
		be := newSpyBackend(fake.WithDeadLetters("sb-prod-weu", "orders", 120))
		m := openOrdersWith(t, be, nil)
		m = keysIn(t, m, "L", "v", "G", "v", "r")
		next, cmd1 := m.Update(press("y"))
		m = next.(Model)
		next, cmd2 := m.Update(firstChunkMsg(t, cmd1))
		m = next.(Model)
		be.SetFault(fake.OpReceive, fake.Fault{Err: errors.New("network dropped")})
		m = runCmd(t, m, cmd2)
		if m.status.level != statusErr || !strings.Contains(m.status.text, "50 Resubmitted, 70 not attempted") || !strings.Contains(m.status.text, "stopped on error") {
			t.Fatalf("chunk 2 resubmit error status = (%v, %q)", m.status.level, m.status.text)
		}
		if len(m.pickedSeqs()) != 70 {
			t.Fatalf("picks after chunk 2 error = %d, want 70", len(m.pickedSeqs()))
		}
	})

	t.Run("NotFoundScan in resubmit keeps item picked", func(t *testing.T) {
		be := newSpyBackend()
		m := openOrdersWith(t, be, nil)
		m = keysIn(t, m, "v", "j", "v")
		seqs := m.pickedSeqs()
		// Simulate chunk result with NotFoundScan on seqs[1].
		m.batchRun = batchRunState{
			active: true,
			req: bus.BatchRequest{
				Namespace: *m.openNS, Entity: *m.openEntity, SubQueue: bus.DeadLetter,
				Items: []bus.BatchItem{{SequenceNumber: seqs[0]}, {SequenceNumber: seqs[1]}},
			},
			target: bus.Target{Kind: bus.TargetQueue, Name: "orders"},
			chunks: [][]bus.BatchItem{{{SequenceNumber: seqs[0]}, {SequenceNumber: seqs[1]}}},
		}
		m.stack.Push(CtxBusy)
		next, _ := m.Update(batchDoneMsg{
			req: m.batchRun.req,
			res: bus.BatchResult{
				Items: []bus.BatchItemResult{
					{RepairResult: bus.RepairResult{Outcome: bus.Resubmitted, SequenceNumber: seqs[0], Target: m.batchRun.target}},
					{RepairResult: bus.RepairResult{Outcome: bus.NotFound, NotFound: bus.NotFoundScan, SequenceNumber: seqs[1], Target: m.batchRun.target}},
				},
			},
		})
		m = next.(Model)
		if got := m.pickedSeqs(); len(got) != 1 || got[0] != seqs[1] {
			t.Fatalf("NotFoundScan should stay picked: got %v, want [%d]", got, seqs[1])
		}
	})
}
