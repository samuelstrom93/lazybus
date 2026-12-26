package ui

import (
	"errors"
	"strings"
	"testing"

	tea "charm.land/bubbletea/v2"
	"pgregory.net/rapid"

	"github.com/samuelstrom93/lazybus/internal/bus"
	"github.com/samuelstrom93/lazybus/internal/bus/fake"
	"github.com/samuelstrom93/lazybus/internal/export"
)

func TestPropertyTooSmallWindowIgnoresKeys(t *testing.T) {
	dir := t.TempDir()
	rapid.Check(t, func(rt *rapid.T) {
		m := openOrdersWith(t, fake.New(), func(o *Options) { o.ExportDir = dir })
		before := rapid.SampledFrom([][]string{nil, {"D"}, {"r"}, {"v", "j", "j", "D"}, {"e"}, {"?"}}).Draw(rt, "before")
		m = keysIn(t, m, before...)
		small := rapid.SampledFrom([]tea.WindowSizeMsg{
			{Width: minWidth - 1, Height: minHeight}, {Width: minWidth, Height: minHeight - 1}, {Width: 20, Height: 6},
		}).Draw(rt, "size")
		m = run(t, m, small)
		want := run(t, m, tea.WindowSizeMsg{Width: 120, Height: 30}).View().Content
		pressed := rapid.SliceOfN(rapid.SampledFrom([]string{"D", "r", "y", "w", "v", "j", "G", "A", "space", "esc", "enter", "q", "x", "e", "tab"}), 1, 12).Draw(rt, "keys")
		m = keysIn(t, m, pressed...)
		m = run(t, m, tea.WindowSizeMsg{Width: 120, Height: 30})
		if got := m.View().Content; got != want {
			rt.Fatalf("keys changed a window too small to show them:\n%s", got)
		}
	})
	if files := listJSONL(t, dir); len(files) > 0 {
		t.Fatalf("exports written: %v", files)
	}
}

func TestTooSmallWindowStillQuits(t *testing.T) {
	m := resized(t, loaded(t), 40, 12)
	if !strings.Contains(screenText(m), "ctrl-c quits") {
		t.Errorf("screen does not say how to quit:\n%s", screenText(m))
	}
	if _, cmd := m.Update(tea.KeyPressMsg{Code: 'c', Mod: tea.ModCtrl}); !isQuit(cmd) {
		t.Error("ctrl-c did not quit")
	}
}

func TestEscCancelsPreCheckAndDropsItsResult(t *testing.T) {
	for _, tc := range []struct {
		name string
		n    int
		keys []string
	}{
		{"resubmit", 5, []string{"r"}},
		{"bulk resubmit", 5, []string{"space", "r"}},
		{"bulk resubmit over one chunk", 120, []string{"L", "v", "G", "r"}},
		{"delete", 5, []string{"D"}},
		{"delete over one chunk", 120, []string{"L", "v", "G", "D"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			m := openOrdersWith(t, fake.New(fake.WithDeadLetters("sb-prod-weu", "orders", tc.n)), nil)
			last := len(tc.keys) - 1
			m = keysIn(t, m, tc.keys[:last]...)
			next, cmd := m.Update(press(tc.keys[last]))
			m = next.(Model)
			if m.stack.Top() != CtxBusy || !strings.Contains(screenText(m), "esc cancel") {
				t.Fatalf("no cancelable pre-check:\n%s", screenText(m))
			}
			m = keysIn(t, m, "esc")
			if !m.stack.AtRoot() || !strings.Contains(m.status.text, "check canceled") {
				t.Fatalf("after esc: top %v, status %q", m.stack.Top(), m.status.text)
			}
			// A new check runs when the canceled one reports.
			next, second := m.Update(press(tc.keys[last]))
			m = next.(Model)
			// Not runCmd: the spinner ticks for as long as the new check is open.
			m = run(t, m, firstChunkMsg(t, cmd))
			if m.stack.Top() != CtxBusy {
				t.Fatalf("the canceled check's result ended the new one: top %v", m.stack.Top())
			}
			m = runCmd(t, m, second)
			if m.stack.Top() != CtxConfirm {
				t.Fatalf("the new check did not open the confirm popup: top %v, status %q", m.stack.Top(), m.status.text)
			}
		})
	}
}

func TestEscCancelsThePreCheckCall(t *testing.T) {
	be := fake.New()
	m := openOrdersWith(t, be, nil)
	be.SetFault(fake.OpPeek, fake.Fault{Block: true})
	next, cmd := m.Update(press("r"))
	m = keysIn(t, next.(Model), "esc")
	m = runCmd(t, m, cmd) // hangs until the test timeout unless esc canceled the call
	if !m.stack.AtRoot() || m.status.level == statusErr {
		t.Fatalf("top %v, status %q", m.stack.Top(), m.status.text)
	}
}

func TestNarrowScreenKeepsExportFileName(t *testing.T) {
	const dir = "/home/samuel/.local/state/lazybus/exports/"
	const name = "orders-20261226T050837Z.jsonl"
	m := resized(t, openOrdersWith(t, fake.New(), nil), 80, 24)
	m = run(t, m, exportDoneMsg{res: export.Result{Path: dir + name, Count: 1}})
	lines := strings.Split(screenText(m), "\n")
	bar := lines[len(lines)-1]
	if !strings.Contains(bar, "exported 1 message → …/"+name) {
		t.Errorf("status bar = %q", bar)
	}
	if log := strings.Join(lines[:len(lines)-1], "\n"); !strings.Contains(log, name) {
		t.Errorf("log lacks the file name:\n%s", log)
	}
	if wide := screenText(resized(t, m, 200, 40)); strings.Count(wide, dir+name) != 2 {
		t.Errorf("wide screen lacks the full path in status bar and log:\n%s", wide)
	}
}

func TestNarrowScreenKeepsBackupFileName(t *testing.T) {
	for _, tc := range []struct {
		name string
		be   *fake.Backend
		keys []string
	}{
		{"three messages", fake.New(), []string{"v", "j", "j", "D", "y"}},
		{"the only message", fake.New(fake.WithDeadLetters("sb-prod-weu", "orders", 1)), []string{"D", "y"}},
		{"long entity path", fake.New(), []string{"2", "k", "k", "enter", "D", "y"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			m, dir := deleteTestOrders(t, tc.be, func(o *Options) { o.ExportDays = 30 })
			m = keysIn(t, resized(t, m, 80, 24), tc.keys...)
			files := listJSONL(t, dir)
			if len(files) != 1 {
				t.Fatalf("backups = %v", files)
			}
			stamp := files[0][len(files[0])-len("20261226T050837Z.jsonl"):]
			lines := strings.Split(screenText(m), "\n")
			if log := strings.Join(lines[:len(lines)-1], "\n"); !strings.Contains(log, stamp) {
				t.Errorf("log lacks %s:\n%s", stamp, log)
			}
		})
	}
}

func TestFitPath(t *testing.T) {
	const path = "/state/exports/order-events_billing-20261226T050837Z.jsonl"
	text := "saved → " + path + " (30 days)"
	for _, tc := range []struct {
		width int
		want  string
	}{
		{100, text},
		{len("saved > ") + len(path) + 1, text}, // only the suffix is cut
		{len("saved > ") + len(path) + len(" (30 days)"), text},
		{len("saved > ") + len(path), "saved → …/order-events_billing-20261226T050837Z.jsonl (30 days)"},
		{40, "saved → …_billing-20261226T050837Z.jsonl (30 days)"},
	} {
		if got := fitPath(text, path, tc.width); got != tc.want {
			t.Errorf("width %d: %q, want %q", tc.width, got, tc.want)
		}
	}
}

func TestFitFileNameBounds(t *testing.T) {
	const path = "/x/orders-20261226T050837Z.jsonl"
	for width, want := range map[int]string{
		31: "…/orders-20261226T050837Z.jsonl",
		30: "…orders-20261226T050837Z.jsonl",
		27: "…ers-20261226T050837Z.jsonl",
		26: "…/orders-20261226T050837Z.jsonl",
	} {
		if got := fitFileName(path, width); got != want {
			t.Errorf("width %d: %q, want %q", width, got, want)
		}
	}
}

func TestSmallestWindowTakesKeys(t *testing.T) {
	m := resized(t, openOrdersWith(t, fake.New(), nil), minWidth, minHeight)
	if m = keysIn(t, m, "D"); m.stack.Top() != CtxConfirm {
		t.Errorf("D at %d×%d: top %v", minWidth, minHeight, m.stack.Top())
	}
}

func TestExportKeptForeverLogsNoExpiry(t *testing.T) {
	m, _ := exportTestModel(t, fake.New(), func(o *Options) { o.ExportDays = 0 })
	if m = keysIn(t, m, "3", "w"); hasLog(m, "export files are removed") {
		t.Errorf("log = %+v", m.log)
	}
}

func TestTooSmallWindowDuringCall(t *testing.T) {
	m := keysIn(t, openOrdersWith(t, fake.New(), nil), "r")
	next, _ := m.Update(press("y"))
	if text := screenText(resized(t, next.(Model), 40, 12)); strings.Contains(text, "ctrl-c quits") || !strings.Contains(text, "while a call runs") {
		t.Errorf("screen:\n%s", text)
	}
}

func TestKeysWithoutMessageSaySo(t *testing.T) {
	m := openOrdersWith(t, fake.New(fake.WithDeadLetters("sb-prod-weu", "orders", 0)), nil)
	if strings.Contains(screenText(m), "r resubmit") {
		t.Error("options bar offers r on an empty DLQ")
	}
	for k, what := range map[string]string{
		"r": "resubmit", "c": "clean up", "D": "delete", "w": "export", "space": "pick", "v": "pick", "A": "pick",
	} {
		if got := keysIn(t, m, k).status.text; got != "no message selected: nothing to "+what {
			t.Errorf("%s: status = %q", k, got)
		}
	}
}

func TestEntitiesTitleShowsFilterOnce(t *testing.T) {
	m := keysIn(t, loaded(t), "2", "/", "o", "r", "d")
	if got := segsText(m.entitiesTitle()); got != "2 Entities /ord▏ 3/4" {
		t.Errorf("title = %q", got)
	}
}

func TestDeleteStoppedSaysPickedOnlyForPicks(t *testing.T) {
	for _, tc := range []struct {
		name   string
		keys   []string
		picked bool
	}{
		{"cursor row", []string{"D", "y"}, false},
		{"picked row", []string{"space", "D", "y"}, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			be := fake.New()
			m, _ := deleteTestOrders(t, be, nil)
			be.SetFault(fake.OpComplete, fake.Fault{Err: &bus.Error{Kind: bus.ErrLockLost, Err: errors.New("lock lost")}})
			m = keysIn(t, m, tc.keys...)
			if !strings.Contains(m.status.text, "(D to retry)") || strings.Contains(m.status.text, "stay picked") != tc.picked {
				t.Errorf("status = %q, picked %v", m.status.text, tc.picked)
			}
		})
	}
}
