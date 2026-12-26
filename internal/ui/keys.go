package ui

import "charm.land/bubbles/v2/key"

// keyMap holds every binding lazybus knows in this build. Only bindings that
// are implemented are listed, so the options bar and the `?` menu never
// advertise a key that does nothing.
type keyMap struct {
	FocusNamespaces key.Binding
	FocusEntities   key.Binding
	FocusMessages   key.Binding
	FocusMain       key.Binding
	PrevPanel       key.Binding
	NextPanel       key.Binding
	Down            key.Binding
	Up              key.Binding
	Top             key.Binding
	Bottom          key.Binding
	HalfDown        key.Binding
	HalfUp          key.Binding
	PrevTab         key.Binding
	NextTab         key.Binding
	Help            key.Binding
	Back            key.Binding
	Quit            key.Binding
	ForceQuit       key.Binding
	Filter          key.Binding
	Jump            key.Binding
	Refresh         key.Binding
	Copy            key.Binding
	CopyID          key.Binding
	Zoom            key.Binding
	Recent          key.Binding

	Open          key.Binding // Namespaces, Entities
	FocusMainOp   key.Binding // Messages: enter
	SubQueue      key.Binding // Messages: tab
	LoadAll       key.Binding // Messages: L
	Resubmit      key.Binding // Messages, Main: r
	FinishCleanup key.Binding // Messages, Main: c
	Delete        key.Binding // Messages, Main: D
	Export        key.Binding // Messages, Main: w
	Sort          key.Binding // Entities: s
	Pick          key.Binding // Messages: space
	PickRange     key.Binding // Messages: v
	PickReason    key.Binding // Messages: A

	EditBody   key.Binding // Messages, Main (Body tab): E
	AddPropMsg key.Binding // Messages: e (add with an empty key)
	EditProp   key.Binding // Main (Properties tab): e
	EditField  key.Binding // Main (System tab): e
	AddProp    key.Binding // Main (Properties tab): a
	RemoveProp key.Binding // Main (Properties tab): d
	Discard    key.Binding // Messages, Main: x

	EditSave   key.Binding // Property Edit popup: enter
	EditNext   key.Binding
	EditPrev   key.Binding
	EditType   key.Binding // ← → on the Type field (help only)
	EditCancel key.Binding

	Confirm  key.Binding // destructive popups: y only (spec §2)
	Cancel   key.Binding
	ToggleID key.Binding // resubmit popup: m

	HelpUp    key.Binding
	HelpDown  key.Binding
	HelpClose key.Binding
	HelpErase key.Binding

	FilterKeep  key.Binding // / input: enter
	FilterClear key.Binding // / input: esc
	FilterMove  key.Binding // / input: ↑ ↓ (help only)
	JumpOpen    key.Binding
	JumpCancel  key.Binding
	JumpUp      key.Binding
	JumpDown    key.Binding

	Search      key.Binding // Main: / (help only; keys.Filter handles it)
	NextMatch   key.Binding // Main: n
	PrevMatch   key.Binding // Main: N
	SearchKeep  key.Binding // / input on the main pane: enter
	SearchClear key.Binding // / input on the main pane: esc
}

var keys = keyMap{
	FocusNamespaces: key.NewBinding(key.WithKeys("1"), key.WithHelp("1", "focus Namespaces")),
	FocusEntities:   key.NewBinding(key.WithKeys("2"), key.WithHelp("2", "focus Entities")),
	FocusMessages:   key.NewBinding(key.WithKeys("3"), key.WithHelp("3", "focus Messages")),
	FocusMain:       key.NewBinding(key.WithKeys("0"), key.WithHelp("0", "inspect")),
	PrevPanel:       key.NewBinding(key.WithKeys("h", "left"), key.WithHelp("h ←", "previous panel")),
	NextPanel:       key.NewBinding(key.WithKeys("l", "right"), key.WithHelp("l →", "next panel / open")),
	Down:            key.NewBinding(key.WithKeys("j", "down"), key.WithHelp("j ↓", "move down")),
	Up:              key.NewBinding(key.WithKeys("k", "up"), key.WithHelp("k ↑", "move up")),
	Top:             key.NewBinding(key.WithKeys("g", "home"), key.WithHelp("g", "top")),
	Bottom:          key.NewBinding(key.WithKeys("G", "end"), key.WithHelp("G", "bottom")),
	HalfDown:        key.NewBinding(key.WithKeys("ctrl+d"), key.WithHelp("ctrl-d", "half page down")),
	HalfUp:          key.NewBinding(key.WithKeys("ctrl+u"), key.WithHelp("ctrl-u", "half page up")),
	PrevTab:         key.NewBinding(key.WithKeys("[", "ö"), key.WithHelp("[ ö", "previous main tab")),
	NextTab:         key.NewBinding(key.WithKeys("]", "ä"), key.WithHelp("] ä", "next main tab")),
	Help:            key.NewBinding(key.WithKeys("?"), key.WithHelp("?", "keybindings")),
	Back:            key.NewBinding(key.WithKeys("esc"), key.WithHelp("esc", "back")),
	Quit:            key.NewBinding(key.WithKeys("q"), key.WithHelp("q", "quit")),
	ForceQuit:       key.NewBinding(key.WithKeys("ctrl+c"), key.WithHelp("ctrl-c", "quit")),
	Filter:          key.NewBinding(key.WithKeys("/"), key.WithHelp("/", "filter")),
	Jump:            key.NewBinding(key.WithKeys(":"), key.WithHelp(":", "jump")),
	Refresh:         key.NewBinding(key.WithKeys("R"), key.WithHelp("R", "refresh panel")),
	Copy:            key.NewBinding(key.WithKeys("y"), key.WithHelp("y", "copy body / value / field")),
	CopyID:          key.NewBinding(key.WithKeys("Y"), key.WithHelp("Y", "copy MessageId")),
	Recent:          key.NewBinding(key.WithKeys("ctrl+r"), key.WithHelp("ctrl-r", "recent entities")),
	Zoom:            key.NewBinding(key.WithKeys("+"), key.WithHelp("+", "zoom")),

	Open:        key.NewBinding(key.WithKeys("enter"), key.WithHelp("enter", "open")),
	FocusMainOp: key.NewBinding(key.WithKeys("enter"), key.WithHelp("enter", "inspect")),
	SubQueue:    key.NewBinding(key.WithKeys("tab"), key.WithHelp("tab", "DLQ/Active")),
	LoadAll:     key.NewBinding(key.WithKeys("L"), key.WithHelp("L", "load all")),

	Resubmit:      key.NewBinding(key.WithKeys("r"), key.WithHelp("r", "resubmit")),
	FinishCleanup: key.NewBinding(key.WithKeys("c"), key.WithHelp("c", "finish cleanup")),
	Delete:        key.NewBinding(key.WithKeys("D"), key.WithHelp("D", "delete")),
	Export:        key.NewBinding(key.WithKeys("w"), key.WithHelp("w", "export")),
	Sort:          key.NewBinding(key.WithKeys("s"), key.WithHelp("s", "sort path / DLQ")),
	Pick:          key.NewBinding(key.WithKeys("space"), key.WithHelp("space", "pick")),
	PickRange:     key.NewBinding(key.WithKeys("v"), key.WithHelp("v", "pick range")),
	PickReason:    key.NewBinding(key.WithKeys("A"), key.WithHelp("A", "pick same reason / all")),

	EditBody:   key.NewBinding(key.WithKeys("E"), key.WithHelp("E", "edit body")),
	AddPropMsg: key.NewBinding(key.WithKeys("e"), key.WithHelp("e", "set prop")),
	EditProp:   key.NewBinding(key.WithKeys("e"), key.WithHelp("e", "edit prop")),
	EditField:  key.NewBinding(key.WithKeys("e"), key.WithHelp("e", "edit ✎ field")),
	AddProp:    key.NewBinding(key.WithKeys("a"), key.WithHelp("a", "add prop")),
	RemoveProp: key.NewBinding(key.WithKeys("d"), key.WithHelp("d", "remove prop")),
	Discard:    key.NewBinding(key.WithKeys("x"), key.WithHelp("x", "discard edits")),

	EditSave:   key.NewBinding(key.WithKeys("enter"), key.WithHelp("enter", "save")),
	EditNext:   key.NewBinding(key.WithKeys("tab", "down"), key.WithHelp("tab ↓", "next field")),
	EditPrev:   key.NewBinding(key.WithKeys("shift+tab", "up"), key.WithHelp("⇧tab ↑", "previous field")),
	EditType:   key.NewBinding(key.WithKeys("left", "right"), key.WithHelp("← →", "change type")),
	EditCancel: key.NewBinding(key.WithKeys("esc"), key.WithHelp("esc", "cancel")),

	Confirm:  key.NewBinding(key.WithKeys("y"), key.WithHelp("y", "confirm (enter does nothing)")),
	Cancel:   key.NewBinding(key.WithKeys("n", "esc"), key.WithHelp("n esc", "cancel")),
	ToggleID: key.NewBinding(key.WithKeys("m"), key.WithHelp("m", "MessageId keep/new")),

	HelpUp:    key.NewBinding(key.WithKeys("up", "ctrl+p"), key.WithHelp("↑", "scroll up")),
	HelpDown:  key.NewBinding(key.WithKeys("down", "ctrl+n"), key.WithHelp("↓", "scroll down")),
	HelpClose: key.NewBinding(key.WithKeys("esc", "enter"), key.WithHelp("esc", "close")),
	HelpErase: key.NewBinding(key.WithKeys("backspace"), key.WithHelp("backspace", "erase")),

	FilterKeep:  key.NewBinding(key.WithKeys("enter"), key.WithHelp("enter", "keep filter")),
	FilterClear: key.NewBinding(key.WithKeys("esc"), key.WithHelp("esc", "clear filter")),
	FilterMove:  key.NewBinding(key.WithKeys("up", "down"), key.WithHelp("↑ ↓", "move")),
	JumpOpen:    key.NewBinding(key.WithKeys("enter"), key.WithHelp("enter", "open")),
	JumpCancel:  key.NewBinding(key.WithKeys("esc"), key.WithHelp("esc", "cancel")),
	JumpUp:      key.NewBinding(key.WithKeys("up", "ctrl+p"), key.WithHelp("↑", "previous")),
	JumpDown:    key.NewBinding(key.WithKeys("down", "ctrl+n"), key.WithHelp("↓", "next")),

	Search:      key.NewBinding(key.WithKeys("/"), key.WithHelp("/", "search")),
	NextMatch:   key.NewBinding(key.WithKeys("n"), key.WithHelp("n", "next match")),
	PrevMatch:   key.NewBinding(key.WithKeys("N"), key.WithHelp("N", "previous match")),
	SearchKeep:  key.NewBinding(key.WithKeys("enter"), key.WithHelp("enter", "keep search")),
	SearchClear: key.NewBinding(key.WithKeys("esc"), key.WithHelp("esc", "clear search")),
}

// contextBindings are the keys specific to one context.
func contextBindings(c ContextID) []key.Binding {
	switch c {
	case CtxNamespaces:
		return []key.Binding{keys.Open}
	case CtxEntities:
		return []key.Binding{keys.Open, keys.Sort}
	case CtxMessages:
		return []key.Binding{keys.FocusMainOp, keys.SubQueue, keys.LoadAll, keys.Resubmit, keys.FinishCleanup,
			keys.Delete, keys.Export, keys.AddPropMsg, keys.EditBody, keys.Discard, keys.Pick, keys.PickRange, keys.PickReason}
	case CtxMain:
		return []key.Binding{keys.Back, keys.Resubmit, keys.FinishCleanup, keys.Delete, keys.Export,
			keys.EditBody, keys.EditProp, keys.AddProp, keys.RemoveProp, keys.EditField, keys.Discard,
			keys.Search, keys.NextMatch, keys.PrevMatch}
	case CtxHelp:
		return []key.Binding{keys.HelpUp, keys.HelpDown, keys.HelpErase, keys.HelpClose}
	case CtxFilter:
		return []key.Binding{keys.FilterKeep, keys.FilterClear, keys.FilterMove}
	case CtxSearch:
		return []key.Binding{keys.SearchKeep, keys.SearchClear}
	case CtxRecent:
		return []key.Binding{keys.JumpOpen, keys.JumpCancel, keys.JumpUp, keys.JumpDown}
	case CtxJump:
		return []key.Binding{keys.JumpOpen, keys.JumpCancel, keys.JumpUp, keys.JumpDown}
	case CtxEdit:
		return []key.Binding{keys.EditSave, keys.EditNext, keys.EditPrev, keys.EditType, keys.EditCancel}
	}
	return nil
}

// changesBroker reports whether h belongs to a key --read-only disables.
func changesBroker(h key.Help) bool {
	return h == keys.Resubmit.Help() || h == keys.FinishCleanup.Help() || h == keys.Delete.Help()
}

// confirmBindings are the keys of the Resubmit and Finish Cleanup confirm
// popups, listed in the help menu where r and c work.
func confirmBindings() []key.Binding {
	return []key.Binding{keys.Confirm, keys.Cancel, keys.ToggleID}
}

// globalBindings are the keys every panel context accepts.
func globalBindings() []key.Binding {
	return []key.Binding{
		keys.FocusNamespaces, keys.FocusEntities, keys.FocusMessages, keys.FocusMain,
		keys.PrevPanel, keys.NextPanel, keys.Down, keys.Up, keys.Top, keys.Bottom,
		keys.HalfDown, keys.HalfUp, keys.PrevTab, keys.NextTab,
		keys.Filter, keys.Jump, keys.Refresh, keys.Copy, keys.CopyID, keys.Zoom, keys.Recent, keys.Help, keys.Quit,
	}
}

// optionFlags say which context keys apply to the selected message.
type optionFlags struct {
	loadAll bool    // L: entity open and more pages may follow (DLQ or Active, including --read-only)
	repair  bool    // r: DLQ tab, not --read-only, and allowed for the selected row / picks
	del     bool    // D: DLQ tab, not --read-only, entity open with a message or picks
	pick    bool    // space: entity open with a message or picks (DLQ or Active, including --read-only)
	export  bool    // w: entity open with a message or picks (DLQ or Active, including --read-only)
	cleanup bool    // c: a CleanupPending row, not --read-only
	edit    bool    // edit keys: DLQ tab with an editable message selected
	discard bool    // x: the message has Pending Edits (and is editable)
	search  bool    // n N: a main pane search term is set
	tab     mainTab // main pane tab: which edit keys it takes
}

// tabsHint is the options bar entry for the main pane tabs ([ ] and
// ö ä; the ? menu lists both).
var tabsHint = key.NewBinding(key.WithKeys("[", "]"), key.WithHelp("[ ]", "details"))

// optionsBindings are the keys shown in the options bar for context c. A
// popup's bar is empty because its own bottom border lists its controls.
func optionsBindings(c ContextID, f optionFlags) []key.Binding { //nolint:gocognit,gocyclo // flat table: one case per key with the one-line condition under which the options bar shows it
	switch c {
	case CtxHelp, CtxJump, CtxRecent, CtxConfirm, CtxEdit, CtxBusy:
		return nil
	}
	var out []key.Binding
	for _, b := range contextBindings(c) {
		switch b.Help() {
		case keys.PickRange.Help(), keys.PickReason.Help():
			continue // in the ? menu; the bar has room for space only
		case keys.LoadAll.Help():
			if !f.loadAll {
				continue
			}
		case keys.Resubmit.Help():
			if !f.repair {
				continue
			}
		case keys.Delete.Help():
			if !f.del {
				continue
			}
		case keys.Pick.Help():
			if !f.pick {
				continue
			}
		case keys.Export.Help():
			if !f.export {
				continue
			}
		case keys.FinishCleanup.Help():
			if !f.cleanup {
				continue
			}
		case keys.Discard.Help():
			if !f.edit || !f.discard {
				continue
			}
		case keys.AddPropMsg.Help():
			if !f.edit {
				continue
			}
		case keys.EditBody.Help():
			if !f.edit || c == CtxMain && f.tab != tabBody {
				continue
			}
		case keys.EditProp.Help(), keys.AddProp.Help(), keys.RemoveProp.Help():
			if !f.edit || f.tab != tabProperties {
				continue
			}
		case keys.EditField.Help():
			if !f.edit || f.tab != tabSystem {
				continue
			}
		case keys.NextMatch.Help(), keys.PrevMatch.Help():
			if !f.search {
				continue
			}
		}
		out = append(out, b)
	}
	if c != CtxNamespaces {
		out = append(out, tabsHint)
	}
	if c.isSide() {
		out = append(out, keys.Filter)
	}
	if c == CtxMain {
		out = append(out, keys.Zoom)
	}
	return append(out, keys.Jump, keys.Help, keys.Quit)
}
