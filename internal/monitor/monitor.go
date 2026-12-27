// Package monitor stores bounded, local health observations. It never submits chats.
package monitor

import (
	"context"
	"encoding/json"
	"fmt"
	"log"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"time"
	"workbuddy2api/internal/pool"
)

const Slow = 10 * time.Second
const cooldown = 5 * time.Minute

type Event struct {
	At              time.Time
	Account, Change string
}
type State struct {
	Accounts  map[string]string
	Events    []Event
	Auth      []Event
	Slow      []Timing
	Network   []Probe
	LastProbe time.Time
}
type View struct {
	State
	Last     *Timing
	Checking bool
	Next     int
}
type Monitor struct {
	mu              sync.Mutex
	state           State
	path            string
	last            *Timing
	dirty, checking bool
	next            time.Time
	notify          func(string, string) error
	probe           func() []Probe
}

func New(path string, notify func(string, string) error) *Monitor {
	m := &Monitor{path: path, notify: notify, probe: measure}
	if data, err := os.ReadFile(path); err == nil {
		var state State
		if json.Unmarshal(data, &state) == nil {
			m.state = state
			for i := range m.state.Slow {
				m.state.Slow[i].Pending = false
			}
		} else {
			log.Print("[monitor] 无法解析历史记录")
		}
	}
	if m.state.Accounts == nil {
		m.state.Accounts = map[string]string{}
	}
	if left := time.Until(m.state.LastProbe.Add(cooldown)); left > 0 && left <= cooldown {
		m.next = m.state.LastProbe.Add(cooldown)
	}
	return m
}
func (m *Monitor) View() *View {
	if m == nil {
		return nil
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	s := m.state
	s.Accounts = nil // only events leave the monitor
	return &View{s, m.last, m.checking, max(0, int(time.Until(m.next).Seconds()+0.99))}
}
func (m *Monitor) save() {
	if m.path == "" {
		return
	}
	m.mu.Lock()
	if !m.dirty {
		m.mu.Unlock()
		return
	}
	raw, err := json.Marshal(m.state)
	m.dirty = false
	m.mu.Unlock()
	if err == nil {
		err = os.MkdirAll(filepath.Dir(m.path), 0700)
	}
	if err == nil {
		err = os.WriteFile(m.path+".tmp", raw, 0600)
	}
	if err == nil {
		err = os.Rename(m.path+".tmp", m.path)
	}
	if err != nil {
		m.mu.Lock()
		m.dirty = true
		m.mu.Unlock()
		log.Printf("[monitor] 保存失败 %v", err)
	}
}
func class(a pool.Status) string {
	if !a.Disabled {
		return "启用"
	}
	r := strings.ToLower(a.DisabledReason)
	switch {
	case strings.Contains(r, "revoked"):
		return "会话已撤销"
	case strings.Contains(r, "12153") || strings.Contains(r, "session dead"):
		return "会话失效"
	case strings.Contains(r, "11140"):
		return "账号受限"
	default:
		return "已禁用"
	}
}
func (m *Monitor) observe(accounts []pool.Status) {
	m.mu.Lock()
	current := make(map[string]string, len(accounts))
	var alerts []string
	for _, a := range accounts {
		key := accountKey(a.UID)
		c := class(a)
		current[key] = c
		old, known := m.state.Accounts[key]
		if known && old == c {
			continue
		}
		m.dirty = true
		if !known {
			continue
		}
		label := short(a.UID)
		e := Event{time.Now(), label, old + " → " + c}
		m.state.Events = prepend(m.state.Events, e, 100)
		log.Printf("[monitor] 账号 %s %s", label, e.Change)
		if c == "会话已撤销" || c == "会话失效" || c == "账号受限" {
			alerts = append(alerts, label+" "+c)
		}
	}
	if len(current) != len(m.state.Accounts) {
		m.dirty = true
	}
	m.state.Accounts = current
	m.mu.Unlock()
	if len(alerts) > 0 && m.notify != nil {
		_ = m.notify("WorkBuddy 账号池异常", fmt.Sprintf("%s（共 %d 个），请检查账号池。", alerts[0], len(alerts)))
	}
}
func prepend[T any](list []T, item T, limit int) []T {
	return append([]T{item}, list[:min(len(list), limit-1)]...)
}
func (m *Monitor) Run(ctx context.Context, p *pool.Pool) {
	t := time.NewTicker(5 * time.Second)
	defer t.Stop()
	for {
		m.observe(p.List())
		m.save()
		select {
		case <-ctx.Done():
			m.observe(p.List())
			m.save()
			return
		case <-t.C:
		}
	}
}
func (m *Monitor) Check() bool {
	m.mu.Lock()
	if m.checking || time.Now().Before(m.next) {
		m.mu.Unlock()
		return false
	}
	m.checking = true
	m.next = time.Now().Add(cooldown)
	m.mu.Unlock()
	go func() {
		results := m.probe()
		m.mu.Lock()
		m.state.Network = results
		m.state.LastProbe = time.Now()
		rows := append([]Timing(nil), m.state.Slow...)
		for i, t := range rows {
			if t.Pending || (len(t.Network) == 0 && time.Since(t.At) < cooldown) {
				rows[i].Network = results
				rows[i].ProbeAt = m.state.LastProbe
			}
		}
		m.state.Slow = rows
		m.checking = false
		m.dirty = true
		m.mu.Unlock()
		for _, r := range results {
			log.Printf("[monitor] %s HTTP=%d 首字节=%dms %s", r.Route, r.Status, r.First, r.Error)
		}
	}()
	return true
}
