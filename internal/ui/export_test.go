package ui

import (
	"bufio"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"

	tea "charm.land/bubbletea/v2"
	"github.com/charmbracelet/x/ansi"

	"github.com/samuelstrom93/lazybus/internal/bus"
	"github.com/samuelstrom93/lazybus/internal/bus/fake"
	"github.com/samuelstrom93/lazybus/internal/export"
)

func exportTestModel(t *testing.T, be bus.Backend, mutate func(*Options)) (Model, string) {
	t.Helper()
	dir := filepath.Join(t.TempDir(), "exports")
	opts := testOptions()
	opts.ExportDir = dir
	if mutate != nil {
		mutate(&opts)
	}
	m := New(be, opts)
	m = run(t, m, tea.WindowSizeMsg{Width: 120, Height: 30})
	return runCmd(t, m, m.Init()), dir
}

func readExportRecords(t *testing.T, path string) []export.Record {
	t.Helper()
	f, err := os.Open(path)
	if err != nil {
		t.Fatalf("open export %s: %v", path, err)
	}
	defer f.Close()
	var recs []export.Record
	sc := bufio.NewScanner(f)
	for sc.Scan() {
		var rec export.Record
		if err := json.Unmarshal(sc.Bytes(), &rec); err != nil {
			t.Fatalf("unmarshal line %q: %v", sc.Text(), err)
		}
		recs = append(recs, rec)
	}
	if err := sc.Err(); err != nil {
		t.Fatalf("scan export: %v", err)
	}
	return recs
}

func listJSONL(t *testing.T, dir string) []string {
	t.Helper()
	entries, err := os.ReadDir(dir)
	if err != nil {
		t.Fatalf("readdir %s: %v", dir, err)
	}
	var out []string
	for _, e := range entries {
		if strings.HasSuffix(e.Name(), ".jsonl") {
			out = append(out, filepath.Join(dir, e.Name()))
		}
	}
	return out
}

func TestExportSingleFromMessagesAndMain(t *testing.T) {
	for _, tc := range []struct {
		name string
		keys []string
	}{
		{"Messages", []string{"3", "w"}},
		{"Main", []string{"0", "w"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			m, dir := exportTestModel(t, fake.New(), nil)
			wantMsg, ok := m.selectedMessage()
			if !ok {
				t.Fatal("expected initial message")
			}
			m = keysIn(t, m, tc.keys...)
			if !m.stack.AtRoot() {
				t.Fatalf("export opened popup: top %v", m.stack.Top())
			}
			files := listJSONL(t, dir)
			if len(files) != 1 {
				t.Fatalf("got %d files, want 1: %v", len(files), files)
			}
			path := files[0]
			if m.status.level != statusOK || !strings.Contains(m.status.text, "exported 1 message → "+path) {
				t.Fatalf("status = %q (level %v), want exported 1 message → %s", m.status.text, m.status.level, path)
			}
			if !hasLog(m, "exported 1 message → "+path) {
				t.Fatalf("log missing export entry: %+v", m.log)
			}
			// Check dir 0700 and file 0600 modes.
			if di, err := os.Stat(dir); err != nil || di.Mode().Perm() != 0o700 {
				t.Fatalf("dir perm = %v (err %v), want 0700", di.Mode().Perm(), err)
			}
			if fi, err := os.Stat(path); err != nil || fi.Mode().Perm() != 0o600 {
				t.Fatalf("file perm = %v (err %v), want 0600", fi.Mode().Perm(), err)
			}
			recs := readExportRecords(t, path)
			if len(recs) != 1 {
				t.Fatalf("got %d records, want 1", len(recs))
			}
			r := recs[0]
			if r.SchemaVersion != export.SchemaVersion || r.SubQueue != "DLQ" || r.Entity.Path != "invoices" || r.Message.SequenceNumber != wantMsg.SequenceNumber || r.Message.MessageID != wantMsg.MessageID {
				t.Fatalf("unexpected record: %+v", r)
			}
		})
	}
}

func TestExportPickedAndCommitsVRangeInListOrder(t *testing.T) {
	m, dir := exportTestModel(t, fake.New(), nil)
	// Switch to orders (37 DLQ messages), start v range across 3 rows without committing,
	// then press w directly: must commit the range and export all 3 in list order.
	m = keysIn(t, m, "2", "j", "j", "j", "enter", "j", "j", "v", "k", "k", "w")
	if m.picks.ranging {
		t.Fatal("w did not commit active v range")
	}
	if len(m.pickedSeqs()) != 3 {
		t.Fatalf("pickedSeqs after w = %v, want 3 committed picks", m.pickedSeqs())
	}
	files := listJSONL(t, dir)
	if len(files) != 1 {
		t.Fatalf("got %d files, want 1", len(files))
	}
	recs := readExportRecords(t, files[0])
	if len(recs) != 3 {
		t.Fatalf("got %d records, want 3", len(recs))
	}
	if recs[0].Message.SequenceNumber >= recs[1].Message.SequenceNumber || recs[1].Message.SequenceNumber >= recs[2].Message.SequenceNumber {
		t.Fatalf("records not in ascending list order: %d, %d, %d",
			recs[0].Message.SequenceNumber, recs[1].Message.SequenceNumber, recs[2].Message.SequenceNumber)
	}
	if m.status.level != statusOK || !strings.Contains(m.status.text, "exported 3 messages → "+files[0]) {
		t.Fatalf("status = %q (level %v)", m.status.text, m.status.level)
	}
	if !hasLog(m, "exported 3 messages → "+files[0]) {
		t.Fatalf("log missing export entry: %+v", m.log)
	}

	// Exporting again never prunes the earlier file.
	m = keysIn(t, m, "w")
	if got := listJSONL(t, dir); len(got) != 2 {
		t.Fatalf("second export should not prune old files: got %v", got)
	}
}

func TestExportIgnoresPendingEdits(t *testing.T) {
	m, dir := exportTestModel(t, fake.New(), nil)
	orig, _ := m.selectedMessage()
	// Add a Pending Edit (property + body) to the selected DLQ message.
	mk, _ := m.markKeyOf(orig.SequenceNumber)
	subj := "EditedSubject"
	ed := bus.Edits{
		BodyEdited: true,
		Body:       []byte(`{"edited":true}`),
		Subject:    &subj,
		Properties: []bus.PropertyEdit{{Key: "injected", Type: bus.TypeString, Value: "pending"}},
	}
	m.setEdits(mk, ed)

	m = keysIn(t, m, "3", "w")
	files := listJSONL(t, dir)
	if len(files) != 1 {
		t.Fatalf("got %d files, want 1", len(files))
	}
	recs := readExportRecords(t, files[0])
	if len(recs) != 1 {
		t.Fatalf("got %d records, want 1", len(recs))
	}
	got := recs[0].Message
	if got.Body != string(orig.Body) {
		t.Fatalf("exported edited body %q, want original %q", got.Body, string(orig.Body))
	}
	if got.Subject != orig.Subject {
		t.Fatalf("exported edited subject %q, want original %q", got.Subject, orig.Subject)
	}
	for _, p := range got.Properties {
		if p.Key == "injected" {
			t.Fatal("exported Pending Edit property 'injected'")
		}
	}
}

func TestExportAndPickOnActiveTab(t *testing.T) {
	m, dir := exportTestModel(t, fake.New(), nil)
	// Switch to Active tab on invoices (12 active messages).
	m = keysIn(t, m, "3", "tab")
	if m.subQueue != bus.Active || len(m.messages.items) != 12 {
		t.Fatalf("subQueue %v len %d", m.subQueue, len(m.messages.items))
	}

	// A on Active picks all visible loaded rows with accurate status (not "with reason -").
	m = keysIn(t, m, "A")
	if len(m.pickedSeqs()) != 12 {
		t.Fatalf("A on Active picked %d, want 12", len(m.pickedSeqs()))
	}
	if !strings.HasPrefix(m.status.text, "picked 12 loaded rows") || strings.Contains(m.status.text, "reason") {
		t.Fatalf("A on Active status = %q, want 'picked 12 loaded rows...'", m.status.text)
	}
	if !strings.Contains(m.status.text, "more may follow") {
		t.Fatalf("expected more suffix when messages.more is true: %q", m.status.text)
	}

	// w exports all 12 Active messages with subQueue "Active".
	m = keysIn(t, m, "w")
	files := listJSONL(t, dir)
	if len(files) != 1 {
		t.Fatalf("got %d files, want 1", len(files))
	}
	recs := readExportRecords(t, files[0])
	if len(recs) != 12 {
		t.Fatalf("got %d records, want 12", len(recs))
	}
	for i, r := range recs {
		if r.SubQueue != "Active" {
			t.Fatalf("record %d subQueue = %q, want Active", i, r.SubQueue)
		}
	}

	// A again unpicks all visible loaded rows with accurate status.
	m = keysIn(t, m, "A")
	if len(m.pickedSeqs()) != 0 {
		t.Fatalf("A again on Active should unpick: %v", m.pickedSeqs())
	}
	if m.status.text != "unpicked 12 rows" {
		t.Fatalf("unpick status = %q, want 'unpicked 12 rows'", m.status.text)
	}

	// Filter applies to A on Active.
	m = keysIn(t, m, "/", "1", "0", "0", "6", "enter", "A")
	if len(m.pickedSeqs()) != 1 {
		t.Fatalf("filtered A on Active picked %d, want 1", len(m.pickedSeqs()))
	}
	if !strings.HasPrefix(m.status.text, "picked 1 loaded row") || strings.Contains(m.status.text, "rows") {
		t.Fatalf("singular status = %q", m.status.text)
	}
	m = keysIn(t, m, "A")
	if m.status.text != "unpicked 1 row" {
		t.Fatalf("singular unpick status = %q, want 'unpicked 1 row'", m.status.text)
	}
}

func TestExportAndPickInReadOnlyModeRefusesResubmitAndCleanup(t *testing.T) {
	be := fake.New()
	m, dir := exportTestModel(t, be, func(o *Options) { o.ReadOnly = true })

	// Picking (space, v, A) works in --read-only mode.
	m = keysIn(t, m, "3", "space", "j", "space")
	if len(m.pickedSeqs()) != 2 {
		t.Fatalf("read-only picks = %v, want 2", m.pickedSeqs())
	}

	// Export works in --read-only mode.
	m = keysIn(t, m, "w")
	files := listJSONL(t, dir)
	if len(files) != 1 {
		t.Fatalf("read-only export wrote %d files, want 1", len(files))
	}
	if recs := readExportRecords(t, files[0]); len(recs) != 2 {
		t.Fatalf("read-only export wrote %d records, want 2", len(recs))
	}

	// Resubmit (r) and Finish Cleanup (c) remain strictly refused in --read-only even with picks.
	m = keysIn(t, m, "r")
	if !m.stack.AtRoot() || m.status.level != statusWarn || m.status.text != "read-only mode (--read-only): r is disabled" || len(be.Events()) != 0 {
		t.Fatalf("read-only r with picks: top %v status %q events %v", m.stack.Top(), m.status.text, be.Events())
	}
	m = keysIn(t, m, "c")
	if !m.stack.AtRoot() || m.status.level != statusWarn || m.status.text != "read-only mode (--read-only): c is disabled" || len(be.Events()) != 0 {
		t.Fatalf("read-only c with picks: top %v status %q events %v", m.stack.Top(), m.status.text, be.Events())
	}
	// v and A also work in --read-only.
	m = keysIn(t, m, "esc", "v", "j", "v")
	if len(m.pickedSeqs()) != 2 {
		t.Fatalf("read-only v range = %v, want 2", m.pickedSeqs())
	}
	m = keysIn(t, m, "esc", "A")
	if len(m.pickedSeqs()) == 0 {
		t.Fatal("read-only A picked 0 rows")
	}
}

func TestExportDefaultDirUsesXDGStateHome(t *testing.T) {
	xdg := t.TempDir()
	t.Setenv("XDG_STATE_HOME", xdg)
	m := New(fake.New(), testOptions()) // ExportDir empty -> DefaultDir(os.Getenv)
	m = run(t, m, tea.WindowSizeMsg{Width: 120, Height: 30})
	m = runCmd(t, m, m.Init())
	m = keysIn(t, m, "3", "w")
	wantDir := filepath.Join(xdg, "lazybus", "exports")
	files := listJSONL(t, wantDir)
	if len(files) != 1 {
		t.Fatalf("default export dir %s has %d files, want 1", wantDir, len(files))
	}
	if m.status.level != statusOK || !strings.Contains(m.status.text, files[0]) {
		t.Fatalf("status = %q (level %v)", m.status.text, m.status.level)
	}
}

func TestExportErrorAndEmptyListAndWrongPanel(t *testing.T) {
	t.Run("write error", func(t *testing.T) {
		blocker := filepath.Join(t.TempDir(), "not-a-dir")
		if err := os.WriteFile(blocker, []byte("x"), 0o600); err != nil {
			t.Fatal(err)
		}
		m, _ := exportTestModel(t, fake.New(), func(o *Options) { o.ExportDir = blocker })
		m = keysIn(t, m, "3", "w")
		if m.status.level != statusErr || !strings.HasPrefix(m.status.text, "export failed:") {
			t.Fatalf("status = %q (level %v), want statusErr", m.status.text, m.status.level)
		}
		if !hasLog(m, "export failed:") {
			t.Fatalf("log missing export error: %+v", m.log)
		}
	})

	t.Run("empty list", func(t *testing.T) {
		m, dir := exportTestModel(t, fake.New(), nil)
		// order-events/shipping has 0 DLQ messages.
		m = keysIn(t, m, "2", "j", "j", "enter", "w")
		if m.status.level != statusInfo || m.status.text != "no message selected: nothing to export" {
			t.Fatalf("status = %q (level %v)", m.status.text, m.status.level)
		}
		if _, err := os.Stat(dir); !os.IsNotExist(err) {
			t.Fatalf("export dir should not be created when nothing to export: err=%v", err)
		}
	})

	t.Run("ignored on Namespaces and Entities", func(t *testing.T) {
		m, dir := exportTestModel(t, fake.New(), nil)
		m = keysIn(t, m, "1", "w", "2", "w")
		if m.status.text != "" {
			t.Fatalf("unexpected status on Namespaces/Entities: %q", m.status.text)
		}
		if _, err := os.Stat(dir); !os.IsNotExist(err) {
			t.Fatalf("w on Namespaces/Entities should not export: err=%v", err)
		}
	})
}

func TestOptionsBarExportAndPickOnActiveAndReadOnly(t *testing.T) {
	bar := func(m Model) string { return ansi.Strip(m.renderOptions()) }

	// Active tab on Messages: shows w export and space pick, hides r resubmit.
	m := keysIn(t, loaded(t), "3", "tab")
	if got := bar(m); !strings.Contains(got, "w export") || !strings.Contains(got, "space pick") || strings.Contains(got, "r resubmit") {
		t.Errorf("Active Messages bar = %q", got)
	}
	// Active tab on Main: shows w export, hides r resubmit.
	m = keysIn(t, m, "0")
	if got := bar(m); !strings.Contains(got, "w export") || strings.Contains(got, "r resubmit") {
		t.Errorf("Active Main bar = %q", got)
	}

	// Read-only mode on Messages DLQ: shows w export, hides r resubmit.
	opts := testOptions()
	opts.ReadOnly = true
	ro := New(fake.New(), opts)
	ro = run(t, ro, tea.WindowSizeMsg{Width: 120, Height: 30})
	ro = runCmd(t, ro, ro.Init())
	ro = keysIn(t, ro, "3")
	if got := bar(ro); !strings.Contains(got, "w export") || strings.Contains(got, "r resubmit") {
		t.Errorf("ReadOnly Messages DLQ bar = %q", got)
	}
	// Read-only mode on Messages Active: shows both w export and space pick, hides r resubmit.
	ro = keysIn(t, ro, "tab")
	if got := bar(ro); !strings.Contains(got, "w export") || !strings.Contains(got, "space pick") || strings.Contains(got, "r resubmit") {
		t.Errorf("ReadOnly Messages Active bar = %q", got)
	}
	// Read-only mode on Main DLQ: shows w export, hides r resubmit.
	ro = keysIn(t, ro, "tab", "0")
	if got := bar(ro); !strings.Contains(got, "w export") || strings.Contains(got, "r resubmit") {
		t.Errorf("ReadOnly Main bar = %q", got)
	}
}

func TestPruneExportsAtStart(t *testing.T) {
	for _, tc := range []struct {
		name  string
		days  int
		prune bool
		left  int
	}{
		{"on", 30, true, 1},
		{"kept forever", 0, true, 2},
		{"demo", 30, false, 2},
	} {
		t.Run(tc.name, func(t *testing.T) {
			m, dir := exportTestModel(t, fake.New(), func(o *Options) {
				o.ExportDays, o.PruneExports = tc.days, tc.prune
				for _, age := range []int{31, 29} {
					at := testNow.AddDate(0, 0, -age)
					res, err := export.Write(export.Request{Dir: o.ExportDir, Entity: bus.Entity{Path: "orders"}, Messages: []bus.Message{{}}, Now: at})
					if err != nil {
						t.Fatal(err)
					}
					if err := os.Chtimes(res.Path, at, at); err != nil {
						t.Fatal(err)
					}
				}
			})
			if got := listJSONL(t, dir); len(got) != tc.left {
				t.Fatalf("left %v, want %d", got, tc.left)
			}
			if got := hasLog(m, "removed 1 export file older than 30 days from "+dir); got != (tc.left == 1) {
				t.Fatalf("removal logged = %v: %+v", got, m.log)
			}
		})
	}
}

func TestPruneExportsFailureIsLogged(t *testing.T) {
	blocker := filepath.Join(t.TempDir(), "not-a-dir")
	if err := os.WriteFile(blocker, []byte("x"), 0o600); err != nil {
		t.Fatal(err)
	}
	m, _ := exportTestModel(t, fake.New(), func(o *Options) {
		o.ExportDir, o.ExportDays, o.PruneExports = blocker, 30, true
	})
	if !hasLog(m, "remove old exports failed:") {
		t.Fatalf("log = %+v", m.log)
	}
}

func TestExportAndBackupSayWhenTheyAreRemoved(t *testing.T) {
	m, _ := deleteTestOrders(t, fake.New(), func(o *Options) { o.ExportDays = 30 })
	m = keysIn(t, m, "w")
	if !strings.HasSuffix(m.status.text, ".jsonl (removed after 30 days)") || !hasLog(m, "export files are removed after 30 days") {
		t.Fatalf("status = %q, log = %+v", m.status.text, m.log)
	}
	m = keysIn(t, m, "D")
	if popup := confirmPopupText(m); !strings.Contains(popup, "writes a .jsonl backup before deleting (removed after 30 days); aborts if backup fails") {
		t.Fatalf("popup = %s", popup)
	}
	m = keysIn(t, m, "y")
	if !strings.Contains(m.status.text, ".jsonl) (removed after 30 days)") {
		t.Fatalf("status = %q", m.status.text)
	}
}
