package monitor

import (
	"context"
	"testing"
	"time"
)

func TestRealThresholdWhileWaiting(t *testing.T) {
	if testing.Short() {
		t.Skip("full 10 second threshold")
	}
	m := New("", nil)
	called := make(chan time.Time, 1)
	m.probe = func() []Probe { called <- time.Now(); return nil }
	start := time.Now()
	_, trace := m.Begin(context.Background(), "test", "demo")
	defer trace.Response(nil, 0)
	select {
	case ts := <-called:
		if ts.Sub(start) < Slow || len(m.View().Slow) != 1 || !m.View().Slow[0].Pending {
			t.Fatal("threshold or pending mismatch")
		}
	case <-time.After(Slow + 5*time.Second):
		t.Fatal("probe did not start while waiting")
	}
}
