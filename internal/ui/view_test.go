package ui

import (
	"fmt"
	"slices"
	"strings"
	"testing"

	tea "charm.land/bubbletea/v2"
	"github.com/charmbracelet/x/ansi"

	"github.com/samuelstrom93/lazybus/internal/bus"
	"github.com/samuelstrom93/lazybus/internal/bus/fake"
)

// resized returns m redrawn at w×h.
func resized(t *testing.T, m Model, w, h int) Model {
	t.Helper()
	return run(t, m, tea.WindowSizeMsg{Width: w, Height: h})
}

// mainText is the main pane content as one line of words.
func mainText(m Model, n int) string {
	lines := m.mainLines(m.layout().mainW - 2)
	return strings.Join(strings.Fields(ansi.Strip(strings.Join(lines[:min(n, len(lines))], " "))), " ")
}

// The failure strip leads every tab of a dead-lettered message, with the
// whole description at 80 columns, and is absent on an Active message.
func TestFailureStrip(t *testing.T) {
	m := resized(t, keysIn(t, loaded(t), "3"), 80, 24)
	want := "SchemaMismatch Required property 'customer.id' is missing."
	for _, tab := range []string{"Body", "Properties", "System"} {
		if got := mainText(m, 2); got != want {
			t.Errorf("%s tab starts %q, want %q", tab, got, want)
		}
		m = keysIn(t, m, "]")
	}
	m = keysIn(t, m, "tab")
	if got := mainText(m, 1); got != "{" {
		t.Errorf("Active message starts %q, want the body", got)
	}
}

// The cached failure strip follows the width, the selection and the
// message's own markers, and drawing a frame never writes into it.
func TestFailureStripCacheFollowsChanges(t *testing.T) {
	check := func(step string, m Model, want string) {
		t.Helper()
		msg, _ := m.selectedMessage()
		width := m.layout().mainW - 2
		fail := failureLines(msg, width)
		got := m.mainLines(width)
		if len(got) < len(fail) || !slices.Equal(got[:len(fail)], fail) {
			t.Errorf("%s: strip %q, want %q", step, got[:min(len(got), len(fail))], fail)
		}
		if want != "" && !strings.Contains(mainText(m, len(fail)), want) {
			t.Errorf("%s: strip %q lacks %q", step, mainText(m, len(fail)), want)
		}
		if c := m.strip.lines; len(c) == 0 || len(c) != cap(c) || c[len(c)-1] != "" {
			t.Errorf("%s: cached banner %q, cap %d: want a blank last row and no spare capacity", step, c, cap(c))
		}
	}
	m := keysIn(t, loaded(t), "3")
	check("120 columns", m, "SchemaMismatch")
	m = resized(t, m, 80, 24)
	check("80 columns", m, "SchemaMismatch")
	before, _ := m.selectedMessage()
	m = keysIn(t, m, "j")
	if after, _ := m.selectedMessage(); after.DeadLetterReason == before.DeadLetterReason {
		t.Fatalf("setup: next message has the same reason %q", after.DeadLetterReason)
	}
	check("next message", m, "")
	m.messages.items[m.messages.cursor].DeadLetterErrorDescription = "a brand new description"
	check("changed description", m, "a brand new description")
	m.messages.items[m.messages.cursor].DeadLetterReason = "BrandNewReason"
	check("changed reason", m, "BrandNewReason")
}

func TestFailureStripCapsAnEnormousDescription(t *testing.T) {
	msg := bus.Message{DeadLetterReason: "Boom", DeadLetterErrorDescription: strings.Repeat("word ", 200)}
	lines := failureLines(msg, 40)
	if len(lines) != failureMaxLines {
		t.Fatalf("%d lines, want %d", len(lines), failureMaxLines)
	}
	last := strings.TrimRight(ansi.Strip(lines[len(lines)-1]), " ")
	if !strings.HasSuffix(last, "…") || ansi.StringWidth(lines[len(lines)-1]) != 40 {
		t.Errorf("last line %q", last)
	}
	// Exactly failureMaxLines lines: nothing is cut.
	msg.DeadLetterErrorDescription = strings.Repeat("abcdefghijklmnopqrstuvwxyz0123456789ab ", failureMaxLines-1)
	lines = failureLines(msg, 40)
	if len(lines) != failureMaxLines || strings.Contains(ansi.Strip(strings.Join(lines, "")), "…") {
		t.Errorf("%d lines, cut: %q", len(lines), ansi.Strip(strings.Join(lines, "\n")))
	}
}

// The main pane title names the message; at 80 columns the MessageId
// gives way first.
func TestMainTitleIdentity(t *testing.T) {
	m := keysIn(t, loaded(t), "3")
	top := func(m Model) string { return strings.SplitN(screenText(m), "\n", 2)[0] }
	if got := top(m); !strings.Contains(got, "System · invoices/$DLQ seq 2 · inv-1002 ─") {
		t.Errorf("120 columns: %q", got)
	}
	m = resized(t, m, 80, 24)
	if got := top(m); !strings.Contains(got, "System · invoices/$DLQ seq 2 ─") || strings.Contains(got, "inv-1002") {
		t.Errorf("80 columns: %q", got)
	}
}

// A long entity path is cut so "seq N" stays in the title at 80 columns.
func TestMainTitleKeepsSeq(t *testing.T) {
	m := resized(t, keysIn(t, loaded(t), "2", "j", "enter"), 80, 24)
	top := strings.SplitN(screenText(m), "\n", 2)[0]
	// The cut path fills the title: no border dash is left before ┐.
	if !strings.Contains(top, "System · order-events/") || !strings.HasSuffix(top, "… seq 2 ┐") {
		t.Errorf("80 columns: %q", top)
	}
}

// The MessageId is kept when it fits exactly.
// A segment that exactly fills the cut still ends in "…", so the
// segments dropped after it are not lost silently.
func TestCutSegsMarksAnExactFit(t *testing.T) {
	got := cutSegs([]seg{{"  /customer", stPlain}, {" 1/3", stDim}}, 11)
	if len(got) != 1 || got[0].text != "  /custome…" {
		t.Fatalf("cutSegs = %v, want [\"  /custome…\"]", got)
	}
}

func TestMainTitleIdentityExactFit(t *testing.T) {
	m := keysIn(t, loaded(t), "3")
	full := " · invoices/$DLQ seq 2 · inv-1002"
	w := ansi.StringWidth(full)
	if got := m.titleTail(nil, 10, 10+w); len(got) != 1 || got[0].text != full {
		t.Errorf("exact fit: %v", got)
	}
}

// While searching at 80 columns the search and the long path are both cut
// so "seq N" stays.
func TestMainTitleKeepsSeqWhileSearching(t *testing.T) {
	m := keysIn(t, loaded(t), "2", "j", "enter", "0", "/", "c", "u", "s", "t", "o", "m", "e", "r", "enter")
	top := strings.SplitN(screenText(resized(t, m, 80, 24)), "\n", 2)[0]
	if !strings.Contains(top, "System  /cu") || !strings.Contains(top, " · order-") || !strings.HasSuffix(top, "… seq 2 ┐") {
		t.Errorf("80 columns: %q", top)
	}
}

// The Type row lists every type when it fits, else the chosen one with
// its cycle keys.
func TestEditTypeRowFits(t *testing.T) {
	e := editState{kind: editProperty, typ: bus.TypeDateTime, field: fieldType}
	full := ansi.Strip(row(e.typeSegs(80), 80, false))
	if !strings.Contains(full, "String") || !strings.Contains(full, "DateTime") {
		t.Errorf("wide row: %q", full)
	}
	compact := ansi.Strip(row(e.typeSegs(48), 48, false))
	if strings.Contains(compact, "String") || !strings.Contains(compact, "Type    ← DateTime →") {
		t.Errorf("narrow row: %q", compact)
	}
}

// The edit popups at 80×24: the Type row is compact and inside the frame.
func TestEditGoldens80x24(t *testing.T) {
	for name, setup := range map[string]func() Model{
		"prop-edit-80x24": func() Model { return keysIn(t, onProperties(t, fake.New()), "j", "e") },
		"prop-add-type-80x24": func() Model {
			m := keysIn(t, typeText(t, keysIn(t, onProperties(t, fake.New()), "a"), "region"), "tab")
			return keysIn(t, m, "left") // String wraps back to DateTime
		},
	} {
		t.Run(name, func(t *testing.T) {
			m := resized(t, setup(), 80, 24)
			if name == "prop-add-type-80x24" && m.edit.typ != bus.TypeDateTime {
				t.Fatalf("type %v, want DateTime", m.edit.typ)
			}
			screen := m.View().Content
			requireScreenSize(t, screen, 80, 24)
			requireGolden(t, name, screen)
		})
	}
}

// The narrow edit popup footer shortens its labels, then drops the tab
// hint, before it ever cuts "esc cancel".
func TestEditFooterKeepsEscCancel(t *testing.T) {
	for name, setup := range map[string]func() Model{
		"value field": func() Model { return keysIn(t, onProperties(t, fake.New()), "j", "e") },
		"type field": func() Model {
			return keysIn(t, typeText(t, keysIn(t, onProperties(t, fake.New()), "a"), "region"), "tab")
		},
	} {
		t.Run(name, func(t *testing.T) {
			m := resized(t, setup(), 80, 24)
			var footer string
			for _, l := range strings.Split(ansi.Strip(m.View().Content), "\n") {
				if strings.Contains(l, "└ enter save") {
					footer = l
				}
			}
			// The trailing space is hBorder's padding: "cancel" is not cut.
			if !strings.Contains(footer, "esc cancel ") {
				t.Errorf("footer %q, want esc cancel whole", footer)
			}
		})
	}
	e := keysIn(t, typeText(t, keysIn(t, onProperties(t, fake.New()), "a"), "region"), "tab").edit
	if got := segsText(e.footer(36)); got != "enter save  ←→ type  esc cancel" {
		t.Errorf("footer(36) = %q, want the tab hint dropped", got)
	}
}

// segsText is the plain text of segs.
func segsText(segs []seg) string {
	var b strings.Builder
	for _, s := range segs {
		b.WriteString(s.text)
	}
	return b.String()
}

// The reason column keeps its full width; the MessageId gives way.
func TestMessageReasonBeforeID(t *testing.T) {
	s := screenText(loaded(t))
	if !strings.Contains(s, "MaxDeliveryCountExceeded") || !strings.Contains(s, "DownstreamTimeout") {
		t.Errorf("reasons cut:\n%s", s)
	}
}

func TestSideRows(t *testing.T) {
	for _, tc := range []struct {
		name     string
		counts   [3]int
		expanded int
		want     [3]int
	}{
		{"focused short list gives its rows to Messages", [3]int{2, 4, 20}, 0, [3]int{2, 4, 19}},
		{"focused long list grows", [3]int{2, 4, 120}, 2, [3]int{2, 4, 19}},
		{"focused Entities grows past a quarter", [3]int{2, 40, 3}, 1, [3]int{2, 20, 3}},
		{"capped Messages: spare rows pad it", [3]int{2, 4, 3}, 2, [3]int{2, 4, 19}},
		{"capped Messages: spare rows show more Entities", [3]int{2, 9, 3}, 2, [3]int{2, 9, 14}},
		{"empty lists keep a row", [3]int{0, 0, 0}, 1, [3]int{1, 1, 23}},
	} {
		got := sideRows(25, tc.counts, tc.expanded)
		if got != tc.want || got[0]+got[1]+got[2] != 25 {
			t.Errorf("%s: %v, want %v", tc.name, got, tc.want)
		}
	}
}

// Popups sit over the main pane at 120 columns, with a blank cell around
// the frame.
func TestPopupOverMainPaneWithGutter(t *testing.T) {
	m := keysIn(t, onOrders(t, fake.New()), "r")
	lines := strings.Split(screenText(m), "\n")
	top := -1
	for i, l := range lines {
		if strings.Contains(l, "┌ Resubmit") {
			top = i
		}
	}
	if top < 1 {
		t.Fatalf("no popup:\n%s", strings.Join(lines, "\n"))
	}
	row := []rune(lines[top])
	x := strings.Index(string(row), "┌ Resubmit")
	x = len([]rune(lines[top][:x]))
	if l := m.layout(); x <= l.leftW {
		t.Errorf("popup at column %d covers the side panels (width %d)", x, l.leftW)
	}
	if row[x-1] != ' ' || strings.TrimSpace(string([]rune(lines[top-1])[x-1:x+maxPopupW+1])) != "" {
		t.Errorf("no gutter around the popup:\n%s\n%s", lines[top-1], lines[top])
	}
}

// A long edit error is cut so the edit popup stays above the Log rule.
func TestEditPopupLongErrorStaysInMainPane(t *testing.T) {
	m := resized(t, keysIn(t, onProperties(t, fake.New()), "j", "e"), 80, 24)
	m.edit.err = strings.Repeat("abcdefgh ", 80)
	footer, logRule := -1, -1
	for i, l := range strings.Split(screenText(m), "\n") {
		if strings.Contains(l, "└ enter save") {
			footer = i
		}
		if strings.Contains(l, "├ Log ") {
			logRule = i
		}
	}
	if footer < 0 || logRule < 0 || footer >= logRule {
		t.Errorf("popup footer row %d, Log rule row %d:\n%s", footer, logRule, screenText(m))
	}
}

// A long Pending Edit shows editPreviewLines rows in the confirm popup;
// cut further on a short terminal, the summary still counts every hidden
// line.
func TestConfirmCapsALongEdit(t *testing.T) {
	b := newConfirmBuilder(40)
	b.edits([]diffLine{{label: "Properties", text: strings.Repeat("abcdefghi ", 40), level: statusWarn}})
	all := len(wrapLines(strings.TrimSpace(strings.Repeat("abcdefghi ", 40)), b.valW))
	text := func(lines []string) string { return ansi.Strip(lines[len(lines)-1]) }
	lines := fitBlocks(b.blocks, 20)
	if len(lines) != editPreviewLines || !strings.Contains(text(lines), fmt.Sprintf("… %d more lines", all-editPreviewLines+1)) {
		t.Errorf("capped: %d lines, last %q", len(lines), text(lines))
	}
	lines = fitBlocks(b.blocks, 3)
	if len(lines) != 3 || !strings.Contains(text(lines), fmt.Sprintf("… %d more lines", all-2)) {
		t.Errorf("cut to 3: %d lines, last %q", len(lines), text(lines))
	}
}

// The confirm popup at 80×24 stays inside the main pane: the side panels
// and their right border are untouched.
func TestConfirmGolden80x24(t *testing.T) {
	screen := resized(t, keysIn(t, onOrders(t, fake.New()), "r"), 80, 24).View().Content
	requireScreenSize(t, screen, 80, 24)
	requireGolden(t, "confirm-queue-80x24", screen)
}

// At 80×24 the confirm popup fits in the main pane and still shows
// every field, the optional ones too.
func TestConfirmFitsAt80x24(t *testing.T) {
	m := resized(t, keysIn(t, onOrders(t, fake.New()), "r"), 80, 24)
	text := stripBoxes(m.View().Content)
	for _, want := range []string{"Source orders/$DLQ seq 2", "Target queue orders", "Body unchanged", "Edits none", "Markers removed", "MessageId kept ord-4002", "Scan locks up to", "y resubmit"} {
		if !strings.Contains(text, want) {
			t.Errorf("confirm at 80x24 lacks %q:\n%s", want, screenText(m))
		}
	}
	if strings.Contains(text, "more lines") {
		t.Errorf("confirm at 80x24 is cut:\n%s", screenText(m))
	}
}

func TestOptionsBar(t *testing.T) {
	bar := func(m Model) string { return ansi.Strip(m.renderOptions()) }
	m := keysIn(t, loaded(t), "3")
	if got := bar(m); !strings.Contains(got, "[ ] details") || strings.Contains(got, "ö") {
		t.Errorf("tab hint: %q", got)
	}
	if got := bar(resized(t, m, 115, 30)); strings.Contains(got, "space pick") || !strings.Contains(got, "[ ] details") {
		t.Errorf("115 columns: pick before tabs: %q", got)
	}
	m = keysIn(t, onOrders(t, fake.New()), "r")
	if got := strings.TrimSpace(bar(m)); got != "" {
		t.Errorf("confirm popup repeats its keys: %q", got)
	}
	next, _ := m.Update(press("y"))
	if got := strings.TrimSpace(bar(next.(Model))); got != "working…" {
		t.Errorf("busy: %q", got)
	}
}

func TestFitEntityPathKeepsSubscription(t *testing.T) {
	a := fitEntityPath("order-events/billing", 15)
	b := fitEntityPath("order-events/shipping", 15)
	if !strings.HasSuffix(strings.TrimSpace(a), "/billing") {
		t.Errorf("got %q, want /billing suffix", a)
	}
	if !strings.HasSuffix(strings.TrimSpace(b), "/shipping") {
		t.Errorf("got %q, want /shipping suffix", b)
	}
	if a == b {
		t.Errorf("sibling subscriptions collided: %q", a)
	}
	// Long subscription exceeding column budget still keeps "…/" + subscription prefix.
	la := fitEntityPath("very-long-topic/billing-events-eu", 15)
	lb := fitEntityPath("very-long-topic/shipping-events-eu", 15)
	if !strings.HasPrefix(la, "…/billing") || !strings.HasPrefix(lb, "…/shipping") || la == lb {
		t.Errorf("long subscription fallback collided: %q vs %q", la, lb)
	}
}

func TestMessageRowDropsTimeForNarrowAndLongSeq(t *testing.T) {
	// Side panel inner width at 80×24 is 24 cells (leftW=26).
	_, showTime, reasonW, _ := messageRowLayout(24, 2, 24)
	if showTime || reasonW < len("CleanupPending") {
		t.Errorf("80x24 narrow: showTime=%v reasonW=%d, want time dropped and full outcome fit", showTime, reasonW)
	}
	// Side panel inner width at 120×30 is 38 cells (leftW=40) with a 17-digit partitioned seq.
	_, showTimeLong, reasonWLong, _ := messageRowLayout(38, 17, 24)
	if showTimeLong || reasonWLong < len("CleanupPending") {
		t.Errorf("long seq: showTime=%v reasonW=%d, want time dropped", showTimeLong, reasonWLong)
	}
}

func TestMarkedRowWith17DigitSeqAt80x24(t *testing.T) {
	m := resized(t, onOrders(t, fake.New()), 80, 24)
	const bigSeq int64 = 12345678901234567
	m.messages.items[0].SequenceNumber = bigSeq
	m.messages.all[0].SequenceNumber = bigSeq
	m.msgCols = m.msgCols.add(m.messages.all)
	mk, _ := m.markKeyOf(bigSeq)
	m.setMark(mk, rowMark{outcome: bus.CleanupPending, source: "orders/$DLQ", target: bus.Target{Kind: bus.TargetQueue, Name: "orders"}})
	rows := m.messageRows(m.layout().leftW-2, 4)
	row0 := ansi.Strip(rows[0])
	row1 := ansi.Strip(rows[1])
	if !strings.Contains(row0, "…234567 CleanupPending") {
		t.Errorf("marked row at 80x24 = %q, want abbreviated seq + full CleanupPending", row0)
	}
	if !strings.Contains(row1, "MaxDeliveryCo…") {
		t.Errorf("unmarked row at 80x24 with 17-digit peer = %q, want readable reason", row1)
	}
}

func TestMessagesTitle80x24ShowsFilterAndPicks(t *testing.T) {
	m := resized(t, onOrders(t, fake.New()), 80, 24)
	// Typing a filter echoes in the Messages title at 80×24.
	typing := keysIn(t, m, "/", "d", "o", "w", "n")
	if s := screenText(typing); !strings.Contains(s, "/down▏") {
		t.Errorf("80x24 typing filter not visible in title:\n%s", s)
	}
	// Kept filter stays visible at 80×24.
	kept := keysIn(t, typing, "enter")
	if s := screenText(kept); !strings.Contains(s, "/down") {
		t.Errorf("80x24 kept filter not visible in title:\n%s", s)
	}
	// Picked count stays visible at 80×24, including with filter active.
	picked := keysIn(t, kept, "space")
	if s := screenText(picked); !strings.Contains(s, "1●") || !strings.Contains(s, "/down") {
		t.Errorf("80x24 picks+filter not visible in title:\n%s", s)
	}
}

func TestOptionsBarHidesBlockedKeysOnMarkedRows(t *testing.T) {
	be := fake.New()
	m := onOrders(t, be)
	seq := selectedSeq(t, m)
	mk, _ := m.markKeyOf(seq)
	m.setMark(mk, rowMark{outcome: bus.CleanupPending, source: "orders/$DLQ", target: bus.Target{Kind: bus.TargetQueue, Name: "orders"}})
	m.status = statusLine{}
	bar := ansi.Strip(m.renderOptions())
	if !strings.Contains(bar, "c finish cleanup") || strings.Contains(bar, "r resubmit") || strings.Contains(bar, "e set prop") || strings.Contains(bar, "E edit body") {
		t.Errorf("CleanupPending bar = %q", bar)
	}

	// Picking a CleanupPending row and moving to an ordinary row still hides r resubmit.
	pickedMarked := keysIn(t, m, "space", "j")
	pickedMarked.status = statusLine{}
	if bar := ansi.Strip(pickedMarked.renderOptions()); strings.Contains(bar, "r resubmit") {
		t.Errorf("ordinary cursor with picked CleanupPending should hide r resubmit: %q", bar)
	}

	m.setMark(mk, rowMark{outcome: bus.SendUncertain, source: "orders/$DLQ", target: bus.Target{Kind: bus.TargetQueue, Name: "orders"}})
	bar = ansi.Strip(m.renderOptions())
	if !strings.Contains(bar, "r resubmit") || strings.Contains(bar, "e set prop") || strings.Contains(bar, "E edit body") {
		t.Errorf("SendUncertain bar = %q", bar)
	}

	nsBar := ansi.Strip(loaded(t).renderOptions())
	if strings.Contains(nsBar, "[ ] details") {
		t.Errorf("Namespaces bar should not advertise [ ] details: %q", nsBar)
	}
}
