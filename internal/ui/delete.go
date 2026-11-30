package ui

import (
	"context"
	"fmt"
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

// startDelete handles D on Messages and Main: refusals, selection resolution
// (picked rows in list order, committing an active v range first; otherwise
// the cursor row), batch-cap check, and PlanDelete pre-check under CtxBusy.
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
	if len(seqs) > bus.MaxDeleteBatch {
		m.setStatus(statusWarn, "%d picked: one delete removes at most %d", len(seqs), bus.MaxDeleteBatch)
		return m, nil
	}
	req := bus.DeleteRequest{
		Namespace: *m.openNS,
		Entity:    *m.openEntity,
		SubQueue:  bus.DeadLetter,
		Items:     make([]bus.DeleteItem, 0, len(seqs)),
	}
	for _, seq := range seqs {
		req.Items = append(req.Items, bus.DeleteItem{SequenceNumber: seq, Index: m.allIndexBySeq(seq)})
	}
	m.busy = busyState{text: fmt.Sprintf("checking %d message%s of %s", len(seqs), plural(len(seqs)), entityLabel(req.Entity, bus.DeadLetter))}
	m.stack.Push(CtxBusy)
	be, timeout := m.be, m.repairTimeout()
	plan := func() tea.Msg {
		ctx, cancel := context.WithTimeout(context.Background(), timeout)
		defer cancel()
		p, err := call(func() (bus.DeletePlan, error) { return be.PlanDelete(ctx, req) })
		return deletePlanDoneMsg{req: req, plan: p, err: err}
	}
	return m, tea.Batch(plan, m.spin.Tick)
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

// executeDelete writes the mandatory upfront .jsonl backup of original broker
// messages before calling DeleteBatch. If backup writing fails, it aborts with
// zero broker delete calls.
func (m Model) executeDelete(c confirmState) (Model, tea.Cmd) {
	req := c.del
	n := len(req.Items)
	m.busy = busyState{
		text:    fmt.Sprintf("deleting %d message%s of %s", n, plural(n), entityLabel(req.Entity, bus.DeadLetter)),
		changes: true,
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
	be, timeout := m.be, m.repairTimeout()+time.Duration(n)*m.opts.CallTimeout
	run := func() tea.Msg {
		defer holdSignals()()
		backup, err := writeExport(expReq)
		if err != nil {
			return deleteDoneMsg{req: req, backupErr: err}
		}
		ctx, cancel := context.WithTimeout(context.Background(), timeout)
		defer cancel()
		res, err := call(func() (bus.DeleteResult, error) { return be.DeleteBatch(ctx, req) })
		return deleteDoneMsg{req: req, backup: backup, res: res, err: err}
	}
	return m, tea.Batch(run, m.spin.Tick)
}

func (m Model) deleteDone(msg deleteDoneMsg) (Model, tea.Cmd) {
	m.endBusy()
	if msg.backupErr != nil {
		text := fmt.Sprintf("%s aborted: backup failed: %v", deleteOp(msg.req), msg.backupErr)
		m.logf(true, "%s", text)
		m.setStatus(statusErr, "%s", text)
		return m, nil
	}
	if msg.backup.Path != "" {
		m.logf(false, "backup %d message%s → %s", msg.backup.Count, plural(msg.backup.Count), msg.backup.Path)
	}
	for _, l := range msg.res.Log {
		m.logBusLine(l)
	}
	if msg.err != nil {
		text := errText(deleteOp(msg.req), msg.err)
		m.logf(true, "%s", text)
		m.setStatus(statusErr, "%s", text)
		return m, nil
	}
	counts, skipped, cmds := m.applyDeleteItems(msg)
	if counts[bus.Deleted] > 0 {
		cmds = append(cmds, m.refreshRepairCounts(msg.req.Namespace))
	}
	m.status = deleteStatus(msg, counts, skipped)
	return m, tea.Batch(cmds...)
}

func (m *Model) applyDeleteItems(msg deleteDoneMsg) (map[bus.Outcome]int, int, []tea.Cmd) {
	counts := map[bus.Outcome]int{}
	skipped := 0
	var cmds []tea.Cmd
	for i, it := range msg.req.Items {
		if i >= len(msg.res.Items) {
			break
		}
		ir := msg.res.Items[i]
		if ir.Skipped != "" {
			skipped++
			m.logf(true, "delete %s seq %d: %s", msg.res.Source, it.SequenceNumber, ir.Skipped)
			continue
		}
		counts[ir.Outcome]++
		m.logDeleteOutcome(msg.res.Source, ir)
		if cmd := m.deleteOutcomeRow(msg.req, ir); cmd != nil {
			cmds = append(cmds, cmd)
		}
	}
	return counts, skipped, cmds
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

func deleteStatus(msg deleteDoneMsg, counts map[bus.Outcome]int, skipped int) statusLine {
	var parts []string
	for _, o := range []bus.Outcome{bus.Deleted, bus.NotFound, bus.LockLost, bus.CompleteFailed} {
		if n := counts[o]; n > 0 {
			parts = append(parts, fmt.Sprintf("%d %s", n, o))
		}
	}
	if skipped > 0 {
		parts = append(parts, fmt.Sprintf("%d not attempted", skipped))
	}
	n := len(msg.req.Items)
	text := fmt.Sprintf("Delete %d of %s: %s", n, msg.res.Source, strings.Join(parts, ", "))
	level := statusOK
	switch {
	case counts[bus.CompleteFailed] > 0:
		level = statusErr
	case counts[bus.Deleted] < n:
		level = statusWarn
	}
	if msg.res.Stopped != 0 {
		text += fmt.Sprintf(" — stopped at seq %d; remaining items stay picked (D to retry)", msg.res.Stopped)
	}
	if ab := len(msg.res.AbandonErrors); ab > 0 {
		text += fmt.Sprintf(" (%d abandon error%s, see log)", ab, plural(ab))
		level = max(level, statusWarn)
	}
	if msg.backup.Path != "" {
		text += " (backup → " + msg.backup.Path + ")"
	}
	return statusLine{text: text, level: level}
}

// --- confirm popup ---------------------------------------------------------

// deleteBlocks is the confirm popup of D (single or bulk DLQ Delete).
func (m Model) deleteBlocks(b *confirmBuilder) (title string, footer []seg) {
	c := m.confirm
	p := c.delPlan
	n := len(c.del.Items)
	title = fmt.Sprintf("Delete %d message%s", n, plural(n))
	b.field("Source", p.Source, statusInfo, false)
	b.field("Count", fmt.Sprintf("%d message%s", n, plural(n)), statusInfo, false)
	lines := make([]string, 0, len(c.delMsgs))
	for _, msg := range c.delMsgs {
		lines = append(lines, m.deleteMessageLine(msg))
	}
	b.list("Messages", lines)
	var gone []string
	for _, it := range p.Items {
		if !it.Found {
			gone = append(gone, fmt.Sprintf("seq %d already gone", it.SequenceNumber))
		}
	}
	if len(gone) > 0 {
		b.listStyled("Skipped", gone, statusWarn)
	}
	b.field("Backup", "writes a .jsonl backup before deleting; aborts if backup fails", statusInfo, false)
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
