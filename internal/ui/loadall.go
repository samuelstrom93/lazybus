package ui

import (
	"fmt"

	tea "charm.land/bubbletea/v2"

	"github.com/samuelstrom93/lazybus/internal/bus"
)

// loadAllCap is the maximum number of messages L (Load All) loads into the
// Messages list. Once reached, manual scroll-paging at the bottom still
// loads further pages when more exist.
const loadAllCap = 1000

// startLoadAll handles L in CtxMessages (both DLQ and Active, including
// --read-only): sequentially peeks pages up to loadAllCap, stopping early on
// an empty page, a broker error, esc, refresh, or navigation away.
func (m Model) startLoadAll() (Model, tea.Cmd) {
	if m.openNS == nil || m.openEntity == nil {
		m.setStatus(statusWarn, "open an entity first")
		return m, nil
	}
	if m.isSessionful(m.messages.err) {
		m.setStatus(statusWarn, "%s", shortErr(m.messages.err))
		return m, nil
	}
	if m.loadAll {
		m.setStatus(statusInfo, "%s", m.loadAllProgress())
		return m, nil
	}
	loaded := len(m.messages.all)
	if loaded >= loadAllCap {
		if m.messages.more {
			m.setStatus(statusInfo, "loaded %d messages (cap reached)", loaded)
		} else {
			m.setStatus(statusInfo, "all %d message%s already loaded", loaded, plural(loaded))
		}
		return m, nil
	}
	if !m.messages.more && !m.messages.loading {
		if loaded == 0 {
			m.setStatus(statusInfo, "no messages to load")
		} else {
			m.setStatus(statusInfo, "all %d message%s already loaded", loaded, plural(loaded))
		}
		return m, nil
	}
	m.loadAll = true
	m.hasKeepIndex = false
	m.setStatus(statusInfo, "%s", m.loadAllProgress())
	if m.messages.loading {
		return m, nil
	}
	return m, m.dispatchLoadAllPage()
}

func (m Model) loadAllProgress() string {
	return fmt.Sprintf("loading… %d / %d (esc cancels)", len(m.messages.all), loadAllCap)
}

func (m *Model) dispatchLoadAllPage() tea.Cmd {
	if m.openNS == nil || m.openEntity == nil {
		m.loadAll = false
		return nil
	}
	rem := loadAllCap - len(m.messages.all)
	if rem <= 0 {
		m.loadAll = false
		return nil
	}
	from := int64(0)
	if n := len(m.messages.all); n > 0 {
		from = m.messages.all[n-1].SequenceNumber + 1
	}
	return m.peekPage(*m.openNS, *m.openEntity, m.subQueue, from, min(bus.PageSize, rem))
}

// cancelLoadAll stops an in-flight Load All cleanly, cancelling any active
// peek context and advancing req so stale page responses are discarded while
// keeping every already-loaded page intact.
func (m *Model) cancelLoadAll() {
	m.loadAll = false
	if m.messages.cancel != nil {
		m.messages.cancel()
		m.messages.cancel = nil
	}
	m.messages.req++
	m.messages.loading = false
}

// nextLoadAllPage continues or completes Load All after a page arrives.
func (m *Model) nextLoadAllPage(label string) tea.Cmd {
	if !m.loadAll {
		return nil
	}
	loaded := len(m.messages.all)
	if !m.messages.more {
		m.loadAll = false
		m.logf(false, "load all %s: %d message%s", label, loaded, plural(loaded))
		m.setStatus(statusOK, "loaded all %d message%s", loaded, plural(loaded))
		return nil
	}
	if loaded >= loadAllCap {
		m.loadAll = false
		m.logf(false, "load all %s: loaded %d messages (cap reached)", label, loaded)
		m.setStatus(statusInfo, "loaded %d messages (cap reached)", loaded)
		return nil
	}
	m.setStatus(statusInfo, "%s", m.loadAllProgress())
	return m.dispatchLoadAllPage()
}

// failLoadAll stops Load All on a broker error, keeping all pages loaded so far.
func (m *Model) failLoadAll(err error) {
	if !m.loadAll {
		return
	}
	m.loadAll = false
	m.setStatus(statusErr, "load all stopped at %d: %s", len(m.messages.all), shortErr(err))
}
