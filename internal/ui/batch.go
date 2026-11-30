package ui

import (
	"context"
	"fmt"
	"maps"
	"strings"
	"time"

	tea "charm.land/bubbletea/v2"

	"github.com/samuelstrom93/lazybus/internal/bus"
)

// Picking messages (for export on DLQ/Active and bulk DLQ Repair) and
// resubmitting picked DLQ rows in one call. space picks the row, v starts a
// range that follows the cursor (v or space again keeps it), A picks every
// visible loaded row with the cursor row's DeadLetterReason on DLQ or every
// visible loaded row on Active. r with picks resubmits them all: one scan,
// then each in turn, stopping at the first SendUncertain or CleanupPending.

// Messages returned by the bulk commands.
type (
	batchPlanDoneMsg struct {
		req  bus.BatchRequest
		plan bus.BatchPlan
		err  error
	}
	batchDoneMsg struct {
		req bus.BatchRequest
		res bus.BatchResult
		err error
	}
)

// pickKey identifies a picked message row across reloads of the open list
// (either DLQ or Active).
type pickKey struct {
	fqdn, path string
	kind       bus.EntityKind
	sub        bus.SubQueue
	seq        int64
}

func (m Model) pickKeyOf(seq int64) (pickKey, bool) {
	if m.openNS == nil || m.openEntity == nil {
		return pickKey{}, false
	}
	return pickKey{m.openNS.FQDN, m.openEntity.Path, m.openEntity.Kind, m.subQueue, seq}, true
}

// pickState is the picked rows of the open message list.
type pickState struct {
	// rows are the picked rows; copied on write.
	rows map[pickKey]bool
	// ranging: v is on; the rows from anchor to the cursor are picked too.
	ranging bool
	anchor  int64
}

// clearPicks drops every pick: another list opened, or a batch ran.
func (m *Model) clearPicks() { m.picks = pickState{} }

// canPick reports why rows can't be picked now; empty when they can.
// Picking is allowed in --read-only and on Active so rows can be exported.
func (m Model) canPick() string {
	if m.openNS == nil || m.openEntity == nil {
		return "open an entity first"
	}
	return ""
}

// canBatch reports why a bulk resubmit can't run now; empty when it can.
func (m Model) canBatch() string {
	switch {
	case m.opts.ReadOnly:
		return "read-only mode (--read-only): r is disabled"
	case m.subQueue == bus.Active:
		return activeRefusal
	default:
		return m.canPick()
	}
}

// rangeRows are the visible indices v covers: anchor to cursor.
func (m Model) rangeRows() (from, to int, ok bool) {
	if !m.picks.ranging {
		return 0, 0, false
	}
	a := -1
	for i, msg := range m.messages.items {
		if msg.SequenceNumber == m.picks.anchor {
			a = i
		}
	}
	if a < 0 {
		return 0, 0, false
	}
	return min(a, m.messages.cursor), max(a, m.messages.cursor), true
}

// isPicked reports whether visible row i is picked.
func (m Model) isPicked(i int) bool {
	if i < 0 || i >= len(m.messages.items) {
		return false
	}
	if from, to, ok := m.rangeRows(); ok && i >= from && i <= to {
		return true
	}
	k, ok := m.pickKeyOf(m.messages.items[i].SequenceNumber)
	return ok && m.picks.rows[k]
}

// pickedSeqs are the picked loaded rows, in list order.
func (m Model) pickedSeqs() []int64 {
	// View calls this every frame: with nothing picked, skip the walk over
	// every loaded row.
	if len(m.picks.rows) == 0 && !m.picks.ranging {
		return nil
	}
	if _, ok := m.pickKeyOf(0); !ok {
		return nil
	}
	inRange := map[int64]bool{}
	if from, to, ok := m.rangeRows(); ok {
		for i := from; i <= to; i++ {
			inRange[m.messages.items[i].SequenceNumber] = true
		}
	}
	var out []int64
	for _, msg := range m.messages.all {
		k, _ := m.pickKeyOf(msg.SequenceNumber)
		if m.picks.rows[k] || inRange[msg.SequenceNumber] {
			out = append(out, msg.SequenceNumber)
		}
	}
	return out
}

// setPicked picks or unpicks seqs of the open list.
func (m *Model) setPicked(on bool, seqs ...int64) {
	rows := maps.Clone(m.picks.rows)
	if rows == nil {
		rows = map[pickKey]bool{}
	}
	for _, seq := range seqs {
		if k, ok := m.pickKeyOf(seq); ok {
			if on {
				rows[k] = true
			} else {
				delete(rows, k)
			}
		}
	}
	m.picks.rows = rows
}

// commitRange ends v, keeping its rows picked.
func (m *Model) commitRange() {
	seqs := m.pickedSeqs()
	m.picks.ranging = false
	m.setPicked(true, seqs...)
}

// togglePick is space on Messages.
func (m Model) togglePick() (Model, tea.Cmd) {
	if why := m.canPick(); why != "" {
		m.setStatus(statusWarn, "%s", why)
		return m, nil
	}
	if m.picks.ranging {
		m.commitRange()
		return m, nil
	}
	msg, ok := m.selectedMessage()
	if !ok {
		return m, nil
	}
	m.setPicked(!m.isPicked(m.messages.cursor), msg.SequenceNumber)
	return m, nil
}

// toggleRange is v on Messages: start a range at the cursor, or keep it.
func (m Model) toggleRange() (Model, tea.Cmd) {
	if why := m.canPick(); why != "" {
		m.setStatus(statusWarn, "%s", why)
		return m, nil
	}
	if m.picks.ranging {
		m.commitRange()
		return m, nil
	}
	msg, ok := m.selectedMessage()
	if !ok {
		return m, nil
	}
	m.picks.ranging, m.picks.anchor = true, msg.SequenceNumber
	return m, nil
}

// pickSameReason is A on Messages: on DLQ, pick every visible loaded row with
// the cursor row's DeadLetterReason (the filter applies), or unpick them when
// all already are; on Active, pick or unpick every visible loaded row.
func (m Model) pickSameReason() (Model, tea.Cmd) {
	if why := m.canPick(); why != "" {
		m.setStatus(statusWarn, "%s", why)
		return m, nil
	}
	cur, ok := m.selectedMessage()
	if !ok {
		return m, nil
	}
	if m.picks.ranging {
		m.commitRange()
	}
	if m.subQueue == bus.Active {
		m.pickAllVisible()
		return m, nil
	}
	var seqs []int64
	all := true
	for i, msg := range m.messages.items {
		if msg.DeadLetterReason == cur.DeadLetterReason {
			seqs = append(seqs, msg.SequenceNumber)
			all = all && m.isPicked(i)
		}
	}
	reason := orDash(cur.DeadLetterReason)
	m.setPicked(!all, seqs...)
	if all {
		m.setStatus(statusInfo, "unpicked %d with reason %s", len(seqs), reason)
		return m, nil
	}
	text := fmt.Sprintf("picked %d loaded row%s with reason %s", len(seqs), plural(len(seqs)), reason)
	if m.messages.more {
		text += " (more may follow on pages not loaded yet)"
	}
	m.setStatus(statusInfo, "%s", text)
	return m, nil
}

func (m *Model) pickAllVisible() {
	seqs := make([]int64, 0, len(m.messages.items))
	all := true
	for i, msg := range m.messages.items {
		seqs = append(seqs, msg.SequenceNumber)
		all = all && m.isPicked(i)
	}
	m.setPicked(!all, seqs...)
	if all {
		m.setStatus(statusInfo, "unpicked %d row%s", len(seqs), plural(len(seqs)))
		return
	}
	text := fmt.Sprintf("picked %d loaded row%s", len(seqs), plural(len(seqs)))
	if m.messages.more {
		text += " (more may follow on pages not loaded yet)"
	}
	m.setStatus(statusInfo, "%s", text)
}

// --- resubmit --------------------------------------------------------------

// batchRunState tracks an active single- or multi-chunk bulk resubmit.
type batchRunState struct {
	active         bool
	req            bus.BatchRequest
	target         bus.Target
	source         string
	chunks         [][]bus.BatchItem
	chunkIdx       int
	doneItems      int
	stopAfterChunk bool
	logStart       int

	counts        map[bus.Outcome]int
	skipped       int
	stoppedSeq    int64
	chunkErr      error
	chunkErrText  string
	abandonErrors int
	changed       bool
}

func (r batchRunState) busyState() busyState {
	if len(r.chunks) > 1 {
		return multiChunkBusy("resubmitting", len(r.req.Items), r.chunkIdx, len(r.chunks), r.doneItems, r.stopAfterChunk)
	}
	n := len(r.req.Items)
	return busyState{
		text:    fmt.Sprintf("resubmitting %d message%s of %s → %s %s", n, plural(n), entityLabel(r.req.Entity, bus.DeadLetter), r.target.Kind, r.target.Name),
		changes: true,
	}
}

func splitBatchItems(items []bus.BatchItem, size int) [][]bus.BatchItem {
	var chunks [][]bus.BatchItem
	for i := 0; i < len(items); i += size {
		end := min(i+size, len(items))
		chunks = append(chunks, items[i:end])
	}
	return chunks
}

func buildLocalBatchPlanItems(items []bus.BatchItem, bySeq map[int64]bus.Message) []bus.BatchPlanItem {
	out := make([]bus.BatchPlanItem, 0, len(items))
	for _, it := range items {
		msg, ok := bySeq[it.SequenceNumber]
		pi := bus.BatchPlanItem{SequenceNumber: it.SequenceNumber, Found: ok, Message: msg}
		if ok {
			if err := it.Edits.Validate(); err != nil {
				pi.Refused = "refused: " + err.Error()
			} else if msg.Unsupported != "" {
				pi.Refused = fmt.Sprintf("refused: unsupported AMQP body or id; not repaired (%s)", msg.Unsupported)
			}
		}
		out = append(out, pi)
	}
	return out
}

// startBatch is r with picked rows: refusals, then the pre-check (PlanBatch
// for <= MaxBatch, guard-only PlanBatchGuard for larger multi-chunk runs).
func (m Model) startBatch() (Model, tea.Cmd) {
	if why := m.canBatch(); why != "" {
		m.setStatus(statusWarn, "%s", why)
		return m, nil
	}
	if m.picks.ranging {
		m.commitRange()
	}
	seqs := m.pickedSeqs()
	if why := m.markedRefusal(seqs); why != "" {
		m.setStatus(statusWarn, "%s", why)
		return m, nil
	}
	req, maxIndex := m.buildBatchRequest(seqs)
	m.busy = busyState{text: fmt.Sprintf("checking %d message%s of %s", len(seqs), plural(len(seqs)), entityLabel(req.Entity, bus.DeadLetter))}
	m.stack.Push(CtxBusy)
	be, timeout := m.be, m.repairTimeout()
	if len(seqs) > bus.MaxBatch {
		localItems := buildLocalBatchPlanItems(req.Items, localMessageMap(m.messages.all))
		plan := func() tea.Msg {
			ctx, cancel := context.WithTimeout(context.Background(), timeout)
			defer cancel()
			rp, err := call(func() (bus.RepairPlan, error) {
				return be.PlanBatchGuard(ctx, req.Namespace, req.Entity, bus.DeadLetter, maxIndex)
			})
			return batchPlanDoneMsg{req: req, plan: bus.BatchPlan{RepairPlan: rp, Items: localItems}, err: err}
		}
		return m, tea.Batch(plan, m.spin.Tick)
	}
	plan := func() tea.Msg {
		ctx, cancel := context.WithTimeout(context.Background(), timeout)
		defer cancel()
		p, err := call(func() (bus.BatchPlan, error) { return be.PlanBatch(ctx, req) })
		return batchPlanDoneMsg{req: req, plan: p, err: err}
	}
	return m, tea.Batch(plan, m.spin.Tick)
}

func (m Model) markedRefusal(seqs []int64) string {
	var marked []string
	for _, seq := range seqs {
		if mk, ok := m.markOf(seq); ok {
			marked = append(marked, fmt.Sprintf("seq %d is %s", seq, mk.outcome))
		}
	}
	if len(marked) == 0 {
		return ""
	}
	return fmt.Sprintf("%s: resolve it with r or c on its own (space unpicks)", strings.Join(marked, ", "))
}

func (m Model) buildBatchRequest(seqs []int64) (bus.BatchRequest, int) {
	req := bus.BatchRequest{
		Namespace: *m.openNS,
		Entity:    *m.openEntity,
		SubQueue:  bus.DeadLetter,
		Items:     make([]bus.BatchItem, 0, len(seqs)),
	}
	maxIndex := 0
	for _, seq := range seqs {
		idx := m.allIndexBySeq(seq)
		maxIndex = max(maxIndex, idx)
		// The repair consumes each message's Pending Edits.
		req.Items = append(req.Items, bus.BatchItem{SequenceNumber: seq, Index: idx, Edits: m.editsOf(seq).Edits})
	}
	return req, maxIndex
}

func batchOp(req bus.BatchRequest) string {
	return fmt.Sprintf("resubmit %d message%s of %s", len(req.Items), plural(len(req.Items)), entityLabel(req.Entity, bus.DeadLetter))
}

func (m Model) batchPlanDone(msg batchPlanDoneMsg) (Model, tea.Cmd) {
	m.endBusy()
	if msg.err != nil {
		text := repairErrorText(batchOp(msg.req), msg.err, true)
		m.logf(true, "%s", text)
		m.setStatus(statusErr, "%s", text)
		return m, nil
	}
	// Rows the pre-check found gone leave now, as for one message.
	var cmds []tea.Cmd
	ready := msg.req
	ready.Items = nil
	for i, it := range msg.req.Items {
		p := msg.plan.Items[i]
		switch {
		case !p.Found:
			res := bus.RepairResult{Outcome: bus.NotFound, Source: msg.plan.Source, SequenceNumber: it.SequenceNumber,
				Target: msg.plan.Target, Detail: "already gone (nothing locked)"}
			r := msg.req.Item(it)
			m.logOutcome(confirmRepair, r, res)
			m.setPicked(false, it.SequenceNumber)
			cmds = append(cmds, m.outcomeRows(r, res))
		case p.Refused == "":
			ready.Items = append(ready.Items, it)
		default:
			m.setPicked(false, it.SequenceNumber)
			m.logf(true, "resubmit %s seq %d: %s", msg.plan.Source, p.SequenceNumber, p.Refused)
		}
	}
	if len(ready.Items) == 0 {
		m.setStatus(statusWarn, "nothing to resubmit: the picked messages are gone or refused (see log)")
		return m, tea.Batch(cmds...)
	}
	m.confirm = confirmState{kind: confirmBatch, batch: ready, batchPlan: msg.plan, newID: msg.plan.NewIDByDefault}
	m.stack.Push(CtxConfirm)
	return m, tea.Batch(cmds...)
}

// executeBatch starts the confirmed single- or multi-chunk bulk resubmit.
func (m Model) executeBatch(c confirmState) (Model, tea.Cmd) {
	req := c.batch
	req.MessageID = bus.MessageIDKeep
	if c.newID {
		req.MessageID = bus.MessageIDNew
	}
	m.batchRun = batchRunState{
		active:   true,
		req:      req,
		target:   c.batchPlan.Target,
		source:   c.batchPlan.Source,
		chunks:   splitBatchItems(req.Items, bus.MaxBatch),
		logStart: len(m.log),
	}
	m.stack.Push(CtxBusy)
	return m, m.launchBatchChunk()
}

func (m *Model) launchBatchChunk() tea.Cmd {
	raw := m.batchRun.chunks[m.batchRun.chunkIdx]
	items := make([]bus.BatchItem, len(raw))
	for i, it := range raw {
		it.Index = m.allIndexOrKeep(it.SequenceNumber, it.Index)
		items[i] = it
	}
	chunkReq := bus.BatchRequest{
		Namespace: m.batchRun.req.Namespace,
		Entity:    m.batchRun.req.Entity,
		SubQueue:  m.batchRun.req.SubQueue,
		MessageID: m.batchRun.req.MessageID,
		Items:     items,
	}
	m.busy = m.batchRun.busyState()
	// One repair's budget plus a call per message for its send and complete.
	be, timeout := m.be, m.repairTimeout()+time.Duration(len(chunkReq.Items))*m.opts.CallTimeout
	run := func() tea.Msg {
		// As for one message: the outcome must reach the log and the rows.
		defer holdSignals()()
		ctx, cancel := context.WithTimeout(context.Background(), timeout)
		defer cancel()
		res, err := call(func() (bus.BatchResult, error) { return be.RepairBatch(ctx, chunkReq) })
		return batchDoneMsg{req: chunkReq, res: res, err: err}
	}
	return tea.Batch(run, m.spin.Tick)
}

func (m Model) batchDone(msg batchDoneMsg) (Model, tea.Cmd) {
	if !m.batchRun.active {
		var target bus.Target
		if len(msg.res.Items) > 0 {
			target = msg.res.Items[0].Target
		}
		m.batchRun = batchRunState{
			active:   true,
			req:      msg.req,
			target:   target,
			chunks:   [][]bus.BatchItem{msg.req.Items},
			logStart: len(m.log),
		}
	}
	for _, l := range msg.res.Log {
		m.logBusLine(l)
	}
	m.batchRun.abandonErrors += len(msg.res.AbandonErrors)
	if msg.err != nil {
		text := repairErrorText(batchOp(msg.req), msg.err, true)
		m.logf(true, "%s", text)
		m.batchRun.chunkErr = msg.err
		m.batchRun.chunkErrText = text
		m.batchRun.skipped += len(msg.req.Items)
		return m.finishBatchRun(nil)
	}
	cmds := m.applyBatchChunk(msg)
	stop := m.batchRun.stoppedSeq != 0 ||
		m.batchRun.stopAfterChunk ||
		m.quitAfterCall != nil ||
		m.batchRun.chunkIdx+1 >= len(m.batchRun.chunks)
	if !stop {
		m.batchRun.chunkIdx++
		return m, m.launchBatchChunk()
	}
	return m.finishBatchRun(cmds)
}

func (m *Model) applyBatchChunk(msg batchDoneMsg) []tea.Cmd {
	counts := maps.Clone(m.batchRun.counts)
	if counts == nil {
		counts = map[bus.Outcome]int{}
	}
	var cmds []tea.Cmd
	for i, it := range msg.req.Items {
		if i >= len(msg.res.Items) {
			break
		}
		ir := msg.res.Items[i]
		r := msg.req.Item(it)
		if ir.Skipped != "" {
			m.batchRun.skipped++
			m.logf(true, "%s: %s", confirmRepair.op(r), ir.Skipped)
			continue
		}
		if m.batchRun.target.Name == "" && ir.Target.Name != "" {
			m.batchRun.target = ir.Target
		}
		counts[ir.Outcome]++
		m.logOutcome(confirmRepair, r, ir.RepairResult)
		if ir.Outcome == bus.Resubmitted || (ir.Outcome == bus.NotFound && ir.NotFound != bus.NotFoundScan) {
			m.setPicked(false, it.SequenceNumber)
		}
		if ir.Outcome == bus.Resubmitted || ir.Outcome == bus.SendUncertain || ir.Outcome == bus.CleanupPending {
			m.batchRun.changed = true
		}
		if cmd := m.outcomeRows(r, ir.RepairResult); cmd != nil {
			cmds = append(cmds, cmd)
		}
	}
	m.batchRun.counts = counts
	m.batchRun.doneItems += len(msg.req.Items)
	if msg.res.Stopped != 0 {
		m.batchRun.stoppedSeq = msg.res.Stopped
	}
	return cmds
}

func (m Model) finishBatchRun(cmds []tea.Cmd) (Model, tea.Cmd) {
	run := m.batchRun
	unstarted := 0
	for j := run.chunkIdx + 1; j < len(run.chunks); j++ {
		unstarted += len(run.chunks[j])
	}
	if unstarted > 0 {
		run.skipped += unstarted
		m.logf(true, "resubmit %s: %d remaining message%s not attempted", entityLabel(run.req.Entity, bus.DeadLetter), unstarted, plural(unstarted))
	}
	m.endBusy()
	m.batchRun = batchRunState{}
	if run.changed {
		cmds = append(cmds, m.refreshRepairCounts(run.req.Namespace))
	}
	m.status = batchRunStatus(run, unstarted, m.quitAfterCall != nil)
	cmd := m.finishCall(tea.Batch(cmds...), batchRunFailed(run), run.logStart)
	return m, cmd
}

func batchRunStatus(run batchRunState, unstarted int, quitRequested bool) statusLine {
	if run.chunkErr != nil && len(run.chunks) == 1 {
		return statusLine{text: run.chunkErrText, level: statusErr}
	}
	var parts []string
	for _, o := range []bus.Outcome{bus.Resubmitted, bus.NotFound, bus.LockLost, bus.SendFailed, bus.SendUncertain, bus.CleanupPending} {
		if n := run.counts[o]; n > 0 {
			parts = append(parts, fmt.Sprintf("%d %s", n, o))
		}
	}
	if run.skipped > 0 {
		parts = append(parts, fmt.Sprintf("%d not attempted", run.skipped))
	}
	total := len(run.req.Items)
	text := fmt.Sprintf("Resubmit %d → %s %s: %s", total, run.target.Kind, run.target.Name, strings.Join(parts, ", "))
	level := statusOK
	switch {
	case run.chunkErr != nil || run.counts[bus.SendFailed] > 0 || run.counts[bus.CleanupPending] > 0:
		level = statusErr
	case run.counts[bus.Resubmitted] < total:
		level = statusWarn
	}
	switch {
	case run.stoppedSeq != 0:
		hint := "check the target before retrying"
		if run.counts[bus.CleanupPending] > 0 {
			hint = "press c on it to finish cleanup"
		}
		text += fmt.Sprintf(" — stopped at seq %d: %s", run.stoppedSeq, hint)
	case run.chunkErr != nil:
		text += " — stopped on error: " + shortErr(run.chunkErr)
	case run.stopAfterChunk && unstarted > 0:
		text += fmt.Sprintf(" — stopped after chunk %d/%d; remaining items stay picked", run.chunkIdx+1, len(run.chunks))
	case quitRequested && unstarted > 0:
		text += fmt.Sprintf(" — stopped after chunk %d/%d (quit requested)", run.chunkIdx+1, len(run.chunks))
	}
	if run.abandonErrors > 0 {
		text += fmt.Sprintf(" (%d abandon error%s, see log)", run.abandonErrors, plural(run.abandonErrors))
		level = max(level, statusWarn)
	}
	return statusLine{text: text, level: level}
}

func batchRunFailed(run batchRunState) bool {
	if run.chunkErr != nil || run.skipped > 0 {
		return true
	}
	for _, o := range []bus.Outcome{bus.SendFailed, bus.SendUncertain, bus.CleanupPending, bus.LockLost} {
		if run.counts[o] > 0 {
			return true
		}
	}
	return false
}

// batchBlocks is the confirm popup of a bulk resubmit.
func (m Model) batchBlocks(b *confirmBuilder) (title string, footer []seg) {
	c := m.confirm
	p := c.batchPlan
	n := len(c.batch.Items)
	chunks := chunkCount(n, bus.MaxBatch)
	title = fmt.Sprintf("Resubmit %d message%s", n, plural(n))
	b.field("Source", p.Source, statusInfo, false)
	b.field("Target", fmt.Sprintf("%s %s", p.Target.Kind, p.Target.Name), statusInfo, false)
	if chunks > 1 {
		b.field("Chunks", fmt.Sprintf("%d chunks of up to %d", chunks, bus.MaxBatch), statusInfo, false)
	}
	readyMsgs, lines := batchConfirmMessages(c.batch.Items, p.Items)
	if n > confirmPreviewLimit {
		b.field("Reasons", reasonSummary(readyMsgs), statusInfo, false)
	}
	b.cappedList("Messages", lines, confirmPreviewLimit)
	if skipped := batchSkippedLines(p.Items); len(skipped) > 0 {
		b.listStyled("Skipped", skipped, statusWarn)
	}
	b.field("Markers", "removed: "+strings.Join(p.MarkersRemoved, ", "), statusInfo, true)
	batchMessageIDField(b, c, p)
	b.field("Scan", p.ScanCost, statusInfo, true)
	b.gap()
	if chunks > 1 {
		b.note(fmt.Sprintf("runs in %d sequential chunks of up to %d; stops at the first SendUncertain or CleanupPending, or on esc between chunks", chunks, bus.MaxBatch), statusInfo)
	} else {
		b.note("one by one after one scan; stops at the first SendUncertain or CleanupPending, and the rest are not sent", statusInfo)
	}
	for _, w := range p.Warnings {
		b.note(w, statusWarn)
	}
	keep := "new MessageIds"
	if c.newID {
		keep = "keep MessageIds"
	}
	footer = []seg{{"y", stKey}, {fmt.Sprintf(" resubmit %d  ", n), stDim}, {"n", stKey}, {" cancel", stDim},
		{"  ", stDim}, {"m", stKey}, {" " + keep, stDim}}
	return title, footer
}

func batchConfirmMessages(items []bus.BatchItem, planItems []bus.BatchPlanItem) ([]bus.Message, []string) {
	plan := make(map[int64]bus.BatchPlanItem, len(planItems))
	for _, it := range planItems {
		plan[it.SequenceNumber] = it
	}
	msgs := make([]bus.Message, 0, len(items))
	lines := make([]string, 0, len(items))
	for _, it := range items {
		msg := plan[it.SequenceNumber].Message
		msgs = append(msgs, msg)
		line := fmt.Sprintf("seq %d  %s  %s", it.SequenceNumber, msg.MessageID, orDash(msg.DeadLetterReason))
		if e := it.Edits.Count(); e > 0 {
			line += fmt.Sprintf("  (%d edit%s)", e, plural(e))
		}
		lines = append(lines, line)
	}
	return msgs, lines
}

func batchSkippedLines(planItems []bus.BatchPlanItem) []string {
	var skipped []string
	for _, it := range planItems {
		switch {
		case !it.Found:
			skipped = append(skipped, fmt.Sprintf("seq %d already gone", it.SequenceNumber))
		case it.Refused != "":
			skipped = append(skipped, fmt.Sprintf("seq %d %s", it.SequenceNumber, it.Refused))
		}
	}
	return skipped
}

func batchMessageIDField(b *confirmBuilder, c confirmState, p bus.BatchPlan) {
	if c.newID {
		b.field("MessageId", "a new one for each copy", statusInfo, false)
		return
	}
	level := statusInfo
	if p.DuplicateDetection {
		level = statusWarn
	}
	b.field("MessageId", "kept (each copy keeps its original)", level, false)
}
