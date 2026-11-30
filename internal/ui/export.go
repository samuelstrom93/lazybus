package ui

import (
	"os"

	tea "charm.land/bubbletea/v2"

	"github.com/samuelstrom93/lazybus/internal/bus"
	"github.com/samuelstrom93/lazybus/internal/export"
)

type exportDoneMsg struct {
	res export.Result
	err error
}

// startExport handles w on Messages and Main: writes picked rows (committing
// an active v range first) or the message under the cursor to a JSONL file.
// Always exports the original peeked broker messages, never Pending Edits.
func (m Model) startExport() (Model, tea.Cmd) {
	if m.openNS == nil || m.openEntity == nil {
		m.setStatus(statusInfo, "no message selected: nothing to export")
		return m, nil
	}
	if m.picks.ranging {
		m.commitRange()
	}
	msgs := m.exportMessages()
	if len(msgs) == 0 {
		m.setStatus(statusInfo, "no message selected: nothing to export")
		return m, nil
	}
	req := export.Request{
		Dir:       m.opts.ExportDir,
		Namespace: *m.openNS,
		Entity:    *m.openEntity,
		SubQueue:  m.subQueue,
		Messages:  msgs,
		Now:       m.opts.Now(),
	}
	return m, func() tea.Msg {
		res, err := writeExport(req)
		return exportDoneMsg{res: res, err: err}
	}
}

// writeExport resolves the default export directory when req.Dir is empty and
// writes the JSONL file. Shared by manual export (w) and pre-delete backup (D).
func writeExport(req export.Request) (export.Result, error) {
	if req.Dir == "" {
		dir, err := export.DefaultDir(os.Getenv)
		if err != nil {
			return export.Result{}, err
		}
		req.Dir = dir
	}
	return export.Write(req)
}

// exportMessages returns the original peeked messages to export: picked rows
// in list order when any are picked, otherwise the message under the cursor.
func (m Model) exportMessages() []bus.Message {
	seqs := m.pickedSeqs()
	if len(seqs) > 0 {
		picked := make(map[int64]bool, len(seqs))
		for _, seq := range seqs {
			picked[seq] = true
		}
		msgs := make([]bus.Message, 0, len(seqs))
		for _, msg := range m.messages.all {
			if picked[msg.SequenceNumber] {
				msgs = append(msgs, msg)
			}
		}
		return msgs
	}
	msg, ok := m.selectedMessage()
	if !ok {
		return nil
	}
	return []bus.Message{msg}
}

func (m Model) exportDone(msg exportDoneMsg) Model {
	if msg.err != nil {
		text := errText("export", msg.err)
		m.logf(true, "%s", text)
		m.setStatus(statusErr, "%s", text)
		return m
	}
	m.logf(false, "exported %d message%s → %s", msg.res.Count, plural(msg.res.Count), msg.res.Path)
	m.setStatus(statusOK, "exported %d message%s → %s", msg.res.Count, plural(msg.res.Count), msg.res.Path)
	return m
}
