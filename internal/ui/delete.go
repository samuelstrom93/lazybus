package ui

import (
	"context"
	"fmt"
	"maps"
	"strings"
	"time"

	tea "charm.land/bubbletea/v2"

	"github.com/samuelstrom93/lazybus/internal/bus"
	"github.com/samuelstrom93/lazybus/internal/export"
)

// Peek-lock DLQ Delete (D) in the UI: pre-check via bus.BatchDeleter.PlanDelete,
// confirm popup with mandatory .jsonl backup notice and warnings, upfront
// backup of original broker messages before any broker deletion, and per-item
// outcome handling that unpicks removed items while keeping failed/skipped
// items picked for idempotent retry.

const activeDeleteRefusal = "read-only: Active messages can't be deleted"

// Messages returned by delete commands.
type (
	deletePlanDoneMsg struct {
		req  bus.DeleteRequest
		plan bus.DeletePlan
		err  error
	}
	deleteDoneMsg struct {
		req       bus.DeleteRequest
		backup    export.Result
		backupErr error
		res       bus.DeleteResult
		err       error
	}
)

// canDelete reports why D can't run now; empty when it can.
func (m Model) canDelete() string {
	switch {
	case m.opts.ReadOnly:
		return "read-only mode (--read-only): D is disabled"
	case m.subQueue == bus.Active:
		return activeDeleteRefusal
	case m.openNS == nil || m.openEntity == nil:
		return "open an entity first"
	default:
		return ""
	}
}

func deleteOp(req bus.DeleteRequest) string {
	if len(req.Items) == 1 {
		return fmt.Sprintf("delete %s seq %d", entityLabel(req.Entity, bus.DeadLetter), req.Items[0].SequenceNumber)
	}
	return fmt.Sprintf("delete %d messages of %s", len(req.Items), entityLabel(req.Entity, bus.DeadLetter))
}

func deleteItemRepairReq(req bus.DeleteRequest, seq int64) bus.RepairRequest {
	return bus.RepairRequest{
		Namespace:      req.Namespace,
		Entity:         req.Entity,
		SubQueue:       bus.DeadLetter,
		SequenceNumber: seq,
	}
}

func (m Model) allIndexBySeq(seq int64) int {
	for i, msg := range m.messages.all {
		if msg.SequenceNumber == seq {
			return i
		}
	}
	return 0
}

// deleteRunState tracks an active single- or multi-chunk DLQ Delete.
type deleteRunState struct {
	active         bool
	req            bus.DeleteRequest
	source         string
	chunks         [][]bus.DeleteItem
	chunkIdx       int
	doneItems      int
	stopAfterChunk bool
	logStart       int

	backup        export.Result
	backupErr     error
	counts        map[bus.Outcome]int
	skipped       int
	stoppedSeq    int64
	chunkErr      error
	chunkErrText  string
	abandonErrors int
	changed       bool
}

func (r deleteRunState) busyState() busyState {
	if len(r.chunks) > 1 {
		return multiChunkBusy("deleting", len(r.req.Items), r.chunkIdx, len(r.chunks), r.doneItems, r.stopAfterChunk)
	}
	n := len(r.req.Items)
	return busyState{
		text:    fmt.Sprintf("deleting %d message%s of %s", n, plural(n), entityLabel(r.req.Entity, bus.DeadLetter)),
		changes: true,
	}
}

func splitDeleteItems(items []bus.DeleteItem, size int) [][]bus.DeleteItem {
	var chunks [][]bus.DeleteItem
	for i := 0; i < len(items); i += size {
		end := min(i+size, len(items))
		chunks = append(chunks, items[i:end])
	}
	return chunks
}

func buildLocalDeletePlanItems(items []bus.DeleteItem, bySeq map[int64]bus.Message) []bus.DeletePlanItem {
	out := make([]bus.DeletePlanItem, 0, len(items))
	for _, it := range items {
		msg, ok := bySeq[it.SequenceNumber]
		out = append(out, bus.DeletePlanItem{SequenceNumber: it.SequenceNumber, Found: ok, Message: msg})
	}
	return out
}

// startDelete handles D on Messages and Main: refusals, selection resolution
// (picked rows in list order, committing an active v range first; otherwise
// the cursor row), and PlanDelete (<= MaxDeleteBatch) or guard-only
// PlanDeleteGuard (> MaxDeleteBatch) pre-check under CtxBusy.
func (m Model) startDelete() (Model, tea.Cmd) {
	if why := m.canDelete(); why != "" {
		m.setStatus(statusWarn, "%s", why)
		return m, nil
	}
	if m.picks.ranging {
		m.commitRange()
	}
	seqs := m.pickedSeqs()
	if len(seqs) == 0 {
		msg, ok := m.selectedMessage()
		if !ok {
			m.setStatus(statusInfo, "no message selected: nothing to delete")
			return m, nil
		}
		seqs = []int64{msg.SequenceNumber}
	}
	req, maxIndex := m.buildDeleteRequest(seqs)
	m.busy = busyState{text: fmt.Sprintf("checking %d message%s of %s", len(seqs), plural(len(seqs)), entityLabel(req.Entity, bus.DeadLetter))}
	m.stack.Push(CtxBusy)
	be, timeout := m.be, m.repairTimeout()
	if len(seqs) > bus.MaxDeleteBatch {
		localItems := buildLocalDeletePlanItems(req.Items, localMessageMap(m.messages.all))
		plan := func() tea.Msg {
			ctx, cancel := context.WithTimeout(context.Background(), timeout)
			defer cancel()
			p, err := call(func() (bus.DeletePlan, error) {
				return be.PlanDeleteGuard(ctx, req.Namespace, req.Entity, bus.DeadLetter, maxIndex)
			})
			p.Items = localItems
			return deletePlanDoneMsg{req: req, plan: p, err: err}
		}
		return m, tea.Batch(plan, m.spin.Tick)
	}
	plan := func() tea.Msg {
		ctx, cancel := context.WithTimeout(context.Background(), timeout)
		defer cancel()
		p, err := call(func() (bus.DeletePlan, error) { return be.PlanDelete(ctx, req) })
		return deletePlanDoneMsg{req: req, plan: p, err: err}
	}
	return m, tea.Batch(plan, m.spin.Tick)
}

func (m Model) buildDeleteRequest(seqs []int64) (bus.DeleteRequest, int) {
	req := bus.DeleteRequest{
		Namespace: *m.openNS,
		Entity:    *m.openEntity,
		SubQueue:  bus.DeadLetter,
		Items:     make([]bus.DeleteItem, 0, len(seqs)),
	}
	maxIndex := 0
	for _, seq := range seqs {
		idx := m.allIndexBySeq(seq)
		maxIndex = max(maxIndex, idx)
		req.Items = append(req.Items, bus.DeleteItem{SequenceNumber: seq, Index: idx})
	}
	return req, maxIndex
}

func (m Model) deletePlanDone(msg deletePlanDoneMsg) (Model, tea.Cmd) {
	m.endBusy()
	if msg.err != nil {
		text := errText(deleteOp(msg.req), msg.err)
		m.logf(true, "%s", text)
		m.setStatus(statusErr, "%s", text)
		return m, nil
	}
	var cmds []tea.Cmd
	ready := msg.req
	ready.Items = nil
	var msgs []bus.Message
	for i, it := range msg.req.Items {
		p := msg.plan.Items[i]
		if !p.Found {
			m.logLevel(statusInfo, "delete %s seq %d  NotFound: already gone (nothing locked)", msg.plan.Source, it.SequenceNumber)
			m.setPicked(false, it.SequenceNumber)
			cmds = append(cmds, m.removeRow(deleteItemRepairReq(msg.req, it.SequenceNumber)))
			continue
		}
		ready.Items = append(ready.Items, it)
		msgs = append(msgs, p.Message)
	}
	if len(ready.Items) == 0 {
		if len(msg.req.Items) == 1 {
			m.setStatus(statusWarn, "NotFound: %s seq %d already gone (nothing locked)", msg.plan.Source, msg.req.Items[0].SequenceNumber)
		} else {
			m.setStatus(statusWarn, "nothing to delete: the selected messages are already gone (see log)")
		}
		return m, tea.Batch(cmds...)
	}
	m.confirm = confirmState{kind: confirmDelete, del: ready, delPlan: msg.plan, delMsgs: msgs}
	m.stack.Push(CtxConfirm)
	return m, tea.Batch(cmds...)
}

// executeDelete writes ONE mandatory upfront .jsonl backup of ALL selected
// original broker messages before chunk 1 calls DeleteBatch. If backup writing
// fails, it aborts completely with zero broker delete calls.
func (m Model) executeDelete(c confirmState) (Model, tea.Cmd) {
	req := c.del
	m.deleteRun = deleteRunState{
		active:   true,
		req:      req,
		source:   c.delPlan.Source,
		chunks:   splitDeleteItems(req.Items, bus.MaxDeleteBatch),
		logStart: len(m.log),
	}
	m.stack.Push(CtxBusy)
	expReq := export.Request{
		Dir:       m.opts.ExportDir,
		Namespace: req.Namespace,
		Entity:    req.Entity,
		SubQueue:  bus.DeadLetter,
		Messages:  c.delMsgs,
		Now:       m.opts.Now(),
	}
	return m, m.launchDeleteChunk(&expReq)
}

func (m *Model) launchDeleteChunk(expReq *export.Request) tea.Cmd {
	raw := m.deleteRun.chunks[m.deleteRun.chunkIdx]
	items := make([]bus.DeleteItem, len(raw))
	for i, it := range raw {
		it.Index = m.allIndexOrKeep(it.SequenceNumber, it.Index)
		items[i] = it
	}
	chunkReq := bus.DeleteRequest{
		Namespace: m.deleteRun.req.Namespace,
		Entity:    m.deleteRun.req.Entity,
		SubQueue:  m.deleteRun.req.SubQueue,
		Items:     items,
	}
	m.busy = m.deleteRun.busyState()
	be, timeout := m.be, m.repairTimeout()+time.Duration(len(chunkReq.Items))*m.opts.CallTimeout
	run := func() tea.Msg {
		defer holdSignals()()
		var backup export.Result
		if expReq != nil {
			var err error
			backup, err = writeExport(*expReq)
			if err != nil {
				return deleteDoneMsg{req: chunkReq, backupErr: err}
			}
		}
		ctx, cancel := context.WithTimeout(context.Background(), timeout)
		defer cancel()
		res, err := call(func() (bus.DeleteResult, error) { return be.DeleteBatch(ctx, chunkReq) })
		return deleteDoneMsg{req: chunkReq, backup: backup, res: res, err: err}
	}
	return tea.Batch(run, m.spin.Tick)
}

func (m Model) deleteDone(msg deleteDoneMsg) (Model, tea.Cmd) {
	if !m.deleteRun.active {
		m.deleteRun = deleteRunState{
			active:   true,
			req:      msg.req,
			source:   msg.res.Source,
			chunks:   [][]bus.DeleteItem{msg.req.Items},
			logStart: len(m.log),
		}
	}
	if msg.backupErr != nil {
		text := fmt.Sprintf("%s aborted: backup failed: %v", deleteOp(m.deleteRun.req), msg.backupErr)
		m.logf(true, "%s", text)
		m.deleteRun.backupErr = msg.backupErr
		m.deleteRun.chunkErrText = text
		return m.finishDeleteRun(nil)
	}
	if msg.backup.Path != "" {
		m.deleteRun.backup = msg.backup
		m.logf(false, "backup %d message%s → %s", msg.backup.Count, plural(msg.backup.Count), msg.backup.Path)
		m.logExportExpiry()
	}
	if m.deleteRun.source == "" && msg.res.Source != "" {
		m.deleteRun.source = msg.res.Source
	}
	for _, l := range msg.res.Log {
		m.logBusLine(l)
	}
	m.deleteRun.abandonErrors += len(msg.res.AbandonErrors)
	if msg.err != nil {
		text := errText(deleteOp(msg.req), msg.err)
		m.logf(true, "%s", text)
		m.deleteRun.chunkErr = msg.err
		m.deleteRun.chunkErrText = text
		m.deleteRun.skipped += len(msg.req.Items)
		return m.finishDeleteRun(nil)
	}
	cmds := m.applyDeleteChunk(msg)
	stop := m.deleteRun.stoppedSeq != 0 ||
		m.deleteRun.stopAfterChunk ||
		m.quitAfterCall != nil ||
		m.deleteRun.chunkIdx+1 >= len(m.deleteRun.chunks)
	if !stop {
		m.deleteRun.chunkIdx++
		return m, m.launchDeleteChunk(nil)
	}
	return m.finishDeleteRun(cmds)
}

func (m *Model) applyDeleteChunk(msg deleteDoneMsg) []tea.Cmd {
	counts := maps.Clone(m.deleteRun.counts)
	if counts == nil {
		counts = map[bus.Outcome]int{}
	}
	var cmds []tea.Cmd
	for i, it := range msg.req.Items {
		if i >= len(msg.res.Items) {
			break
		}
		ir := msg.res.Items[i]
		if ir.Skipped != "" {
			m.deleteRun.skipped++
			m.logf(true, "delete %s seq %d: %s", msg.res.Source, it.SequenceNumber, ir.Skipped)
			continue
		}
		counts[ir.Outcome]++
		if ir.Outcome == bus.Deleted {
			m.deleteRun.changed = true
		}
		m.logDeleteOutcome(msg.res.Source, ir)
		if cmd := m.deleteOutcomeRow(msg.req, ir); cmd != nil {
			cmds = append(cmds, cmd)
		}
	}
	m.deleteRun.counts = counts
	m.deleteRun.doneItems += len(msg.req.Items)
	if msg.res.Stopped != 0 {
		m.deleteRun.stoppedSeq = msg.res.Stopped
	}
	return cmds
}

func (m Model) finishDeleteRun(cmds []tea.Cmd) (Model, tea.Cmd) {
	run := m.deleteRun
	unstarted := 0
	for j := run.chunkIdx + 1; j < len(run.chunks); j++ {
		unstarted += len(run.chunks[j])
	}
	if unstarted > 0 && run.backupErr == nil {
		run.skipped += unstarted
		m.logf(true, "delete %s: %d remaining message%s not attempted", entityLabel(run.req.Entity, bus.DeadLetter), unstarted, plural(unstarted))
	}
	m.endBusy()
	m.deleteRun = deleteRunState{}
	if run.changed {
		cmds = append(cmds, m.refreshRepairCounts(run.req.Namespace))
	}
	m.status = deleteRunStatus(run, unstarted, m.quitAfterCall != nil, m.exportExpiry())
	cmd := m.finishCall(tea.Batch(cmds...), deleteRunFailed(run), run.logStart)
	return m, cmd
}

func (m *Model) deleteOutcomeRow(req bus.DeleteRequest, ir bus.DeleteItemResult) tea.Cmd {
	switch ir.Outcome {
	case bus.Deleted:
		m.setPicked(false, ir.SequenceNumber)
		return m.removeRow(deleteItemRepairReq(req, ir.SequenceNumber))
	case bus.NotFound:
		if ir.NotFound == bus.NotFoundScan {
			return nil // pre-check saw it; may still be in the DLQ
		}
		m.setPicked(false, ir.SequenceNumber)
		return m.removeRow(deleteItemRepairReq(req, ir.SequenceNumber))
	}
	// CompleteFailed and LockLost: leave row in list, keep picked, no permanent mark.
	return nil
}

func (m *Model) logDeleteOutcome(source string, ir bus.DeleteItemResult) {
	summary := fmt.Sprintf("delete %s seq %d  %s", source, ir.SequenceNumber, ir.Outcome)
	if ir.Detail != "" {
		summary += ": " + ir.Detail
	}
	switch ir.Outcome {
	case bus.Deleted, bus.NotFound:
		m.logLevel(statusInfo, "%s", summary)
	case bus.LockLost:
		m.logLevel(statusWarn, "%s", summary)
	default:
		m.logLevel(statusErr, "%s", summary)
	}
}

func deleteRunStatus(run deleteRunState, unstarted int, quitRequested bool, backupExpiry string) statusLine {
	if run.backupErr != nil || (run.chunkErr != nil && len(run.chunks) == 1) {
		return statusLine{text: run.chunkErrText, level: statusErr}
	}
	var parts []string
	for _, o := range []bus.Outcome{bus.Deleted, bus.NotFound, bus.LockLost, bus.CompleteFailed} {
		if n := run.counts[o]; n > 0 {
			parts = append(parts, fmt.Sprintf("%d %s", n, o))
		}
	}
	if run.skipped > 0 {
		parts = append(parts, fmt.Sprintf("%d not attempted", run.skipped))
	}
	n := len(run.req.Items)
	text := fmt.Sprintf("Delete %d of %s: %s", n, run.source, strings.Join(parts, ", "))
	level := statusOK
	switch {
	case run.chunkErr != nil || run.counts[bus.CompleteFailed] > 0:
		level = statusErr
	case run.counts[bus.Deleted] < n:
		level = statusWarn
	}
	switch {
	case run.stoppedSeq != 0:
		text += fmt.Sprintf(" — stopped at seq %d; remaining items stay picked (D to retry)", run.stoppedSeq)
	case run.chunkErr != nil:
		text += " — stopped on error: " + shortErr(run.chunkErr)
	case run.stopAfterChunk && unstarted > 0:
		text += fmt.Sprintf(" — stopped after chunk %d/%d; remaining items stay picked (D to retry)", run.chunkIdx+1, len(run.chunks))
	case quitRequested && unstarted > 0:
		text += fmt.Sprintf(" — stopped after chunk %d/%d (quit requested)", run.chunkIdx+1, len(run.chunks))
	}
	if run.abandonErrors > 0 {
		text += fmt.Sprintf(" (%d abandon error%s, see log)", run.abandonErrors, plural(run.abandonErrors))
		level = max(level, statusWarn)
	}
	if run.backup.Path != "" {
		text += " (backup → " + run.backup.Path + ")" + backupExpiry
	}
	return statusLine{text: text, level: level}
}

func deleteRunFailed(run deleteRunState) bool {
	if run.backupErr != nil || run.chunkErr != nil || run.skipped > 0 {
		return true
	}
	return run.counts[bus.CompleteFailed] > 0 || run.counts[bus.LockLost] > 0
}

// --- confirm popup ---------------------------------------------------------

// deleteBlocks is the confirm popup of D (single or bulk DLQ Delete).
func (m Model) deleteBlocks(b *confirmBuilder) (title string, footer []seg) {
	c := m.confirm
	p := c.delPlan
	n := len(c.del.Items)
	chunks := chunkCount(n, bus.MaxDeleteBatch)
	title = fmt.Sprintf("Delete %d message%s", n, plural(n))
	b.field("Source", p.Source, statusInfo, false)
	b.field("Count", fmt.Sprintf("%d message%s", n, plural(n)), statusInfo, false)
	if chunks > 1 {
		b.field("Chunks", fmt.Sprintf("%d chunks of up to %d", chunks, bus.MaxDeleteBatch), statusInfo, false)
	}
	if len(c.delMsgs) > confirmPreviewLimit {
		b.field("Reasons", reasonSummary(c.delMsgs), statusInfo, false)
	}
	lines := make([]string, 0, len(c.delMsgs))
	for _, msg := range c.delMsgs {
		lines = append(lines, m.deleteMessageLine(msg))
	}
	b.cappedList("Messages", lines, confirmPreviewLimit)
	var gone []string
	for _, it := range p.Items {
		if !it.Found {
			gone = append(gone, fmt.Sprintf("seq %d already gone", it.SequenceNumber))
		}
	}
	if len(gone) > 0 {
		b.listStyled("Skipped", gone, statusWarn)
	}
	b.field("Backup", "writes a .jsonl backup before deleting"+m.exportExpiry()+"; aborts if backup fails", statusInfo, false)
	b.field("Scan", p.ScanCost, statusInfo, true)
	b.gap()
	for _, w := range p.Warnings {
		b.note(w, statusWarn)
	}
	m.deleteWarningNotes(b, c.delMsgs)
	footer = []seg{{"y", stKey}, {fmt.Sprintf(" delete %d  ", n), stDim}, {"n", stKey}, {" cancel", stDim}}
	return title, footer
}

func (m Model) deleteMessageLine(msg bus.Message) string {
	line := fmt.Sprintf("seq %d  %s  %s", msg.SequenceNumber, msg.MessageID, orDash(msg.DeadLetterReason))
	var tags []string
	if mk, ok := m.markOf(msg.SequenceNumber); ok {
		tags = append(tags, mk.outcome.String())
	}
	if e := m.editsOf(msg.SequenceNumber).Count(); e > 0 {
		tags = append(tags, fmt.Sprintf("%d edit%s", e, plural(e)))
	}
	if msg.Unsupported != "" {
		tags = append(tags, "unsupported")
	}
	if len(tags) > 0 {
		line += "  (" + strings.Join(tags, ", ") + ")"
	}
	return line
}

func (m Model) deleteWarningNotes(b *confirmBuilder, msgs []bus.Message) {
	var unsupported, sendUncertain, cleanupPending, edited int
	var firstUnsupported string
	for _, msg := range msgs {
		if msg.Unsupported != "" {
			if firstUnsupported == "" {
				firstUnsupported = msg.Unsupported
			}
			unsupported++
		}
		if mk, ok := m.markOf(msg.SequenceNumber); ok {
			switch mk.outcome {
			case bus.SendUncertain:
				sendUncertain++
			case bus.CleanupPending:
				cleanupPending++
			}
		}
		if !m.editsOf(msg.SequenceNumber).IsZero() {
			edited++
		}
	}
	if unsupported > 0 {
		b.note(fmt.Sprintf("%d message%s unsupported (%s): .jsonl backup may lack the full body; deletion is still allowed",
			unsupported, plural(unsupported), firstUnsupported), statusWarn)
	}
	if sendUncertain > 0 {
		b.note(fmt.Sprintf("%d message%s marked SendUncertain: an earlier resubmit may have delivered a copy — check the target",
			sendUncertain, plural(sendUncertain)), statusWarn)
	}
	if cleanupPending > 0 {
		b.note(fmt.Sprintf("%d message%s marked CleanupPending: a copy was already accepted by the target; deleting removes the DLQ original",
			cleanupPending, plural(cleanupPending)), statusWarn)
	}
	if edited > 0 {
		b.note(fmt.Sprintf("%d message%s with Pending Edits: edits will be discarded on delete (backup saves original broker message)",
			edited, plural(edited)), statusInfo)
	}
}
