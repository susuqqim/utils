package monitor

import (
	"crypto/tls"
	"net/http"
	"net/http/httptrace"
	"net/url"
	"sync"
	"time"
)

type Probe struct {
	Route, Error         string
	Status               int
	DNS, TCP, TLS, First int64
}

func measure() []Probe {
	rows := []Probe{{Route: "直连"}}
	proxy := systemProxy()
	if proxy != nil {
		rows = append(rows, Probe{Route: "系统代理"})
	}
	var wg sync.WaitGroup
	for i := range rows {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			tr := &http.Transport{DisableKeepAlives: true, TLSHandshakeTimeout: 5 * time.Second}
			if i == 1 {
				tr.Proxy = http.ProxyURL(proxy)
			}
			client := &http.Client{Transport: tr, Timeout: 8 * time.Second, CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}
			rows[i] = testRoute(client, rows[i].Route, "https://copilot.tencent.com/")
		}(i)
	}
	wg.Wait()
	return rows
}
func testRoute(client *http.Client, route, address string) Probe {
	var mu sync.Mutex
	r := Probe{Route: route, DNS: -1, TCP: -1, TLS: -1, First: -1}
	start := time.Now()
	stamp := func(v *int64) {
		mu.Lock()
		defer mu.Unlock()
		if *v < 0 {
			*v = time.Since(start).Milliseconds()
		}
	}
	trace := &httptrace.ClientTrace{
		DNSDone: func(httptrace.DNSDoneInfo) { stamp(&r.DNS) },
		ConnectDone: func(_, _ string, err error) {
			if err == nil {
				stamp(&r.TCP)
			}
		},
		TLSHandshakeDone: func(_ tls.ConnectionState, err error) {
			if err == nil {
				stamp(&r.TLS)
			}
		},
		GotFirstResponseByte: func() { stamp(&r.First) },
	}
	req, _ := http.NewRequest("GET", address, nil)
	resp, err := client.Do(req.WithContext(httptrace.WithClientTrace(req.Context(), trace)))
	if resp != nil {
		resp.Body.Close()
	}
	mu.Lock()
	defer mu.Unlock()
	if err != nil {
		r.Error = "连接失败或超时"
	} else {
		r.Status = resp.StatusCode
	}
	return r
}
func loopbackProxy(value string) *url.URL {
	u, err := url.Parse("http://" + value)
	if err != nil || u.User != nil || u.Port() == "" || u.Path != "" || u.RawQuery != "" || u.Fragment != "" {
		return nil
	}
	switch u.Hostname() {
	case "127.0.0.1", "localhost", "::1":
		return u
	}
	return nil
}
