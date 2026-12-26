package ui

import (
	"context"
	"errors"
	"fmt"
	"maps"
	"strings"
	"time"

	"charm.land/bubbles/v2/key"
	tea "charm.land/bubbletea/v2"

	"github.com/samuelstrom93/lazybus/internal/bus"
)

// DLQ Repair and Finish Cleanup in the UI (spec §6). The algorithm and the
// guards live in the service layer (bus.Repairer); this file runs the
// pre-check, the confirm popup and the call, and applies the outcome to
// the message rows.

// confirmKind tells the two confirm popups apart.
type confirmKind int

const (
	confirmRepair confirmKind = iota
	confirmCleanup
	confirmDiscard // x: discard the Pending Edits of a message (local)
	confirmBatch   // r with picked rows: resubmit them all
	confirmDelete  // D: permanently delete selected DLQ row(s) after backup
)

// confirmState is the open confirm popup.
type confirmState struct {
	kind confirmKind
	req  bus.RepairRequest
	plan bus.RepairPlan
	// newID: the copy gets plan.NewMessageID instead of the original id.
	// Starts at plan.NewIDByDefault; m toggles it.
	newID bool
	// uncertain: the row is SendUncertain, so an earlier attempt may have
	// delivered a copy.
	uncertain bool
	// batch and batchPlan are the bulk resubmit (confirmBatch): the items
	// that will go, and the pre-check of every picked one.
	batch     bus.BatchRequest
	batchPlan bus.BatchPlan
	// del, delPlan and delMsgs are the DLQ Delete (confirmDelete): the found
	// items to delete, the pre-check plan, and the original broker messages
	// written to the mandatory .jsonl backup before deleting.
	del     bus.DeleteRequest
	delPlan bus.DeletePlan
	delMsgs []bus.Message
	// scroll is the first visible row when mandatory confirm content exceeds
	// the popup height; y is gated until the bottom is visible.
	scroll int
}

// busyState is the busy popup: what runs, and whether it changes state
// (Repair, Finish Cleanup) or is only the pre-check (a peek, no lock).
type busyState struct {
	text    string
	changes bool
	footer  string // optional override; empty uses default footer text
}

// statusLevel colours the status bar text.
type statusLevel int

const (
	statusInfo statusLevel = iota
	statusOK
	statusWarn
	statusErr
)

// statusLine is the status bar text; it replaces the key hints in the
// options bar until the next key.
type statusLine struct {
	text  string
	level statusLevel
	path  string // file named in text; shortened when the bar is too narrow
}

// markKey identifies a message row across reloads of the list.
type markKey struct {
	fqdn, path string
	kind       bus.EntityKind
	seq        int64
}

// rowMark is the outcome a row keeps after a repair: SendUncertain
// (amber) or CleanupPending (red).
type rowMark struct {
	outcome bus.Outcome
	source  string
	target  bus.Target
	// messageID is the MessageId the attempt sent, and newID whether it
	// was a new one: a SendUncertain retry reuses it, to allow
	// duplicate detection within the target's window (spec §6 step 4).
	messageID string
	newID     bool
}

// Messages returned by repair commands.
type (
	planDoneMsg struct {
		kind confirmKind
		req  bus.RepairRequest
		plan bus.RepairPlan
		err  error
	}
	repairDoneMsg struct {
		kind confirmKind
		req  bus.RepairRequest
		res  bus.RepairResult
		err  error
	}
)

func (k confirmKind) key() string {
	switch k {
	case confirmCleanup:
		return "c"
	case confirmDiscard:
		return "x"
	case confirmDelete:
		return "D"
	}
	return "r"
}

func (k confirmKind) op(req bus.RepairRequest) string {
	switch k {
	case confirmCleanup:
		return fmt.Sprintf("finish cleanup %s seq %d", entityLabel(req.Entity, bus.DeadLetter), req.SequenceNumber)
	case confirmDiscard:
		return fmt.Sprintf("discard Pending Edits of %s seq %d", entityLabel(req.Entity, bus.DeadLetter), req.SequenceNumber)
	}
	return fmt.Sprintf("resubmit %s seq %d", entityLabel(req.Entity, bus.DeadLetter), req.SequenceNumber)
}

// repairTimeout bounds a pre-check (target guards and a peek) and a Repair
// or FinishCleanup (a scan of several receives, a send, a complete and
// the abandons): each is several calls, so longer than one.
func (m Model) repairTimeout() time.Duration { return 4 * m.opts.CallTimeout }

func (m *Model) setStatus(level statusLevel, format string, args ...any) {
	m.status = statusLine{text: fmt.Sprintf(format, args...), level: level}
}

func (m Model) markKeyOf(seq int64) (markKey, bool) {
	if m.openNS == nil || m.openEntity == nil || m.subQueue != bus.DeadLetter {
		return markKey{}, false
	}
	return markKey{m.openNS.FQDN, m.openEntity.Path, m.openEntity.Kind, seq}, true
}

func reqMarkKey(req bus.RepairRequest) markKey {
	return markKey{req.Namespace.FQDN, req.Entity.Path, req.Entity.Kind, req.SequenceNumber}
}

// markOf returns the mark of the row with sequence number seq in the open
// list.
func (m Model) markOf(seq int64) (rowMark, bool) {
	k, ok := m.markKeyOf(seq)
	if !ok {
		return rowMark{}, false
	}
	mk, ok := m.marks[k]
	return mk, ok
}

// setMark and clearMark copy the map: the Model is a value, and older
// copies must not see the change.
func (m *Model) setMark(k markKey, mk rowMark) {
	marks := maps.Clone(m.marks)
	if marks == nil {
		marks = map[markKey]rowMark{}
	}
	marks[k] = mk
	m.marks = marks
}

func (m *Model) clearMark(k markKey) {
	if _, ok := m.marks[k]; !ok {
		return
	}
	marks := maps.Clone(m.marks)
	delete(marks, k)
	m.marks = marks
}

// startRepair handles r (confirmRepair) and c (confirmCleanup) on the
// selected message: refusals, then the pre-check.
func (m Model) startRepair(kind confirmKind) (Model, tea.Cmd) {
	if m.opts.ReadOnly {
		m.setStatus(statusWarn, "read-only mode (--read-only): %s is disabled", kind.key())
		return m, nil
	}
	if m.subQueue == bus.Active {
		m.setStatus(statusWarn, activeRefusal)
		return m, nil
	}
	msg, ok := m.selectedMessage()
	if !ok || m.openNS == nil || m.openEntity == nil {
		what := "resubmit"
		if kind == confirmCleanup {
			what = "clean up"
		}
		m.setStatus(statusInfo, "no message selected: nothing to %s", what)
		return m, nil
	}
	mark, marked := m.markOf(msg.SequenceNumber)
	switch {
	case kind == confirmRepair && marked && mark.outcome == bus.CleanupPending:
		m.setStatus(statusErr, "send already accepted — press c to check the original")
		return m, nil
	case kind == confirmCleanup && (!marked || mark.outcome != bus.CleanupPending):
		m.setStatus(statusInfo, "c finishes cleanup on a CleanupPending row only")
		return m, nil
	}
	req := bus.RepairRequest{
		Namespace: *m.openNS, Entity: *m.openEntity, SubQueue: bus.DeadLetter,
		SequenceNumber: msg.SequenceNumber, Index: m.messages.allIndex(m.messages.cursor),
	}
	if kind == confirmRepair {
		// The repair consumes the message's Pending Edits.
		req.Edits = m.editsOf(msg.SequenceNumber).Edits
	}
	text := fmt.Sprintf("checking %s seq %d", entityLabel(req.Entity, bus.DeadLetter), req.SequenceNumber)
	be := m.be
	cmd := m.startPlan(text, func(ctx context.Context) tea.Msg {
		p, err := call(func() (bus.RepairPlan, error) {
			if kind == confirmCleanup {
				return be.PlanCleanup(ctx, req)
			}
			return be.PlanRepair(ctx, req)
		})
		return planDoneMsg{kind: kind, req: req, plan: p, err: err}
	})
	return m, cmd
}

// preCheckMsg wraps the plan message of pre-check id, to drop it when canceled.
type preCheckMsg struct {
	id   int
	done tea.Msg
}

// startPlan runs a pre-check (target guards and peeks) under the busy popup.
func (m *Model) startPlan(text string, plan func(context.Context) tea.Msg) tea.Cmd {
	m.busy = busyState{text: text}
	m.stack.Push(CtxBusy)
	ctx, cancel := context.WithTimeout(context.Background(), m.repairTimeout())
	m.planID++
	m.planCancel = cancel
	id := m.planID
	run := func() tea.Msg {
		defer cancel()
		return preCheckMsg{id: id, done: plan(ctx)}
	}
	return tea.Batch(run, m.spin.Tick)
}

// cancelPlan stops the running pre-check; its late result is dropped.
func (m *Model) cancelPlan() {
	m.planCancel()
	m.planID++
	m.endBusy()
	m.setStatus(statusInfo, "check canceled; nothing changed")
}

// endBusy closes the busy popup.
func (m *Model) endBusy() {
	if m.stack.Top() == CtxBusy {
		m.stack.Pop()
	}
	m.busy = busyState{}
}

// An error returned by Repair or RepairBatch precedes any send. Errors
// from the transfer itself arrive as outcomes, including cancellation.
func repairErrorText(op string, err error, resubmitting bool) string {
	text := errText(op, err)
	if resubmitting && (errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded)) {
		return "no send attempted: " + text
	}
	return text
}

func (m Model) planDone(msg planDoneMsg) (Model, tea.Cmd) {
	m.endBusy()
	if msg.err != nil {
		text := repairErrorText(msg.kind.op(msg.req), msg.err, msg.kind == confirmRepair)
		m.logf(true, "%s", text)
		m.setStatus(statusErr, "%s", text)
		return m, nil
	}
	if !msg.plan.Found {
		// The pre-check did not find it: NotFound, zero messages touched.
		res := bus.RepairResult{
			Outcome: bus.NotFound, Source: msg.plan.Source, SequenceNumber: msg.req.SequenceNumber,
			Target: msg.plan.Target, Detail: "already gone (nothing locked)",
		}
		cmd := m.applyResult(msg.kind, msg.req, res)
		return m, cmd
	}
	mark, marked := m.markOf(msg.req.SequenceNumber)
	m.confirm = confirmState{
		kind: msg.kind, req: msg.req, plan: msg.plan,
		newID:     msg.plan.NewIDByDefault,
		uncertain: marked && mark.outcome == bus.SendUncertain,
	}
	if m.confirm.uncertain && msg.kind == confirmRepair {
		// The retry sends what the uncertain attempt sent.
		m.confirm.newID = mark.newID
		if mark.newID {
			m.confirm.plan.NewMessageID = mark.messageID
		}
	}
	m.stack.Push(CtxConfirm)
	return m, nil
}

// handleConfirmKey: y confirms (once any scrolled warnings are visible),
// n/esc cancel, m toggles the MessageId (not on a SendUncertain retry,
// which reuses the previous attempt's), and scroll keys move when mandatory
// content overflows; every other key, enter included, is ignored, so the
// popup defaults to cancel (spec §2).
func (m Model) handleConfirmKey(msg tea.KeyPressMsg) (Model, tea.Cmd) {
	if m.scrollConfirm(msg) {
		return m, nil
	}
	c := m.confirm
	switch {
	case key.Matches(msg, keys.Confirm):
		if _, _, _, _, offset, maxScroll := m.confirmViewport(); offset < maxScroll {
			return m, nil
		}
		m.stack.Pop()
		m.confirm = confirmState{}
		return m.runConfirm(c)
	case key.Matches(msg, keys.Cancel):
		m.stack.Pop()
		m.confirm = confirmState{}
		m.confirmCanceled(c)
	case (c.kind == confirmRepair && !c.uncertain || c.kind == confirmBatch) && key.Matches(msg, keys.ToggleID):
		m.confirm.newID = !m.confirm.newID
		m.confirm.scroll = 0
	}
	return m, nil
}

func (m *Model) scrollConfirm(msg tea.KeyPressMsg) bool {
	if !key.Matches(msg, keys.Down, keys.Up, keys.HalfDown, keys.HalfUp, keys.Top, keys.Bottom) {
		return false
	}
	_, _, _, room, offset, maxScroll := m.confirmViewport()
	if maxScroll == 0 {
		return false
	}
	step := max(1, room/2)
	switch {
	case key.Matches(msg, keys.Down):
		m.confirm.scroll = min(offset+1, maxScroll)
	case key.Matches(msg, keys.Up):
		m.confirm.scroll = max(offset-1, 0)
	case key.Matches(msg, keys.HalfDown):
		m.confirm.scroll = min(offset+step, maxScroll)
	case key.Matches(msg, keys.HalfUp):
		m.confirm.scroll = max(offset-step, 0)
	case key.Matches(msg, keys.Top):
		m.confirm.scroll = 0
	case key.Matches(msg, keys.Bottom):
		m.confirm.scroll = maxScroll
	}
	return true
}

func (m Model) runConfirm(c confirmState) (Model, tea.Cmd) {
	switch c.kind {
	case confirmDiscard:
		m.setEdits(reqMarkKey(c.req), bus.Edits{})
		m.setStatus(statusOK, "discarded %d Pending Edit%s of %s seq %d", c.req.Edits.Count(), plural(c.req.Edits.Count()),
			entityLabel(c.req.Entity, bus.DeadLetter), c.req.SequenceNumber)
		return m, nil
	case confirmBatch:
		return m.executeBatch(c)
	case confirmDelete:
		return m.executeDelete(c)
	default:
		return m.execute(c)
	}
}

func (m *Model) confirmCanceled(c confirmState) {
	switch c.kind {
	case confirmDiscard:
		m.setStatus(statusInfo, "discard canceled; Pending Edits kept")
	case confirmBatch:
		m.setStatus(statusInfo, "%s canceled before execution", batchOp(c.batch))
	case confirmDelete:
		m.setStatus(statusInfo, "%s canceled before execution", deleteOp(c.del))
	default:
		m.setStatus(statusInfo, "%s canceled before execution", c.kind.op(c.req))
	}
}

// execute runs the confirmed Repair or FinishCleanup.
func (m Model) execute(c confirmState) (Model, tea.Cmd) {
	req := c.req
	src := entityLabel(req.Entity, bus.DeadLetter)
	if c.kind == confirmRepair {
		req.NewMessageID = c.plan.NewMessageID
		req.MessageID = bus.MessageIDKeep
		if c.newID {
			req.MessageID = bus.MessageIDNew
		}
		m.busy = busyState{text: fmt.Sprintf("resubmitting %s seq %d → %s %s", src, req.SequenceNumber, c.plan.Target.Kind, c.plan.Target.Name), changes: true}
	} else {
		m.busy = busyState{text: fmt.Sprintf("finishing cleanup of %s seq %d", src, req.SequenceNumber), changes: true}
	}
	m.stack.Push(CtxBusy)
	be, timeout := m.be, m.repairTimeout()
	run := func() tea.Msg {
		// The outcome must reach the log and the row: a closed terminal
		// (SIGHUP) waits for the call like ctrl-c does, and Filter defers
		// the quit Bubble Tea makes of a SIGTERM or SIGINT (spec §2).
		defer holdSignals()()
		ctx, cancel := context.WithTimeout(context.Background(), timeout)
		defer cancel()
		res, err := call(func() (bus.RepairResult, error) {
			if c.kind == confirmCleanup {
				return be.FinishCleanup(ctx, req)
			}
			return be.Repair(ctx, req)
		})
		return repairDoneMsg{kind: c.kind, req: req, res: res, err: err}
	}
	return m, tea.Batch(run, m.spin.Tick)
}

func (m Model) repairDone(msg repairDoneMsg) (Model, tea.Cmd) {
	m.endBusy()
	for _, l := range msg.res.Log {
		m.logBusLine(l)
	}
	if msg.err != nil {
		text := repairErrorText(msg.kind.op(msg.req), msg.err, msg.kind == confirmRepair)
		m.logf(true, "%s", text)
		m.setStatus(statusErr, "%s", text)
		// A Finish Cleanup completion can take effect even when its reply
		// is lost. Preserve the existing mark and re-read the counts.
		if msg.kind == confirmCleanup && msg.res.Err != nil {
			cmd := m.refreshRepairCounts(msg.req.Namespace)
			return m, cmd
		}
		return m, nil
	}
	cmd := m.applyResult(msg.kind, msg.req, msg.res)
	return m, cmd
}

// applyResult logs the outcome, shows it in the status bar and applies the
// row handling of spec §6 step 4.
func (m *Model) applyResult(kind confirmKind, req bus.RepairRequest, res bus.RepairResult) tea.Cmd {
	m.logOutcome(kind, req, res)
	m.status = m.outcomeStatus(kind, req, res)
	rows := m.outcomeRows(req, res)
	switch res.Outcome {
	case bus.Resubmitted, bus.Cleaned, bus.SendUncertain, bus.CleanupPending:
		return tea.Batch(rows, m.refreshRepairCounts(req.Namespace))
	}
	return rows
}

// logBusLine writes a service-layer log line, keeping uncertain sends amber
// to match the row, banner, and status bar.
func (m *Model) logBusLine(l bus.LogLine) {
	if l.Err && strings.Contains(l.Text, "→ uncertain") {
		m.logLevel(statusWarn, "%s", l.Text)
		return
	}
	m.logf(l.Err, "%s", l.Text)
}

// logOutcome is the command-log line of one outcome.
func (m *Model) logOutcome(kind confirmKind, req bus.RepairRequest, res bus.RepairResult) {
	t := res.Target
	summary := kind.op(req)
	if kind == confirmRepair && t.Name != "" {
		summary += " → " + t.Name
	}
	summary += "  " + res.Outcome.String()
	if res.Detail != "" {
		summary += ": " + res.Detail
	}
	switch res.Outcome {
	case bus.Resubmitted, bus.Cleaned, bus.NotFound:
		m.logLevel(statusInfo, "%s", summary)
	case bus.SendUncertain:
		m.logLevel(statusWarn, "%s", summary)
	default:
		m.logLevel(statusErr, "%s", summary)
	}
}

// outcomeStatus is the status bar line of one outcome.
func (m Model) outcomeStatus(kind confirmKind, req bus.RepairRequest, res bus.RepairResult) statusLine {
	src := entityLabel(req.Entity, bus.DeadLetter)
	t := res.Target
	var level statusLevel
	var text string
	retry := kind.key()
	switch res.Outcome {
	case bus.Resubmitted:
		level, text = statusOK, fmt.Sprintf("Resubmitted %s seq %d → %s %s", src, req.SequenceNumber, t.Kind, t.Name)
		if res.NewMessageID != res.OldMessageID {
			text += " with new MessageId " + res.NewMessageID
		}
		if n := req.Edits.Count(); n > 0 {
			text += fmt.Sprintf(" (%d edit%s applied)", n, plural(n))
		}
	case bus.Cleaned:
		level, text = statusOK, fmt.Sprintf("Cleaned: %s seq %d removed; nothing sent", src, req.SequenceNumber)
	case bus.NotFound:
		level, text = statusWarn, fmt.Sprintf("NotFound: %s seq %d %s", src, req.SequenceNumber, res.Detail)
		if res.NotFound == bus.NotFoundScan {
			text = fmt.Sprintf("NotFound: %s seq %d not reached within the scan limit — may still be in the DLQ; R to refresh", src, req.SequenceNumber)
		}
	case bus.LockLost:
		level, text = statusWarn, fmt.Sprintf("LockLost: no send or completion attempted; %s to retry", retry)
	case bus.SendFailed:
		level, text = statusErr, fmt.Sprintf("SendFailed: this attempt sent no copy to %s %s (%s)", t.Kind, t.Name, res.Detail)
	case bus.SendUncertain:
		level, text = statusWarn, fmt.Sprintf("SendUncertain (check target before retry): %s. Acceptance by %s %s is unknown", res.Detail, t.Kind, t.Name)
	case bus.CleanupPending:
		level, text = statusErr, fmt.Sprintf("CleanupPending (c to check): send accepted by %s %s, completion unconfirmed (%s)",
			t.Kind, t.Name, res.Detail)
	}
	if n := len(res.AbandonErrors); n > 0 {
		text += fmt.Sprintf(" (%d abandon error%s, see log)", n, plural(n))
		level = max(level, statusWarn)
	}
	return statusLine{text: text, level: level}
}

// outcomeRows is the row handling of one outcome (spec §6 step 4).
func (m *Model) outcomeRows(req bus.RepairRequest, res bus.RepairResult) tea.Cmd {
	src := entityLabel(req.Entity, bus.DeadLetter)
	t := res.Target
	k := reqMarkKey(req)
	switch res.Outcome {
	case bus.Resubmitted, bus.Cleaned:
		return m.removeRow(req)
	case bus.NotFound:
		if res.NotFound == bus.NotFoundScan {
			return nil // the pre-check saw it: it may still be there
		}
		return m.removeRow(req)
	case bus.SendUncertain, bus.CleanupPending:
		m.setMark(k, rowMark{outcome: res.Outcome, source: src, target: t,
			messageID: res.NewMessageID, newID: res.NewMessageID != res.OldMessageID})
	}
	return nil
}

func plural(n int) string {
	if n == 1 {
		return ""
	}
	return "s"
}

// isOpenList reports whether req's DLQ is the list on screen.
func (m Model) isOpenList(req bus.RepairRequest) bool {
	return m.openNS != nil && m.openEntity != nil && m.subQueue == bus.DeadLetter &&
		m.openNS.FQDN == req.Namespace.FQDN && m.openEntity.Path == req.Entity.Path && m.openEntity.Kind == req.Entity.Kind
}

// removeRow drops req's row and its Pending Edits. The cursor keeps its index, which puts it on
// the next message (or the new last row), so `r y r y` works down a list.
// With a filter, "next" is the next visible row.
func (m *Model) removeRow(req bus.RepairRequest) tea.Cmd {
	m.clearMark(reqMarkKey(req))
	// The message is gone: its Pending Edits go with it (spec §6 step 4).
	if _, ok := m.pending[reqMarkKey(req)]; ok {
		m.setEdits(reqMarkKey(req), bus.Edits{})
	}
	if !m.isOpenList(req) {
		return nil
	}
	all := m.messages.all
	i := -1
	for j, it := range all {
		if it.SequenceNumber == req.SequenceNumber {
			i = j
			break
		}
	}
	if i < 0 {
		return nil
	}
	v := m.messages.visibleIndex(i)
	// A new slice: older Model copies keep theirs.
	m.messages.setAll(append(all[:i:i], all[i+1:]...), m.messageText)
	// The removed row may have been the widest: measure again.
	m.msgCols = msgCols{}.add(m.messages.all)
	if v >= 0 && m.messages.cursor > v {
		m.messages.cursor--
	}
	m.messages.move(m.messages.cursor)
	m.resetMain()
	m.clearLines()
	if m.messages.loading && m.hasKeepIndex {
		// A refresh in flight peeked before the row left: its first page
		// would bring the row back. Peek again from here; the old response
		// is dropped.
		m.keepIndex = m.messages.cursor
		return m.peekFrom(*m.openNS, *m.openEntity, m.subQueue, 0)
	}
	if v < 0 || v < len(m.messages.items) || !m.messages.more {
		return m.loadMore()
	}
	// The removed row was the last visible one and more may follow: the
	// next message may be on the next page, so the cursor moves there when
	// it arrives (an empty page leaves it on the new last row).
	if m.messages.loading {
		m.afterPage, m.hasAfterPage = v, true
		return nil
	}
	if len(m.messages.all) == 0 {
		m.afterPage, m.hasAfterPage = 0, true
		return m.peekFrom(*m.openNS, *m.openEntity, m.subQueue, req.SequenceNumber+1)
	}
	cmd := m.loadMore()
	if cmd != nil {
		m.afterPage, m.hasAfterPage = v, true
	}
	return cmd
}

// Count changes depend on duplicate detection, subscription rules and possibly
// unacknowledged operations. Read a fresh snapshot after the repair.
func (m *Model) refreshRepairCounts(ns bus.Namespace) tea.Cmd {
	if m.openNS == nil || m.openNS.FQDN != ns.FQDN {
		return nil
	}
	return m.loadEntities(ns, false, true)
}

// --- rendering -----------------------------------------------------------

// markStyle is the row colour of a mark.
func markStyleOf(o bus.Outcome) statusLevel {
	if o == bus.CleanupPending {
		return statusErr
	}
	return statusWarn
}

// bannerLines are the main pane lines above msg on every tab: the
// outcome of a marked message, then why it was dead-lettered, then a
// blank row. Nil when there is neither.
func (m Model) bannerLines(msg bus.Message, width int) []string {
	fail := m.failureBanner(msg, width) // ends in the blank row
	out := m.markLines(msg.SequenceNumber, width)
	switch {
	case out == nil:
		return fail
	case fail != nil:
		return append(append(out, ""), fail...)
	default:
		return append(out, "")
	}
}

// markLines say what the outcome of a marked message leaves to do.
func (m Model) markLines(seq int64, width int) []string {
	mark, ok := m.markOf(seq)
	if !ok {
		return nil
	}
	var lead, body string
	switch mark.outcome {
	case bus.CleanupPending:
		lead = "CleanupPending:"
		body = fmt.Sprintf("send accepted by %s %s, completion unconfirmed for %s. Press c to check and remove the original if present. Nothing is sent.",
			mark.target.Kind, mark.target.Name, mark.source)
	case bus.SendUncertain:
		lead = "SendUncertain:"
		body = fmt.Sprintf("acceptance by %s %s is unknown. Check the target before pressing r again.",
			mark.target.Kind, mark.target.Name)
	default:
		return nil
	}
	st := levelStyle(markStyleOf(mark.outcome))
	boldSt := st.Bold(true)
	lines := wrapLines(lead+" "+body, width-2)
	out := make([]string, 0, len(lines))
	for i, l := range lines {
		if i == 0 && strings.HasPrefix(l, lead) {
			out = append(out, row([]seg{{" " + lead, boldSt}, {l[len(lead):], st}}, width, false))
			continue
		}
		out = append(out, row([]seg{{" " + l, st}}, width, false))
	}
	return out
}

// confirmBlock is one item of the confirm popup: a field or a warning.
// Optional blocks are dropped first when the terminal is too short; then
// a block with more, when set, is cut to its first lines and more(n), the
// row that says n lines are hidden.
type confirmBlock struct {
	lines    []string
	optional bool
	more     func(hidden int) string
}

// confirmBlocks builds the confirm popup body: label/value rows and
// warnings, wrapped to inner cells.
func (m Model) confirmBlocks(inner int) (title string, blocks []confirmBlock, footer []seg) {
	b := newConfirmBuilder(inner)
	switch m.confirm.kind {
	case confirmBatch:
		title, footer = m.batchBlocks(b)
	case confirmDelete:
		title, footer = m.deleteBlocks(b)
	case confirmDiscard:
		title, footer = m.discardBlocks(b)
	case confirmCleanup:
		title, footer = m.cleanupBlocks(b)
	default:
		title, footer = m.resubmitBlocks(b)
	}
	return title, b.blocks, footer
}

// confirmBuilder collects the blocks of a confirm popup, wrapped to inner
// cells.
type confirmBuilder struct {
	inner, valW int
	blocks      []confirmBlock
}

// confirmLabelW is the label column of a confirm popup field.
const confirmLabelW = 12

func newConfirmBuilder(inner int) *confirmBuilder {
	return &confirmBuilder{inner: inner, valW: max(10, inner-2-confirmLabelW)}
}

// field adds a label/value block; the value wraps under the label.
func (b *confirmBuilder) field(label, value string, level statusLevel, optional bool) {
	var lines []string
	for i, l := range wrapLines(sanitize(value), b.valW) {
		lab := ""
		if i == 0 {
			lab = label
		}
		lines = append(lines, row([]seg{{" " + fitPlain(lab, confirmLabelW), stDim}, {l, levelStyle(level)}}, b.inner, false))
	}
	b.blocks = append(b.blocks, confirmBlock{lines: lines, optional: optional})
}

// more is the row that stands for hidden lines of a cut block.
func (b *confirmBuilder) more(hidden int) string {
	return row([]seg{{" " + fitPlain("", confirmLabelW), stDim}, {fmt.Sprintf("… %d more lines", hidden), stDim}}, b.inner, false)
}

// editPreviewLines caps one Pending Edit line in the confirm popup,
// "… N more lines" included, so a long value leaves room for the rest.
const editPreviewLines = 6

// edits adds a field per Pending Edit line; a long one is cut, not what
// follows it: to editPreviewLines always, and further on a short
// terminal.
func (b *confirmBuilder) edits(diff []diffLine) {
	for _, d := range diff {
		b.field(d.label, d.text, d.level, d.optional)
		blk := &b.blocks[len(b.blocks)-1]
		blk.more = b.more
		if capped := len(blk.lines) - (editPreviewLines - 1); capped > 1 {
			blk.lines = append(blk.lines[:editPreviewLines-1], b.more(capped))
			// fitBlocks hides the summary row first when it cuts more.
			blk.more = func(hidden int) string { return b.more(hidden - 1 + capped) }
		}
	}
}

// list adds one block of values, one per row, each cut to the value
// column; the block is cut on a short terminal.
func (b *confirmBuilder) list(label string, values []string) {
	b.listStyled(label, values, statusInfo)
}

// cappedList adds a list block capped at limit rows plus a "… and N more"
// summary line when len(values) > limit. If fitBlocks cuts the block further
// on a short terminal, the hidden count includes the already-capped rows.
func (b *confirmBuilder) cappedList(label string, values []string, limit int) {
	if len(values) <= limit {
		b.list(label, values)
		return
	}
	extra := len(values) - limit
	b.list(label, values[:limit])
	blk := &b.blocks[len(b.blocks)-1]
	summary := row([]seg{{" " + fitPlain("", confirmLabelW), stDim}, {fmt.Sprintf("… and %d more", extra), stDim}}, b.inner, false)
	blk.lines = append(blk.lines, summary)
	blk.more = func(hidden int) string { return b.more(hidden - 1 + extra) }
}

// listStyled adds a collapsible list block styled with level.
func (b *confirmBuilder) listStyled(label string, values []string, level statusLevel) {
	st := levelStyle(level)
	var lines []string
	for i, v := range values {
		lab := ""
		if i == 0 {
			lab = label
		}
		lines = append(lines, row([]seg{{" " + fitPlain(lab, confirmLabelW), stDim}, {fitPlain(v, b.valW), st}}, b.inner, false))
	}
	b.blocks = append(b.blocks, confirmBlock{lines: lines, more: b.more})
}

// note adds a warning or informational note.
func (b *confirmBuilder) note(text string, level statusLevel) {
	lead := " · "
	if level == statusWarn || level == statusErr {
		lead = " ! "
	}
	var lines []string
	for i, l := range wrapLines(sanitize(text), b.inner-4) {
		prefix := "   "
		if i == 0 {
			prefix = lead
		}
		lines = append(lines, row([]seg{{prefix + l, levelStyle(level)}}, b.inner, false))
	}
	b.blocks = append(b.blocks, confirmBlock{lines: lines})
}

// gap adds a blank row, dropped first on a short terminal.
func (b *confirmBuilder) gap() {
	b.blocks = append(b.blocks, confirmBlock{lines: []string{strings.Repeat(" ", b.inner)}, optional: true})
}

func planSource(p bus.RepairPlan) string { return fmt.Sprintf("%s seq %d", p.Source, p.SequenceNumber) }
func planTarget(p bus.RepairPlan) string { return fmt.Sprintf("%s %s", p.Target.Kind, p.Target.Name) }

// planMessage is the source and MessageId of p's message.
func planMessage(p bus.RepairPlan) string {
	return planSource(p) + " (MessageId " + p.Message.MessageID + ")"
}

// discardBlocks is the confirm popup of x: discard a message's Pending
// Edits.
func (m Model) discardBlocks(b *confirmBuilder) (title string, footer []seg) {
	c := m.confirm
	p := c.plan
	b.field("Message", planMessage(p), statusInfo, false)
	b.edits(m.editDiff(p.Message, c.req.Edits))
	b.note("the edits live only in memory: discarded edits can't be restored", statusWarn)
	return "Discard Pending Edits", []seg{{"y", stKey}, {" discard  ", stDim}, {"n", stKey}, {" cancel", stDim}}
}

// cleanupBlocks is the confirm popup of a Finish Cleanup.
func (m Model) cleanupBlocks(b *confirmBuilder) (title string, footer []seg) {
	p := m.confirm.plan
	b.field("Remove", planMessage(p), statusInfo, false)
	if p.Target.Name != "" {
		b.field("Copy", "send accepted by "+planTarget(p), statusInfo, false)
	}
	b.field("Send", "nothing is sent", statusInfo, false)
	b.field("Scan", p.ScanCost, statusInfo, true)
	return "Finish Cleanup", []seg{{"y", stKey}, {" remove  ", stDim}, {"n", stKey}, {" cancel", stDim}}
}

// resubmitBlocks is the confirm popup of a Repair.
func (m Model) resubmitBlocks(b *confirmBuilder) (title string, footer []seg) {
	c := m.confirm
	p := c.plan
	b.field("Source", planSource(p), statusInfo, false)
	b.field("Target", planTarget(p), statusInfo, false)
	if !c.req.Edits.BodyEdited {
		b.field("Body", bodySummary("unchanged", p.Message.Body), statusInfo, true)
	}
	if c.req.Edits.IsZero() {
		b.field("Edits", "none (properties, Subject and ContentType unchanged)", statusInfo, true)
	}
	// Every Pending Edit is listed (what y sends); per-property lines give
	// way on a short terminal, the count stays, and a long value is cut.
	b.edits(m.editDiff(p.Message, c.req.Edits))
	b.field("Markers", "removed: "+strings.Join(p.MarkersRemoved, ", "), statusInfo, true)
	b.field("MessageId", c.messageIDText(), c.messageIDLevel(), false)
	b.field("Scan", p.ScanCost, statusInfo, true)
	if len(p.Warnings) > 0 || c.uncertain {
		b.gap()
	}
	for _, w := range p.Warnings {
		b.note(w, statusWarn)
	}
	if c.uncertain {
		b.note("the previous attempt may have delivered a copy — check the target first", statusErr)
	}
	footer = []seg{{"y", stKey}, {" resubmit  ", stDim}, {"n", stKey}, {" cancel", stDim}}
	if !c.uncertain {
		keep := "new MessageId"
		if c.newID {
			keep = "keep MessageId"
		}
		footer = append(footer, seg{"  ", stDim}, seg{"m", stKey}, seg{" " + keep, stDim})
	}
	return "Resubmit", footer
}

// messageIDText is the MessageId row of the Repair popup: new or kept,
// and whether it repeats the previous attempt's.
func (c confirmState) messageIDText() string {
	p := c.plan
	same := ""
	if c.uncertain {
		same = ", as the previous attempt"
	}
	if c.newID {
		return fmt.Sprintf("new %s (was %s)%s", p.NewMessageID, p.Message.MessageID, same)
	}
	return "kept " + p.Message.MessageID + same
}

// messageIDLevel warns when a kept MessageId may be dropped by duplicate
// detection (not on a retry, where keeping it is the point).
func (c confirmState) messageIDLevel() statusLevel {
	if !c.newID && c.plan.DuplicateDetection && !c.uncertain {
		return statusWarn
	}
	return statusInfo
}

// fitBlocks tries to fit blocks in n rows by dropping optional blocks first
// (from the last one up) and then collapsing blocks with more (from the last
// one up). Mandatory lines that still exceed n are returned in full so
// overlayConfirm can scroll them rather than silently dropping warnings.
func fitBlocks(blocks []confirmBlock, n int) []string {
	total := 0
	for _, b := range blocks {
		total += len(b.lines)
	}
	drop := make([]bool, len(blocks))
	for i := len(blocks) - 1; i >= 0 && total > n; i-- {
		if blocks[i].optional {
			drop[i] = true
			total -= len(blocks[i].lines)
		}
	}
	var out []string
	cut := make([]int, len(blocks)) // lines kept of a cut block
	for i := len(blocks) - 1; i >= 0 && total > n; i-- {
		if b := blocks[i]; !drop[i] && b.more != nil && len(b.lines) > 2 {
			keep := max(1, len(b.lines)-(total-n)-1)
			cut[i] = keep
			total -= len(b.lines) - keep - 1
		}
	}
	for i, b := range blocks {
		switch {
		case drop[i]:
		case cut[i] > 0:
			out = append(out, b.lines[:cut[i]]...)
			out = append(out, b.more(len(b.lines)-cut[i]))
		default:
			out = append(out, b.lines...)
		}
	}
	return out
}

func (m Model) confirmViewport() (title string, body []string, footer []seg, room, offset, maxScroll int) {
	w := m.popupW(104)
	title, blocks, footer := m.confirmBlocks(w - 2)
	room = max(1, m.popupArea().h-2)
	body = fitBlocks(blocks, room)
	maxScroll = max(0, len(body)-room)
	offset = max(0, min(m.confirm.scroll, maxScroll))
	return title, body, footer, room, offset, maxScroll
}

func (m Model) overlayConfirm(screen string) string {
	w := m.popupW(104)
	inner := w - 2
	title, body, footer, room, offset, maxScroll := m.confirmViewport()
	visible := body[offset:min(len(body), offset+room)]
	titleSegs := []seg{{title, stTitleFocus}}
	if maxScroll > 0 {
		titleSegs = append(titleSegs, seg{fmt.Sprintf(" %d–%d/%d", offset+1, offset+len(visible), len(body)), stDim})
		footer = scrollConfirmFooter(footer, offset < maxScroll, inner-2)
	}
	// A blank row above and below when they fit.
	pad := len(visible)+2 <= room
	blank := boxRow(strings.Repeat(" ", inner), stBorderFocus)
	lines := []string{hBorder(w, "┌", "┐", titleSegs, stBorderFocus)}
	if pad {
		lines = append(lines, blank)
	}
	for _, l := range visible {
		lines = append(lines, boxRow(fitStyled(l, inner), stBorderFocus))
	}
	if pad {
		lines = append(lines, blank)
	}
	lines = append(lines, hBorder(w, "└", "┘", footer, stBorderFocus))
	return m.overlay(screen, lines, w)
}

func scrollConfirmFooter(footer []seg, gated bool, maxW int) []seg {
	if gated && len(footer) >= 2 {
		long := append([]seg{{"↓", stKey}, {" scroll to confirm  ", stWarn}}, footer[2:]...)
		if segsWidth(long) <= maxW {
			return long
		}
		return append([]seg{{"↓", stKey}, {" scroll  ", stWarn}}, footer[2:]...)
	}
	withScroll := append(append([]seg{}, footer...), seg{"  ", stDim}, seg{"↑↓", stKey}, seg{" scroll", stDim})
	if segsWidth(withScroll) <= maxW {
		return withScroll
	}
	return footer
}

func (m Model) overlayBusy(screen string) string {
	text := m.busy.text + "…"
	footer := m.busy.footer
	if footer == "" {
		footer = "peek only, nothing locked  esc cancel"
		if m.busy.changes {
			footer = "locks are released before this returns"
		}
	}
	w := m.popupW(max(44, len([]rune(text))+8, len([]rune(footer))+6))
	inner := w - 2
	lines := []string{
		hBorder(w, "┌", "┐", []seg{{"Working", stTitleFocus}}, stBorderFocus),
		boxRow(row([]seg{{" " + m.spin.View() + " ", stKey}, {text, stPlain}}, inner, false), stBorderFocus),
		hBorder(w, "└", "┘", []seg{{footer, stDim}}, stBorderFocus),
	}
	return m.overlay(screen, lines, w)
}
