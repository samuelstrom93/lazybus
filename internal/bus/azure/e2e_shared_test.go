//go:build emulator || azure

// Helpers shared by the emulator E2E (-tags emulator) and the real-namespace
// E2E (-tags azure).
package azure_test

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"testing"
	"time"

	tea "charm.land/bubbletea/v2"
	"github.com/Azure/go-amqp"
	"github.com/charmbracelet/x/ansi"

	"github.com/samuelstrom93/lazybus/internal/bus"
	"github.com/samuelstrom93/lazybus/internal/bus/azure"
	"github.com/samuelstrom93/lazybus/internal/export"
	"github.com/samuelstrom93/lazybus/internal/seed"
	"github.com/samuelstrom93/lazybus/internal/ui"
)

// opTimeout bounds each broker operation; the emulator can stall for
// seconds when it throttles (S−1).
const opTimeout = 30 * time.Second

// expect is the bus type and value a seeded property value reads back as.
func expect(v any) (bus.PropertyType, any) {
	switch v := v.(type) {
	case string:
		return bus.TypeString, v
	case int32:
		return bus.TypeInt, v
	case int64:
		return bus.TypeLong, v
	case float64:
		return bus.TypeDouble, v
	case bool:
		return bus.TypeBool, v
	case amqp.UUID:
		return bus.TypeGUID, v.String()
	case time.Time:
		return bus.TypeDateTime, v
	}
	panic("unexpected seed property type")
}

// repairTimeout bounds one repair: pre-check, guards, scan, send, complete.
const repairTimeout = 2 * opTimeout

// peekAll peeks every message of ent's sub-queue, page by page. The
// emulator has no runtime counts, so this is how the E2E counts.
func peekAll(t *testing.T, b *azure.Backend, ns bus.Namespace, ent bus.Entity, sub bus.SubQueue) []bus.Message {
	t.Helper()
	var out []bus.Message
	from := int64(0)
	for {
		ctx, cancel := context.WithTimeout(context.Background(), opTimeout)
		page, err := b.Peek(ctx, bus.PeekRequest{Namespace: ns, Entity: ent, SubQueue: sub, FromSequence: from})
		cancel()
		if err != nil {
			t.Fatalf("peek %s %v: %v", ent.Path, sub, err)
		}
		if len(page) == 0 {
			return out
		}
		out = append(out, page...)
		from = page[len(page)-1].SequenceNumber + 1
	}
}

func repairReq(ns bus.Namespace, ent bus.Entity, seq int64) bus.RepairRequest {
	return bus.RepairRequest{Namespace: ns, Entity: ent, SubQueue: bus.DeadLetter, SequenceNumber: seq}
}

func plan(t *testing.T, b *azure.Backend, r bus.RepairRequest) bus.RepairPlan {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), opTimeout)
	defer cancel()
	p, err := b.PlanRepair(ctx, r)
	if err != nil {
		t.Fatalf("plan %s seq %d: %v", r.Entity.Path, r.SequenceNumber, err)
	}
	if !p.Found {
		t.Fatalf("plan %s seq %d: pre-check did not find it", r.Entity.Path, r.SequenceNumber)
	}
	return p
}

func doRepair(t *testing.T, b *azure.Backend, r bus.RepairRequest) bus.RepairResult {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), repairTimeout)
	defer cancel()
	res, err := b.Repair(ctx, r)
	for _, l := range res.Log {
		t.Logf("log: %s", l.Text)
	}
	if err != nil {
		t.Fatalf("repair %s seq %d: %v", r.Entity.Path, r.SequenceNumber, err)
	}
	if res.Outcome != bus.Resubmitted || len(res.AbandonErrors) != 0 {
		t.Fatalf("repair %s seq %d: %v (%s), abandon errors %v", r.Entity.Path, r.SequenceNumber, res.Outcome, res.Detail, res.AbandonErrors)
	}
	return res
}

// checkCopy compares a resubmitted copy with the seeded message: no
// markers, same body and fields, property types kept.
func checkCopy(t *testing.T, got bus.Message, want seed.Message, messageID string) {
	t.Helper()
	if got.MessageID != messageID || string(got.Body) != string(want.Body) || got.Subject != want.Subject ||
		got.ContentType != want.ContentType || got.CorrelationID != want.CorrelationID {
		t.Errorf("copy = %s %q %q %q, want %s %q %q %q", got.MessageID, got.Subject, got.ContentType, got.Body,
			messageID, want.Subject, want.ContentType, want.Body)
	}
	if got.DeadLetterReason != "" || got.DeadLetterErrorDescription != "" {
		t.Errorf("copy carries markers %q / %q", got.DeadLetterReason, got.DeadLetterErrorDescription)
	}
	if len(got.Properties) != len(want.Properties) {
		t.Errorf("copy has %d properties, want %d: %+v", len(got.Properties), len(want.Properties), got.Properties)
	}
	for _, p := range got.Properties {
		wv, ok := want.Properties[p.Key]
		if !ok {
			t.Errorf("copy: unexpected property %s", p.Key)
			continue
		}
		wantType, wantVal := expect(wv)
		equal := p.Value == wantVal
		if tv, ok := p.Value.(time.Time); ok {
			equal = tv.Equal(wantVal.(time.Time))
		}
		if p.Type != wantType || !equal {
			t.Errorf("copy: %s = %v %v, want %v %v", p.Key, p.Type, p.Value, wantType, wantVal)
		}
	}
}

func findByID(msgs []bus.Message, id string) (bus.Message, bool) {
	for _, m := range msgs {
		if m.MessageID == id {
			return m, true
		}
	}
	return bus.Message{}, false
}

// checkProps compares the received properties, with their AMQP types,
// against want.
func checkProps(t *testing.T, got []bus.Property, want map[string]bus.Property) {
	t.Helper()
	if len(got) != len(want) {
		t.Errorf("copy has %d properties, want %d: %+v", len(got), len(want), got)
	}
	for _, p := range got {
		w, ok := want[p.Key]
		if !ok {
			t.Errorf("copy: unexpected property %s", p.Key)
			continue
		}
		equal := p.Value == w.Value
		if tv, ok := p.Value.(time.Time); ok {
			equal = tv.Equal(w.Value.(time.Time))
		}
		if p.Type != w.Type || !equal {
			t.Errorf("copy: %s = %v %v (%T), want %v %v", p.Key, p.Type, p.Value, p.Value, w.Type, w.Value)
		}
	}
}

func drive(t *testing.T, m tea.Model, msg tea.Msg) tea.Model {
	t.Helper()
	m, cmd := m.Update(msg)
	return runCmds(m, cmd)
}

// runCmds runs cmd and what follows inline; a batch runs depth first, in
// order (the broker call before the spinner tick).
func runCmds(m tea.Model, cmd tea.Cmd) tea.Model {
	for cmd != nil {
		msg := cmd()
		if batch, ok := msg.(tea.BatchMsg); ok {
			for _, c := range batch {
				m = runCmds(m, c)
			}
			return m
		}
		m, cmd = m.Update(msg)
	}
	return m
}

func key(s string) tea.KeyPressMsg {
	switch s {
	case "enter":
		return tea.KeyPressMsg{Code: tea.KeyEnter}
	case "tab":
		return tea.KeyPressMsg{Code: tea.KeyTab}
	case "space":
		return tea.KeyPressMsg{Code: tea.KeySpace, Text: " "}
	case "right":
		return tea.KeyPressMsg{Code: tea.KeyRight}
	}
	return tea.KeyPressMsg{Code: []rune(s)[0], Text: s}
}

func screen(m tea.Model) string { return ansi.Strip(m.View().Content) }

// checkDeleteUI deletes the second and third message of ent's DLQ with D in
// the UI and checks the backup file, the DLQ and the active side. The DLQ
// must hold exactly the four messages of seeded, in order.
func checkDeleteUI(t *testing.T, b *azure.Backend, ns bus.Namespace, ent bus.Entity, seeded []seed.Message) {
	t.Helper()
	before := peekAll(t, b, ns, ent, bus.DeadLetter)
	if len(before) != 4 || len(seeded) != 4 {
		t.Fatalf("%s/$DLQ has %d messages, %d seeded, want 4", ent.Path, len(before), len(seeded))
	}
	activeBefore := len(peekAll(t, b, ns, ent, bus.Active))

	dir := filepath.Join(t.TempDir(), "exports")
	m := openDLQ(t, b, ns, ent, ui.Options{Location: time.UTC, CallTimeout: opTimeout, ExportDir: dir})
	for _, k := range []string{"3", "j", "space", "j", "space", "D"} {
		m = drive(t, m, key(k))
	}
	// y deletes for real: go on only if the popup names this DLQ and the two
	// picked messages.
	popup := screen(m)
	source := regexp.MustCompile(`Source\s+` + regexp.QuoteMeta(ent.Path+"/$DLQ") + `\s`)
	if !source.MatchString(popup) {
		t.Fatalf("delete popup has another source than %s/$DLQ:\n%s", ent.Path, popup)
	}
	for _, want := range []string{
		"Delete 2 messages",
		fmt.Sprintf("seq %d ", before[1].SequenceNumber), fmt.Sprintf("seq %d ", before[2].SequenceNumber),
	} {
		if !strings.Contains(popup, want) {
			t.Fatalf("delete popup lacks %q:\n%s", want, popup)
		}
	}
	if files, _ := filepath.Glob(filepath.Join(dir, "*")); len(files) != 0 {
		t.Fatalf("backup written before y: %v", files)
	}
	m = drive(t, m, key("y"))
	if s, want := screen(m), fmt.Sprintf("Delete 2 of %s/$DLQ: 2 Deleted", ent.Path); !strings.Contains(s, want) {
		t.Fatalf("status lacks %q:\n%s", want, s)
	}

	checkBackup(t, dir, ns, ent, before[1:3], seeded[1:3])

	after := peekAll(t, b, ns, ent, bus.DeadLetter)
	if len(after) != 2 {
		t.Fatalf("%s/$DLQ: 4 → %d messages, want 2", ent.Path, len(after))
	}
	for i, want := range []bus.Message{before[0], before[3]} {
		if after[i].SequenceNumber != want.SequenceNumber || after[i].DeliveryCount != want.DeliveryCount {
			t.Errorf("message left %d: seq %d, DeliveryCount %d, want %d, %d", i,
				after[i].SequenceNumber, after[i].DeliveryCount, want.SequenceNumber, want.DeliveryCount)
		}
	}
	if n := len(peekAll(t, b, ns, ent, bus.Active)); n != activeBefore {
		t.Errorf("%s: %d → %d active messages after a delete", ent.Path, activeBefore, n)
	}
}

// openDLQ starts the UI on b and opens ent, which shows its DLQ.
func openDLQ(t *testing.T, b *azure.Backend, ns bus.Namespace, ent bus.Entity, opts ui.Options) tea.Model {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), opTimeout)
	ents, err := b.ListEntities(ctx, ns)
	cancel()
	if err != nil {
		t.Fatal(err)
	}
	var m tea.Model = ui.New(b, opts)
	m = drive(t, m, tea.WindowSizeMsg{Width: 130, Height: 40})
	m = runCmds(m, m.Init())
	m = drive(t, m, key("2"))
	for _, e := range ents {
		if e.Path == ent.Path && e.Kind == ent.Kind {
			return drive(t, m, key("enter"))
		}
		m = drive(t, m, key("j"))
	}
	t.Fatalf("%s not listed", ent.Path)
	return nil
}

// checkBackup checks that dir holds one backup file with one record per
// deleted message: the broker's sequence numbers and the seeded content.
func checkBackup(t *testing.T, dir string, ns bus.Namespace, ent bus.Entity, deleted []bus.Message, seeded []seed.Message) {
	t.Helper()
	files, err := filepath.Glob(filepath.Join(dir, "*.jsonl"))
	if err != nil || len(files) != 1 {
		t.Fatalf("backup files %v, %v, want one", files, err)
	}
	data, err := os.ReadFile(files[0])
	if err != nil {
		t.Fatal(err)
	}
	dec := json.NewDecoder(bytes.NewReader(data))
	dec.UseNumber() // keeps long values exact
	var recs []export.Record
	for dec.More() {
		var r export.Record
		if err := dec.Decode(&r); err != nil {
			t.Fatalf("backup %s: %v", files[0], err)
		}
		recs = append(recs, r)
	}
	if len(recs) != len(deleted) {
		t.Fatalf("backup has %d records, want %d", len(recs), len(deleted))
	}
	for i, r := range recs {
		if r.Namespace.FQDN != ns.FQDN || r.Entity.Path != ent.Path || r.SubQueue != "DLQ" {
			t.Errorf("backup record %d is from %s %s %s", i, r.Namespace.FQDN, r.Entity.Path, r.SubQueue)
		}
		checkBackupMessage(t, r.Message, deleted[i].SequenceNumber, seeded[i])
	}
}

func checkBackupMessage(t *testing.T, got export.Message, seq int64, want seed.Message) {
	t.Helper()
	if got.SequenceNumber != seq || got.MessageID != want.MessageID {
		t.Errorf("backup has seq %d %s, want %d %s", got.SequenceNumber, got.MessageID, seq, want.MessageID)
	}
	if got.Body != string(want.Body) || got.BodyEncoding != "utf8" {
		t.Errorf("%s: backup body %q (%s), want %q", want.MessageID, got.Body, got.BodyEncoding, want.Body)
	}
	if got.Subject != want.Subject || got.ContentType != want.ContentType || got.CorrelationID != want.CorrelationID {
		t.Errorf("%s: backup has %q %q %q, want %q %q %q", want.MessageID, got.Subject, got.ContentType, got.CorrelationID,
			want.Subject, want.ContentType, want.CorrelationID)
	}
	if got.DeadLetterReason != want.Reason || got.DeadLetterErrorDescription != want.Description {
		t.Errorf("%s: backup markers %q / %q, want %q / %q", want.MessageID, got.DeadLetterReason, got.DeadLetterErrorDescription,
			want.Reason, want.Description)
	}
	if len(got.Properties) != len(want.Properties) {
		t.Errorf("%s: backup has %d properties, want %d", want.MessageID, len(got.Properties), len(want.Properties))
	}
	for _, p := range got.Properties {
		wv, ok := want.Properties[p.Key]
		if !ok {
			t.Errorf("%s: unexpected property %s in the backup", want.MessageID, p.Key)
			continue
		}
		wantType, wantVal := expect(wv)
		text := fmt.Sprint(wantVal)
		if tv, ok := wantVal.(time.Time); ok {
			text = tv.Format(time.RFC3339Nano)
		}
		if p.Type != wantType.String() || fmt.Sprint(p.Value) != text {
			t.Errorf("%s: backup %s = %s %v, want %v %s", want.MessageID, p.Key, p.Type, p.Value, wantType, text)
		}
	}
}
