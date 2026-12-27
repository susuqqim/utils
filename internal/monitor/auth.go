package monitor

import (
	"regexp"
	"time"
)

// Only server-issued correlation IDs with a conventional format are retained.
// Never persist the challenge, response body, account email or request headers.
var requestID = regexp.MustCompile("^(?:[a-fA-F0-9]{32}|[a-fA-F0-9]{8}-[a-fA-F0-9]{4}-[a-fA-F0-9]{4}-[a-fA-F0-9]{4}-[a-fA-F0-9]{12})$")

func (m *Monitor) AuthEvent(uid, kind, ref string) {
	if requestID.MatchString(ref) {
		kind += " · requestId=" + ref
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	m.state.Auth = prepend(m.state.Auth, Event{time.Now(), short(uid), kind}, 100)
	m.dirty = true
}
