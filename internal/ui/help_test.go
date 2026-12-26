package ui

import (
	"strings"
	"testing"

	"github.com/charmbracelet/x/ansi"
)

func TestHelpFooterSaysWhatEscDoes(t *testing.T) {
	footer := func(m Model) string {
		for _, l := range strings.Split(ansi.Strip(m.render()), "\n") {
			if strings.Contains(l, "↑↓ scroll") {
				return l
			}
		}
		t.Fatal("no `?` menu on screen")
		return ""
	}
	m := keysIn(t, loaded(t), "?")
	if got := footer(m); !strings.Contains(got, "esc close") {
		t.Errorf("no filter: footer %q", got)
	}
	m = keysIn(t, m, "z")
	if got := footer(m); !strings.Contains(got, "esc clear filter") || !strings.Contains(got, "enter close") {
		t.Errorf("with a filter: footer %q", got)
	}
	m = keysIn(t, m, "esc")
	if m.stack.Top() != CtxHelp || m.help.filter != "" {
		t.Fatalf("esc with a filter: top %v filter %q", m.stack.Top(), m.help.filter)
	}
	if got := footer(m); !strings.Contains(got, "esc close") {
		t.Errorf("filter cleared: footer %q", got)
	}
	if m = keysIn(t, m, "z", "enter"); !m.stack.AtRoot() {
		t.Errorf("enter with a filter: top %v, want the menu closed", m.stack.Top())
	}
}

func TestHelpMarksKeysOffInReadOnly(t *testing.T) {
	const off = " (off: --read-only)"
	for _, panel := range []string{"3", "0"} {
		for _, readOnly := range []bool{true, false} {
			m := loaded(t)
			m.opts.ReadOnly = readOnly
			m = keysIn(t, m, panel, "?")
			marked := map[string]bool{}
			for _, e := range m.helpEntries() {
				if strings.HasSuffix(e.desc, off) {
					marked[e.key] = true
				}
			}
			if readOnly && (len(marked) != 3 || !marked["r"] || !marked["c"] || !marked["D"]) {
				t.Errorf("panel %s: marked off in --read-only: %v, want r, c and D", panel, marked)
			}
			if !readOnly && len(marked) != 0 {
				t.Errorf("panel %s: marked off without --read-only: %v", panel, marked)
			}
		}
	}
}

func TestOptionsBarKeepsDeleteAndExportWhenNarrow(t *testing.T) {
	messages := keysIn(t, loaded(t), "3")
	edited := keysIn(t, messages, "0", "]", "d", "3")
	picked := keysIn(t, messages, "space")
	states := map[string]Model{
		"messages":          messages,
		"messages picked":   picked,
		"messages edited":   edited,
		"other row edited":  keysIn(t, edited, "j"),
		"body":              keysIn(t, messages, "0"),
		"body search":       keysIn(t, messages, "0", "/", "a", "enter"),
		"properties":        keysIn(t, messages, "0", "]"),
		"properties edited": keysIn(t, edited, "0"),
		"system":            keysIn(t, messages, "0", "]", "]"),
	}
	if states["messages edited"].pendingCount() != 1 {
		t.Fatal("setup: no Pending Edit")
	}
	for name, m := range states {
		m.status = statusLine{}
		for _, readOnly := range []bool{false, true} {
			m.opts.ReadOnly = readOnly
			for w := minWidth; w <= 140; w++ {
				m.width = w
				bar := ansi.Strip(m.renderOptions())
				del, export := strings.Contains(bar, "D delete"), strings.Contains(bar, "w export")
				if w >= 80 && (del == readOnly || !export) {
					t.Errorf("%s, read-only %v, %d columns: bar %q", name, readOnly, w, bar)
				}
				if !strings.Contains(bar, "? keybindings  q quit") {
					t.Errorf("%s, read-only %v, %d columns: ? or q is cut: %q", name, readOnly, w, bar)
				}
				for _, first := range []string{"details", "DLQ/Active", "edit body", "edit prop", "add prop", "✎ field", "discard edits"} {
					if !export && strings.Contains(bar, first) {
						t.Errorf("%s, read-only %v, %d columns: w gave way before %q: %q", name, readOnly, w, first, bar)
					}
				}
			}
		}
	}
}

func TestOptionsBarAt80ColumnsKeepsSubQueueSwitch(t *testing.T) {
	m := keysIn(t, loaded(t), "3")
	m.width = 80
	if bar := ansi.Strip(m.renderOptions()); !strings.Contains(bar, "tab DLQ/Active") || !strings.Contains(bar, "r resubmit") {
		t.Errorf("bar %q", bar)
	}
}
