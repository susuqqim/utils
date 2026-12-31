package session

import (
	"testing"
	"time"
)

func TestConcurrentClaimOneOwnerUntilExpiry(t *testing.T) {
	r := New(Config{TTL: time.Minute})
	start := make(chan struct{})
	type result struct {
		uid     string
		claimed bool
	}
	results := make(chan result, 2)
	for _, name := range []string{"a", "b"} {
		go func(uid string) {
			<-start
			results <- result{uid, r.Claim("task", uid)}
		}(name)
	}
	close(start)
	first, second := <-results, <-results
	if first.claimed == second.claimed {
		t.Fatal("expected exactly one owner")
	}
	if second.claimed {
		first, second = second, first
	}
	r.UnbindIfOwner("task", second.uid)
	if uid, ok := r.Bound("task"); !ok || uid != first.uid {
		t.Fatal("late failure removed owner")
	}
	r.mu.Lock()
	r.entries["task"] = entry{uid: first.uid, lastActive: time.Now().Add(-2 * time.Minute)}
	r.mu.Unlock()
	if _, ok := r.Bound("task"); ok {
		t.Fatal("binding survived TTL")
	}
	if !r.Claim("task", second.uid) {
		t.Fatal("cannot claim expired binding")
	}
	r.UnbindIfOwner("task", first.uid)
	if uid, ok := r.Bound("task"); !ok || uid != second.uid {
		t.Fatal("expired owner removed new binding")
	}
}
