package export

import (
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"pgregory.net/rapid"

	"github.com/samuelstrom93/lazybus/internal/bus"
)

var pruneNow = time.Date(2026, 12, 25, 12, 0, 0, 0, time.UTC)

// exportAt writes an export made at the given time, with a matching mtime.
func exportAt(t rapid.TB, dir, entity string, at time.Time) string {
	t.Helper()
	res, err := Write(Request{
		Dir: dir, Entity: bus.Entity{Path: entity}, Now: at,
		Messages: []bus.Message{{SequenceNumber: 1, Body: []byte("hi")}},
	})
	if err != nil {
		t.Fatal(err)
	}
	setMtime(t, res.Path, at)
	return res.Path
}

func setMtime(t rapid.TB, path string, at time.Time) {
	t.Helper()
	if err := os.Chtimes(path, at, at); err != nil {
		t.Fatal(err)
	}
}

func fileNames(t rapid.TB, dir string) []string {
	t.Helper()
	entries, err := os.ReadDir(dir)
	if err != nil {
		t.Fatal(err)
	}
	var names []string
	for _, e := range entries {
		names = append(names, e.Name())
	}
	return names
}

func TestPruneRemovesOnlyOldLazybusFiles(t *testing.T) {
	dir := t.TempDir()
	old := pruneNow.AddDate(0, 0, -31)
	write := func(name, content string) {
		t.Helper()
		path := filepath.Join(dir, name)
		if err := os.WriteFile(path, []byte(content), 0o600); err != nil {
			t.Fatal(err)
		}
		setMtime(t, path, old)
	}

	exportAt(t, dir, "orders", old)
	exportAt(t, dir, "orders", old) // same second: gets -1
	exportAt(t, dir, "order-events/billing", old)
	write(".export-123.jsonl.tmp", "{")

	exportAt(t, dir, "fresh", pruneNow.AddDate(0, 0, -29))
	setMtime(t, exportAt(t, dir, "touched", old), pruneNow)
	setMtime(t, exportAt(t, dir, "newname", pruneNow), old)
	renamed := exportAt(t, dir, "renamed", old)
	if err := os.Rename(renamed, filepath.Join(dir, "keep-"+filepath.Base(renamed))); err != nil {
		t.Fatal(err)
	}
	ticket := exportAt(t, dir, "ticket", old)
	if err := os.Rename(ticket, strings.TrimSuffix(ticket, ".jsonl")+"-4711.jsonl"); err != nil {
		t.Fatal(err)
	}
	restamped := exportAt(t, dir, "restamped", old)
	if err := os.Rename(restamped, filepath.Join(dir, "restamped-20200101T000000Z.jsonl")); err != nil {
		t.Fatal(err)
	}
	write("notes.txt", "mine")
	write("mine-20261101T000000Z.jsonl", `{"entity":"mine"}`+"\n")
	write("other-20261101T000000Z.jsonl", `{"entity":{"path":"other"},"exportedAt":"2026-11-01T00:00:00Z"}`+"\n")
	write("empty-20261101T000000Z.jsonl", "")
	outside := exportAt(t, t.TempDir(), "linked", old)
	if err := os.Symlink(outside, filepath.Join(dir, filepath.Base(outside))); err != nil {
		t.Fatal(err)
	}
	if err := os.Mkdir(filepath.Join(dir, "dir-20261101T000000Z.jsonl"), 0o700); err != nil {
		t.Fatal(err)
	}

	n, err := Prune(dir, pruneNow, 30)
	if err != nil || n != 4 {
		t.Fatalf("Prune = %d, %v; want 4 removed", n, err)
	}
	want := []string{
		"dir-20261101T000000Z.jsonl",
		"empty-20261101T000000Z.jsonl",
		"fresh-20261126T120000Z.jsonl",
		"keep-renamed-20261124T120000Z.jsonl",
		"linked-20261124T120000Z.jsonl",
		"mine-20261101T000000Z.jsonl",
		"newname-20261225T120000Z.jsonl",
		"notes.txt",
		"other-20261101T000000Z.jsonl",
		"restamped-20200101T000000Z.jsonl",
		"ticket-20261124T120000Z-4711.jsonl",
		"touched-20261124T120000Z.jsonl",
	}
	if got := fileNames(t, dir); !slices.Equal(got, want) {
		t.Fatalf("left:\n%q\nwant:\n%q", got, want)
	}
	if _, err := os.Stat(outside); err != nil {
		t.Fatalf("symlink target: %v", err)
	}
}

func TestPruneOffAndMissingDir(t *testing.T) {
	dir := t.TempDir()
	exportAt(t, dir, "orders", pruneNow.AddDate(-5, 0, 0))
	if n, err := Prune(dir, pruneNow, 0); n != 0 || err != nil || len(fileNames(t, dir)) != 1 {
		t.Fatalf("0 days: removed %d, %v", n, err)
	}
	if n, err := Prune(filepath.Join(dir, "missing"), pruneNow, 30); n != 0 || err != nil {
		t.Fatalf("missing directory: %d, %v", n, err)
	}
}

func TestPruneReportsFailureAndGoesOn(t *testing.T) {
	if os.Getuid() == 0 {
		t.Skip("root reads every file")
	}
	dir := t.TempDir()
	old := pruneNow.AddDate(0, 0, -31)
	locked := exportAt(t, dir, "a-locked", old)
	if err := os.Chmod(locked, 0); err != nil {
		t.Fatal(err)
	}
	exportAt(t, dir, "orders", old)
	n, err := Prune(dir, pruneNow, 30)
	if n != 1 || err == nil || !slices.Equal(fileNames(t, dir), []string{filepath.Base(locked)}) {
		t.Fatalf("Prune = %d, %v; left %q", n, err, fileNames(t, dir))
	}
}

// Exactly the exports made more than that many days ago go.
func TestPropertyPruneByAge(t *testing.T) {
	base := t.TempDir()
	run := 0
	rapid.Check(t, func(t *rapid.T) {
		run++
		dir := filepath.Join(base, fmt.Sprint(run))
		if err := os.Mkdir(dir, 0o700); err != nil {
			t.Fatal(err)
		}
		days := rapid.IntRange(1, 60).Draw(t, "days")
		limit := int64(days) * 24 * 60 * 60
		var want []string
		removed := 0
		for range rapid.IntRange(0, 8).Draw(t, "files") {
			entity := rapid.String().Draw(t, "entity")
			age := rapid.OneOf(
				rapid.Int64Range(0, 2*limit),
				rapid.Int64Range(limit-2, limit+2),
			).Draw(t, "age seconds")
			path := exportAt(t, dir, entity, pruneNow.Add(-time.Duration(age)*time.Second))
			if age > limit {
				removed++
			} else {
				want = append(want, filepath.Base(path))
			}
		}
		slices.Sort(want)
		n, err := Prune(dir, pruneNow, days)
		if err != nil || n != removed || !slices.Equal(fileNames(t, dir), want) {
			t.Fatalf("Prune = %d, %v; want %d removed\nleft %q\nwant %q", n, err, removed, fileNames(t, dir), want)
		}
	})
}
