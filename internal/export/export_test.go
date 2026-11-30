package export

import (
	"bytes"
	"encoding/base64"
	"encoding/json"
	"errors"
	"io"
	"math"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/samuelstrom93/lazybus/internal/bus"
)

func TestDefaultDir(t *testing.T) {
	env := map[string]string{"XDG_STATE_HOME": "/var/state"}
	got, err := DefaultDir(func(k string) string { return env[k] })
	if err != nil || got != "/var/state/lazybus/exports" {
		t.Fatalf("absolute XDG_STATE_HOME: got %q, %v", got, err)
	}

	home, err := os.UserHomeDir()
	if err != nil {
		t.Fatalf("UserHomeDir: %v", err)
	}
	wantFallback := filepath.Join(home, ".local", "state", "lazybus", "exports")

	env["XDG_STATE_HOME"] = ""
	got, err = DefaultDir(func(k string) string { return env[k] })
	if err != nil || got != wantFallback {
		t.Fatalf("unset XDG_STATE_HOME: got %q, %v; want %q", got, err, wantFallback)
	}

	env["XDG_STATE_HOME"] = "relative/path"
	got, err = DefaultDir(func(k string) string { return env[k] })
	if err != nil || got != wantFallback {
		t.Fatalf("relative XDG_STATE_HOME: got %q, %v; want %q", got, err, wantFallback)
	}
}

func TestWriteFullRecordAndPermissions(t *testing.T) {
	base := t.TempDir()
	dir := filepath.Join(base, "lazybus", "exports")

	cet := time.FixedZone("CET", 3600)
	enqueued := time.Date(2026, 11, 29, 14, 30, 15, 123456789, cet)
	now := time.Date(2026, 11, 30, 22, 50, 42, 987654321, cet) // 21:50:42 UTC
	propTime := time.Date(2026, 10, 1, 8, 0, 0, 500000000, cet)

	msg := bus.Message{
		SequenceNumber:             42,
		EnqueuedTime:               enqueued,
		Body:                       []byte(`{"orderId":1002,"note":"a < b & c > d"}`),
		MessageID:                  "msg-42",
		CorrelationID:              "corr-9",
		Subject:                    "OrderCreated",
		ContentType:                "application/json",
		SessionID:                  "sess-1",
		PartitionKey:               "pk-1",
		To:                         "billing",
		ReplyTo:                    "replies",
		ReplyToSessionID:           "reply-sess-1",
		TimeToLive:                 14 * 24 * time.Hour,
		DeliveryCount:              3,
		DeadLetterReason:           "SchemaMismatch",
		DeadLetterErrorDescription: "missing field total",
		DeadLetterSource:           "orders-upstream",
		Properties: []bus.Property{
			{Key: "pString", Type: bus.TypeString, Value: "hello"},
			{Key: "pNilString", Type: bus.TypeString, Value: nil},
			{Key: "pInt", Type: bus.TypeInt, Value: int32(-12345)},
			{Key: "pLong", Type: bus.TypeLong, Value: int64(math.MaxInt64)},
			{Key: "pDouble", Type: bus.TypeDouble, Value: 3.14159},
			{Key: "pBool", Type: bus.TypeBool, Value: true},
			{Key: "pGuid", Type: bus.TypeGUID, Value: "6f1c2b9e-4d2a-4c1e-9b7a-000000000001"},
			{Key: "pDateTime", Type: bus.TypeDateTime, Value: propTime},
		},
	}

	req := Request{
		Dir:       dir,
		Namespace: bus.Namespace{FQDN: "sb-prod.servicebus.windows.net", Name: "sb-prod"},
		Entity:    bus.Entity{Path: "order-events/billing", Kind: bus.KindSubscription},
		SubQueue:  bus.DeadLetter,
		Messages:  []bus.Message{msg},
		Now:       now,
	}

	res, err := Write(req)
	if err != nil {
		t.Fatalf("Write: %v", err)
	}
	if res.Count != 1 {
		t.Fatalf("Count = %d, want 1", res.Count)
	}
	wantPath := filepath.Join(dir, "order-events_billing-20261130T215042Z.jsonl")
	if res.Path != wantPath {
		t.Fatalf("Path = %q, want %q", res.Path, wantPath)
	}

	// Verify directory permissions 0700 and file permissions 0600.
	dirInfo, err := os.Stat(dir)
	if err != nil {
		t.Fatalf("stat dir: %v", err)
	}
	if got := dirInfo.Mode().Perm(); got != 0o700 {
		t.Fatalf("dir perm = %o, want 0700", got)
	}
	fileInfo, err := os.Stat(res.Path)
	if err != nil {
		t.Fatalf("stat file: %v", err)
	}
	if got := fileInfo.Mode().Perm(); got != 0o600 {
		t.Fatalf("file perm = %o, want 0600", got)
	}

	// Verify exact JSONL format (single line, trailing newline, no HTML escaping).
	raw, err := os.ReadFile(res.Path)
	if err != nil {
		t.Fatalf("ReadFile: %v", err)
	}
	if !bytes.HasSuffix(raw, []byte("\n")) {
		t.Fatal("missing trailing newline")
	}
	lines := strings.Split(strings.TrimSuffix(string(raw), "\n"), "\n")
	if len(lines) != 1 {
		t.Fatalf("got %d lines, want 1", len(lines))
	}
	if !strings.Contains(lines[0], "a < b & c > d") {
		t.Fatalf("expected unescaped HTML chars in JSON body, got: %s", lines[0])
	}

	// Verify raw JSON map keys and exact timestamp/number formatting.
	rawMap := decodeRawObject(t, lines[0])
	if got := rawMap["exportedAt"]; got != "2026-11-30T21:50:42.987654321Z" {
		t.Fatalf("exportedAt = %v, want UTC RFC3339Nano", got)
	}
	rawMsg := rawMap["message"].(map[string]any)
	if _, exists := rawMsg["unsupported"]; exists {
		t.Fatalf("unsupported key should be omitted when empty, got %v", rawMsg["unsupported"])
	}
	if got := rawMsg["enqueuedTime"]; got != "2026-11-29T13:30:15.123456789Z" {
		t.Fatalf("enqueuedTime = %v, want UTC RFC3339Nano", got)
	}

	// Decode into typed Record using UseNumber for lossless int64 checking.
	rec := decodeRecord(t, lines[0])
	if rec.SchemaVersion != SchemaVersion {
		t.Fatalf("SchemaVersion = %d, want %d", rec.SchemaVersion, SchemaVersion)
	}
	if rec.Namespace != (Namespace{FQDN: "sb-prod.servicebus.windows.net", Name: "sb-prod"}) {
		t.Fatalf("Namespace = %+v", rec.Namespace)
	}
	if rec.Entity != (Entity{Path: "order-events/billing", Kind: "subscription"}) {
		t.Fatalf("Entity = %+v", rec.Entity)
	}
	if rec.SubQueue != "DLQ" {
		t.Fatalf("SubQueue = %q, want DLQ", rec.SubQueue)
	}
	if !rec.ExportedAt.Equal(now) {
		t.Fatalf("ExportedAt = %v, want %v", rec.ExportedAt, now)
	}

	m := rec.Message
	if m.SequenceNumber != 42 ||
		!m.EnqueuedTime.Equal(enqueued) ||
		m.MessageID != "msg-42" ||
		m.CorrelationID != "corr-9" ||
		m.Subject != "OrderCreated" ||
		m.ContentType != "application/json" ||
		m.SessionID != "sess-1" ||
		m.PartitionKey != "pk-1" ||
		m.To != "billing" ||
		m.ReplyTo != "replies" ||
		m.ReplyToSessionID != "reply-sess-1" ||
		m.TimeToLive != "336h0m0s" ||
		m.DeliveryCount != 3 ||
		m.DeadLetterReason != "SchemaMismatch" ||
		m.DeadLetterErrorDescription != "missing field total" ||
		m.DeadLetterSource != "orders-upstream" ||
		m.Unsupported != "" ||
		m.BodyEncoding != BodyEncodingUTF8 ||
		m.Body != string(msg.Body) {
		t.Fatalf("unexpected decoded message: %+v", m)
	}

	wantProps := []Property{
		{Key: "pString", Type: "String", Value: "hello"},
		{Key: "pNilString", Type: "String", Value: nil},
		{Key: "pInt", Type: "Int", Value: json.Number("-12345")},
		{Key: "pLong", Type: "Long", Value: json.Number("9223372036854775807")},
		{Key: "pDouble", Type: "Double", Value: json.Number("3.14159")},
		{Key: "pBool", Type: "Bool", Value: true},
		{Key: "pGuid", Type: "Guid", Value: "6f1c2b9e-4d2a-4c1e-9b7a-000000000001"},
		{Key: "pDateTime", Type: "DateTime", Value: "2026-10-01T07:00:00.5Z"},
	}
	if len(m.Properties) != len(wantProps) {
		t.Fatalf("len(Properties) = %d, want %d", len(m.Properties), len(wantProps))
	}
	for i, want := range wantProps {
		got := m.Properties[i]
		if got != want {
			t.Errorf("property[%d] = %#v, want %#v", i, got, want)
		}
	}

	// Verify no temporary files remain in dir.
	entries, err := os.ReadDir(dir)
	if err != nil {
		t.Fatalf("ReadDir: %v", err)
	}
	if len(entries) != 1 || entries[0].Name() != filepath.Base(res.Path) {
		t.Fatalf("unexpected files in dir: %v", entries)
	}
}

func TestBodyEncodingsEmptyUnsupportedAndSpecialDoubles(t *testing.T) {
	dir := t.TempDir()
	now := time.Date(2026, 11, 30, 12, 0, 0, 0, time.UTC)
	binBody := []byte{0x00, 0xff, 0xfe, 0x80, 0x01, 0x02}

	msgs := []bus.Message{
		{
			SequenceNumber: 1,
			Body:           []byte("plain utf-8 ✓"),
		},
		{
			SequenceNumber: 2,
			Body:           binBody,
			Properties: []bus.Property{
				{Key: "nan", Type: bus.TypeDouble, Value: math.NaN()},
				{Key: "posInf", Type: bus.TypeDouble, Value: math.Inf(1)},
				{Key: "negInf", Type: bus.TypeDouble, Value: math.Inf(-1)},
			},
		},
		{
			SequenceNumber: 3,
			Body:           nil,
		},
		{
			SequenceNumber: 4,
			Body:           []byte{},
			Unsupported:    "AMQP value body, message-id is uuid",
		},
	}

	res, err := Write(Request{
		Dir:       dir,
		Namespace: bus.Namespace{FQDN: "sb.servicebus.windows.net", Name: "sb"},
		Entity:    bus.Entity{Path: "orders", Kind: bus.KindQueue},
		SubQueue:  bus.Active,
		Messages:  msgs,
		Now:       now,
	})
	if err != nil {
		t.Fatalf("Write: %v", err)
	}
	if res.Count != 4 {
		t.Fatalf("Count = %d, want 4", res.Count)
	}

	raw, err := os.ReadFile(res.Path)
	if err != nil {
		t.Fatalf("ReadFile: %v", err)
	}
	lines := strings.Split(strings.TrimSuffix(string(raw), "\n"), "\n")
	if len(lines) != 4 {
		t.Fatalf("got %d lines, want 4", len(lines))
	}

	// Line 0: UTF-8 text, Active sub-queue, queue kind, empty TTL, empty properties as [].
	raw0 := decodeRawObject(t, lines[0])
	rawMsg0 := raw0["message"].(map[string]any)
	props0, ok := rawMsg0["properties"].([]any)
	if !ok || len(props0) != 0 {
		t.Fatalf("nil Properties should marshal as [], got %T %v", rawMsg0["properties"], rawMsg0["properties"])
	}
	rec0 := decodeRecord(t, lines[0])
	if rec0.Entity.Kind != "queue" || rec0.SubQueue != "Active" {
		t.Fatalf("envelope = %+v", rec0)
	}
	if rec0.Message.BodyEncoding != BodyEncodingUTF8 || rec0.Message.Body != "plain utf-8 ✓" {
		t.Fatalf("utf8 body = %q (%q)", rec0.Message.Body, rec0.Message.BodyEncoding)
	}
	if rec0.Message.TimeToLive != "" {
		t.Fatalf("zero TTL = %q, want empty", rec0.Message.TimeToLive)
	}

	// Line 1: binary base64 body + non-finite double properties.
	rec1 := decodeRecord(t, lines[1])
	if rec1.Message.BodyEncoding != BodyEncodingBase64 {
		t.Fatalf("binary encoding = %q, want base64", rec1.Message.BodyEncoding)
	}
	decodedBody, err := base64.StdEncoding.DecodeString(rec1.Message.Body)
	if err != nil || !bytes.Equal(decodedBody, binBody) {
		t.Fatalf("decoded binary body = %x, %v; want %x", decodedBody, err, binBody)
	}
	wantSpecial := []Property{
		{Key: "nan", Type: "Double", Value: "NaN"},
		{Key: "posInf", Type: "Double", Value: "+Inf"},
		{Key: "negInf", Type: "Double", Value: "-Inf"},
	}
	for i, want := range wantSpecial {
		if rec1.Message.Properties[i] != want {
			t.Errorf("special double[%d] = %#v, want %#v", i, rec1.Message.Properties[i], want)
		}
	}

	// Line 2: nil body -> utf8 empty string.
	rec2 := decodeRecord(t, lines[2])
	if rec2.Message.BodyEncoding != BodyEncodingUTF8 || rec2.Message.Body != "" {
		t.Fatalf("nil body = %q (%q)", rec2.Message.Body, rec2.Message.BodyEncoding)
	}

	// Line 3: empty slice body + Unsupported preserved.
	rec3 := decodeRecord(t, lines[3])
	if rec3.Message.BodyEncoding != BodyEncodingUTF8 || rec3.Message.Body != "" {
		t.Fatalf("empty body = %q (%q)", rec3.Message.Body, rec3.Message.BodyEncoding)
	}
	if rec3.Message.Unsupported != "AMQP value body, message-id is uuid" {
		t.Fatalf("Unsupported = %q", rec3.Message.Unsupported)
	}
}

func TestSanitizeEntity(t *testing.T) {
	cases := []struct {
		in   string
		want string
	}{
		{in: "orders", want: "orders"},
		{in: "order-events/billing", want: "order-events_billing"},
		{in: "orders.v2", want: "orders.v2"},
		{in: "a/b/c", want: "a_b_c"},
		{in: "../../etc/passwd", want: "etc_passwd"},
		{in: `sub\..\..\win`, want: "sub_____win"},
		{in: "a..b...c", want: "a_b_.c"},
		{in: ".hidden", want: "hidden"},
		{in: "-leading-dash", want: "leading-dash"},
		{in: "", want: "entity"},
		{in: "...", want: "entity"},
		{in: "///", want: "entity"},
		{in: "my queue: test!\x00\n", want: "my_queue__test___"},
		{in: "åäö/sub", want: "sub"},
		{in: "AZaz09._-", want: "AZaz09._-"},
		{in: strings.Repeat("a", maxEntityLen), want: strings.Repeat("a", maxEntityLen)},
		{in: strings.Repeat("a", maxEntityLen+20), want: strings.Repeat("a", maxEntityLen)},
	}
	dir := t.TempDir()
	now := time.Date(2026, 11, 30, 0, 0, 0, 0, time.UTC)

	for _, tc := range cases {
		got := sanitizeEntity(tc.in)
		if got != tc.want {
			t.Errorf("sanitizeEntity(%q) = %q, want %q", tc.in, got, tc.want)
		}
		if strings.Contains(got, "..") || strings.ContainsAny(got, `/\`) {
			t.Errorf("sanitizeEntity(%q) = %q contains unsafe sequence", tc.in, got)
		}

		subDir := filepath.Join(dir, t.Name(), got)
		res, err := Write(Request{
			Dir:      subDir,
			Entity:   bus.Entity{Path: tc.in, Kind: bus.KindQueue},
			Messages: []bus.Message{{SequenceNumber: 1}},
			Now:      now,
		})
		if err != nil {
			t.Fatalf("Write(%q): %v", tc.in, err)
		}
		if filepath.Dir(res.Path) != subDir {
			t.Fatalf("Write(%q) escaped dir: %q not in %q", tc.in, res.Path, subDir)
		}
	}
}

func TestSameSecondCollisions(t *testing.T) {
	dir := t.TempDir()
	now := time.Date(2026, 11, 30, 21, 50, 42, 0, time.UTC)
	baseReq := Request{
		Dir:      dir,
		Entity:   bus.Entity{Path: "orders", Kind: bus.KindQueue},
		SubQueue: bus.DeadLetter,
		Now:      now,
	}

	wantNames := []string{
		"orders-20261130T215042Z.jsonl",
		"orders-20261130T215042Z-1.jsonl",
		"orders-20261130T215042Z-2.jsonl",
	}
	for i, want := range wantNames {
		req := baseReq
		req.Messages = []bus.Message{{SequenceNumber: int64(i + 1)}}
		res, err := Write(req)
		if err != nil {
			t.Fatalf("Write #%d: %v", i, err)
		}
		if filepath.Base(res.Path) != want {
			t.Fatalf("Write #%d path = %q, want %q", i, filepath.Base(res.Path), want)
		}
	}

	// Verify none of the earlier files were overwritten.
	for i, name := range wantNames {
		raw, err := os.ReadFile(filepath.Join(dir, name))
		if err != nil {
			t.Fatalf("ReadFile %s: %v", name, err)
		}
		rec := decodeRecord(t, strings.TrimSpace(string(raw)))
		if rec.Message.SequenceNumber != int64(i+1) {
			t.Fatalf("%s seq = %d, want %d", name, rec.Message.SequenceNumber, i+1)
		}
	}
}

func TestConcurrentSameSecondCollisions(t *testing.T) {
	dir := t.TempDir()
	now := time.Date(2026, 11, 30, 21, 50, 42, 0, time.UTC)
	const workers = 8

	paths := make([]string, workers)
	errs := make([]error, workers)
	var wg sync.WaitGroup
	for i := range workers {
		wg.Add(1)
		go func() {
			defer wg.Done()
			res, err := Write(Request{
				Dir:      dir,
				Entity:   bus.Entity{Path: "orders", Kind: bus.KindQueue},
				Messages: []bus.Message{{SequenceNumber: int64(i + 1)}},
				Now:      now,
			})
			paths[i] = res.Path
			errs[i] = err
		}()
	}
	wg.Wait()

	seen := map[string]bool{}
	for i := range workers {
		if errs[i] != nil {
			t.Fatalf("worker %d: %v", i, errs[i])
		}
		if seen[paths[i]] {
			t.Fatalf("duplicate path %q", paths[i])
		}
		seen[paths[i]] = true
	}
	entries, err := os.ReadDir(dir)
	if err != nil {
		t.Fatalf("ReadDir: %v", err)
	}
	if len(entries) != workers {
		t.Fatalf("got %d files in dir, want %d", len(entries), workers)
	}
}

func TestWriteDefaultsNowToUTC(t *testing.T) {
	dir := t.TempDir()
	before := time.Now().UTC().Truncate(time.Second)
	res, err := Write(Request{
		Dir:      dir,
		Entity:   bus.Entity{Path: "orders", Kind: bus.KindQueue},
		Messages: []bus.Message{{SequenceNumber: 7}},
	})
	after := time.Now().UTC().Add(time.Second)
	if err != nil {
		t.Fatalf("Write: %v", err)
	}
	raw, err := os.ReadFile(res.Path)
	if err != nil {
		t.Fatalf("ReadFile: %v", err)
	}
	rec := decodeRecord(t, strings.TrimSpace(string(raw)))
	if rec.ExportedAt.Before(before) || rec.ExportedAt.After(after) {
		t.Fatalf("ExportedAt = %v, want between %v and %v", rec.ExportedAt, before, after)
	}
}

func TestEncodeDefaultsNowAndPropagatesError(t *testing.T) {
	var buf bytes.Buffer
	before := time.Now().UTC().Add(-time.Second)
	err := Encode(&buf, Request{
		Entity:   bus.Entity{Path: "orders", Kind: bus.KindQueue},
		Messages: []bus.Message{{SequenceNumber: 1}},
	})
	after := time.Now().UTC().Add(time.Second)
	if err != nil {
		t.Fatalf("Encode: %v", err)
	}
	rec := decodeRecord(t, strings.TrimSpace(buf.String()))
	if rec.ExportedAt.Before(before) || rec.ExportedAt.After(after) {
		t.Fatalf("ExportedAt = %v, want between %v and %v", rec.ExportedAt, before, after)
	}

	wantErr := errors.New("disk full")
	if err := Encode(failWriter{err: wantErr}, Request{
		Messages: []bus.Message{{SequenceNumber: 1}},
		Now:      time.Date(2026, 11, 30, 0, 0, 0, 0, time.UTC),
	}); !errors.Is(err, wantErr) {
		t.Fatalf("Encode error = %v, want %v", err, wantErr)
	}
}

func TestWriteValidationAndErrorCleanup(t *testing.T) {
	t.Run("empty dir", func(t *testing.T) {
		if _, err := Write(Request{Messages: []bus.Message{{SequenceNumber: 1}}}); err == nil {
			t.Fatal("expected error for empty dir")
		}
	})

	t.Run("empty messages", func(t *testing.T) {
		dir := filepath.Join(t.TempDir(), "exports")
		if _, err := Write(Request{Dir: dir}); err == nil {
			t.Fatal("expected error for empty messages")
		}
		if _, err := os.Stat(dir); !os.IsNotExist(err) {
			t.Fatalf("dir should not be created when messages are empty: %v", err)
		}
	})

	t.Run("dir is a file", func(t *testing.T) {
		f := filepath.Join(t.TempDir(), "not-a-dir")
		if err := os.WriteFile(f, []byte("x"), 0o600); err != nil {
			t.Fatal(err)
		}
		if _, err := Write(Request{Dir: f, Messages: []bus.Message{{SequenceNumber: 1}}}); err == nil {
			t.Fatal("expected error when dir is a file")
		}
	})

	t.Run("unwritable dir", func(t *testing.T) {
		if os.Geteuid() == 0 {
			t.Skip("root bypasses directory permission checks")
		}
		dir := filepath.Join(t.TempDir(), "readonly")
		if err := os.Mkdir(dir, 0o500); err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = os.Chmod(dir, 0o700) })

		if _, err := Write(Request{Dir: dir, Messages: []bus.Message{{SequenceNumber: 1}}}); err == nil {
			t.Fatal("expected error for unwritable dir")
		}
	})

	t.Run("mid-write error removes temp file", func(t *testing.T) {
		dir := t.TempDir()
		wantErr := errors.New("simulated write failure")
		_, err := writeAtomic(dir, "orders", "20261130T215042Z", func(w io.Writer) error {
			_, _ = w.Write([]byte(`{"partial":true`))
			return wantErr
		})
		if !errors.Is(err, wantErr) {
			t.Fatalf("writeAtomic error = %v, want %v", err, wantErr)
		}
		entries, err := os.ReadDir(dir)
		if err != nil {
			t.Fatalf("ReadDir: %v", err)
		}
		if len(entries) != 0 {
			names := make([]string, len(entries))
			for i, e := range entries {
				names[i] = e.Name()
			}
			t.Fatalf("expected temp file cleanup, left behind: %v", names)
		}
	})

	t.Run("link failure returns error", func(t *testing.T) {
		dir := t.TempDir()
		_, err := linkUnique(dir, filepath.Join(dir, "does-not-exist"), "orders", "20261130T215042Z")
		if err == nil {
			t.Fatal("expected error when linking missing temp file")
		}
	})

	t.Run("unmarshalable property cleans up temp file", func(t *testing.T) {
		dir := t.TempDir()
		_, err := Write(Request{
			Dir:    dir,
			Entity: bus.Entity{Path: "orders", Kind: bus.KindQueue},
			Messages: []bus.Message{
				{
					SequenceNumber: 1,
					Properties:     []bus.Property{{Key: "bad", Type: bus.TypeString, Value: make(chan int)}},
				},
			},
			Now: time.Date(2026, 11, 30, 0, 0, 0, 0, time.UTC),
		})
		if err == nil {
			t.Fatal("expected error for unmarshalable property")
		}
		entries, err := os.ReadDir(dir)
		if err != nil {
			t.Fatalf("ReadDir: %v", err)
		}
		if len(entries) != 0 {
			t.Fatalf("expected empty dir after failed export, got %d files", len(entries))
		}
	})
}

func TestWriteDoesNotMutateInputMessages(t *testing.T) {
	dir := t.TempDir()
	body := []byte("original body")
	props := []bus.Property{{Key: "k", Type: bus.TypeString, Value: "v"}}
	msgs := []bus.Message{{SequenceNumber: 1, Body: slices.Clone(body), Properties: slices.Clone(props)}}

	if _, err := Write(Request{
		Dir:      dir,
		Entity:   bus.Entity{Path: "orders", Kind: bus.KindQueue},
		Messages: msgs,
		Now:      time.Date(2026, 11, 30, 0, 0, 0, 0, time.UTC),
	}); err != nil {
		t.Fatalf("Write: %v", err)
	}
	if !bytes.Equal(msgs[0].Body, body) || !slices.Equal(msgs[0].Properties, props) {
		t.Fatal("Write mutated caller's message slice")
	}
}

type failWriter struct{ err error }

func (f failWriter) Write([]byte) (int, error) { return 0, f.err }

func decodeRawObject(t *testing.T, line string) map[string]any {
	t.Helper()
	dec := json.NewDecoder(strings.NewReader(line))
	dec.UseNumber()
	var m map[string]any
	if err := dec.Decode(&m); err != nil {
		t.Fatalf("decode raw JSON: %v\nline: %s", err, line)
	}
	return m
}

func decodeRecord(t *testing.T, line string) Record {
	t.Helper()
	dec := json.NewDecoder(strings.NewReader(line))
	dec.UseNumber()
	var rec Record
	if err := dec.Decode(&rec); err != nil {
		t.Fatalf("decode Record: %v\nline: %s", err, line)
	}
	return rec
}
