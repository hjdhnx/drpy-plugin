package main

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"
)

type sessionHarness struct {
	srv    *sessionServer
	base   string
	key    string
	client *http.Client
}

func startSessionHarness(t *testing.T, allowLoopback bool) *sessionHarness {
	t.Helper()
	key := "test-control-key-0123456789"
	srv := newSessionServer(key, allowLoopback)
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("listen: %v", err)
	}
	port := ln.Addr().(*net.TCPAddr).Port
	srv.port.Store(int64(port))
	srv.httpServer = &http.Server{Handler: srv.handler(), ReadHeaderTimeout: 5 * time.Second}
	go func() { _ = srv.httpServer.Serve(ln) }()
	t.Cleanup(srv.stopServer)
	return &sessionHarness{
		srv:  srv,
		base: fmt.Sprintf("http://127.0.0.1:%d", port),
		key:  key,
		client: &http.Client{
			Timeout: 10 * time.Second,
		},
	}
}

func (h *sessionHarness) ctrl(t *testing.T, method, path string, body any) (*http.Response, []byte) {
	t.Helper()
	var reader io.Reader
	if body != nil {
		raw, err := json.Marshal(body)
		if err != nil {
			t.Fatalf("marshal: %v", err)
		}
		reader = bytes.NewReader(raw)
	}
	req, err := http.NewRequest(method, h.base+path, reader)
	if err != nil {
		t.Fatalf("new request: %v", err)
	}
	req.Header.Set("Authorization", "Bearer "+h.key)
	if body != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	resp, err := h.client.Do(req)
	if err != nil {
		t.Fatalf("%s %s: %v", method, path, err)
	}
	data, _ := io.ReadAll(resp.Body)
	_ = resp.Body.Close()
	return resp, data
}

func (h *sessionHarness) create(t *testing.T, url string, headers map[string]string, concurrency int, chunk int64) (string, string) {
	t.Helper()
	resp, data := h.ctrl(t, http.MethodPost, "/v1/sessions", map[string]any{
		"url": url, "headers": headers, "concurrency": concurrency, "chunkBytes": chunk,
	})
	if resp.StatusCode != http.StatusCreated {
		t.Fatalf("create session status=%d body=%s", resp.StatusCode, data)
	}
	var out struct {
		ID        string `json:"id"`
		MediaPath string `json:"mediaPath"`
	}
	if err := json.Unmarshal(data, &out); err != nil || out.ID == "" || out.MediaPath == "" {
		t.Fatalf("bad create response: %s", data)
	}
	return out.ID, out.MediaPath
}

func readAll(t *testing.T, client *http.Client, method, url string, headers map[string]string) (*http.Response, []byte) {
	t.Helper()
	req, err := http.NewRequest(method, url, nil)
	if err != nil {
		t.Fatalf("request: %v", err)
	}
	for k, v := range headers {
		req.Header.Set(k, v)
	}
	resp, err := client.Do(req)
	if err != nil {
		t.Fatalf("%s %s: %v", method, url, err)
	}
	data, err := io.ReadAll(resp.Body)
	_ = resp.Body.Close()
	if err != nil {
		t.Fatalf("read: %v", err)
	}
	return resp, data
}

func TestSessionAuthAndCapabilities(t *testing.T) {
	h := startSessionHarness(t, true)
	// 无认证拒绝
	resp, _ := http.Get(h.base + "/v1/capabilities")
	if resp.StatusCode != http.StatusUnauthorized {
		t.Fatalf("capabilities without auth status=%d", resp.StatusCode)
	}
	_ = resp.Body.Close()
	req, _ := http.NewRequest(http.MethodPost, h.base+"/v1/sessions", strings.NewReader(`{}`))
	resp, _ = http.DefaultClient.Do(req)
	if resp.StatusCode != http.StatusUnauthorized {
		t.Fatalf("create without auth status=%d", resp.StatusCode)
	}
	_ = resp.Body.Close()
	// 浏览器跨站 Origin 拒绝
	req, _ = http.NewRequest(http.MethodGet, h.base+"/v1/capabilities", nil)
	req.Header.Set("Authorization", "Bearer "+h.key)
	req.Header.Set("Origin", "https://evil.example")
	resp, _ = http.DefaultClient.Do(req)
	if resp.StatusCode != http.StatusForbidden {
		t.Fatalf("cross origin status=%d", resp.StatusCode)
	}
	_ = resp.Body.Close()
	// 正常能力
	resp, body := h.ctrl(t, http.MethodGet, "/v1/capabilities", nil)
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("capabilities status=%d", resp.StatusCode)
	}
	var caps map[string]any
	if err := json.Unmarshal(body, &caps); err != nil {
		t.Fatalf("caps json: %v", err)
	}
	if caps["protocol"] != float64(sessionProtocolVersion) || caps["progressive"] != true {
		t.Fatalf("caps = %v", caps)
	}
	if _, leaked := caps["key"]; leaked {
		t.Fatalf("capabilities must not echo key")
	}
}

func TestSessionCreateValidation(t *testing.T) {
	h := startSessionHarness(t, true)
	cases := []struct {
		name string
		body map[string]any
	}{
		{"concurrency-zero", map[string]any{"url": "https://example.com/a.mp4", "headers": map[string]string{}, "concurrency": 0, "chunkBytes": sessionAllowedChunkSizeForTest()}},
		{"concurrency-33", map[string]any{"url": "https://example.com/a.mp4", "headers": map[string]string{}, "concurrency": 33, "chunkBytes": sessionAllowedChunkSizeForTest()}},
		{"chunk-bad", map[string]any{"url": "https://example.com/a.mp4", "headers": map[string]string{}, "concurrency": 2, "chunkBytes": 65536}},
		{"scheme", map[string]any{"url": "file:///etc/passwd", "headers": map[string]string{}, "concurrency": 2, "chunkBytes": sessionAllowedChunkSizeForTest()}},
		{"loopback", map[string]any{"url": "http://127.0.0.1:1/a.mp4", "headers": map[string]string{}, "concurrency": 2, "chunkBytes": sessionAllowedChunkSizeForTest()}},
		{"private", map[string]any{"url": "http://10.0.0.1/a.mp4", "headers": map[string]string{}, "concurrency": 2, "chunkBytes": sessionAllowedChunkSizeForTest()}},
		{"hls", map[string]any{"url": "https://example.com/a.m3u8", "headers": map[string]string{}, "concurrency": 2, "chunkBytes": sessionAllowedChunkSizeForTest()}},
		{"unknown-field", map[string]any{"url": "https://example.com/a.mp4", "headers": map[string]string{}, "concurrency": 2, "chunkBytes": sessionAllowedChunkSizeForTest(), "extra": 1}},
	}
	// 回环源生产模式（非测试放行）拒绝
	prod := startSessionHarness(t, false)
	resp, _ := prod.ctrl(t, http.MethodPost, "/v1/sessions", map[string]any{
		"url": "http://127.0.0.1:1/a.mp4", "headers": map[string]string{}, "concurrency": 2, "chunkBytes": sessionAllowedChunkSizeForTest(),
	})
	if resp.StatusCode != http.StatusBadRequest {
		t.Fatalf("loopback production status=%d", resp.StatusCode)
	}
	for _, tc := range cases {
		resp, data := h.ctrl(t, http.MethodPost, "/v1/sessions", tc.body)
		if tc.name == "loopback" {
			// 测试放行模式用于夹具；这里只断言其余在测试模式也拒绝或后续真实地址不解析
			continue
		}
		if resp.StatusCode != http.StatusBadRequest {
			t.Fatalf("%s expected 400 got %d (%s)", tc.name, resp.StatusCode, data)
		}
		if strings.Contains(string(data), "127.0.0.1") || strings.Contains(string(data), "10.0.0.1") {
			t.Fatalf("%s error echoed url: %s", tc.name, data)
		}
	}
}

func sessionAllowedChunkSizeForTest() int64 { return 128 << 10 }

func TestSessionMediaRangesAndStatus(t *testing.T) {
	h := startSessionHarness(t, true)
	data := bytes.Repeat([]byte("0123456789abcdef"), 256*1024) // 4 MiB
	origin := &testOrigin{data: data, etag: `"v1"`}
	ts := httptest.NewServer(origin)
	defer ts.Close()

	id, media := h.create(t, ts.URL+"/movie.mp4?sig=secret", map[string]string{"Cookie": "sid=abc", "User-Agent": "fixture"}, 4, 512<<10)
	full := h.base + media

	resp, body := readAll(t, h.client, http.MethodGet, full, nil)
	if resp.StatusCode != http.StatusOK || !bytes.Equal(body, data) {
		t.Fatalf("full status=%d len=%d want=%d", resp.StatusCode, len(body), len(data))
	}
	// 状态：并发已观察
	_, stBody := h.ctrl(t, http.MethodGet, "/v1/sessions/"+id+"/status", nil)
	var st map[string]any
	_ = json.Unmarshal(stBody, &st)
	if st["mode"] != "concurrent" {
		t.Fatalf("expected concurrent mode, got %v", st)
	}
	if peak, _ := st["peakConcurrency"].(float64); peak < 2 || peak > 4 {
		t.Fatalf("peak concurrency %v out of [2,4] (%s)", peak, stBody)
	}
	// 拖动/seek 区间
	const offset = 700_000
	resp, part := readAll(t, h.client, http.MethodGet, full, map[string]string{"Range": fmt.Sprintf("bytes=%d-", offset)})
	if resp.StatusCode != http.StatusPartialContent || !bytes.Equal(part, data[offset:]) {
		t.Fatalf("seek status=%d len=%d", resp.StatusCode, len(part))
	}
	wantCR := fmt.Sprintf("bytes %d-%d/%d", offset, len(data)-1, len(data))
	if got := resp.Header.Get("Content-Range"); got != wantCR {
		t.Fatalf("content-range=%q want=%q", got, wantCR)
	}
	// HEAD
	resp, body = readAll(t, h.client, http.MethodHead, full, nil)
	if resp.StatusCode != http.StatusOK || len(body) != 0 || resp.Header.Get("Content-Length") == "" {
		t.Fatalf("HEAD status=%d len=%d headers=%v", resp.StatusCode, len(body), resp.Header)
	}
	// 参数替换源被拒
	resp, _ = readAll(t, h.client, http.MethodGet, full+"?url=https://evil.example/x.mp4", nil)
	if resp.StatusCode != http.StatusBadRequest {
		t.Fatalf("query override status=%d", resp.StatusCode)
	}
	// 删除后租约失效
	resp, _ = h.ctrl(t, http.MethodDelete, "/v1/sessions/"+id, nil)
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("delete status=%d", resp.StatusCode)
	}
	resp, _ = readAll(t, h.client, http.MethodGet, full, nil)
	if resp.StatusCode != http.StatusNotFound && resp.StatusCode != http.StatusGone {
		t.Fatalf("deleted lease status=%d", resp.StatusCode)
	}
}

func TestSessionSingleStreamModes(t *testing.T) {
	h := startSessionHarness(t, true)
	data := bytes.Repeat([]byte("abcdefgh"), 64*1024)
	origin := &testOrigin{data: data, etag: `"v1"`}
	ts := httptest.NewServer(origin)
	defer ts.Close()

	// concurrency=1 → 单流
	id, media := h.create(t, ts.URL+"/one.mp4", nil, 1, 128<<10)
	resp, body := readAll(t, h.client, http.MethodGet, h.base+media, nil)
	if resp.StatusCode != http.StatusOK || !bytes.Equal(body, data) {
		t.Fatalf("single full status=%d", resp.StatusCode)
	}
	_, stBody := h.ctrl(t, http.MethodGet, "/v1/sessions/"+id+"/status", nil)
	var st map[string]any
	_ = json.Unmarshal(stBody, &st)
	if st["mode"] != "single" {
		t.Fatalf("single mode expected, got %s", stBody)
	}

	// 无 validator → 不并发拼接
	noVal := &testOrigin{data: data}
	ts2 := httptest.NewServer(noVal)
	defer ts2.Close()
	id2, media2 := h.create(t, ts2.URL+"/noval.mp4", nil, 8, 128<<10)
	resp, body = readAll(t, h.client, http.MethodGet, h.base+media2, nil)
	if resp.StatusCode != http.StatusOK || !bytes.Equal(body, data) {
		t.Fatalf("no-validator status=%d len=%d", resp.StatusCode, len(body))
	}
	_, stBody = h.ctrl(t, http.MethodGet, "/v1/sessions/"+id2+"/status", nil)
	_ = json.Unmarshal(stBody, &st)
	if st["mode"] != "single" || st["degradeReason"] != "no_validator" {
		t.Fatalf("no-validator status=%s", stBody)
	}

	// 源站忽略 Range → 单流完整响应
	noRange := &testOrigin{data: data, noRange: true}
	ts3 := httptest.NewServer(noRange)
	defer ts3.Close()
	id3, media3 := h.create(t, ts3.URL+"/norange.mp4", nil, 8, 128<<10)
	resp, body = readAll(t, h.client, http.MethodGet, h.base+media3, nil)
	if resp.StatusCode != http.StatusOK || !bytes.Equal(body, data) {
		t.Fatalf("no-range status=%d len=%d", resp.StatusCode, len(body))
	}
	_, stBody = h.ctrl(t, http.MethodGet, "/v1/sessions/"+id3+"/status", nil)
	_ = json.Unmarshal(stBody, &st)
	if st["mode"] != "single" || st["degradeReason"] != "no_range" {
		t.Fatalf("no-range status=%s", stBody)
	}
}

func TestSessionFirstBytesAndCancel(t *testing.T) {
	h := startSessionHarness(t, true)
	data := bytes.Repeat([]byte("Z"), 8*1024*1024)
	origin := &testOrigin{data: data, etag: `"v1"`, throttle: 40 * time.Millisecond}
	ts := httptest.NewServer(origin)
	defer ts.Close()
	id, media := h.create(t, ts.URL+"/slow.mp4", nil, 4, 256<<10)
	if id == "" {
		t.Fatal("missing id")
	}
	ctx, cancel := context.WithCancel(context.Background())
	req, _ := http.NewRequestWithContext(ctx, http.MethodGet, h.base+media, nil)
	start := time.Now()
	resp, err := h.client.Do(req)
	if err != nil {
		t.Fatalf("do: %v", err)
	}
	buf := make([]byte, 1024)
	if _, err := io.ReadFull(resp.Body, buf); err != nil {
		t.Fatalf("first bytes: %v", err)
	}
	if elapsed := time.Since(start); elapsed > 2*time.Second {
		t.Fatalf("first bytes too slow: %v", elapsed)
	}
	// 客户端取消：上游请求应被终止，随后服务端请求计数归零
	cancel()
	_ = resp.Body.Close()
	deadline := time.Now().Add(3 * time.Second)
	for {
		if origin.connsCount() == 0 {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("upstream connection still open after cancel: %d", origin.connsCount())
		}
		time.Sleep(20 * time.Millisecond)
	}
}

func (o *testOrigin) connsCount() int {
	o.mu.Lock()
	defer o.mu.Unlock()
	return o.conns
}

func TestSessionRedirectStripsCredentials(t *testing.T) {
	h := startSessionHarness(t, true)
	var mu sync.Mutex
	var gotCookie, gotAuth string
	target := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		gotCookie = r.Header.Get("Cookie")
		gotAuth = r.Header.Get("Authorization")
		mu.Unlock()
		if r.Header.Get("Range") != "" {
			w.Header().Set("Content-Range", "bytes 0-3/4")
			w.Header().Set("Content-Length", "4")
			w.WriteHeader(http.StatusPartialContent)
		} else {
			w.Header().Set("Content-Length", "4")
			w.WriteHeader(http.StatusOK)
		}
		_, _ = w.Write([]byte("data"))
	}))
	defer target.Close()
	// 不同端口（不同 origin）触发跨源重定向，凭据头不得转发
	redir := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.Redirect(w, r, target.URL+"/final.mp4", http.StatusFound)
	}))
	defer redir.Close()
	id, media := h.create(t, redir.URL+"/start.mp4", map[string]string{
		"Cookie": "sid=secret", "Authorization": "Bearer upstream", "Referer": "https://pan.example/",
	}, 2, 128<<10)
	resp, _ := readAll(t, h.client, http.MethodGet, h.base+media, nil)
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("redirect status=%d", resp.StatusCode)
	}
	mu.Lock()
	defer mu.Unlock()
	if gotCookie != "" || gotAuth != "" {
		t.Fatalf("cross-host redirect leaked credentials cookie=%q auth=%q", gotCookie, gotAuth)
	}
	_, _ = h.ctrl(t, http.MethodDelete, "/v1/sessions/"+id, nil)

	// 重定向到内网地址被拒
	badRedir := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.Redirect(w, r, "http://10.255.255.1/x.mp4", http.StatusFound)
	}))
	defer badRedir.Close()
	_, badMedia := h.create(t, badRedir.URL+"/start.mp4", nil, 2, 128<<10)
	resp, _ = readAll(t, h.client, http.MethodGet, h.base+badMedia, nil)
	if resp.StatusCode != http.StatusBadGateway {
		t.Fatalf("redirect to private status=%d", resp.StatusCode)
	}
}

func TestSessionActiveNotExpired(t *testing.T) {
	h := startSessionHarness(t, true)
	srv := h.srv
	sess := srv.newMediaSession("https://example.com/a.mp4", http.Header{}, 2, 128<<10)
	if !sess.expired(time.Now().Add(sessionIdleTTL + time.Second)) {
		t.Fatal("idle session should expire")
	}
	sess2 := srv.newMediaSession("https://example.com/a.mp4", http.Header{}, 2, 128<<10)
	_, cancel := context.WithCancel(context.Background())
	id := sess2.addRequest(cancel)
	if sess2.expired(time.Now().Add(sessionIdleTTL + time.Second)) {
		t.Fatal("active session must not expire")
	}
	sess2.removeRequest(id)
	cancel()
	sess.close()
	sess2.close()
}

func TestStartFromEnvWritesReadyWithoutKey(t *testing.T) {
	// 未注入环境变量（旧宿主/外部调用）→ 不启动安全监听器
	t.Setenv(envSessionControlKey, "")
	t.Setenv(envSessionReadyFile, "")
	if srv := startSessionFromEnv(); srv != nil {
		srv.stopServer()
		t.Fatal("old host without env must stay legacy")
	}
	// 注入后写就绪元数据：只含 protocol/port/pid，不含控制密钥
	dir := t.TempDir()
	ready := dir + string(os.PathSeparator) + "ready.json"
	const key = "super-secret-control-key-xyz"
	t.Setenv(envSessionControlKey, key)
	t.Setenv(envSessionReadyFile, ready)
	srv := startSessionFromEnv()
	if srv == nil {
		t.Fatal("session server should start with env")
	}
	defer srv.stopServer()
	raw, err := os.ReadFile(ready)
	if err != nil {
		t.Fatalf("read ready: %v", err)
	}
	if strings.Contains(string(raw), key) {
		t.Fatal("ready metadata must not contain control key")
	}
	var meta map[string]any
	if err := json.Unmarshal(raw, &meta); err != nil {
		t.Fatalf("ready json: %v", err)
	}
	if meta["protocol"] != float64(sessionProtocolVersion) || meta["port"] == nil || meta["pid"] == nil {
		t.Fatalf("ready metadata = %v", meta)
	}
	// 就绪端口可接受认证控制请求，未认证被拒
	port := meta["port"].(float64)
	base := fmt.Sprintf("http://127.0.0.1:%d", int(port))
	resp, err := http.Get(base + "/v1/capabilities")
	if err != nil || resp.StatusCode != http.StatusUnauthorized {
		t.Fatalf("unauth capabilities: %v %v", err, resp)
	}
	_ = resp.Body.Close()
	req, _ := http.NewRequest(http.MethodGet, base+"/v1/capabilities", nil)
	req.Header.Set("Authorization", "Bearer "+key)
	resp, err = http.DefaultClient.Do(req)
	if err != nil || resp.StatusCode != http.StatusOK {
		t.Fatalf("auth capabilities: %v %v", err, resp)
	}
	_ = resp.Body.Close()
	srv.stopServer()
	if _, err := os.Stat(ready); !os.IsNotExist(err) {
		t.Fatalf("ready file should be removed on stop")
	}
}

func TestSessionConcurrencyAndChunkTable(t *testing.T) {
	cases := []struct {
		name        string
		concurrency int
		chunk       int64
		expected    int
	}{
		{"single", 1, 1 << 20, 1},
		{"32-128k", 32, 128 << 10, 32},
		{"32-1m", 32, 1 << 20, 32},
		{"32-2m", 32, 2 << 20, 16},
		{"32-4m", 32, 4 << 20, 8},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			h := startSessionHarness(t, true)
			size := int(tc.expected) * int(tc.chunk)
			data := fillData(size)
			var mu sync.Mutex
			var rangeHeaders []string
			origin := &testOrigin{
				data:     data,
				etag:     `"v1"`,
				latency:  15 * time.Millisecond,
				throttle: 5 * time.Millisecond,
				hook: func(o *testOrigin, w http.ResponseWriter, r *http.Request, start, end int64) bool {
					mu.Lock()
					rangeHeaders = append(rangeHeaders, r.Header.Get("Range"))
					mu.Unlock()
					return false
				},
			}
			ts := httptest.NewServer(origin)
			defer ts.Close()
			id, media := h.create(t, ts.URL+"/movie.mp4", map[string]string{"Cookie": "c=1"}, tc.concurrency, tc.chunk)
			resp, body := readAll(t, h.client, http.MethodGet, h.base+media, nil)
			if resp.StatusCode != http.StatusOK || !bytes.Equal(body, data) {
				t.Fatalf("status=%d len=%d want=%d", resp.StatusCode, len(body), len(data))
			}
			mu.Lock()
			recorded := append([]string(nil), rangeHeaders...)
			mu.Unlock()
			peak, requests := origin.stats()
			if tc.expected == 1 {
				if peak != 1 {
					t.Fatalf("single stream peak=%d want 1", peak)
				}
				if requests != 1 {
					t.Fatalf("single stream should keep one upstream request, got %d", requests)
				}
			} else {
				if peak > tc.expected {
					t.Fatalf("observed peak=%d exceeds limit=%d", peak, tc.expected)
				}
				if peak <= 1 {
					t.Fatalf("expected observed concurrency > 1, got %d", peak)
				}
				if len(recorded) == 0 {
					t.Fatal("no upstream Range requests recorded")
				}
				for _, rh := range recorded {
					m := rangeRegex.FindStringSubmatch(rh)
					if m == nil || m[2] == "" {
						t.Fatalf("range request %q not bounded by chunk", rh)
					}
					start, _ := strconv.ParseInt(m[1], 10, 64)
					end, _ := strconv.ParseInt(m[2], 10, 64)
					if end-start+1 != tc.chunk {
						t.Fatalf("range %q length=%d want chunk=%d", rh, end-start+1, tc.chunk)
					}
				}
				_, stBody := h.ctrl(t, http.MethodGet, "/v1/sessions/"+id+"/status", nil)
				var st map[string]any
				_ = json.Unmarshal(stBody, &st)
				if st["mode"] != "concurrent" {
					t.Fatalf("status mode=%v want concurrent", st["mode"])
				}
				if peak, _ := st["peakConcurrency"].(float64); int(peak) > tc.expected {
					t.Fatalf("status peak=%v exceeds limit=%d", peak, tc.expected)
				}
			}
		})
	}
}

func TestSessionOverlapSharesWindowAndReturnsSlotsOnRevoke(t *testing.T) {
	h := startSessionHarness(t, true)
	const cap = 8
	started := make(chan struct{}, cap*2)
	origin := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var start, end int64
		if _, err := fmt.Sscanf(r.Header.Get("Range"), "bytes=%d-%d", &start, &end); err != nil {
			t.Error(err)
			w.WriteHeader(http.StatusBadRequest)
			return
		}
		w.Header().Set("ETag", `"overlap-v1"`)
		w.Header().Set("Content-Range", fmt.Sprintf("bytes %d-%d/%d", start, end, 128<<20))
		w.Header().Set("Content-Length", strconv.FormatInt(end-start+1, 10))
		w.WriteHeader(http.StatusPartialContent)
		_, _ = w.Write([]byte{0})
		w.(http.Flusher).Flush()
		started <- struct{}{}
		<-r.Context().Done()
	}))
	defer origin.Close()
	id, media := h.create(t, origin.URL+"/movie.mp4", nil, 32, 4<<20)
	h.srv.mu.Lock()
	sess := h.srv.sessions[id]
	h.srv.mu.Unlock()
	var readers sync.WaitGroup
	for _, value := range []string{"bytes=0-", "bytes=67108864-"} {
		readers.Add(1)
		go func(value string) {
			defer readers.Done()
			req, _ := http.NewRequest(http.MethodGet, h.base+media, nil)
			req.Header.Set("Range", value)
			res, err := h.client.Do(req)
			if err == nil {
				defer res.Body.Close()
				_, _ = io.Copy(io.Discard, res.Body)
			}
		}(value)
	}
	defer func() { sess.close(); readers.Wait() }()
	deadline := time.After(3 * time.Second)
	for i := 0; i < cap; i++ {
		select {
		case <-started:
		case <-deadline:
			t.Fatal("shared window did not fill")
		}
	}
	select {
	case <-started:
		t.Fatal("overlapping requests exceeded the shared window")
	case <-time.After(50 * time.Millisecond):
	}
	res, _ := h.ctrl(t, http.MethodDelete, "/v1/sessions/"+id, nil)
	if res.StatusCode != http.StatusOK {
		t.Fatalf("revoke status=%d", res.StatusCode)
	}
	readers.Wait()
	if slots := len(sess.windowTokens); slots != 0 {
		t.Fatalf("revoke left %d range slots reserved", slots)
	}
}

func TestOldHandlerHasNoSessionRoutes(t *testing.T) {
	// 旧 handler 不注册 /v1：GET 返回首页/提示页，POST 不产出会话
	req := httptest.NewRequest(http.MethodPost, "http://127.0.0.1:5575/v1/sessions", strings.NewReader(`{"url":"https://example.com/a.mp4"}`))
	rec := httptest.NewRecorder()
	handleMethod(rec, req)
	if rec.Code == http.StatusCreated || strings.Contains(rec.Body.String(), "mediaPath") {
		t.Fatalf("old handler unexpectedly served session route: %d %s", rec.Code, rec.Body.String())
	}
}
