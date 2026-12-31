// transport_pool.go 为每个账号 UID 维护独立的 *http.Transport（TCP/TLS 连接池）。
//
// 动机：全号池共享同一个 *http.Transport 时，不同账号会直接复用上一账号遗留的
// Keep-Alive TLS 长连接（监控可见 Reused: true），在 APISIX / 上游风控视角等同于
// 同一条加密连接上切换多个用户的 Bearer Token。按账号隔离连接池并在撤销/重登时
// 立即关闭该号空闲连接，可消除跨号连接串用特征，同时保留单账号内的长连接复用。
package upstream

import (
	"container/list"
	"net/http"
	"strings"
	"sync"

	"workbuddy2api/internal/auth"
)

const (
	maxAccountTransports       = 256
	accountMaxIdleConns        = 16
	accountMaxIdleConnsPerHost = 6
)

type accountTransportEntry struct {
	uid   string
	tr    *http.Transport
	base  *http.Transport
	epoch uint64
}

type accountTransportPool struct {
	mu    sync.Mutex
	epoch uint64
	order *list.List
	byUID map[string]*list.Element
}

func (p *accountTransportPool) transportFor(uid string, base *http.Transport) *http.Transport {
	if base == nil || uid == "" {
		return base
	}
	p.mu.Lock()
	if p.byUID == nil {
		p.order = list.New()
		p.byUID = make(map[string]*list.Element)
	}
	if el, ok := p.byUID[uid]; ok {
		ent := el.Value.(*accountTransportEntry)
		if ent.base == base && ent.epoch == p.epoch {
			p.order.MoveToFront(el)
			tr := ent.tr
			p.mu.Unlock()
			return tr
		}
		old := ent.tr
		p.order.Remove(el)
		delete(p.byUID, uid)
		p.mu.Unlock()
		if old != nil {
			old.CloseIdleConnections()
		}
		return p.createAndStore(uid, base)
	}
	p.mu.Unlock()
	return p.createAndStore(uid, base)
}

func (p *accountTransportPool) createAndStore(uid string, base *http.Transport) *http.Transport {
	cloned := base.Clone()
	if cloned.MaxIdleConns == 0 || cloned.MaxIdleConns > accountMaxIdleConns {
		cloned.MaxIdleConns = accountMaxIdleConns
	}
	if cloned.MaxIdleConnsPerHost == 0 || cloned.MaxIdleConnsPerHost > accountMaxIdleConnsPerHost {
		cloned.MaxIdleConnsPerHost = accountMaxIdleConnsPerHost
	}

	var evicted []*http.Transport
	p.mu.Lock()
	if p.byUID == nil {
		p.order = list.New()
		p.byUID = make(map[string]*list.Element)
	}
	if el, ok := p.byUID[uid]; ok {
		ent := el.Value.(*accountTransportEntry)
		if ent.base == base && ent.epoch == p.epoch {
			p.order.MoveToFront(el)
			tr := ent.tr
			p.mu.Unlock()
			cloned.CloseIdleConnections()
			return tr
		}
		if ent.tr != nil {
			evicted = append(evicted, ent.tr)
		}
		p.order.Remove(el)
		delete(p.byUID, uid)
	}
	ent := &accountTransportEntry{
		uid:   uid,
		tr:    cloned,
		base:  base,
		epoch: p.epoch,
	}
	el := p.order.PushFront(ent)
	p.byUID[uid] = el
	for p.order.Len() > maxAccountTransports {
		back := p.order.Back()
		if back == nil {
			break
		}
		old := back.Value.(*accountTransportEntry)
		p.order.Remove(back)
		delete(p.byUID, old.uid)
		if old.tr != nil {
			evicted = append(evicted, old.tr)
		}
	}
	p.mu.Unlock()

	for _, tr := range evicted {
		tr.CloseIdleConnections()
	}
	return cloned
}

func (p *accountTransportPool) closeUID(uid string) {
	if uid == "" {
		return
	}
	var old *http.Transport
	p.mu.Lock()
	if el, ok := p.byUID[uid]; ok {
		old = el.Value.(*accountTransportEntry).tr
		p.order.Remove(el)
		delete(p.byUID, uid)
	}
	p.mu.Unlock()
	if old != nil {
		old.CloseIdleConnections()
	}
}

func (p *accountTransportPool) resetAll() {
	var all []*http.Transport
	p.mu.Lock()
	p.epoch++
	for _, el := range p.byUID {
		if tr := el.Value.(*accountTransportEntry).tr; tr != nil {
			all = append(all, tr)
		}
	}
	p.byUID = nil
	p.order = nil
	p.mu.Unlock()
	for _, tr := range all {
		tr.CloseIdleConnections()
	}
}

// httpClientFor 返回按账号 UID 隔离连接池的 *http.Client。
// 若底层 Transport 非 *http.Transport（例如单测注入的 mock RoundTripper）或 UID 为空，
// 则原样返回 base，保持零回归。
func (c *Client) httpClientFor(a *auth.Auth, base *http.Client) *http.Client {
	if a == nil {
		return base
	}
	return c.httpClientForUID(a.UID, base)
}

// httpClientForUID 按 UID 返回隔离连接池的 *http.Client。
func (c *Client) httpClientForUID(uid string, base *http.Client) *http.Client {
	if c == nil || base == nil {
		return base
	}
	uid = strings.TrimSpace(uid)
	if uid == "" {
		return base
	}
	baseTr, ok := base.Transport.(*http.Transport)
	if !ok || baseTr == nil {
		return base
	}
	acctTr := c.acctTransports.transportFor(uid, baseTr)
	return &http.Client{
		Transport:     acctTr,
		CheckRedirect: base.CheckRedirect,
		Jar:           base.Jar,
		Timeout:       base.Timeout,
	}
}

// CloseAccountTransport 立即关闭并移除指定账号的独立上游空闲连接池。
// 账号被撤销停用、重登换凭据或移除时调用，防止残留旧连接被复用。
func (c *Client) CloseAccountTransport(uid string) {
	if c == nil {
		return
	}
	c.acctTransports.closeUID(strings.TrimSpace(uid))
}

// ResetAccountTransports 刷新代理或传输配置后清理全部按号连接池。
func (c *Client) ResetAccountTransports() {
	if c == nil {
		return
	}
	c.acctTransports.resetAll()
}
