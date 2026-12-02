package upstream

import (
	"bytes"
	"compress/gzip"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"

	"workbuddy2api/internal/auth"
)

// gunzipBytes 解压一个 gzip 负载；任何失败都直接 Fatal（测试里出现即说明 wire 不是合法 gzip）。
func gunzipBytes(t *testing.T, b []byte) []byte {
	t.Helper()
	zr, err := gzip.NewReader(bytes.NewReader(b))
	if err != nil {
		t.Fatalf("gzip.NewReader: %v (len=%d)", err, len(b))
	}
	defer zr.Close()
	out, err := io.ReadAll(zr)
	if err != nil {
		t.Fatalf("read gunzip: %v", err)
	}
	return out
}

// captureTransport 记录每次请求的 Content-Encoding 与请求体（请求体是拷贝，避免被 Client 复用）。
type captureTransport struct {
	mu      sync.Mutex
	headers []string
	bodies  [][]byte
	paths   []string
	respond func(path string) *http.Response
}

func (c *captureTransport) RoundTrip(r *http.Request) (*http.Response, error) {
	raw, err := io.ReadAll(r.Body)
	if err != nil {
		return nil, err
	}
	c.mu.Lock()
	c.headers = append(c.headers, r.Header.Get("Content-Encoding"))
	c.bodies = append(c.bodies, raw)
	c.paths = append(c.paths, r.URL.Path)
	c.mu.Unlock()
	return c.respond(r.URL.Path), nil
}

func (c *captureTransport) snapshot() (headers []string, bodies [][]byte, paths []string) {
	c.mu.Lock()
	defer c.mu.Unlock()
	return append([]string(nil), c.headers...), append([][]byte(nil), c.bodies...), append([]string(nil), c.paths...)
}

func chatOKResponse() *http.Response {
	return &http.Response{
		StatusCode: 200,
		Header:     http.Header{"Content-Type": []string{"text/event-stream"}},
		Body:       io.NopCloser(strings.NewReader("data: {\"choices\":[]}\n\n")),
	}
}

func drainChat(rc io.ReadCloser) {
	if rc == nil {
		return
	}
	_, _ = io.Copy(io.Discard, rc)
	_ = rc.Close()
}

// 1 + 2：开启 gzip 时 header/内容正确，关闭时是明文；两者出站明文必须一致。
// 以「关闭 gzip 时服务器收到的 body」为权威 oracle —— prepareBody/ensureFirstSystem
// 会改写入参，直接和原始 input 比对会误判。
func TestChatStreamGzipEnabledMatchesPlain(t *testing.T) {
	const input = `{"model":"glm-5.2","messages":[{"role":"user","content":"hello gzip world"}]}`

	// 基准：关闭 gzip。
	plainCap := &captureTransport{respond: func(string) *http.Response { return chatOKResponse() }}
	plainClient := &Client{HTTP: &http.Client{Transport: plainCap}, ChatBaseCN: "https://fake.example"}
	rc, status, _, err := plainClient.ChatStream(&auth.Auth{UID: "u1", AccessToken: "at1"}, []byte(input), "", ChatMeta{})
	if err != nil || status != 200 {
		t.Fatalf("plain ChatStream: status=%d err=%v", status, err)
	}
	drainChat(rc)
	plainHeaders, plainBodies, _ := plainCap.snapshot()
	if len(plainBodies) != 1 {
		t.Fatalf("plain requests=%d want 1", len(plainBodies))
	}
	if ce := plainHeaders[0]; ce != "" {
		t.Fatalf("gzip 关闭时不应带 Content-Encoding，实得 %q", ce)
	}
	if !json.Valid(plainBodies[0]) {
		t.Fatalf("gzip 关闭时请求体不是明文 JSON: %s", plainBodies[0])
	}

	// 开启 gzip。
	gzCap := &captureTransport{respond: func(string) *http.Response { return chatOKResponse() }}
	gzClient := &Client{HTTP: &http.Client{Transport: gzCap}, ChatBaseCN: "https://fake.example"}
	gzClient.GzipChatBody.Store(true)
	rc, status, _, err = gzClient.ChatStream(&auth.Auth{UID: "u1", AccessToken: "at1"}, []byte(input), "", ChatMeta{})
	if err != nil || status != 200 {
		t.Fatalf("gzip ChatStream: status=%d err=%v", status, err)
	}
	drainChat(rc)
	gzHeaders, gzBodies, _ := gzCap.snapshot()
	if len(gzBodies) != 1 {
		t.Fatalf("gzip requests=%d want 1", len(gzBodies))
	}
	if ce := gzHeaders[0]; ce != "gzip" {
		t.Fatalf("gzip 开启时 Content-Encoding=%q want gzip", ce)
	}
	plaintext := gunzipBytes(t, gzBodies[0])
	if !bytes.Equal(plaintext, plainBodies[0]) {
		t.Fatalf("解压后的明文与关闭 gzip 时的出站 body 不一致\n got: %s\nwant: %s", plaintext, plainBodies[0])
	}
	if !json.Valid(plaintext) {
		t.Fatalf("解压后不是合法 JSON: %s", plaintext)
	}
}

// 2（显式）：默认零值 + 显式 Store(false) 都不得带 Content-Encoding，且 body 明文 JSON。
func TestChatStreamGzipDisabledNoHeader(t *testing.T) {
	cap := &captureTransport{respond: func(string) *http.Response { return chatOKResponse() }}
	c := &Client{HTTP: &http.Client{Transport: cap}, ChatBaseCN: "https://fake.example"}
	if c.GzipChatBody.Load() {
		t.Fatal("Client 零值必须默认关闭 gzip")
	}
	c.GzipChatBody.Store(false)
	rc, status, _, err := c.ChatStream(&auth.Auth{UID: "u1", AccessToken: "at1"},
		[]byte(`{"model":"glm-5.2","messages":[{"role":"user","content":"plain"}]}`), "", ChatMeta{})
	if err != nil || status != 200 {
		t.Fatalf("status=%d err=%v", status, err)
	}
	drainChat(rc)
	headers, bodies, _ := cap.snapshot()
	if len(bodies) != 1 {
		t.Fatalf("requests=%d want 1", len(bodies))
	}
	if ce := headers[0]; ce != "" {
		t.Errorf("Content-Encoding=%q want 空", ce)
	}
	if !json.Valid(bodies[0]) {
		t.Errorf("关闭 gzip 时 body 应为明文 JSON: %s", bodies[0])
	}
}

// upstream.New() 的默认值必须是关闭：既有 httptest 单测与生产注入路径都依赖「不显式开启就不压」。
func TestNewDefaultsGzipOff(t *testing.T) {
	if New().GzipChatBody.Load() {
		t.Fatal("upstream.New() 默认 GzipChatBody 必须为 false（零回归）")
	}
}

// 3：doRetryTLS 的握手重试靠 cloneRequest 从 GetBody 重新取 body。
// 这里直接验证该「重放原语」：克隆出的请求与原请求 body 字节一致，且都能解压成同一明文。
// 真实 TLS 握手失败难以确定性构造，故用 cloneRequest（doRetryTLS 内部实际调用它）代表重放路径。
func TestCloneRequestReplaysGzipBody(t *testing.T) {
	plain := []byte(`{"model":"glm-5.2","messages":[{"role":"system","content":"s"},{"role":"user","content":"replay"}]}`)
	gz, ok := gzipChatBody(plain)
	if !ok {
		t.Fatal("gzipChatBody 失败")
	}
	// 与 ChatStreamContextEx 构造方式一致：bytes.Reader ⇒ ContentLength + GetBody 可重放。
	req, err := http.NewRequest(http.MethodPost, "https://fake.example/v2/chat/completions", bytes.NewReader(gz))
	if err != nil {
		t.Fatal(err)
	}
	req.Header.Set("Content-Encoding", "gzip")
	if req.GetBody == nil {
		t.Fatal("bytes.Reader 构造的请求必须有 GetBody（否则 doRetryTLS 无法重放）")
	}
	clone, err := cloneRequest(req)
	if err != nil {
		t.Fatalf("cloneRequest: %v", err)
	}
	if got := clone.Header.Get("Content-Encoding"); got != "gzip" {
		t.Fatalf("克隆请求丢失 Content-Encoding: %q", got)
	}
	origBody, err := io.ReadAll(req.Body)
	if err != nil {
		t.Fatal(err)
	}
	cloneBody, err := io.ReadAll(clone.Body)
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(origBody, cloneBody) {
		t.Fatal("克隆请求 body 与原请求不一致，重放会发出不同字节")
	}
	if orig, cl := gunzipBytes(t, origBody), gunzipBytes(t, cloneBody); !bytes.Equal(orig, cl) {
		t.Fatal("原请求与克隆请求解压后明文不一致")
	}
	if !bytes.Equal(gunzipBytes(t, cloneBody), plain) {
		t.Fatal("重放 body 解压后与原始明文不一致")
	}
}

// 3（端到端）：真实走 ChatStream → doRetryTLS。第一次 RoundTrip 返回 TLS 握手超时
// （请求字节未到上游），doRetryTLS 必须用 cloneRequest/GetBody 重放**完全相同的 gzip 字节**。
// 只测 cloneRequest 原语不够：若将来 ChatStream 改成非可重放的 reader，原语测试仍会绿。
func TestChatStreamGzipDoRetryTLSReplay(t *testing.T) {
	var mu sync.Mutex
	var headers []string
	var bodies [][]byte
	calls := 0
	tr := roundTripFunc(func(r *http.Request) (*http.Response, error) {
		raw, err := io.ReadAll(r.Body)
		if err != nil {
			return nil, err
		}
		mu.Lock()
		calls++
		n := calls
		headers = append(headers, r.Header.Get("Content-Encoding"))
		bodies = append(bodies, append([]byte(nil), raw...))
		mu.Unlock()
		if n == 1 {
			// 形态与 net/http 的 url.Error 一致：doRetryTLS 的 isTLSHandshakeErr 靠子串识别。
			return nil, errors.New("net/http: TLS handshake timeout")
		}
		return chatOKResponse(), nil
	})
	c := &Client{HTTP: &http.Client{Transport: tr}, ChatBaseCN: "https://fake.example"}
	c.GzipChatBody.Store(true)
	body := []byte(`{"model":"glm-5.2","messages":[{"role":"user","content":"retry replay"}]}`)
	rc, status, _, err := c.ChatStream(&auth.Auth{UID: "u1", AccessToken: "at1"}, body, "", ChatMeta{})
	if err != nil {
		t.Fatalf("ChatStream: %v", err)
	}
	if status != 200 {
		t.Fatalf("status=%d want 200（第二次尝试应成功）", status)
	}
	drainChat(rc)
	mu.Lock()
	defer mu.Unlock()
	if calls != 2 {
		t.Fatalf("attempts=%d want 2（首次 TLS 握手失败后应重试一次）", calls)
	}
	for i, ce := range headers {
		if ce != "gzip" {
			t.Errorf("attempt %d Content-Encoding=%q want gzip", i, ce)
		}
	}
	if !bytes.Equal(bodies[0], bodies[1]) {
		t.Fatal("重试发出的 wire 字节与首次不一致（GetBody 重放失败）")
	}
	plain := gunzipBytes(t, bodies[1])
	if !json.Valid(plain) {
		t.Fatalf("重试 body 解压后不是合法 JSON: %s", plain)
	}
	if !strings.Contains(string(plain), "retry replay") {
		t.Error("重试 body 缺少请求正文")
	}
}

// 4：global 首次路径 404 → fallback /v2 200，两次尝试都必须带 gzip 且解压后明文一致。
func TestChatStreamGzipGlobalFallbackBothCompressed(t *testing.T) {
	prev := auth.GlobalEnabled()
	auth.SetGlobalEnabled(true)
	t.Cleanup(func() { auth.SetGlobalEnabled(prev) })

	cap := &captureTransport{respond: func(path string) *http.Response {
		if path == globalChatConsolePath {
			return &http.Response{
				StatusCode: 404,
				Header:     http.Header{"Content-Type": []string{"application/json"}},
				Body:       io.NopCloser(strings.NewReader(`{"msg":"not found"}`)),
			}
		}
		return chatOKResponse()
	}}
	c := &Client{HTTP: &http.Client{Transport: cap}, GlobalEnabled: true, ChatBaseGlobal: "https://global.example"}
	c.GzipChatBody.Store(true)

	a := &auth.Auth{UID: "u1", AccessToken: "at1", Domain: "www.workbuddy.ai"}
	if a.Realm() != "global" {
		t.Fatalf("测试账号 realm=%q want global", a.Realm())
	}
	rc, status, _, err := c.ChatStream(a,
		[]byte(`{"model":"glm-5.2","messages":[{"role":"user","content":"global fallback"}]}`), "", ChatMeta{})
	if err != nil || status != 200 {
		t.Fatalf("status=%d err=%v want 200", status, err)
	}
	drainChat(rc)

	headers, bodies, paths := cap.snapshot()
	if len(bodies) != 2 {
		t.Fatalf("attempts=%d want 2（console 404 后应 fallback 到 /v2）", len(bodies))
	}
	if paths[0] != globalChatConsolePath || paths[1] != chatCompletionsPath {
		t.Fatalf("路径序列=%v want [%s %s]", paths, globalChatConsolePath, chatCompletionsPath)
	}
	for i := range bodies {
		if headers[i] != "gzip" {
			t.Fatalf("attempt %d Content-Encoding=%q want gzip", i, headers[i])
		}
	}
	first := gunzipBytes(t, bodies[0])
	second := gunzipBytes(t, bodies[1])
	if !bytes.Equal(first, second) {
		t.Fatal("两次尝试解压后的明文不一致（fallback 不应重新组装/改写 body）")
	}
	if !json.Valid(first) {
		t.Fatalf("解压后不是合法 JSON: %s", first)
	}
}

// 5：sync.Pool 复用 writer 时并发不得串话（-race 下同时验证无数据竞争）。
func TestGzipChatBodyConcurrentPoolSafety(t *testing.T) {
	const goroutines, iterations = 50, 20
	var wg sync.WaitGroup
	errCh := make(chan error, goroutines*iterations)
	for g := 0; g < goroutines; g++ {
		wg.Add(1)
		go func(g int) {
			defer wg.Done()
			for i := 0; i < iterations; i++ {
				payload := []byte(fmt.Sprintf(`{"g":%d,"i":%d,"pad":"%s"}`, g, i, strings.Repeat("x", g*7+i)))
				out, ok := gzipChatBody(payload)
				if !ok {
					errCh <- fmt.Errorf("g=%d i=%d gzipChatBody 返回失败", g, i)
					continue
				}
				zr, err := gzip.NewReader(bytes.NewReader(out))
				if err != nil {
					errCh <- fmt.Errorf("g=%d i=%d new reader: %w", g, i, err)
					continue
				}
				got, err := io.ReadAll(zr)
				zr.Close()
				if err != nil {
					errCh <- fmt.Errorf("g=%d i=%d read: %w", g, i, err)
					continue
				}
				if !bytes.Equal(got, payload) {
					errCh <- fmt.Errorf("g=%d i=%d 解压内容与输入不一致（池串话）", g, i)
				}
			}
		}(g)
	}
	wg.Wait()
	close(errCh)
	for err := range errCh {
		t.Error(err)
	}
}

// 顺序复用也要互不污染：第二次调用后第一次的输出必须保持原样（局部 buffer 未被池复用）。
func TestGzipChatBodySequentialNoAliasing(t *testing.T) {
	p1 := []byte(`{"n":1,"msg":"first"}`)
	p2 := []byte(`{"n":2,"msg":"second"}`)
	g1, ok := gzipChatBody(p1)
	if !ok {
		t.Fatal("first gzip failed")
	}
	before := append([]byte(nil), g1...)
	g2, ok := gzipChatBody(p2)
	if !ok {
		t.Fatal("second gzip failed")
	}
	if !bytes.Equal(g1, before) {
		t.Fatal("第二次调用改写了第一次的输出（buffer 别名）")
	}
	if !bytes.Equal(gunzipBytes(t, g1), p1) || !bytes.Equal(gunzipBytes(t, g2), p2) {
		t.Fatal("顺序调用的解压内容与各自输入不一致")
	}
}

func TestGzipChatBodyEmptyInput(t *testing.T) {
	if out, ok := gzipChatBody(nil); ok || out != nil {
		t.Fatalf("nil 输入应返回 (nil,false)，实得 (%v,%v)", out, ok)
	}
	if out, ok := gzipChatBody([]byte{}); ok || len(out) != 0 {
		t.Fatalf("空输入应返回 (空,false)，实得 (%v,%v)", out, ok)
	}
}

// 6：gzip 开启时取证落盘的必须是**未压缩**明文，且与 wire 解压结果一致。
func TestOutboundDumpPlaintextWhenGzipEnabled(t *testing.T) {
	const refuse = `{"code":11128,"msg":"request illegal, first message is not system prompt"}`
	var gzBody []byte
	tr := roundTripFunc(func(r *http.Request) (*http.Response, error) {
		b, err := io.ReadAll(r.Body)
		if err != nil {
			return nil, err
		}
		gzBody = append([]byte(nil), b...)
		return &http.Response{
			StatusCode: 400,
			Header:     http.Header{"Content-Type": []string{"application/json"}},
			Body:       io.NopCloser(strings.NewReader(refuse)),
		}, nil
	})
	up := &Client{HTTP: &http.Client{Transport: tr}, ChatBaseCN: "https://fake.example"}
	up.GzipChatBody.Store(true)
	dir := t.TempDir()
	up.SetOutboundDumpDir(dir)

	body := []byte(`{"model":"glm-5.2","messages":[{"role":"user","content":"dump plaintext user content"}]}`)
	_, status, _, err := up.ChatStream(&auth.Auth{UID: "u1", AccessToken: "at1"}, body, "", ChatMeta{})
	if err != nil {
		t.Fatalf("ChatStream: %v", err)
	}
	if status != 400 {
		t.Fatalf("status=%d want 400", status)
	}
	if len(gzBody) == 0 {
		t.Fatal("未捕获到出站 body")
	}
	wirePlain := gunzipBytes(t, gzBody) // 证明 wire 确实是 gzip

	files, err := filepath.Glob(filepath.Join(dir, "11128-*.json"))
	if err != nil {
		t.Fatal(err)
	}
	if len(files) != 1 {
		t.Fatalf("取证文件数=%d want 1", len(files))
	}
	dumped, err := os.ReadFile(files[0])
	if err != nil {
		t.Fatal(err)
	}
	if !json.Valid(dumped) {
		t.Fatalf("取证文件不是明文 JSON（疑似写入了 gzip 字节）: %q", dumped)
	}
	if !bytes.Equal(dumped, wirePlain) {
		t.Fatalf("取证内容应等于未压缩出站 body\n got: %s\nwant: %s", dumped, wirePlain)
	}
	if !strings.Contains(string(dumped), "dump plaintext user content") {
		t.Error("取证内容缺少用户正文")
	}
}

// 7：非 chat RPC（RefreshToken）即使 GzipChatBody=true 也不得带 Content-Encoding。
func TestNonChatRPCNoContentEncoding(t *testing.T) {
	var gotCE []string
	var mu sync.Mutex
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		gotCE = append(gotCE, r.Header.Get("Content-Encoding"))
		mu.Unlock()
		w.Header().Set("Content-Type", "application/json")
		_, _ = io.WriteString(w, `{"code":0,"msg":"ok","data":{"accessToken":"newat","refreshToken":"newrt","expiresIn":3600}}`)
	}))
	t.Cleanup(srv.Close)

	c := &Client{HTTP: srv.Client(), ChatBaseCN: srv.URL}
	c.GzipChatBody.Store(true)
	a := &auth.Auth{AccessToken: "at", RefreshToken: "rt", ExpiresAt: 1}
	if err := c.RefreshToken(a); err != nil {
		t.Fatalf("RefreshToken: %v", err)
	}
	mu.Lock()
	defer mu.Unlock()
	if len(gotCE) != 1 {
		t.Fatalf("refresh 请求数=%d want 1", len(gotCE))
	}
	if gotCE[0] != "" {
		t.Fatalf("非 chat RPC 不应带 Content-Encoding，实得 %q", gotCE[0])
	}
}

// 7（续）：FetchModels 的双路探测（企业端点 + /v3/config 的 IDE/CLI 双 UA）同样不得带
// Content-Encoding。上游全部 403（确定性拒绝，避免无谓重试）即可：本测试只关心出站头。
func TestFetchModelsNoContentEncodingWithGzipEnabled(t *testing.T) {
	var mu sync.Mutex
	var gotCE []string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		gotCE = append(gotCE, r.Header.Get("Content-Encoding"))
		mu.Unlock()
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusForbidden)
		_, _ = io.WriteString(w, `{"code":403,"msg":"denied"}`)
	}))
	t.Cleanup(srv.Close)

	c := &Client{HTTP: srv.Client(), ChatBaseCN: srv.URL}
	c.GzipChatBody.Store(true)
	// 全路 403：FetchModels 会返回错误，这无关紧要——请求已发出且头可断言。
	_, _ = c.FetchModels(&auth.Auth{UID: "u1", AccessToken: "at"})

	mu.Lock()
	defer mu.Unlock()
	if len(gotCE) == 0 {
		t.Fatal("FetchModels 未发出任何请求（探测路径未覆盖）")
	}
	for i, ce := range gotCE {
		if ce != "" {
			t.Errorf("models 探测 #%d 不应带 Content-Encoding，实得 %q", i, ce)
		}
	}
}
