package monitor

import (
	"context"
	"crypto/sha256"
	"fmt"
	"io"
	"log"
	"net/http/httptrace"
	"regexp"
	"sync"
	"time"
)

func accountKey(uid string) string { return fmt.Sprintf("%x", sha256.Sum256([]byte(uid))) }

var safeID = regexp.MustCompile("^[a-zA-Z0-9._:-]{1,80}$")

func short(uid string) string {
	if len(uid) >= 8 && safeID.MatchString(uid) {
		return uid[:8]
	}
	return accountKey(uid)[:8]
}

type Timing struct {
	At                                 time.Time
	Model, Account, Reason             string
	Connected, Written, First, Elapsed int64
	Reused, Pending                    bool
	Status                             int
	Network                            []Probe
	ProbeAt                            time.Time
}
type Trace struct {
	mu    sync.Mutex
	m     *Monitor
	clock *time.Timer
	row   Timing
	done  bool
}

func (m *Monitor) Begin(ctx context.Context, model, uid string) (context.Context, *Trace) {
	if m == nil {
		return ctx, nil
	}
	if !safeID.MatchString(model) {
		model = "other"
	}
	t := &Trace{m: m, row: Timing{At: time.Now(), Model: model, Account: short(uid), Connected: -1, Written: -1, First: -1}}
	t.clock = time.AfterFunc(Slow, func() { t.record(true, false) })
	return httptrace.WithClientTrace(ctx, &httptrace.ClientTrace{
		GotConn: func(info httptrace.GotConnInfo) {
			t.mu.Lock()
			defer t.mu.Unlock()
			t.row.Connected = time.Since(t.row.At).Milliseconds()
			t.row.Reused = info.Reused
			t.row.Written = -1
			t.row.First = -1
		},
		WroteRequest: func(info httptrace.WroteRequestInfo) {
			if info.Err == nil {
				t.mu.Lock()
				t.row.Written = time.Since(t.row.At).Milliseconds()
				t.mu.Unlock()
			}
		},
		GotFirstResponseByte: func() { t.mu.Lock(); t.row.First = time.Since(t.row.At).Milliseconds(); t.mu.Unlock() },
	}), t
}
func (t *Trace) Response(rc io.ReadCloser, status int) io.ReadCloser {
	if t == nil {
		return rc
	}
	t.mu.Lock()
	t.row.Status = status
	t.mu.Unlock()
	if rc == nil || status >= 400 {
		t.record(false, false)
		return rc
	}
	return &watch{ReadCloser: rc, t: t}
}
func (t *Trace) record(pending, data bool) {
	t.mu.Lock()
	if t.done {
		t.mu.Unlock()
		return
	}
	if !pending {
		t.done = true
		t.clock.Stop()
	}
	r := t.row
	r.Elapsed = time.Since(r.At).Milliseconds()
	r.Pending = pending
	slow := r.Elapsed >= Slow.Milliseconds()
	switch {
	case r.Status == 401:
		r.Reason = "上游认证失败"
	case r.Status == 429:
		r.Reason = "上游限流"
	case r.Status >= 400:
		r.Reason = "上游返回错误"
	case !slow && data:
		r.Reason = "首帧正常"
	case !slow:
		r.Reason = "首帧前结束"
	case r.Connected < 0 || r.Connected >= r.Elapsed/2:
		r.Reason = "获取连接较慢，检查 DNS、TCP 或 TLS"
	case r.Written < 0 || r.Written-r.Connected >= r.Elapsed/2:
		r.Reason = "发送请求较慢"
	case r.First >= 0 && r.Elapsed-r.First >= r.Elapsed/2:
		r.Reason = "已收到响应头，等待流式数据"
	default:
		r.Reason = "请求已发出，主要在等上游响应"
	}
	m := t.m
	m.mu.Lock()
	m.last = &r
	if slow {
		if len(m.state.Network) > 0 && time.Since(m.state.LastProbe) <= cooldown {
			r.Network = m.state.Network
			r.ProbeAt = m.state.LastProbe
		}
		found := false
		for i, v := range m.state.Slow {
			if v.At == r.At && v.Account == r.Account {
				rows := append([]Timing(nil), m.state.Slow...)
				rows[i] = r
				m.state.Slow = rows
				found = true
				break
			}
		}
		if !found {
			m.state.Slow = prepend(m.state.Slow, r, 40)
		}
		m.dirty = true
	}
	m.mu.Unlock()
	t.mu.Unlock()
	if slow {
		log.Printf("[monitor] %s %s %dms %s", r.Account, r.Model, r.Elapsed, r.Reason)
		if pending || r.Elapsed < 2*Slow.Milliseconds() {
			m.Check()
		}
	}
}

// Detect an SSE data line, including split reads. Neither copy nor buffer its payload.
type watch struct {
	io.ReadCloser
	t    *Trace
	pos  int
	seen bool
}

func (w *watch) Read(p []byte) (int, error) {
	n, err := w.ReadCloser.Read(p)
	if !w.seen {
		for _, c := range p[:n] {
			if c == '\n' {
				w.pos = 0
				continue
			}
			if w.pos < 0 {
				continue
			}
			if c != "data:"[w.pos] {
				w.pos = -1
				continue
			}
			w.pos++
			if w.pos == 5 {
				w.seen = true
				w.t.record(false, true)
				break
			}
		}
		if err != nil && !w.seen {
			w.t.record(false, false)
		}
	}
	return n, err
}
func (w *watch) Close() error { w.t.record(false, false); return w.ReadCloser.Close() }
