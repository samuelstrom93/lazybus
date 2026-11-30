package ui

import (
	"context"
	"strings"
	"testing"

	tea "charm.land/bubbletea/v2"

	"github.com/samuelstrom93/lazybus/internal/bus"
	"github.com/samuelstrom93/lazybus/internal/bus/fake"
)

func TestPickAndBulkResubmit(t *testing.T) {
	be := fake.New()
	m := onOrders(t, be)
	a := selectedSeq(t, m)
	m = keysIn(t, m, "space", "j", "j")
	b := selectedSeq(t, m)
	m = keysIn(t, m, "space")
	if got := m.pickedSeqs(); len(got) != 2 || got[0] != a || got[1] != b {
		t.Fatalf("picked %v, want [%d %d]", got, a, b)
	}
	m = keysIn(t, m, "r")
	if m.stack.Top() != CtxConfirm || m.confirm.kind != confirmBatch || len(m.confirm.batch.Items) != 2 {
		t.Fatalf("top %v kind %v items %d", m.stack.Top(), m.confirm.kind, len(m.confirm.batch.Items))
	}
	m = keysIn(t, m, "y")
	if len(m.messages.items) != 35 || len(m.pickedSeqs()) != 0 || dlqCount(m, "orders") != 35 {
		t.Fatalf("%d rows, picks %v, dlq %d", len(m.messages.items), m.pickedSeqs(), dlqCount(m, "orders"))
	}
	if !strings.HasPrefix(m.status.text, "Resubmit 2 → queue orders: 2 Resubmitted") || m.status.level != statusOK {
		t.Fatalf("status %q", m.status.text)
	}
	n := 0
	for _, e := range m.log {
		if strings.Contains(e.text, "→ orders  Resubmitted") {
			n++
		}
	}
	if n != 2 {
		t.Fatalf("%d per-message log lines, want 2: %+v", n, m.log)
	}
}

func TestPickRangeReasonAndEsc(t *testing.T) {
	m := onOrders(t, fake.New())
	m = keysIn(t, m, "v", "j", "j")
	if len(m.pickedSeqs()) != 3 || !m.picks.ranging {
		t.Fatalf("range: %v", m.pickedSeqs())
	}
	m = keysIn(t, m, "esc")
	if len(m.pickedSeqs()) != 0 || m.stack.Top() != CtxMessages {
		t.Fatalf("esc cancels the range: %v top %v", m.pickedSeqs(), m.stack.Top())
	}
	m = keysIn(t, m, "v", "j", "v", "j")
	if len(m.pickedSeqs()) != 2 || m.picks.ranging {
		t.Fatalf("v keeps the range: %v", m.pickedSeqs())
	}
	m = keysIn(t, m, "esc")
	if len(m.pickedSeqs()) != 0 || m.stack.Top() != CtxMessages {
		t.Fatalf("esc clears picks: %v top %v", m.pickedSeqs(), m.stack.Top())
	}

	cur, _ := m.selectedMessage()
	want := 0
	for _, msg := range m.messages.items {
		if msg.DeadLetterReason == cur.DeadLetterReason {
			want++
		}
	}
	m = keysIn(t, m, "A")
	if got := len(m.pickedSeqs()); got != want || want < 2 {
		t.Fatalf("A picked %d, want %d", got, want)
	}
	if m = keysIn(t, m, "A"); len(m.pickedSeqs()) != 0 {
		t.Fatalf("A again unpicks: %v", m.pickedSeqs())
	}
}

func TestBulkResubmitStopsAtSendUncertain(t *testing.T) {
	be := fake.New()
	m := keysIn(t, onOrders(t, be), "v", "j", "j", "v")
	seqs := m.pickedSeqs()
	be.SetFault(fake.OpSend, fake.Fault{Err: context.DeadlineExceeded, Seq: seqs[1]})
	m = keysIn(t, m, "r", "y")
	if len(m.messages.items) != 36 {
		t.Fatalf("%d rows, want 36", len(m.messages.items))
	}
	if mk, ok := m.markOf(seqs[1]); !ok || mk.outcome != bus.SendUncertain {
		t.Fatalf("seq %d mark %v %v", seqs[1], mk, ok)
	}
	if _, ok := m.markOf(seqs[2]); ok {
		t.Fatalf("seq %d not attempted but marked", seqs[2])
	}
	if !strings.Contains(m.status.text, "1 Resubmitted, 1 SendUncertain, 1 not attempted") ||
		!strings.Contains(m.status.text, "stopped at seq") || m.status.level != statusWarn {
		t.Fatalf("status %q level %v", m.status.text, m.status.level)
	}
	if !hasLog(m, "not attempted") {
		t.Fatalf("log %+v", m.log)
	}
	// Partial-stop pick retention: completed seqs[0] was unpicked; marked seqs[1]
	// and unattempted seqs[2] remain picked.
	if got := m.pickedSeqs(); len(got) != 2 || got[0] != seqs[1] || got[1] != seqs[2] {
		t.Fatalf("partial-stop picks = %v, want [%d %d]", got, seqs[1], seqs[2])
	}

	// The marked row is refused in the next batch.
	m = keysIn(t, m, "r")
	if m.stack.Top() != CtxMessages || !strings.Contains(m.status.text, "is SendUncertain") {
		t.Fatalf("top %v status %q", m.stack.Top(), m.status.text)
	}
}

func TestBulkResubmitOverMaxBatchOpensMultiChunkConfirm(t *testing.T) {
	be := fake.New(fake.WithDeadLetters("sb-prod-weu", "orders", bus.MaxBatch+10))
	m := keysIn(t, onOrders(t, be), "L", "v", "G", "v", "r")
	if m.stack.Top() != CtxConfirm || m.confirm.kind != confirmBatch || len(m.confirm.batch.Items) != bus.MaxBatch+10 {
		t.Fatalf("top %v kind %v items %d", m.stack.Top(), m.confirm.kind, len(m.confirm.batch.Items))
	}
	text := stripBoxes(m.View().Content)
	if !strings.Contains(text, "2 chunks of up to 50") {
		t.Fatalf("expected multi-chunk note in confirm:\n%s", screenText(m))
	}
}

func TestBulkResubmitGoneRowsLeave(t *testing.T) {
	be := fake.New()
	m := keysIn(t, onOrders(t, be), "v", "j", "j", "v")
	seqs := m.pickedSeqs()
	removeOutOfBand(t, be, m, seqs[0])
	m = keysIn(t, m, "r")
	if m.stack.Top() != CtxConfirm || len(m.confirm.batch.Items) != 2 || len(m.messages.items) != 36 {
		t.Fatalf("top %v items %d rows %d", m.stack.Top(), len(m.confirm.batch.Items), len(m.messages.items))
	}
	m = keysIn(t, m, "y")
	if len(m.messages.items) != 34 || !strings.HasPrefix(m.status.text, "Resubmit 2 ") {
		t.Fatalf("rows %d status %q", len(m.messages.items), m.status.text)
	}
}

func TestPickOnActiveClearedByTabAndRefusesResubmit(t *testing.T) {
	be := fake.New()
	// Picking on DLQ is cleared when switching to Active.
	m := keysIn(t, onOrders(t, be), "space", "tab")
	if len(m.pickedSeqs()) != 0 {
		t.Fatalf("tab should clear DLQ picks: %v", m.pickedSeqs())
	}
	// Picking works on Active (space, v range, A all visible).
	m = keysIn(t, m, "space")
	if len(m.pickedSeqs()) != 1 || m.status.text != "" {
		t.Fatalf("space on Active: picks %v status %q", m.pickedSeqs(), m.status.text)
	}
	// r and c are still strictly refused on Active even with picks.
	m = keysIn(t, m, "r")
	if !m.stack.AtRoot() || m.status.level != statusWarn || m.status.text != activeRefusal || len(be.Events()) != 0 {
		t.Fatalf("r on Active with picks: top %v status %q level %v events %v", m.stack.Top(), m.status.text, m.status.level, be.Events())
	}
	m = keysIn(t, m, "c")
	if !m.stack.AtRoot() || m.status.level != statusWarn || m.status.text != activeRefusal || len(be.Events()) != 0 {
		t.Fatalf("c on Active with picks: top %v status %q level %v events %v", m.stack.Top(), m.status.text, m.status.level, be.Events())
	}
	// Switching back to DLQ clears Active picks.
	if m = keysIn(t, m, "tab"); len(m.pickedSeqs()) != 0 {
		t.Fatalf("back on DLQ: picks %v", m.pickedSeqs())
	}
}

func TestBulkResubmitStopHintAndRefusedLog(t *testing.T) {
	be := fake.New()
	m := keysIn(t, onOrders(t, be), "v", "j", "j", "v")
	seqs := m.pickedSeqs()
	be.SetUnsupported("sb-prod-weu", "orders", bus.KindQueue, seqs[2], "AmqpValue body")
	be.SetFault(fake.OpComplete, fake.Fault{Err: context.DeadlineExceeded, Seq: seqs[0]})
	m = keysIn(t, m, "r")
	if len(m.confirm.batch.Items) != 2 || !hasLog(m, "AmqpValue body") {
		t.Fatalf("items %d log %+v", len(m.confirm.batch.Items), m.log)
	}
	m = keysIn(t, m, "y")
	if !strings.Contains(m.status.text, "stopped at seq") || !strings.Contains(m.status.text, "press c") {
		t.Fatalf("status %q", m.status.text)
	}
}

// TestBatchExitReportAfterDeferredQuit: a quit during a bulk resubmit
// waits for it, then reports it and fails the exit when an item failed.
func TestBatchExitReportAfterDeferredQuit(t *testing.T) {
	for _, tc := range []struct {
		name   string
		fault  fake.Fault
		want   string
		failed bool
	}{
		{"Resubmitted", fake.Fault{}, "lazybus quit after the call finished: Resubmit 2 → queue orders: 2 Resubmitted", false},
		{"SendFailed", fake.Fault{Err: &bus.Error{Kind: bus.ErrNotAllowed, Msg: "not allowed"}, Definite: true}, "lazybus quit after the call finished: Resubmit 2 → queue orders", true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			be := fake.New()
			m := keysIn(t, onOrders(t, be), "space", "j", "space", "r")
			be.SetFault(fake.OpSend, tc.fault)
			next, cmd := m.Update(press("y"))
			m = next.(Model)
			m = run(t, m, Filter(m, tea.QuitMsg{}))
			next, quit := m.Update(cmd().(tea.BatchMsg)[0]())
			if quit == nil || quit() != (tea.QuitMsg{}) {
				t.Fatal("no quit after the batch")
			}
			text, failed := next.(Model).ExitReport()
			if !strings.HasPrefix(text, tc.want) || !strings.Contains(text, "\n  ") {
				t.Errorf("report:\n%s\nwant prefix %q and the log lines", text, tc.want)
			}
			if failed != tc.failed {
				t.Errorf("failed = %v, want %v", failed, tc.failed)
			}
		})
	}
}

func TestBulkResubmitReadsCountsOnceAfterPossibleSend(t *testing.T) {
	for _, tc := range []struct {
		name       string
		op         fake.Op
		fault      fake.Fault
		wantReads  int
		wantActive int64
	}{
		{"uncertain send", fake.OpSend, fake.Fault{After: true, Err: context.Canceled}, 1, 121},
		{"unconfirmed completion", fake.OpComplete, fake.Fault{After: true, Err: context.Canceled}, 1, 121},
		{"definite failure", fake.OpSend, fake.Fault{Definite: true, Err: context.Canceled}, 0, 120},
	} {
		t.Run(tc.name, func(t *testing.T) {
			be := fake.New()
			m := keysIn(t, onOrders(t, be), "space", "j", "space", "r")
			reads := 0
			be.SetFault(fake.OpEntities, fake.Fault{Hook: func() { reads++ }})
			be.SetFault(tc.op, tc.fault)
			m = keysIn(t, m, "y")
			if reads != tc.wantReads || activeCount(m, "orders") != tc.wantActive {
				t.Fatalf("entity reads %d, active %d", reads, activeCount(m, "orders"))
			}
		})
	}
}

func TestBulkConfirm80x24KeepsWarningsWithManySkipped(t *testing.T) {
	be := fake.New()
	m := keysIn(t, onOrders(t, be), "v")
	for range 24 {
		m = keysIn(t, m, "j")
	}
	m = keysIn(t, m, "v")
	seqs := m.pickedSeqs()
	if len(seqs) != 25 {
		t.Fatalf("picked %d, want 25", len(seqs))
	}
	for _, seq := range seqs[1:] {
		be.SetUnsupported("sb-prod-weu", "orders", bus.KindQueue, seq, "AmqpValue body")
	}
	m = keysIn(t, m, "r")
	m.confirm.batchPlan.Warnings = []string{"delivered only to subscriptions whose rules match; no match = dropped"}
	m = resized(t, m, 80, 24)
	text := stripBoxes(m.View().Content)
	for _, want := range []string{"MessageId", "no match = dropped", "first SendUncertain", "more lines", "y resubmit 1"} {
		if !strings.Contains(text, want) {
			t.Errorf("80x24 bulk confirm with 24 skipped lacks %q:\n%s", want, screenText(m))
		}
	}
	if got := len(m.pickedSeqs()); got != 1 {
		t.Errorf("refused rows should be unpicked: %d picked, want 1", got)
	}
}

func TestBulkConfirm80x24ScrollsAndGatesConfirmOnMultipleWarnings(t *testing.T) {
	be := fake.New()
	m := keysIn(t, onOrders(t, be), "v", "j", "j", "j", "v")
	seqs := m.pickedSeqs()
	if len(seqs) != 4 {
		t.Fatalf("picked %d, want 4", len(seqs))
	}
	for _, seq := range seqs[2:] {
		be.SetUnsupported("sb-prod-weu", "orders", bus.KindQueue, seq, "AmqpValue body")
	}
	m = keysIn(t, m, "r")
	m.confirm.batchPlan.DuplicateDetection = true
	m.confirm.batchPlan.Warnings = []string{
		"target is topic order-events (an unknown number of subscriptions): delivered only to subscriptions whose rules match; no match = dropped",
		"duplicate detection unknown (no Manage rights): new MessageId by default; keeping the original id risks silent drop while the original is completed",
	}
	m.confirm.newID = false // operator pressed m to keep original MessageIds
	m = resized(t, m, 80, 24)

	// Mandatory warnings overflow 80×24: y is gated until scrolled to the bottom.
	s := screenText(m)
	if !strings.Contains(s, "↓ scroll") || !strings.Contains(s, "m new MessageIds") || strings.Contains(s, "y resubmit") {
		t.Fatalf("expected scroll gate before reaching bottom:\n%s", s)
	}
	m = keysIn(t, m, "y")
	if m.stack.Top() != CtxConfirm {
		t.Fatalf("y confirmed while warnings were still hidden below the fold")
	}

	// Scroll to the bottom: final warning is visible and y now executes.
	m = keysIn(t, m, "G")
	s = screenText(m)
	if !strings.Contains(s, "silent drop") || !strings.Contains(s, "y resubmit 2") {
		t.Fatalf("expected final warning and y resubmit after scrolling:\n%s", s)
	}
	m = keysIn(t, m, "y")
	if m.stack.Top() != CtxMessages || !strings.HasPrefix(m.status.text, "Resubmit 2 → queue orders: 2 Resubmitted") {
		t.Fatalf("after scroll+y: top %v status %q", m.stack.Top(), m.status.text)
	}
}
