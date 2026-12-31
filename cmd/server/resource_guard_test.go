package main

import (
	"testing"
	"workbuddy2api/internal/auth"
	"workbuddy2api/internal/pool"
)

func TestResourceSyncRespectsLiveState(t *testing.T) {
	p := pool.New("")
	p.Add(&auth.Auth{UID: "a", AccessToken: "access"})
	if resourceSyncAuth(p, "a") == nil || resourceSyncAuth(p, "missing") != nil {
		t.Fatal("unexpected active set")
	}
	p.Disable("a", "session revoked (re-login required)")
	if resourceSyncAuth(p, "a") != nil {
		t.Fatal("disabled account selected for resource sync")
	}
}
