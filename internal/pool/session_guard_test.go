package pool

import (
	"testing"
	"workbuddy2api/internal/auth"
)

func TestLateRevocationDoesNotDisableNewLogin(t *testing.T) {
	p := New("")
	old := &auth.Auth{UID: "u", AccessToken: "old"}
	p.Add(old)
	fresh := &auth.Auth{UID: "u", AccessToken: "fresh"}
	p.Add(fresh)
	if p.DisableCurrentSession(old, "old") {
		t.Fatal("old response disabled new login")
	}
	if st, _ := p.Status("u"); st.Disabled {
		t.Fatal("new login disabled")
	}
	if !p.DisableCurrentSession(fresh, "fresh") {
		t.Fatal("current session not disabled")
	}
	if p.DisableCurrentSession(fresh, "fresh") {
		t.Fatal("duplicate revocation counted twice")
	}
}
