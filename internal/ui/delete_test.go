package ui

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	tea "charm.land/bubbletea/v2"
	"github.com/charmbracelet/x/ansi"

	"github.com/samuelstrom93/lazybus/internal/bus"
	"github.com/samuelstrom93/lazybus/internal/bus/fake"
	"github.com/samuelstrom93/lazybus/internal/export"
)

func deleteTestOrders(t *testing.T, be bus.Backend, mutate func(*Options)) (Model, string) {
	t.Helper()
	m, dir := exportTestModel(t, be, mutate)
	// Switch from invoices to orders (37 DLQ messages, seq 2..38).
	return keysIn(t, m, "2", "j", "j", "j", "enter"), dir
}

// confirmPopupText returns the normalized plain text of the open confirm popup
// (title, wrapped body lines, and footer) without side-panel interference.
func confirmPopupText(m Model) string {
	title, body, footer, _, _, _ := m.confirmViewport()
	parts := []string{title}
	for _, l := range body {
		parts = append(parts, ansi.Strip(l))
	}
	parts = append(parts, segsText(footer))
	return strings.Join(strings.Fields(strings.Join(parts, " ")), " ")
}

func TestDeleteSingleFromMessagesAndMain(t *testing.T) {
	for _, tc := range []struct {
		name      string
		focusKeys []string
	}{
		{"Messages", nil},
		{"Main", []string{"0"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			be := fake.New()
			m, dir := deleteTestOrders(t, be, nil)
			if len(tc.focusKeys) > 0 {
				m = keysIn(t, m, tc.focusKeys...)
			}
			target, ok := m.selectedMessage()
			if !ok {
				t.Fatal("expected selected message")
			}
			activeBefore := activeCount(m, "orders")

			// Open delete confirm popup.
			m = keysIn(t, m, "D")
			if m.stack.Top() != CtxConfirm || m.confirm.kind != confirmDelete || len(m.confirm.del.Items) != 1 {
				t.Fatalf("top %v kind %v items %d", m.stack.Top(), m.confirm.kind, len(m.confirm.del.Items))
			}
			popup := confirmPopupText(m)
			for _, want := range []string{
				"Delete 1 message",
				"Source orders/$DLQ",
				"Count 1 message",
				fmt.Sprintf("seq %d", target.SequenceNumber),
				target.MessageID,
				target.DeadLetterReason,
				"Backup writes a .jsonl backup before deleting; aborts if backup fails",
				"Scan locks up to",
				"permanent:",
				"y delete 1",
				"n cancel",
			} {
				if !strings.Contains(popup, want) {
					t.Errorf("confirm popup missing %q:\n%s", want, screenText(m))
				}
			}
			for _, forbid := range []string{"MessageId", "Skipped", "()", "unsupported", "SendUncertain", "CleanupPending", "Pending Edits"} {
				if strings.Contains(popup, forbid) {
					t.Errorf("normal delete confirm should not show %q:\n%s", forbid, screenText(m))
				}
			}

			// enter and m do nothing in delete confirm (spec §2).
			m = keysIn(t, m, "enter", "m")
			if m.stack.Top() != CtxConfirm || len(be.Events()) != 0 {
				t.Fatalf("enter/m should not confirm: top %v events %v", m.stack.Top(), be.Events())
			}

			// n cancels cleanly with zero broker calls and zero backup files.
			canceled := keysIn(t, m, "n")
			if !canceled.stack.AtRoot() || !strings.Contains(canceled.status.text, "canceled before execution") || len(be.Events()) != 0 {
				t.Fatalf("n cancel: top %v status %q events %v", canceled.stack.Top(), canceled.status.text, be.Events())
			}
			if _, err := os.Stat(dir); !os.IsNotExist(err) {
				t.Fatalf("backup dir should not exist after cancel: err=%v", err)
			}

			// esc also cancels cleanly.
			canceledEsc := keysIn(t, m, "esc")
			if !canceledEsc.stack.AtRoot() || !strings.Contains(canceledEsc.status.text, "canceled before execution") {
				t.Fatalf("esc cancel: top %v status %q", canceledEsc.stack.Top(), canceledEsc.status.text)
			}

			// y writes backup and deletes from DLQ.
			m = keysIn(t, m, "y")
			if !m.stack.AtRoot() || len(m.messages.items) != 36 || dlqCount(m, "orders") != 36 {
				t.Fatalf("after delete: top %v rows %d dlq %d", m.stack.Top(), len(m.messages.items), dlqCount(m, "orders"))
			}
			// Nothing sent to active queue.
			if got := activeCount(m, "orders"); got != activeBefore {
				t.Fatalf("active count changed from %d to %d", activeBefore, got)
			}
			files := listJSONL(t, dir)
			if len(files) != 1 {
				t.Fatalf("got %d backup files, want 1: %v", len(files), files)
			}
			if di, err := os.Stat(dir); err != nil || di.Mode().Perm() != 0o700 {
				t.Fatalf("dir perm = %v (err %v), want 0700", di.Mode().Perm(), err)
			}
			if fi, err := os.Stat(files[0]); err != nil || fi.Mode().Perm() != 0o600 {
				t.Fatalf("file perm = %v (err %v), want 0600", fi.Mode().Perm(), err)
			}
			recs := readExportRecords(t, files[0])
			if len(recs) != 1 || recs[0].Message.SequenceNumber != target.SequenceNumber || recs[0].Message.MessageID != target.MessageID || recs[0].SubQueue != "DLQ" {
				t.Fatalf("unexpected backup records: %+v", recs)
			}
			if m.status.level != statusOK || !strings.Contains(m.status.text, "Delete 1 of orders/$DLQ: 1 Deleted") || !strings.Contains(m.status.text, files[0]) || strings.Contains(m.status.text, "not attempted") {
				t.Fatalf("status = %q (level %v)", m.status.text, m.status.level)
			}
			wantDelLog := fmt.Sprintf("delete orders/$DLQ seq %d  Deleted", target.SequenceNumber)
			hasExactDelLog := false
			for _, e := range m.log {
				if e.text == wantDelLog {
					hasExactDelLog = true
				}
			}
			if !hasLog(m, "backup 1 message → "+files[0]) || !hasExactDelLog {
				t.Fatalf("log missing exact backup/delete entries (want %q): %+v", wantDelLog, m.log)
			}
		})
	}
}

func TestDeleteBulkPickedAndVRangeInListOrder(t *testing.T) {
	t.Run("uncommitted v range in Messages", func(t *testing.T) {
		be := fake.New()
		m, dir := deleteTestOrders(t, be, nil)
		// Move down 2, start v range upwards so anchor > cursor, press D directly.
		m = keysIn(t, m, "j", "j", "v", "k", "k", "D")
		if m.picks.ranging {
			t.Fatal("D did not commit active v range")
		}
		if m.stack.Top() != CtxConfirm || len(m.confirm.del.Items) != 3 {
			t.Fatalf("top %v items %d", m.stack.Top(), len(m.confirm.del.Items))
		}
		m = keysIn(t, m, "y")
		if len(m.messages.items) != 34 || len(m.pickedSeqs()) != 0 || dlqCount(m, "orders") != 34 {
			t.Fatalf("rows %d picks %v dlq %d", len(m.messages.items), m.pickedSeqs(), dlqCount(m, "orders"))
		}
		files := listJSONL(t, dir)
		if len(files) != 1 {
			t.Fatalf("got %d backup files, want 1", len(files))
		}
		recs := readExportRecords(t, files[0])
		if len(recs) != 3 || recs[0].Message.SequenceNumber >= recs[1].Message.SequenceNumber || recs[1].Message.SequenceNumber >= recs[2].Message.SequenceNumber {
			t.Fatalf("backup records not in ascending list order: %+v", recs)
		}
		if m.status.level != statusOK || !strings.Contains(m.status.text, "Delete 3 of orders/$DLQ: 3 Deleted") {
			t.Fatalf("status = %q (level %v)", m.status.text, m.status.level)
		}
	})

	t.Run("picked rows deleted from Main", func(t *testing.T) {
		be := fake.New()
		m, dir := deleteTestOrders(t, be, nil)
		a := selectedSeq(t, m)
		m = keysIn(t, m, "space", "j", "j")
		b := selectedSeq(t, m)
		m = keysIn(t, m, "space", "0", "D")
		if m.stack.Top() != CtxConfirm || len(m.confirm.del.Items) != 2 ||
			m.confirm.del.Items[0].Index != 0 || m.confirm.del.Items[1].Index != 2 {
			t.Fatalf("confirm items = %+v, want indices [0, 2]", m.confirm.del.Items)
		}
		m = keysIn(t, m, "y")
		if len(m.messages.items) != 35 || len(m.pickedSeqs()) != 0 {
			t.Fatalf("rows %d picks %v", len(m.messages.items), m.pickedSeqs())
		}
		recs := readExportRecords(t, listJSONL(t, dir)[0])
		if len(recs) != 2 || recs[0].Message.SequenceNumber != a || recs[1].Message.SequenceNumber != b {
			t.Fatalf("backed up seqs = %+v, want [%d %d]", recs, a, b)
		}
	})
}

func TestDeleteRefusals(t *testing.T) {
	t.Run("read-only mode Messages and Main", func(t *testing.T) {
		be := fake.New()
		m, dir := deleteTestOrders(t, be, func(o *Options) { o.ReadOnly = true })
		m = keysIn(t, m, "space", "D")
		if !m.stack.AtRoot() || m.status.level != statusWarn || m.status.text != "read-only mode (--read-only): D is disabled" || len(be.Events()) != 0 {
			t.Fatalf("read-only Messages D: top %v status %q level %v events %v", m.stack.Top(), m.status.text, m.status.level, be.Events())
		}
		m = keysIn(t, m, "0", "D")
		if !m.stack.AtRoot() || m.status.level != statusWarn || m.status.text != "read-only mode (--read-only): D is disabled" || len(be.Events()) != 0 {
			t.Fatalf("read-only Main D: top %v status %q level %v events %v", m.stack.Top(), m.status.text, m.status.level, be.Events())
		}
		if _, err := os.Stat(dir); !os.IsNotExist(err) {
			t.Fatalf("backup dir should not be created in read-only: err=%v", err)
		}
	})

	t.Run("Active tab Messages and Main", func(t *testing.T) {
		be := fake.New()
		m, dir := deleteTestOrders(t, be, nil)
		m = keysIn(t, m, "tab", "space", "D")
		if !m.stack.AtRoot() || m.status.level != statusWarn || m.status.text != activeDeleteRefusal || len(be.Events()) != 0 {
			t.Fatalf("Active Messages D: top %v status %q level %v events %v", m.stack.Top(), m.status.text, m.status.level, be.Events())
		}
		m = keysIn(t, m, "0", "D")
		if !m.stack.AtRoot() || m.status.level != statusWarn || m.status.text != activeDeleteRefusal || len(be.Events()) != 0 {
			t.Fatalf("Active Main D: top %v status %q level %v events %v", m.stack.Top(), m.status.text, m.status.level, be.Events())
		}
		if _, err := os.Stat(dir); !os.IsNotExist(err) {
			t.Fatalf("backup dir should not be created on Active: err=%v", err)
		}
	})

	t.Run("exact and over MaxDeleteBatch", func(t *testing.T) {
		be := fake.New(fake.WithDeadLetters("sb-prod-weu", "orders", bus.MaxDeleteBatch+5))
		m, _ := deleteTestOrders(t, be, nil)
		m = keysIn(t, m, "L", "v")
		for range bus.MaxDeleteBatch - 1 {
			m = keysIn(t, m, "j")
		}
		// Exact MaxDeleteBatch (75) opens single-chunk confirm.
		atCap := keysIn(t, m, "D")
		if atCap.stack.Top() != CtxConfirm || len(atCap.confirm.del.Items) != bus.MaxDeleteBatch {
			t.Fatalf("exact cap: top %v items %d, want CtxConfirm with %d", atCap.stack.Top(), len(atCap.confirm.del.Items), bus.MaxDeleteBatch)
		}
		// Over MaxDeleteBatch (76) is now allowed and opens multi-chunk confirm.
		overCap := keysIn(t, m, "j", "D")
		if overCap.stack.Top() != CtxConfirm || len(overCap.confirm.del.Items) != bus.MaxDeleteBatch+1 {
			t.Fatalf("over cap: top %v items %d, want CtxConfirm with %d", overCap.stack.Top(), len(overCap.confirm.del.Items), bus.MaxDeleteBatch+1)
		}
		if text := stripBoxes(overCap.View().Content); !strings.Contains(text, "2 chunks of up to 75") {
			t.Fatalf("over cap confirm lacks chunk note:\n%s", screenText(overCap))
		}
	})

	t.Run("empty list and wrong panel and no open entity", func(t *testing.T) {
		m, dir := exportTestModel(t, fake.New(), nil)
		// order-events/shipping has 0 DLQ messages.
		m = keysIn(t, m, "2", "j", "j", "enter", "D")
		if !m.stack.AtRoot() || m.status.level != statusInfo || m.status.text != "no message selected: nothing to delete" {
			t.Fatalf("empty list D: top %v status %q level %v", m.stack.Top(), m.status.text, m.status.level)
		}
		m = keysIn(t, m, "1", "D", "2", "D")
		if m.status.text != "" {
			t.Fatalf("D on Namespaces/Entities should be ignored: status %q", m.status.text)
		}
		m.openEntity = nil
		if why := m.canDelete(); why != "open an entity first" {
			t.Fatalf("canDelete without open entity = %q", why)
		}
		if _, err := os.Stat(dir); !os.IsNotExist(err) {
			t.Fatalf("backup dir should not be created: err=%v", err)
		}
	})
}

func TestDeleteBackupWrittenBeforeBrokerCallAndIgnoresPendingEdits(t *testing.T) {
	be := fake.New()
	m, dir := deleteTestOrders(t, be, nil)
	orig, _ := m.selectedMessage()
	mk, _ := m.markKeyOf(orig.SequenceNumber)
	editedSubj := "EditedSubject"
	m.setEdits(mk, bus.Edits{
		BodyEdited: true,
		Body:       []byte(`{"edited":"never-backed-up"}`),
		Subject:    &editedSubj,
		Properties: []bus.PropertyEdit{{Key: "pending_only", Type: bus.TypeString, Value: "yes"}},
	})

	m = keysIn(t, m, "D")
	popup := stripBoxes(m.View().Content)
	if !strings.Contains(popup, "3 edits") || !strings.Contains(popup, "Pending Edits: edits will be discarded on delete") {
		t.Fatalf("confirm popup missing Pending Edits note:\n%s", screenText(m))
	}

	// Hook OpReceive (the very first broker call in DeleteBatch's scan) and verify
	// the .jsonl backup file is ALREADY written on disk with original broker content.
	var sawBackupBeforeBroker bool
	var backupRecordsAtBrokerCall []export.Record
	be.SetFault(fake.OpReceive, fake.Fault{Hook: func() {
		if sawBackupBeforeBroker {
			return
		}
		entries, err := os.ReadDir(dir)
		if err != nil {
			return
		}
		for _, e := range entries {
			if strings.HasSuffix(e.Name(), ".jsonl") {
				sawBackupBeforeBroker = true
				backupRecordsAtBrokerCall = readExportRecords(t, filepath.Join(dir, e.Name()))
			}
		}
	}})

	m = keysIn(t, m, "y")
	if !sawBackupBeforeBroker {
		t.Fatal("backup .jsonl file was not written before broker DeleteBatch call")
	}
	if len(backupRecordsAtBrokerCall) != 1 {
		t.Fatalf("backup records = %d, want 1", len(backupRecordsAtBrokerCall))
	}
	got := backupRecordsAtBrokerCall[0].Message
	if got.Body != string(orig.Body) || got.Subject != orig.Subject {
		t.Fatalf("backup wrote Pending Edits: body=%q subject=%q, want body=%q subject=%q",
			got.Body, got.Subject, string(orig.Body), orig.Subject)
	}
	for _, p := range got.Properties {
		if p.Key == "pending_only" {
			t.Fatal("backup included Pending Edits property")
		}
	}
	if m.pendingCount() != 0 {
		t.Fatalf("Pending Edits were not cleared after delete: count=%d", m.pendingCount())
	}
}

func TestDeleteBackupWriteFailureAbortsWithZeroBrokerCalls(t *testing.T) {
	blocker := filepath.Join(t.TempDir(), "not-a-dir")
	if err := os.WriteFile(blocker, []byte("x"), 0o600); err != nil {
		t.Fatal(err)
	}
	be := fake.New()
	m, _ := deleteTestOrders(t, be, func(o *Options) { o.ExportDir = blocker })
	m = keysIn(t, m, "space", "j", "space")
	seqs := m.pickedSeqs()

	m = keysIn(t, m, "D")
	if m.stack.Top() != CtxConfirm {
		t.Fatalf("expected CtxConfirm, got %v", m.stack.Top())
	}
	m = keysIn(t, m, "y")

	if !m.stack.AtRoot() || m.status.level != statusErr || !strings.Contains(m.status.text, "aborted: backup failed:") {
		t.Fatalf("after backup failure: top %v status %q level %v", m.stack.Top(), m.status.text, m.status.level)
	}
	if !hasLog(m, "aborted: backup failed:") {
		t.Fatalf("log missing backup abort entry: %+v", m.log)
	}
	if len(be.Events()) != 0 {
		t.Fatalf("broker delete was called despite backup failure: events=%v", be.Events())
	}
	if len(m.messages.items) != 37 || !slices.Equal(m.pickedSeqs(), seqs) {
		t.Fatalf("rows=%d picks=%v, want 37 rows and picks %v preserved", len(m.messages.items), m.pickedSeqs(), seqs)
	}
}

func TestDeleteWarningsAndCleanupForUnsupportedAndMarkedRows(t *testing.T) {
	be := fake.New()
	m, dir := deleteTestOrders(t, be, nil)
	m = keysIn(t, m, "v", "j", "j", "v")
	seqs := m.pickedSeqs()
	if len(seqs) != 3 {
		t.Fatalf("picked %v, want 3", seqs)
	}

	// Row 0: Unsupported; Row 1: SendUncertain; Row 2: CleanupPending.
	be.SetUnsupported("sb-prod-weu", "orders", bus.KindQueue, seqs[0], "AmqpValue body")
	mk1, _ := m.markKeyOf(seqs[1])
	m.setMark(mk1, rowMark{outcome: bus.SendUncertain, source: "orders/$DLQ", target: bus.Target{Kind: bus.TargetQueue, Name: "orders"}, messageID: "ord-1"})
	mk2, _ := m.markKeyOf(seqs[2])
	m.setMark(mk2, rowMark{outcome: bus.CleanupPending, source: "orders/$DLQ", target: bus.Target{Kind: bus.TargetQueue, Name: "orders"}, messageID: "ord-2"})

	m = keysIn(t, m, "D")
	if m.stack.Top() != CtxConfirm || len(m.confirm.del.Items) != 3 {
		t.Fatalf("all 3 rows should be allowed to delete: top %v items %d", m.stack.Top(), len(m.confirm.del.Items))
	}
	popup := confirmPopupText(m)
	for _, want := range []string{
		"AmqpValue body",
		"backup may lack the full body",
		"SendUncertain",
		"may have delivered a copy",
		"CleanupPending",
		"already accepted by the target",
		"(unsupported)",
		"(SendUncerta",
		"(CleanupPending)",
	} {
		if !strings.Contains(popup, want) {
			t.Errorf("confirm popup missing %q:\n%s", want, screenText(m))
		}
	}

	m = keysIn(t, m, "y")
	if len(m.messages.items) != 34 || len(m.pickedSeqs()) != 0 || len(m.marks) != 0 || m.OpenOutcomes() != "" {
		t.Fatalf("after deleting unsupported+marked: rows %d picks %v marks %v", len(m.messages.items), m.pickedSeqs(), m.marks)
	}
	recs := readExportRecords(t, listJSONL(t, dir)[0])
	if len(recs) != 3 || recs[0].Message.Unsupported != "AmqpValue body" {
		t.Fatalf("backup records = %+v", recs)
	}
}

func TestDeletePrecheckAndExecutionNotFound(t *testing.T) {
	t.Run("precheck drops one gone row and confirms rest", func(t *testing.T) {
		be := fake.New()
		m, _ := deleteTestOrders(t, be, nil)
		m = keysIn(t, m, "v", "j", "j", "v")
		seqs := m.pickedSeqs()
		mk0, _ := m.markKeyOf(seqs[0])
		m.setMark(mk0, rowMark{outcome: bus.SendUncertain, source: "orders/$DLQ"})
		m.setEdits(mk0, bus.Edits{BodyEdited: true, Body: []byte("x")})
		removeOutOfBand(t, be, m, seqs[0])

		m = keysIn(t, m, "D")
		if m.stack.Top() != CtxConfirm || len(m.confirm.del.Items) != 2 || len(m.messages.items) != 36 {
			t.Fatalf("top %v items %d rows %d", m.stack.Top(), len(m.confirm.del.Items), len(m.messages.items))
		}
		if _, ok := m.markOf(seqs[0]); ok || m.pendingCount() != 0 {
			t.Fatalf("gone row should clear mark and edits")
		}
		popup := stripBoxes(m.View().Content)
		if !strings.Contains(popup, fmt.Sprintf("seq %d already gone", seqs[0])) {
			t.Fatalf("confirm popup missing skipped gone row:\n%s", screenText(m))
		}
		m = keysIn(t, m, "y")
		if len(m.messages.items) != 34 || len(m.pickedSeqs()) != 0 {
			t.Fatalf("rows %d picks %v", len(m.messages.items), m.pickedSeqs())
		}
	})

	t.Run("precheck finds all gone single and multi", func(t *testing.T) {
		be := fake.New()
		m, _ := deleteTestOrders(t, be, nil)
		seq := selectedSeq(t, m)
		removeOutOfBand(t, be, m, seq)
		m = keysIn(t, m, "D")
		if !m.stack.AtRoot() || m.status.level != statusWarn || !strings.Contains(m.status.text, "already gone") {
			t.Fatalf("single gone: top %v status %q level %v", m.stack.Top(), m.status.text, m.status.level)
		}

		// Two picked rows both gone before D.
		m = keysIn(t, m, "space", "j", "space")
		seqs := m.pickedSeqs()
		removeOutOfBand(t, be, m, seqs[0])
		removeOutOfBand(t, be, m, seqs[1])
		m = keysIn(t, m, "D")
		if !m.stack.AtRoot() || m.status.level != statusWarn || !strings.Contains(m.status.text, "nothing to delete") || len(m.pickedSeqs()) != 0 {
			t.Fatalf("multi gone: top %v status %q picks %v", m.stack.Top(), m.status.text, m.pickedSeqs())
		}
	})

	t.Run("NotFound during DeleteBatch continues and removes gone row", func(t *testing.T) {
		be := fake.New()
		m, _ := deleteTestOrders(t, be, nil)
		m = keysIn(t, m, "space", "j", "space")
		seqs := m.pickedSeqs()
		mk0, _ := m.markKeyOf(seqs[0])
		m.setMark(mk0, rowMark{outcome: bus.CleanupPending, source: "orders/$DLQ"})
		m.setEdits(mk0, bus.Edits{BodyEdited: true, Body: []byte("x")})

		m = keysIn(t, m, "D")
		// Remove seqs[0] out-of-band AFTER confirm opened, BEFORE pressing y.
		removeOutOfBand(t, be, m, seqs[0])
		m = keysIn(t, m, "y")

		if len(m.messages.items) != 35 || len(m.pickedSeqs()) != 0 || len(m.marks) != 0 || m.pendingCount() != 0 {
			t.Fatalf("after NotFound+Deleted: rows %d picks %v marks %v pending %d",
				len(m.messages.items), m.pickedSeqs(), m.marks, m.pendingCount())
		}
		if m.status.level != statusWarn || !strings.Contains(m.status.text, "1 Deleted, 1 NotFound") {
			t.Fatalf("status = %q (level %v)", m.status.text, m.status.level)
		}
	})

	t.Run("NotFoundScan leaves row in list and keeps picked", func(t *testing.T) {
		be := &stubDeleteBackend{
			Backend: fake.New(),
			deleteFn: func(req bus.DeleteRequest) (bus.DeleteResult, error) {
				return bus.DeleteResult{
					Source: "orders/$DLQ",
					Items: []bus.DeleteItemResult{{
						SequenceNumber: req.Items[0].SequenceNumber,
						Outcome:        bus.NotFound,
						NotFound:       bus.NotFoundScan,
						Detail:         "scan limit reached",
					}},
				}, nil
			},
		}
		m, _ := deleteTestOrders(t, be, nil)
		m = keysIn(t, m, "space")
		seq := m.pickedSeqs()[0]
		m = keysIn(t, m, "D", "y")
		if len(m.messages.items) != 37 || !slices.Equal(m.pickedSeqs(), []int64{seq}) {
			t.Fatalf("NotFoundScan should keep row and pick: rows %d picks %v", len(m.messages.items), m.pickedSeqs())
		}
	})
}

func TestDeleteCompleteFailedAndLockLostKeepPickedAndNoPermanentMark(t *testing.T) {
	t.Run("CompleteFailed stops, keeps failed+skipped picked, no mark, idempotent retry", func(t *testing.T) {
		be := fake.New()
		m, dir := deleteTestOrders(t, be, nil)
		m = keysIn(t, m, "v", "j", "j", "v")
		seqs := m.pickedSeqs()
		be.SetFault(fake.OpComplete, fake.Fault{Err: errors.New("link detached"), Seq: seqs[1]})

		m = keysIn(t, m, "D", "y")
		// seqs[0] Deleted -> removed and unpicked; seqs[1] CompleteFailed & seqs[2] Skipped -> kept in list and picked.
		if len(m.messages.items) != 36 {
			t.Fatalf("rows = %d, want 36", len(m.messages.items))
		}
		if got := m.pickedSeqs(); !slices.Equal(got, seqs[1:]) {
			t.Fatalf("picked = %v, want %v (failed + skipped stay picked)", got, seqs[1:])
		}
		if len(m.marks) != 0 {
			t.Fatalf("CompleteFailed must NOT add any permanent row mark: %+v", m.marks)
		}
		if m.status.level != statusErr ||
			!strings.Contains(m.status.text, "1 Deleted, 1 CompleteFailed, 1 not attempted") ||
			!strings.Contains(m.status.text, fmt.Sprintf("stopped at seq %d", seqs[1])) {
			t.Fatalf("status = %q (level %v)", m.status.text, m.status.level)
		}
		if !hasLog(m, "CompleteFailed: link detached") || !hasLog(m, "not attempted") {
			t.Fatalf("log missing CompleteFailed detail/skipped: %+v", m.log)
		}

		// Zero deleted items (failure on first item) must NOT trigger an entity count refresh.
		reads := 0
		be.SetFault(fake.OpEntities, fake.Fault{Hook: func() { reads++ }})
		be.SetFault(fake.OpComplete, fake.Fault{Err: errors.New("still detached"), Seq: seqs[1]})
		m = keysIn(t, m, "D", "y")
		if reads != 0 {
			t.Fatalf("entity reads = %d when 0 items deleted, want 0", reads)
		}

		// Clear fault and press D, y immediately: retries only the remaining picked [seqs[1], seqs[2]].
		be.SetFault(fake.OpComplete, fake.Fault{})
		m = keysIn(t, m, "D", "y")
		if reads != 1 {
			t.Fatalf("entity reads = %d after successful delete, want 1", reads)
		}
		if len(m.messages.items) != 34 || len(m.pickedSeqs()) != 0 || dlqCount(m, "orders") != 34 {
			t.Fatalf("after retry: rows %d picks %v dlq %d", len(m.messages.items), m.pickedSeqs(), dlqCount(m, "orders"))
		}
		if len(listJSONL(t, dir)) != 3 {
			t.Fatalf("retries should write their own backup files without pruning earlier ones: %v", listJSONL(t, dir))
		}
	})

	t.Run("LockLost stops, keeps failed+skipped picked, no mark", func(t *testing.T) {
		be := fake.New()
		m, _ := deleteTestOrders(t, be, nil)
		m = keysIn(t, m, "v", "j", "j", "v")
		seqs := m.pickedSeqs()
		be.SetFault(fake.OpComplete, fake.Fault{
			Err: &bus.Error{Kind: bus.ErrLockLost, Msg: "lock lost"},
			Seq: seqs[1],
		})

		m = keysIn(t, m, "D", "y")
		if len(m.messages.items) != 36 {
			t.Fatalf("rows = %d, want 36", len(m.messages.items))
		}
		if got := m.pickedSeqs(); !slices.Equal(got, seqs[1:]) {
			t.Fatalf("picked = %v, want %v", got, seqs[1:])
		}
		if len(m.marks) != 0 {
			t.Fatalf("LockLost must NOT add any permanent row mark: %+v", m.marks)
		}
		if m.status.level != statusWarn ||
			!strings.Contains(m.status.text, "1 Deleted, 1 LockLost, 1 not attempted") ||
			!strings.Contains(m.status.text, fmt.Sprintf("stopped at seq %d", seqs[1])) {
			t.Fatalf("status = %q (level %v)", m.status.text, m.status.level)
		}
		if !hasLog(m, "LockLost") {
			t.Fatalf("log missing LockLost: %+v", m.log)
		}
	})

	t.Run("broker errors and abandon errors", func(t *testing.T) {
		be := fake.New()
		m, _ := deleteTestOrders(t, be, nil)
		m = keysIn(t, m, "space")
		seqs := m.pickedSeqs()

		// PlanDelete error.
		be.SetFault(fake.OpPeek, fake.Fault{Err: errors.New("peek failed")})
		m = keysIn(t, m, "D")
		if !m.stack.AtRoot() || m.status.level != statusErr || !strings.Contains(m.status.text, "peek failed") || !slices.Equal(m.pickedSeqs(), seqs) {
			t.Fatalf("PlanDelete error: top %v status %q picks %v", m.stack.Top(), m.status.text, m.pickedSeqs())
		}
		be.SetFault(fake.OpPeek, fake.Fault{})

		// DeleteBatch pre-completion error preserves picks and logs backup.
		m = keysIn(t, m, "D")
		be.SetFault(fake.OpReceive, fake.Fault{Err: errors.New("receiver closed")})
		m = keysIn(t, m, "y")
		if !m.stack.AtRoot() || m.status.level != statusErr || !strings.Contains(m.status.text, "receiver closed") || !slices.Equal(m.pickedSeqs(), seqs) {
			t.Fatalf("DeleteBatch error: top %v status %q picks %v", m.stack.Top(), m.status.text, m.pickedSeqs())
		}
		if !hasLog(m, "backup 1 message → ") {
			t.Fatalf("expected backup log even when DeleteBatch errored: %+v", m.log)
		}

		// AbandonErrors suffix in status line.
		be.SetFault(fake.OpReceive, fake.Fault{})
		be.SetFault(fake.OpAbandon, fake.Fault{Err: errors.New("abandon failed")})
		m = keysIn(t, m, "j", "space")                    // pick 2nd row too so seq 1..N scan abandons or stops
		m = keysIn(t, m, "g", "space", "j", "j", "space") // pick row 3 so rows 0,1 are scanned & abandoned
		m = keysIn(t, m, "D", "y")
		if !strings.Contains(m.status.text, "abandon error") || m.status.level < statusWarn {
			t.Fatalf("expected abandon error note in status: %q (level %v)", m.status.text, m.status.level)
		}
	})
}

func TestDeleteExitReportAfterDeferredQuit(t *testing.T) {
	blocker := filepath.Join(t.TempDir(), "not-a-dir")
	if err := os.WriteFile(blocker, []byte("x"), 0o600); err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct {
		name      string
		exportDir string
		setup     func(*fake.Backend, []int64)
		want      string
		failed    bool
	}{
		{
			name:   "Deleted",
			want:   "lazybus quit after the call finished: Delete 2 of orders/$DLQ: 2 Deleted",
			failed: false,
		},
		{
			name: "CompleteFailed",
			setup: func(be *fake.Backend, seqs []int64) {
				be.SetFault(fake.OpComplete, fake.Fault{Err: errors.New("link detached"), Seq: seqs[0]})
			},
			want:   "lazybus quit after the call finished: Delete 2 of orders/$DLQ: 1 CompleteFailed, 1 not attempted",
			failed: true,
		},
		{
			name: "LockLost",
			setup: func(be *fake.Backend, _ []int64) {
				be.SetLockDuration(5 * time.Second)
			},
			want:   "lazybus quit after the call finished: Delete 2 of orders/$DLQ: 1 LockLost, 1 not attempted",
			failed: true,
		},
		{
			name: "BrokerError",
			setup: func(be *fake.Backend, _ []int64) {
				be.SetFault(fake.OpReceive, fake.Fault{Err: errors.New("receiver failed")})
			},
			want:   "lazybus quit after the call finished: delete 2 messages of orders/$DLQ failed: receiver failed",
			failed: true,
		},
		{
			name:      "BackupError",
			exportDir: blocker,
			want:      "lazybus quit after the call finished: delete 2 messages of orders/$DLQ aborted: backup failed:",
			failed:    true,
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			be := fake.New()
			m, _ := deleteTestOrders(t, be, func(o *Options) {
				if tc.exportDir != "" {
					o.ExportDir = tc.exportDir
				}
			})
			m = keysIn(t, m, "space", "j", "space")
			seqs := m.pickedSeqs()
			m = keysIn(t, m, "D")
			if tc.setup != nil {
				tc.setup(be, seqs)
			}
			next, cmd := m.Update(press("y"))
			m = next.(Model)
			if !m.callRunning() {
				t.Fatal("expected callRunning() == true during executeDelete")
			}
			m = run(t, m, Filter(m, tea.QuitMsg{}))
			next, quit := m.Update(cmd().(tea.BatchMsg)[0]())
			if quit == nil || quit() != (tea.QuitMsg{}) {
				t.Fatal("no quit after delete finished")
			}
			text, failed := next.(Model).ExitReport()
			if !strings.HasPrefix(text, tc.want) || !strings.Contains(text, "\n  ") {
				t.Errorf("report:\n%s\nwant prefix %q and log lines", text, tc.want)
			}
			if failed != tc.failed {
				t.Errorf("failed = %v, want %v", failed, tc.failed)
			}
		})
	}

	// Verify deleteFailed directly for Skipped-only and NotFound-only cases.
	if !deleteFailed(deleteDoneMsg{res: bus.DeleteResult{Items: []bus.DeleteItemResult{{Skipped: "stopped"}}}}) {
		t.Error("deleteFailed should be true when an item is Skipped")
	}
	if deleteFailed(deleteDoneMsg{res: bus.DeleteResult{Items: []bus.DeleteItemResult{{Outcome: bus.NotFound}}}}) {
		t.Error("deleteFailed should be false for NotFound")
	}
}

func TestDeleteOptionsBarAndHelpMenu(t *testing.T) {
	bar := func(m Model) string { return ansi.Strip(m.renderOptions()) }

	// DLQ Messages & Main show D delete.
	m := keysIn(t, loaded(t), "3")
	if got := bar(m); !strings.Contains(got, "D delete") {
		t.Errorf("DLQ Messages bar missing D delete: %q", got)
	}
	// CleanupPending and SendUncertain rows still show D delete.
	seq := selectedSeq(t, m)
	mk, _ := m.markKeyOf(seq)
	m.setMark(mk, rowMark{outcome: bus.CleanupPending, source: "invoices/$DLQ"})
	if got := bar(m); !strings.Contains(got, "D delete") {
		t.Errorf("CleanupPending Messages bar missing D delete: %q", got)
	}
	m.clearMark(mk)

	m = keysIn(t, m, "0")
	if got := bar(m); !strings.Contains(got, "D delete") {
		t.Errorf("DLQ Main bar missing D delete: %q", got)
	}

	// Active tab hides D delete in both Messages and Main.
	m = keysIn(t, m, "3", "tab")
	if got := bar(m); strings.Contains(got, "D delete") {
		t.Errorf("Active Messages bar should hide D delete: %q", got)
	}
	m = keysIn(t, m, "0")
	if got := bar(m); strings.Contains(got, "D delete") {
		t.Errorf("Active Main bar should hide D delete: %q", got)
	}

	// Read-only mode hides D delete in both Messages and Main.
	opts := testOptions()
	opts.ReadOnly = true
	ro := New(fake.New(), opts)
	ro = run(t, ro, tea.WindowSizeMsg{Width: 120, Height: 30})
	ro = runCmd(t, ro, ro.Init())
	if got := bar(keysIn(t, ro, "3")); strings.Contains(got, "D delete") {
		t.Errorf("ReadOnly Messages bar should hide D delete: %q", got)
	}
	if got := bar(keysIn(t, ro, "0")); strings.Contains(got, "D delete") {
		t.Errorf("ReadOnly Main bar should hide D delete: %q", got)
	}

	// Empty DLQ hides D delete.
	empty := keysIn(t, loaded(t), "2", "j", "j", "enter")
	if got := bar(empty); strings.Contains(got, "D delete") {
		t.Errorf("Empty DLQ bar should hide D delete: %q", got)
	}

	// Help menu (?) lists D delete in both Messages and Main.
	for _, focus := range []string{"3", "0"} {
		hm := keysIn(t, loaded(t), focus, "?", "d", "e", "l", "e", "t", "e")
		if s := screenText(hm); !strings.Contains(s, "D        delete") {
			t.Errorf("help menu for focus %s missing 'D delete':\n%s", focus, s)
		}
	}
}

func TestDeleteConfirm80x24ScrollsAndGatesConfirm(t *testing.T) {
	be := fake.New()
	m, _ := deleteTestOrders(t, be, nil)
	m = keysIn(t, m, "v", "j", "j", "v")
	seqs := m.pickedSeqs()
	be.SetUnsupported("sb-prod-weu", "orders", bus.KindQueue, seqs[0], "AmqpValue body")
	mk1, _ := m.markKeyOf(seqs[1])
	m.setMark(mk1, rowMark{outcome: bus.SendUncertain, source: "orders/$DLQ"})
	mk2, _ := m.markKeyOf(seqs[2])
	m.setMark(mk2, rowMark{outcome: bus.CleanupPending, source: "orders/$DLQ"})
	m.setEdits(mk0Of(m, seqs[0]), bus.Edits{BodyEdited: true, Body: []byte("edited")})

	m = keysIn(t, m, "D")
	m = resized(t, m, 80, 24)

	// Mandatory warnings overflow 80x24 -> y is gated until scrolled to bottom.
	s := screenText(m)
	if !strings.Contains(s, "↓ scroll") || strings.Contains(s, "y delete") {
		t.Fatalf("expected scroll gate at 80x24:\n%s", s)
	}
	m = keysIn(t, m, "y")
	if m.stack.Top() != CtxConfirm {
		t.Fatal("y confirmed while warnings were still hidden below the fold")
	}

	m = keysIn(t, m, "G")
	s = screenText(m)
	if !strings.Contains(s, "Pending Edits") || !strings.Contains(s, "y delete 3") {
		t.Fatalf("expected final warning and y delete 3 after G:\n%s", s)
	}
	m = keysIn(t, m, "y")
	if m.stack.Top() != CtxMessages || !strings.Contains(m.status.text, "Delete 3 of orders/$DLQ: 3 Deleted") {
		t.Fatalf("after scroll+y: top %v status %q", m.stack.Top(), m.status.text)
	}
}

func mk0Of(m Model, seq int64) markKey {
	mk, _ := m.markKeyOf(seq)
	return mk
}

type stubDeleteBackend struct {
	*fake.Backend
	deleteFn func(bus.DeleteRequest) (bus.DeleteResult, error)
}

func (s *stubDeleteBackend) DeleteBatch(_ context.Context, req bus.DeleteRequest) (bus.DeleteResult, error) {
	return s.deleteFn(req)
}
