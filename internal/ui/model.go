// Package ui is the Bubble Tea front end of lazybus. It talks to the broker
// only through the interfaces in internal/bus, and every broker call runs as
// a tea.Cmd that returns a message; Update never blocks.
package ui

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"time"

	"charm.land/bubbles/v2/key"
	"charm.land/bubbles/v2/spinner"
	tea "charm.land/bubbletea/v2"

	"github.com/samuelstrom93/lazybus/internal/bus"
	"github.com/samuelstrom93/lazybus/internal/recent"
)

// Options configure the UI.
type Options struct {
	// ReadOnly disables every state-changing key and shows READ-ONLY.
	ReadOnly bool
	// Location is the time zone times are shown in; nil means time.Local.
	Location *time.Location
	// Now is the clock; nil means time.Now.
	Now func() time.Time
	// CallTimeout bounds every broker call; zero means DefaultCallTimeout.
	CallTimeout time.Duration
	// Recent keeps the entities opened last, for ctrl-r; nil keeps none
	// (--demo, tests).
	Recent *recent.Store
	// ExportDir is the directory w writes JSONL exports to; empty uses
	// export.DefaultDir(os.Getenv).
	ExportDir string
	// ExportDays is how many days exports and backups are kept; 0 keeps them
	// until the user removes them.
	ExportDays int
	// PruneExports removes the ones older than ExportDays at start.
	PruneExports bool
}

// DefaultCallTimeout is the per-call deadline for broker calls.
const DefaultCallTimeout = 30 * time.Second

// mainTab is a tab of the main pane.
type mainTab int

const (
	tabBody mainTab = iota
	tabProperties
	tabSystem
	tabCount
)

func (t mainTab) String() string {
	return [...]string{"Body", "Properties", "System"}[t]
}

// list is the state of one side panel.
type list[T any] struct {
	// all holds every loaded item in display order; items the visible
	// ones: all, or those matching filter. items[i] is all[idx[i]]; idx
	// is nil when no filter is set. The cursor indexes items. Replace all
	// only through setAll, which re-applies the filter.
	all     []T
	items   []T
	idx     []int
	filter  string
	cursor  int
	offset  int
	loading bool
	err     error
	req     int  // id of the newest load; older responses are dropped
	more    bool // the last page was not empty: another page may follow

	cancel context.CancelFunc // cancels the newest load
}

// setAll replaces the items and applies the filter, matching each item's
// visible text (text). The cursor is left to the caller; it is clamped.
func (l *list[T]) setAll(all []T, text func(T) string) {
	l.all = all
	l.applyFilter(text)
}

// applyFilter recomputes the visible items: a case-insensitive substring
// match of the filter on each item's text.
func (l *list[T]) applyFilter(text func(T) string) {
	if l.filter == "" {
		l.items, l.idx = l.all, nil
	} else {
		f := strings.ToLower(l.filter)
		var items []T
		var idx []int
		for i, it := range l.all {
			if strings.Contains(strings.ToLower(text(it)), f) {
				items = append(items, it)
				idx = append(idx, i)
			}
		}
		l.items, l.idx = items, idx
	}
	l.move(l.cursor)
}

// allIndex maps a visible index to its index in all; -1 when out of range.
func (l list[T]) allIndex(i int) int {
	if i < 0 || i >= len(l.items) {
		return -1
	}
	if l.idx == nil {
		return i
	}
	return l.idx[i]
}

// visibleIndex maps an index in all to its visible index; -1 when the
// filter hides it.
func (l list[T]) visibleIndex(i int) int {
	if l.idx == nil {
		if i < 0 || i >= len(l.items) {
			return -1
		}
		return i
	}
	for v, a := range l.idx {
		if a == i {
			return v
		}
	}
	return -1
}

// begin starts a new load: it cancels the one in flight (its response
// will be dropped by req anyway) and returns a context with the per-call
// deadline. The caller's command must call the returned cancel when done.
func (l *list[T]) begin(timeout time.Duration) (context.Context, context.CancelFunc, int) {
	if l.cancel != nil {
		l.cancel()
	}
	l.req++
	l.loading = true
	l.err = nil
	ctx, cancel := context.WithTimeout(context.Background(), timeout)
	l.cancel = cancel
	return ctx, cancel, l.req
}

// reset cancels any load in flight and empties the list, filter included.
// Responses to earlier loads are dropped.
func (l *list[T]) reset() {
	if l.cancel != nil {
		l.cancel()
	}
	*l = list[T]{req: l.req + 1}
}

func (l *list[T]) selected() (T, bool) {
	var zero T
	if l.cursor < 0 || l.cursor >= len(l.items) {
		return zero, false
	}
	return l.items[l.cursor], true
}

// move puts the cursor at i, clamped to the list.
func (l *list[T]) move(i int) {
	l.cursor = max(0, min(i, len(l.items)-1))
}

// scrollTo keeps the cursor inside a window of n rows.
func (l *list[T]) scrollTo(n int) {
	if n <= 0 {
		return
	}
	if l.cursor < l.offset {
		l.offset = l.cursor
	}
	if l.cursor >= l.offset+n {
		l.offset = l.cursor - n + 1
	}
	l.offset = max(0, min(l.offset, len(l.items)-n))
}

type logEntry struct {
	at    time.Time
	text  string
	err   bool
	level statusLevel
	path  string // file named in text; shortened when the log is too narrow
}

type helpState struct {
	filter string
	offset int
}

// Model is the root Bubble Tea model.
type Model struct {
	be   bus.Backend
	opts Options

	width, height int

	stack    ContextStack
	lastSide ContextID // side panel that stays expanded while main is focused

	namespaces list[nsRow]
	entities   list[bus.Entity]
	messages   list[bus.Message]
	// msgCols are the column widths of messages.all, kept in step with it
	// so a frame does not measure every loaded row.
	msgCols msgCols

	disc    discoveryState
	discSem chan struct{} // bounds the discovery calls in flight
	sortDLQ bool          // s: Entities sorted by DLQ count, not path

	openNS     *bus.Namespace
	openEntity *bus.Entity
	subQueue   bus.SubQueue

	tab        mainTab
	zoom       bool // +: the main pane takes the full width while focused
	mainScroll int
	// mainCursor is the selected row on the Properties and System tabs:
	// what y copies.
	mainCursor int

	// afterPage is the cursor index to apply when the next page arrives:
	// a repair removed the last loaded row, and the next message is on
	// that page.
	afterPage    int
	hasAfterPage bool
	// keepIndex is the cursor index to restore after a refresh (R): pages
	// load until it is loaded, keepLoaded rows (the rows loaded at R) are
	// loaded, or the list ends.
	keepIndex    int
	keepLoaded   int
	hasKeepIndex bool
	// loadAll is true while L is sequentially peeking pages up to loadAllCap.
	loadAll bool

	jump   jumpState   // the : popup (CtxJump)
	search searchState // the main pane search (/ on the main pane)

	recents []recent.Entry // newest first (ctrl-r)
	recent  recentState    // the ctrl-r popup (CtxRecent)
	// afterEntities is the entity to open once the open namespace's
	// entities arrive: picked in the ctrl-r popup.
	afterEntities *bus.Entity
	clip          clipboard

	log  []logEntry
	help helpState

	// status is the status bar text (an outcome or a refusal); the next
	// key clears it.
	status statusLine
	// marks are the rows that keep an outcome (SendUncertain,
	// CleanupPending). Copied on write.
	marks   map[markKey]rowMark
	confirm confirmState // the open confirm popup (CtxConfirm)
	picks   pickState    // the picked rows of the open list (space, v, A)
	edit    editState    // the open edit popup (CtxEdit)
	// pending holds the Pending Edits per DLQ message, in memory only.
	// Copied on write. editRev numbers the edits (pending.rev).
	pending map[markKey]pending
	editRev int
	busy    busyState // the busy popup (CtxBusy)
	// planID is the running pre-check, planCancel cancels it (startPlan).
	planID     int
	planCancel context.CancelFunc
	batchRun   batchRunState  // active single/multi-chunk bulk resubmit
	deleteRun  deleteRunState // active single/multi-chunk bulk delete
	// quitAfterCall is the quit (tea.Quit or tea.Interrupt) a signal asked
	// for during a state-changing call; run once the outcome is in.
	quitAfterCall tea.Cmd
	exit          exitReport // the outcome of that call, for ExitReport
	spin          spinner.Model
	// quitAsked is set by a q that open marks held back: the next key,
	// if q, quits.
	quitAsked bool

	// lines caches the main pane content of the selected message, so a
	// large body is not re-formatted on every keystroke. A pointer: the
	// Model is copied by value on every Update.
	lines *linesCache
	// strip caches the failure strip of the selected message, which every
	// frame shows on every tab. A pointer for the same reason as lines.
	strip *stripCache
}

// New returns the root model for backend be.
func New(be bus.Backend, opts Options) Model {
	if opts.Location == nil {
		opts.Location = time.Local
	}
	if opts.Now == nil {
		opts.Now = time.Now
	}
	if opts.CallTimeout <= 0 {
		opts.CallTimeout = DefaultCallTimeout
	}
	m := Model{
		lines:      &linesCache{},
		strip:      &stripCache{},
		be:         be,
		opts:       opts,
		stack:      NewContextStack(CtxNamespaces),
		lastSide:   CtxNamespaces,
		namespaces: list[nsRow]{loading: true},
		disc:       newDiscovery(),
		discSem:    make(chan struct{}, maxParallelDiscovery),
		spin:       spinner.New(spinner.WithSpinner(spinner.MiniDot)),
		clip:       newClipboard(),
		search:     searchState{line: -1},
	}
	if opts.Recent != nil {
		entries, err := opts.Recent.Load()
		if err != nil {
			m.logf(true, "read recent entities %s: %v", opts.Recent.Path(), err)
		}
		m.recents = entries
	}
	return m
}

// Messages returned by broker commands.
type (
	entitiesLoadedMsg struct {
		req     int
		ns      bus.Namespace
		items   []bus.Entity
		err     error
		cascade bool // open the first entity (startup)
		keep    bool // a refresh: keep the cursor on the same entity
	}
	messagesLoadedMsg struct {
		req   int
		ns    bus.Namespace
		ent   bus.Entity
		sub   bus.SubQueue
		from  int64 // first sequence number asked for; > 0 for a next page
		items []bus.Message
		err   error
	}
)

// call runs one broker call. A panic in the backend becomes an error, so a
// broken backend never takes the UI down.
func call[T any](f func() (T, error)) (v T, err error) {
	defer func() {
		if r := recover(); r != nil {
			err = fmt.Errorf("internal error: %v", r)
		}
	}()
	return f()
}

// Init starts namespace discovery.
func (m Model) Init() tea.Cmd {
	if m.opts.PruneExports {
		return tea.Batch(m.discover(), m.pruneExports())
	}
	return m.discover()
}

func (m *Model) loadEntities(ns bus.Namespace, cascade, keep bool) tea.Cmd {
	ctx, cancel, req := m.entities.begin(m.opts.CallTimeout)
	be := m.be
	return func() tea.Msg {
		defer cancel()
		items, err := call(func() ([]bus.Entity, error) { return be.ListEntities(ctx, ns) })
		return entitiesLoadedMsg{req: req, ns: ns, items: items, err: err, cascade: cascade, keep: keep}
	}
}

// peek loads the first page of ent's sub-queue, replacing the list.
func (m *Model) peek(ns bus.Namespace, ent bus.Entity, sub bus.SubQueue) tea.Cmd {
	m.resetMessages()
	return m.peekFrom(ns, ent, sub, 0)
}

// resetMessages empties the message list and drops the cached main pane
// lines, which belong to the old list.
func (m *Model) resetMessages() {
	m.messages.reset()
	m.msgCols = msgCols{}
	m.hasAfterPage = false
	m.hasKeepIndex = false
	m.loadAll = false
	m.clearLines()
}

// resetMain puts the main pane back at its top: another message or tab.
func (m *Model) resetMain() {
	m.mainScroll = 0
	m.mainCursor = 0
	m.search.line = -1
}

func (m *Model) clearLines() {
	if m.lines != nil {
		*m.lines = linesCache{}
	}
}

// keepIndexOrLoad is a refresh's next step once a page arrived: the cursor
// goes back to keepIndex, now on whatever message is there, or the next
// page loads first when that index is not loaded yet, fewer rows than at R
// are loaded, and more may follow. The bound keeps a filter that lost its
// matches, or a shrunk list, from paging through the whole DLQ. The cursor
// moves only when paging is done.
func (m *Model) keepIndexOrLoad() tea.Cmd {
	l := &m.messages
	if m.keepIndex >= len(l.items) && len(l.all) < m.keepLoaded && l.more && len(l.all) > 0 && m.openNS != nil && m.openEntity != nil {
		return m.peekFrom(*m.openNS, *m.openEntity, m.subQueue, l.all[len(l.all)-1].SequenceNumber+1)
	}
	m.hasKeepIndex = false
	m.resetMain()
	l.move(m.keepIndex)
	return nil
}

// loadMore loads the page after the last message when the cursor is on
// the last row and the last page was not empty. Only an empty page ends
// paging: a short page can be followed by messages enqueued since.
func (m *Model) loadMore() tea.Cmd {
	l := &m.messages
	atEnd := len(l.items) > 0 && l.cursor == len(l.items)-1
	// A filter that hides every loaded row: the next page may hold matches.
	if len(l.items) == 0 && l.filter != "" && len(l.all) > 0 {
		atEnd = true
	}
	if !l.more || l.loading || !atEnd || m.openNS == nil || m.openEntity == nil {
		return nil
	}
	return m.peekFrom(*m.openNS, *m.openEntity, m.subQueue, l.all[len(l.all)-1].SequenceNumber+1)
}

func (m *Model) peekFrom(ns bus.Namespace, ent bus.Entity, sub bus.SubQueue, from int64) tea.Cmd {
	return m.peekPage(ns, ent, sub, from, bus.PageSize)
}

func (m *Model) peekPage(ns bus.Namespace, ent bus.Entity, sub bus.SubQueue, from int64, maxItems int) tea.Cmd {
	ctx, cancel, req := m.messages.begin(m.opts.CallTimeout)
	be := m.be
	return func() tea.Msg {
		defer cancel()
		items, err := call(func() ([]bus.Message, error) {
			return be.Peek(ctx, bus.PeekRequest{
				Namespace: ns, Entity: ent, SubQueue: sub, FromSequence: from, Max: maxItems,
			})
		})
		return messagesLoadedMsg{req: req, ns: ns, ent: ent, sub: sub, from: from, items: items, err: err}
	}
}

func (m *Model) logf(isErr bool, format string, args ...any) {
	level := statusInfo
	if isErr {
		level = statusErr
	}
	m.logLevel(level, format, args...)
}

func (m *Model) logLevel(level statusLevel, format string, args ...any) {
	m.log = append(m.log, logEntry{
		at:    m.opts.Now(),
		text:  fmt.Sprintf(format, args...),
		err:   level == statusErr || level == statusWarn,
		level: level,
	})
}

// errText is the log line for a failed call: a *bus.Error already names
// its operation.
func errText(op string, err error) string {
	var be *bus.Error
	if errors.As(err, &be) && be.Op != "" {
		return be.Error()
	}
	return op + " failed: " + err.Error()
}

func entityLabel(e bus.Entity, sub bus.SubQueue) string {
	if sub == bus.DeadLetter {
		return e.Path + "/$DLQ"
	}
	return e.Path
}

// Update handles messages.
func (m Model) Update(msg tea.Msg) (tea.Model, tea.Cmd) { //nolint:gocyclo // bubbletea message dispatch, one case per message type; the handling is in the called methods (cognitive complexity stays under 20)
	var cmd tea.Cmd
	switch msg := msg.(type) {
	case tea.WindowSizeMsg:
		m.width, m.height = msg.Width, msg.Height

	case configuredLoadedMsg:
		m, cmd = m.configuredLoaded(msg)

	case subscriptionsLoadedMsg:
		m, cmd = m.subscriptionsLoaded(msg)

	case subNamespacesLoadedMsg:
		m = m.subNamespacesLoaded(msg)

	case entitiesLoadedMsg:
		m, cmd = m.entitiesLoaded(msg)

	case messagesLoadedMsg:
		m, cmd = m.messagesLoaded(msg)

	case preCheckMsg:
		if msg.id != m.planID {
			return m, nil // canceled with esc
		}
		return m.Update(msg.done)

	case planDoneMsg:
		m, cmd = m.planDone(msg)

	case repairDoneMsg:
		start := len(m.log)
		m, cmd = m.repairDone(msg)
		cmd = m.finishCall(cmd, repairFailed(msg), start)

	case batchPlanDoneMsg:
		m, cmd = m.batchPlanDone(msg)

	case batchDoneMsg:
		m, cmd = m.batchDone(msg)

	case deletePlanDoneMsg:
		m, cmd = m.deletePlanDone(msg)

	case deleteDoneMsg:
		m, cmd = m.deleteDone(msg)

	case recentSavedMsg:
		if msg.err != nil {
			m.logf(true, "save recent entities: %v", msg.err)
		}

	case exportDoneMsg:
		m = m.exportDone(msg)

	case exportsPrunedMsg:
		m = m.exportsPruned(msg)

	case deferredQuitMsg:
		m.quitAfterCall = msg.quit
		if m.inMultiChunk() {
			m.setStatus(statusWarn, "quit after the current chunk finishes")
		} else {
			m.setStatus(statusWarn, "quit after the call finishes")
		}

	case editorDoneMsg:
		m = m.editorDone(msg)

	case tea.PasteMsg:
		if m.stack.Top() == CtxEdit && !m.tooSmall() {
			m = m.paste(msg.Content)
		}

	case spinner.TickMsg:
		// A tick after the busy popup closed ends the tick chain.
		if m.stack.Top() == CtxBusy {
			m.spin, cmd = m.spin.Update(msg)
		}

	case tea.KeyPressMsg:
		m, cmd = m.handleKey(msg)
	}
	m.clampScroll()
	return m, cmd
}

// entitiesLoaded applies the entity list of the current request.
func (m Model) entitiesLoaded(msg entitiesLoadedMsg) (Model, tea.Cmd) {
	if msg.req != m.entities.req {
		return m, nil
	}
	m.entities.loading = false
	m.entities.cancel = nil
	var partial *bus.PartialError
	if errors.As(msg.err, &partial) {
		// A usable list with a part missing (Basic tier: no topics).
		m.logf(true, "%s", errText("list topics "+msg.ns.Name, partial.Err))
		msg.err = nil
	}
	m.entities.err = msg.err
	after := m.afterEntities
	m.afterEntities = nil
	if msg.err != nil {
		m.logf(true, "%s", errText("list entities "+msg.ns.Name, msg.err))
		return m, nil
	}
	prev, hadPrev := m.entities.selected()
	m.entities.setAll(sortEntities(msg.items, m.sortDLQ), m.entityText)
	if msg.keep && hadPrev {
		m.selectEntity(prev)
	} else {
		m.entities.offset = 0
		m.entities.move(0)
	}
	m.logf(false, "list entities %s → %d", msg.ns.Name, len(msg.items))
	if after != nil {
		return m.openRecentEntity(*after)
	}
	if ent, ok := m.entities.selected(); ok && msg.cascade {
		m.openEntity = &ent
		cmd := tea.Batch(m.peek(msg.ns, ent, m.subQueue), m.remember(msg.ns, ent))
		return m, cmd
	}
	return m, nil
}

// messagesLoaded applies a page of messages of the current request: a
// first page replaces the list, a next page (from > 0) is appended.
func (m Model) messagesLoaded(msg messagesLoadedMsg) (Model, tea.Cmd) {
	if msg.req != m.messages.req {
		return m, nil
	}
	m.messages.loading = false
	m.messages.cancel = nil
	m.messages.err = msg.err
	label := entityLabel(msg.ent, msg.sub)
	if msg.err != nil {
		// A failed next page keeps the rows and `more`, so moving onto
		// the last row again retries.
		if m.isSessionful(msg.err) {
			m.logf(false, "peek %s: %s", label, shortErr(msg.err))
		} else {
			m.logf(true, "%s", errText("peek "+label, msg.err))
		}
		m.hasAfterPage, m.hasKeepIndex = false, false
		m.failLoadAll(msg.err)
		return m, nil
	}
	m.messages.more = len(msg.items) > 0
	if msg.from > 0 {
		return m.nextPageLoaded(msg, label)
	}
	return m.firstPageLoaded(msg, label)
}

// nextPageLoaded appends a next page; a pending refresh or cursor move
// applies once it is in.
func (m Model) nextPageLoaded(msg messagesLoadedMsg, label string) (Model, tea.Cmd) {
	// Appended in place, amortized: older Model copies only see
	// their own length, and only the current Model pages on.
	m.messages.setAll(append(m.messages.all, msg.items...), m.messageText)
	m.msgCols = m.msgCols.add(msg.items)
	m.logf(false, "peek %s from %d → %d", label, msg.from, len(msg.items))
	if m.loadAll {
		cmd := m.nextLoadAllPage(label)
		return m, cmd
	}
	if m.hasKeepIndex {
		cmd := m.keepIndexOrLoad()
		return m, cmd
	}
	if m.hasAfterPage {
		m.hasAfterPage = false
		m.messages.move(m.afterPage)
		m.resetMain()
	}
	return m, nil
}

// firstPageLoaded replaces the list with a first page.
func (m Model) firstPageLoaded(msg messagesLoadedMsg, label string) (Model, tea.Cmd) {
	m.clearLines()
	// Clipped: the first append copies, so paging never writes into
	// spare capacity of the backend's slice.
	m.messages.setAll(msg.items[:len(msg.items):len(msg.items)], m.messageText)
	m.msgCols = msgCols{}.add(msg.items)
	// A first page replaces the list: a cursor move pending for a next
	// page no longer applies.
	m.hasAfterPage = false
	m.logf(false, "peek %s → %d", label, len(msg.items))
	if m.loadAll {
		m.messages.offset = 0
		m.messages.move(0)
		m.resetMain()
		cmd := m.nextLoadAllPage(label)
		return m, cmd
	}
	if m.hasKeepIndex {
		cmd := m.keepIndexOrLoad()
		return m, cmd
	}
	m.messages.offset = 0
	m.messages.move(0)
	m.resetMain()
	return m, nil
}

// handleKey routes a key to the top context only.
func (m Model) handleKey(msg tea.KeyPressMsg) (Model, tea.Cmd) {
	if key.Matches(msg, keys.ForceQuit) && !m.callRunning() {
		return m, tea.Quit
	}
	if m.tooSmall() && !key.Matches(msg, keys.ForceQuit) {
		return m, nil // nothing a key would change is on screen
	}
	switch m.stack.Top() {
	case CtxBusy:
		// A call is running. Single calls ignore keys; multi-chunk runs accept
		// esc (stop after current chunk) and deferred quit (q / ctrl-c).
		return m.handleBusyKey(msg)
	case CtxConfirm:
		return m.handleConfirmKey(msg)
	}
	m.status = statusLine{}
	quitAsked := m.quitAsked
	m.quitAsked = false
	switch m.stack.Top() {
	case CtxHelp:
		return m.handleHelpKey(msg)
	case CtxFilter:
		return m.handleFilterKey(msg)
	case CtxJump:
		return m.handleJumpKey(msg)
	case CtxEdit:
		return m.handleEditKey(msg)
	case CtxSearch:
		return m.handleSearchKey(msg)
	case CtxRecent:
		return m.handleRecentKey(msg)
	}
	return m.handlePanelKey(msg, quitAsked)
}

func (m Model) handleHelpKey(msg tea.KeyPressMsg) (Model, tea.Cmd) {
	switch {
	case key.Matches(msg, keys.HelpClose):
		// esc clears a non-empty filter first; esc on an empty one (or
		// enter) closes the menu.
		if msg.String() == "esc" && m.help.filter != "" {
			m.help = helpState{}
			break
		}
		m.stack.Pop()
	case key.Matches(msg, keys.HelpUp):
		m.help.offset = max(0, m.help.offset-1)
	case key.Matches(msg, keys.HelpDown):
		m.help.offset++
	case key.Matches(msg, keys.HelpErase):
		if r := []rune(m.help.filter); len(r) > 0 {
			m.help.filter = string(r[:len(r)-1])
			m.help.offset = 0
		}
	case msg.Text != "" && msg.Mod&(tea.ModCtrl|tea.ModAlt) == 0:
		m.help.filter += msg.Text
		m.help.offset = 0
	}
	return m, nil
}

var panelOrder = []ContextID{CtxNamespaces, CtxEntities, CtxMessages, CtxMain}

func (m *Model) focus(c ContextID) {
	m.stack.Focus(c)
	if c.isSide() {
		m.lastSide = c
		if m.zoom {
			m.zoom = false
			m.search.line = -1 // the Body re-wraps at the new width
		}
	}
}

// handlePanelKey handles a key on a panel; quitAsked when the previous
// key was a q that open marks held back.
func (m Model) handlePanelKey(msg tea.KeyPressMsg, quitAsked bool) (Model, tea.Cmd) { //nolint:gocognit,gocyclo // flat key switch: ~50 guarded cases in priority order, most a one-line call to a handler (Quit, Back, panel cycling and SubQueue have a few lines); 98% covered
	cur := m.stack.Top()
	if m.isMove(msg) {
		m.move(cur, msg)
		if cur == CtxMessages {
			cmd := m.loadMore()
			return m, cmd
		}
		return m, nil
	}
	switch {
	case key.Matches(msg, keys.Quit):
		if !m.stack.AtRoot() {
			break
		}
		// SendUncertain and CleanupPending marks live in memory only:
		// after a restart nothing stops a second copy (OpenOutcomes).
		if n := len(m.marks); n > 0 && !quitAsked {
			m.quitAsked = true
			m.setStatus(statusWarn, "%d open outcome%s (SendUncertain or CleanupPending): lost on quit, listed on stderr; q again to quit", n, plural(n))
			return m, nil
		}
		return m, tea.Quit
	case key.Matches(msg, keys.Help):
		m.help = helpState{}
		m.stack.Push(CtxHelp)
	case key.Matches(msg, keys.FocusNamespaces):
		m.focus(CtxNamespaces)
	case key.Matches(msg, keys.FocusEntities):
		m.focus(CtxEntities)
	case key.Matches(msg, keys.FocusMessages):
		m.focus(CtxMessages)
	case key.Matches(msg, keys.FocusMain):
		m.focus(CtxMain)
	case key.Matches(msg, keys.NextPanel) && m.rowIsNotOpen(cur):
		return m.open(cur)
	case key.Matches(msg, keys.PrevPanel), key.Matches(msg, keys.NextPanel):
		i := 0
		for j, c := range panelOrder {
			if c == cur {
				i = j
			}
		}
		if key.Matches(msg, keys.PrevPanel) {
			i--
		} else {
			i++
		}
		m.focus(panelOrder[max(0, min(i, len(panelOrder)-1))])
	case key.Matches(msg, keys.PrevTab):
		m.tab = (m.tab + tabCount - 1) % tabCount
		m.resetMain()
	case key.Matches(msg, keys.NextTab):
		m.tab = (m.tab + 1) % tabCount
		m.resetMain()
	case key.Matches(msg, keys.Back):
		if m.loadAll {
			m.cancelLoadAll()
			m.setStatus(statusInfo, "load all canceled (%d loaded)", len(m.messages.all))
		} else if cur == CtxMessages && m.picks.ranging {
			m.picks.ranging = false
			m.setStatus(statusInfo, "range canceled")
		} else if cur == CtxMessages && len(m.pickedSeqs()) > 0 {
			m.clearPicks()
			m.setStatus(statusInfo, "picks cleared")
		} else if cur == CtxMain && m.search.term != "" {
			m.search = searchState{line: -1}
			m.setStatus(statusInfo, "search cleared")
		} else if cur == CtxMain {
			m.focus(m.lastSide)
		} else if m.clearFilter(cur) {
			m.setStatus(statusInfo, "filter cleared")
		}
	case key.Matches(msg, keys.Filter):
		return m.startFilter(cur)
	case key.Matches(msg, keys.Jump):
		return m.startJump()
	case cur == CtxMain && key.Matches(msg, keys.NextMatch):
		return m.nextMatch(1)
	case cur == CtxMain && key.Matches(msg, keys.PrevMatch):
		return m.nextMatch(-1)
	case key.Matches(msg, keys.Recent):
		return m.startRecent()
	case key.Matches(msg, keys.Zoom):
		m.zoom = !m.zoom
		m.search.line = -1 // the Body re-wraps at the new width
		if m.zoom {
			m.focus(CtxMain)
		}
	case key.Matches(msg, keys.Refresh):
		return m.refresh(cur)
	case key.Matches(msg, keys.Copy):
		return m.copySelected(cur)
	case key.Matches(msg, keys.CopyID):
		return m.copyMessageID()
	case cur == CtxEntities && key.Matches(msg, keys.Sort):
		m.toggleSort()
	case cur == CtxMessages && key.Matches(msg, keys.SubQueue):
		if m.openNS != nil && m.openEntity != nil {
			if m.subQueue == bus.DeadLetter {
				m.subQueue = bus.Active
			} else {
				m.subQueue = bus.DeadLetter
			}
			m.clearPicks()
			cmd := m.peek(*m.openNS, *m.openEntity, m.subQueue)
			return m, cmd
		}
	case cur == CtxMessages && key.Matches(msg, keys.LoadAll):
		return m.startLoadAll()
	case (cur == CtxMessages || cur == CtxMain) && key.Matches(msg, keys.Resubmit) && len(m.pickedSeqs()) > 0:
		return m.startBatch()
	case (cur == CtxMessages || cur == CtxMain) && key.Matches(msg, keys.Resubmit):
		return m.startRepair(confirmRepair)
	case cur == CtxMessages && key.Matches(msg, keys.Pick):
		return m.togglePick()
	case cur == CtxMessages && key.Matches(msg, keys.PickRange):
		return m.toggleRange()
	case cur == CtxMessages && key.Matches(msg, keys.PickReason):
		return m.pickSameReason()
	case (cur == CtxMessages || cur == CtxMain) && key.Matches(msg, keys.FinishCleanup):
		return m.startRepair(confirmCleanup)
	case (cur == CtxMessages || cur == CtxMain) && key.Matches(msg, keys.Delete):
		return m.startDelete()
	case (cur == CtxMessages || cur == CtxMain) && key.Matches(msg, keys.Export):
		return m.startExport()
	case (cur == CtxMessages || cur == CtxMain) && key.Matches(msg, keys.Discard):
		return m.startDiscard()
	case cur == CtxMessages && key.Matches(msg, keys.EditBody),
		cur == CtxMain && m.tab == tabBody && key.Matches(msg, keys.EditBody):
		return m.startBodyEdit()
	case cur == CtxMessages && key.Matches(msg, keys.AddPropMsg):
		return m.startAddProperty()
	case cur == CtxMain && m.tab == tabProperties && key.Matches(msg, keys.EditProp):
		return m.startEditProperty()
	case cur == CtxMain && m.tab == tabProperties && key.Matches(msg, keys.AddProp):
		return m.startAddProperty()
	case cur == CtxMain && m.tab == tabProperties && key.Matches(msg, keys.RemoveProp):
		return m.toggleRemove()
	case cur == CtxMain && m.tab == tabSystem && key.Matches(msg, keys.EditField):
		return m.startEditField()
	case cur == CtxMain && key.Matches(msg, keys.EditBody, keys.EditProp, keys.AddProp, keys.RemoveProp):
		m.setStatus(statusInfo, "E edits the body (Body tab); e edits a property (Properties) or Subject / ContentType (System); a adds, d removes a property")
	case key.Matches(msg, keys.Open):
		return m.open(cur)
	}
	return m, nil
}

// rowIsNotOpen reports whether l on Namespaces or Entities should open the
// selected row, as enter does: the row is a namespace or entity that differs
// from the open one. Otherwise, as on a loading or failed subscription row, l
// only moves focus.
func (m Model) rowIsNotOpen(cur ContextID) bool {
	switch cur {
	case CtxNamespaces:
		r, ok := m.namespaces.selected()
		return ok && r.kind == rowNamespace && (m.openNS == nil || r.ns != *m.openNS)
	case CtxEntities:
		ent, ok := m.entities.selected()
		return ok && m.openNS != nil && (m.openEntity == nil || ent.Path != m.openEntity.Path || ent.Kind != m.openEntity.Kind)
	}
	return false
}

// open handles enter on a panel: Namespaces and Entities open the next
// panel, Messages focuses the main pane.
func (m Model) open(cur ContextID) (Model, tea.Cmd) {
	switch cur {
	case CtxNamespaces:
		r, ok := m.namespaces.selected()
		if !ok {
			return m, nil
		}
		switch r.kind {
		case rowSubLoading:
			m.setStatus(statusInfo, "still listing the namespaces of %s", r.sub.Name)
			return m, nil
		case rowSubFailed:
			m.setStatus(statusWarn, "listing the namespaces of %s failed (see log); R retries", r.sub.Name)
			return m, nil
		}
		m = m.openNamespace(r.ns)
		cmd := m.loadEntities(r.ns, false, false)
		return m, cmd
	case CtxEntities:
		ent, ok := m.entities.selected()
		if !ok || m.openNS == nil {
			return m, nil
		}
		return m.openEntityMessages(ent)
	case CtxMessages:
		m.focus(CtxMain)
	}
	return m, nil
}

// openNamespace makes ns the open namespace, emptying Entities and
// Messages, and focuses Entities. The caller loads the entities.
func (m Model) openNamespace(ns bus.Namespace) Model {
	m.openNS = &ns
	m.openEntity = nil
	m.afterEntities = nil
	m.clearPicks()
	m.entities.reset()
	m.resetMessages()
	m.focus(CtxEntities)
	return m
}

// isMove reports whether msg is a cursor movement key.
func (m Model) isMove(msg tea.KeyPressMsg) bool {
	return key.Matches(msg, keys.Down, keys.Up, keys.HalfDown, keys.HalfUp, keys.Top, keys.Bottom)
}

// move applies a movement key to context c.
func (m *Model) move(c ContextID, msg tea.KeyPressMsg) {
	switch {
	case key.Matches(msg, keys.Down):
		m.moveBy(c, 1)
	case key.Matches(msg, keys.Up):
		m.moveBy(c, -1)
	case key.Matches(msg, keys.HalfDown):
		m.moveBy(c, max(1, m.pageRows(c)/2))
	case key.Matches(msg, keys.HalfUp):
		m.moveBy(c, -max(1, m.pageRows(c)/2))
	case key.Matches(msg, keys.Top):
		m.moveTo(c, 0)
	case key.Matches(msg, keys.Bottom):
		m.moveTo(c, 1<<30)
	}
}

func (m *Model) moveBy(c ContextID, d int) {
	switch c {
	case CtxNamespaces:
		m.namespaces.move(m.namespaces.cursor + d)
	case CtxEntities:
		m.entities.move(m.entities.cursor + d)
	case CtxMessages:
		before := m.messages.cursor
		m.messages.move(m.messages.cursor + d)
		if m.messages.cursor != before {
			m.resetMain()
		}
	case CtxMain:
		if m.tab == tabBody {
			m.mainScroll += d
		} else {
			m.mainCursor += d
		}
	}
}

func (m *Model) moveTo(c ContextID, i int) {
	switch c {
	case CtxNamespaces:
		m.namespaces.move(i)
	case CtxEntities:
		m.entities.move(i)
	case CtxMessages:
		before := m.messages.cursor
		m.messages.move(i)
		if m.messages.cursor != before {
			m.resetMain()
		}
	case CtxMain:
		if m.tab == tabBody {
			m.mainScroll = i
		} else {
			m.mainCursor = i
		}
	}
}

// pageRows is the number of visible rows of context c.
func (m Model) pageRows(c ContextID) int {
	l := m.layout()
	switch c {
	case CtxNamespaces:
		return l.side[0]
	case CtxEntities:
		return l.side[1]
	case CtxMessages:
		return l.side[2]
	}
	return l.mainRows
}

// clampScroll keeps list cursors visible and the main pane inside its content.
func (m *Model) clampScroll() {
	if m.width == 0 || m.height == 0 {
		return
	}
	l := m.layout()
	m.namespaces.scrollTo(l.side[0])
	m.entities.scrollTo(l.side[1])
	m.messages.scrollTo(l.side[2])
	lines, rows := m.mainContent(l.mainW - 2)
	if len(rows) > 0 {
		// Properties and System: the scroll follows the cursor.
		m.mainCursor = max(0, min(m.mainCursor, len(rows)-1))
		at := rows[m.mainCursor]
		if at < m.mainScroll {
			m.mainScroll = at
		}
		if at >= m.mainScroll+l.mainRows {
			m.mainScroll = at - l.mainRows + 1
		}
	} else {
		m.mainCursor = 0
	}
	maxScroll := max(0, len(lines)-l.mainRows)
	m.mainScroll = max(0, min(m.mainScroll, maxScroll))
	switch m.stack.Top() {
	case CtxHelp:
		_, _, n := m.helpBox()
		m.help.offset = max(0, min(m.help.offset, len(m.helpEntries())-n))
	case CtxJump:
		m.jump.cursor = max(0, min(m.jump.cursor, len(m.jumpMatches())-1))
	}
}

// View renders the screen.
func (m Model) View() tea.View {
	v := tea.NewView(m.render())
	v.AltScreen = true
	v.WindowTitle = "lazybus"
	return v
}

// focusedSide is the side panel that is expanded: the focused one, or the
// last focused one while the main pane or a popup has focus.
func (m Model) focusedSide() ContextID {
	if r := m.stack.Root(); r.isSide() {
		return r
	}
	return m.lastSide
}

// selectedMessage is the message under the cursor. While a next page
// loads, the rows (and the selection) stay.
func (m Model) selectedMessage() (bus.Message, bool) {
	return m.messages.selected()
}

// helpEntries returns the `?` menu lines for the root context, filtered.
func (m Model) helpEntries() []helpLine {
	root := m.stack.Root()
	var out []helpLine
	add := func(section string, bs []key.Binding) {
		var rows []helpLine
		f := strings.ToLower(m.help.filter)
		for _, b := range bs {
			h := b.Help()
			if m.opts.ReadOnly && changesBroker(h) {
				h.Desc += " (off: --read-only)"
			}
			if f != "" && !strings.Contains(strings.ToLower(h.Key+" "+h.Desc), f) {
				continue
			}
			rows = append(rows, helpLine{key: h.Key, desc: h.Desc})
		}
		if len(rows) > 0 {
			out = append(out, helpLine{section: section})
			out = append(out, rows...)
		}
	}
	name := root.String()
	if root == CtxMain {
		name = "Main pane"
	}
	add(name, contextBindings(root))
	if root.isSide() {
		add("Filter (/)", contextBindings(CtxFilter))
	}
	if root == CtxMain {
		add("Search (/)", contextBindings(CtxSearch))
	}
	add("Jump popup (:)", contextBindings(CtxJump))
	add("Recent popup (ctrl-r)", contextBindings(CtxRecent))
	if root == CtxMessages || root == CtxMain {
		add("Confirm popup", confirmBindings())
		add("Edit popup", contextBindings(CtxEdit))
		if note := "kept in memory only: lost on quit"; m.help.filter == "" ||
			strings.Contains("pending edits "+note, strings.ToLower(m.help.filter)) {
			out = append(out, helpLine{section: "Pending Edits"}, helpLine{desc: note})
		}
	}
	add("Global", globalBindings())
	return out
}

type helpLine struct {
	section   string
	key, desc string
}
