package ui

import (
	"fmt"
	"os"

	tea "charm.land/bubbletea/v2"

	"github.com/samuelstrom93/lazybus/internal/bus"
	"github.com/samuelstrom93/lazybus/internal/export"
)

type exportDoneMsg struct {
	res export.Result
	err error
}

type exportsPrunedMsg struct {
	dir     string
	removed int
	err     error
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
	dir, err := exportDir(req.Dir)
	if err != nil {
		return export.Result{}, err
	}
	req.Dir = dir
	return export.Write(req)
}

func exportDir(dir string) (string, error) {
	if dir != "" {
		return dir, nil
	}
	return export.DefaultDir(os.Getenv)
}

// pruneExports removes the exports and backups older than ExportDays.
func (m Model) pruneExports() tea.Cmd {
	opts := m.opts
	return func() tea.Msg {
		dir, err := exportDir(opts.ExportDir)
		if err != nil {
			return exportsPrunedMsg{err: err}
		}
		n, err := export.Prune(dir, opts.Now(), opts.ExportDays)
		return exportsPrunedMsg{dir: dir, removed: n, err: err}
	}
}

func (m Model) exportsPruned(msg exportsPrunedMsg) Model {
	if msg.removed > 0 {
		m.logf(false, "removed %d export file%s older than %s from %s", msg.removed, plural(msg.removed), m.exportAge(), msg.dir)
	}
	if msg.err != nil {
		m.logf(true, "%s", errText("remove old exports", msg.err))
	}
	return m
}

// logFile logs text, which names the file path. When the file goes is a line of
// its own above it, so the lines that follow push it out first.
func (m *Model) logFile(text, path string) {
	if m.opts.ExportDays > 0 {
		m.logf(false, "export files are removed after %s", m.exportAge())
	}
	m.logf(false, "%s", text)
	m.log[len(m.log)-1].path = path
}

func (m Model) exportAge() string {
	return fmt.Sprintf("%d day%s", m.opts.ExportDays, plural(m.opts.ExportDays))
}

// exportExpiry says when an export or backup is removed; empty when it is kept.
func (m Model) exportExpiry() string {
	if m.opts.ExportDays <= 0 {
		return ""
	}
	return " (removed after " + m.exportAge() + ")"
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
	text := fmt.Sprintf("exported %d message%s → %s", msg.res.Count, plural(msg.res.Count), msg.res.Path)
	m.logFile(text, msg.res.Path)
	m.setStatus(statusOK, "%s%s", text, m.exportExpiry())
	m.status.path = msg.res.Path
	return m
}
