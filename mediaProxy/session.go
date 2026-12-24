package main

import (
	"context"
	"crypto/rand"
	"crypto/subtle"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/netip"
	"net/url"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"MediaProxy/base"
)

// 本机安全会话（docs/player/PAN-PUSH-FAST-PLAY-TASK.md §三）。
//
// 与旧 /mediaProxy?url=…&header=… 完全分离：独立 loopback 监听器（系统分配
// 端口）、控制密钥经宿主注入环境变量（不走命令行、不落盘、不打印）、就绪
// 元数据文件只含端口/pid/协议版本。旧监听器不注册任何 /v1 路由。

const (
	sessionProtocolVersion = 1
	sessionIdleTTL         = 120 * time.Second
	sessionSweepInterval   = 15 * time.Second
	sessionMaxSessions     = 16
	sessionMaxBody         = 64 << 10
	sessionWindowBytes     = 32 * 1024 * 1024

	// 宿主通过 env 注入（key 不进命令行/磁盘/日志；ready file 不含 key）
	envSessionControlKey = "DS_CONTROL_KEY"
	envSessionReadyFile  = "DS_READY_FILE"
)

var sessionAllowedChunkSizes = map[int64]bool{
	128 << 10:  true,
	256 << 10:  true,
	512 << 10:  true,
	1024 << 10: true,
	2 << 20:    true,
	4 << 20:    true,
}

type sessionServer struct {
	controlKey string
	readyFile  string
	httpServer *http.Server
	port       atomic.Int64
	mu         sync.Mutex
	sessions   map[string]*mediaSession
	stop       chan struct{}
	stopOnce   sync.Once
	allowLoop  bool
}

func newSessionServer(controlKey string, allowLoopback bool) *sessionServer {
	return &sessionServer{
		controlKey: controlKey,
		sessions:   make(map[string]*mediaSession),
		stop:       make(chan struct{}),
		allowLoop:  allowLoopback,
	}
}

// startFromEnv：仅当宿主注入控制密钥与就绪元数据路径时启动安全监听器。
// 旧版宿主/外部调用者不注入 → 不产生安全就绪信号（按旧版处理）。
func startSessionFromEnv() *sessionServer {
	key := strings.TrimSpace(os.Getenv(envSessionControlKey))
	ready := strings.TrimSpace(os.Getenv(envSessionReadyFile))
	if key == "" || ready == "" {
		return nil
	}
	srv := newSessionServer(key, false)
	srv.readyFile = ready
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		// 不回显密钥/路径详情
		return nil
	}
	addr, ok := ln.Addr().(*net.TCPAddr)
	if !ok {
		_ = ln.Close()
		return nil
	}
	srv.port.Store(int64(addr.Port))
	if err := srv.writeReadyFile(addr.Port); err != nil {
		_ = ln.Close()
		return nil
	}
	srv.httpServer = &http.Server{
		Handler:           srv.handler(),
		ReadHeaderTimeout: 15 * time.Second,
	}
	go func() {
		_ = srv.httpServer.Serve(ln)
	}()
	go srv.sweeper()
	return srv
}

func (s *sessionServer) writeReadyFile(port int) error {
	dir := filepath.Dir(s.readyFile)
	if dir != "" && dir != "." {
		if err := os.MkdirAll(dir, 0o700); err != nil {
			return err
		}
	}
	payload := map[string]any{
		"protocol": sessionProtocolVersion,
		"port":     port,
		"pid":      os.Getpid(),
	}
	data, err := json.Marshal(payload)
	if err != nil {
		return err
	}
	tmp := fmt.Sprintf("%s.%d.tmp", s.readyFile, os.Getpid())
	if err := os.WriteFile(tmp, data, 0o600); err != nil {
		return err
	}
	return os.Rename(tmp, s.readyFile)
}

func (s *sessionServer) stopServer() {
	s.stopOnce.Do(func() {
		close(s.stop)
		if s.httpServer != nil {
			_ = s.httpServer.Close()
		}
		s.mu.Lock()
		list := s.sessions
		s.sessions = nil
		s.mu.Unlock()
		for _, sess := range list {
			sess.close()
		}
		if s.readyFile != "" {
			_ = os.Remove(s.readyFile)
		}
	})
}

func (s *sessionServer) sweeper() {
	t := time.NewTicker(sessionSweepInterval)
	defer t.Stop()
	for {
		select {
		case <-s.stop:
			return
		case <-t.C:
			now := time.Now()
			var expired []*mediaSession
			s.mu.Lock()
			for id, sess := range s.sessions {
				if sess.expired(now) {
					delete(s.sessions, id)
					expired = append(expired, sess)
				}
			}
			s.mu.Unlock()
			for _, sess := range expired {
				sess.close()
			}
		}
	}
}

func (s *sessionServer) handler() http.Handler {
	return http.HandlerFunc(s.serveHTTP)
}

func remoteIsLoopback(r *http.Request) bool {
	host, _, err := net.SplitHostPort(strings.TrimSpace(r.RemoteAddr))
	if err != nil {
		host = strings.TrimSpace(r.RemoteAddr)
	}
	ip, err := netip.ParseAddr(strings.Trim(host, "[]"))
	if err != nil {
		return false
	}
	return ip.Unmap().IsLoopback()
}

func (s *sessionServer) hostAllowed(r *http.Request) bool {
	host := strings.TrimSpace(r.Host)
	if host == "" {
		return false
	}
	h, portStr, err := net.SplitHostPort(host)
	if err != nil {
		h, portStr = host, ""
	}
	h = strings.ToLower(strings.Trim(h, "[]"))
	if h != "127.0.0.1" && h != "localhost" && h != "::1" {
		return false
	}
	want := s.port.Load()
	if want > 0 {
		p, err := strconv.Atoi(portStr)
		if err != nil || int64(p) != want {
			return false
		}
	}
	return true
}

// 浏览器跨站控制/外部网卡访问一律拒绝（无 CORS；带 Origin 即拒）。
func (s *sessionServer) requestTrustedOrigin(r *http.Request) bool {
	if !remoteIsLoopback(r) || !s.hostAllowed(r) {
		return false
	}
	if strings.TrimSpace(r.Header.Get("Origin")) != "" {
		return false
	}
	if site := strings.ToLower(strings.TrimSpace(r.Header.Get("Sec-Fetch-Site"))); site != "" && site != "none" && site != "same-origin" {
		return false
	}
	return true
}

func (s *sessionServer) controlAuthorized(r *http.Request) bool {
	if s.controlKey == "" {
		return false
	}
	raw := strings.TrimSpace(r.Header.Get("Authorization"))
	if !strings.HasPrefix(raw, "Bearer ") {
		return false
	}
	got := strings.TrimSpace(strings.TrimPrefix(raw, "Bearer "))
	return subtle.ConstantTimeCompare([]byte(got), []byte(s.controlKey)) == 1
}

func writeJSON(w http.ResponseWriter, status int, v any) {
	w.Header().Set("Content-Type", "application/json; charset=utf-8")
	w.Header().Set("Cache-Control", "no-store")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(v)
}

func writeSessionError(w http.ResponseWriter, status int, code string) {
	// 错误响应不回显 URL / headers / 认证值；只给稳定错误码
	writeJSON(w, status, map[string]any{
		"error": map[string]any{"code": code},
	})
}

func (s *sessionServer) serveHTTP(w http.ResponseWriter, r *http.Request) {
	if !s.requestTrustedOrigin(r) {
		writeSessionError(w, http.StatusForbidden, "forbidden_origin")
		return
	}
	path := r.URL.Path
	switch {
	case path == "/v1/capabilities":
		if r.Method != http.MethodGet {
			writeSessionError(w, http.StatusMethodNotAllowed, "method_not_allowed")
			return
		}
		if !s.controlAuthorized(r) {
			writeSessionError(w, http.StatusUnauthorized, "unauthorized")
			return
		}
		writeJSON(w, http.StatusOK, map[string]any{
			"protocol":    sessionProtocolVersion,
			"progressive": true,
			"maxConcurrency": 32,
			"chunkSizes": []int64{128 << 10, 256 << 10, 512 << 10, 1024 << 10, 2 << 20, 4 << 20},
			"windowBytes": sessionWindowBytes,
		})
		return
	case path == "/v1/sessions":
		if r.Method != http.MethodPost {
			writeSessionError(w, http.StatusMethodNotAllowed, "method_not_allowed")
			return
		}
		if !s.controlAuthorized(r) {
			writeSessionError(w, http.StatusUnauthorized, "unauthorized")
			return
		}
		s.handleCreateSession(w, r)
		return
	case strings.HasPrefix(path, "/v1/sessions/"):
		rest := strings.TrimPrefix(path, "/v1/sessions/")
		if !s.controlAuthorized(r) {
			writeSessionError(w, http.StatusUnauthorized, "unauthorized")
			return
		}
		if strings.HasSuffix(rest, "/status") {
			id := strings.TrimSuffix(rest, "/status")
			if id == "" || strings.Contains(id, "/") || r.Method != http.MethodGet {
				writeSessionError(w, http.StatusNotFound, "not_found")
				return
			}
			s.handleStatus(w, id)
			return
		}
		if rest == "" || strings.Contains(rest, "/") || r.Method != http.MethodDelete {
			writeSessionError(w, http.StatusNotFound, "not_found")
			return
		}
		s.handleDelete(w, rest)
		return
	case strings.HasPrefix(path, "/v1/media/"):
		if r.Method != http.MethodGet && r.Method != http.MethodHead {
			w.Header().Set("Allow", "GET, HEAD")
			writeSessionError(w, http.StatusMethodNotAllowed, "method_not_allowed")
			return
		}
		if r.URL.RawQuery != "" {
			writeSessionError(w, http.StatusBadRequest, "query_not_allowed")
			return
		}
		id := strings.TrimPrefix(path, "/v1/media/")
		if id == "" || strings.Contains(id, "/") {
			writeSessionError(w, http.StatusNotFound, "not_found")
			return
		}
		s.handleMedia(w, r, id)
		return
	default:
		writeSessionError(w, http.StatusNotFound, "not_found")
	}
}

type createSessionRequest struct {
	URL         string            `json:"url"`
	Headers     map[string]string `json:"headers"`
	Concurrency int               `json:"concurrency"`
	ChunkBytes  int64             `json:"chunkBytes"`
}

func (s *sessionServer) handleCreateSession(w http.ResponseWriter, r *http.Request) {
	r.Body = http.MaxBytesReader(w, r.Body, sessionMaxBody)
	dec := json.NewDecoder(r.Body)
	dec.DisallowUnknownFields()
	var req createSessionRequest
	if err := dec.Decode(&req); err != nil {
		writeSessionError(w, http.StatusBadRequest, "bad_json")
		return
	}
	if req.Concurrency < 1 || req.Concurrency > 32 {
		writeSessionError(w, http.StatusBadRequest, "bad_concurrency")
		return
	}
	if !sessionAllowedChunkSizes[req.ChunkBytes] {
		writeSessionError(w, http.StatusBadRequest, "bad_chunk_size")
		return
	}
	// 并发受 32 MiB 窗口硬上限约束（不覆盖用户保存值，仅本次会话调度）
	effective := int64(req.Concurrency)
	if cap := sessionWindowBytes / req.ChunkBytes; effective > cap {
		effective = cap
	}
	if effective < 1 {
		effective = 1
	}
	if len(req.Headers) > 64 {
		writeSessionError(w, http.StatusBadRequest, "bad_headers")
		return
	}
	headers := make(http.Header)
	for k, v := range req.Headers {
		if strings.TrimSpace(k) == "" || len(k) > 256 || len(v) > 16<<10 {
			writeSessionError(w, http.StatusBadRequest, "bad_headers")
			return
		}
		if strings.ContainsAny(k, "\r\n") || strings.ContainsAny(v, "\r\n") {
			writeSessionError(w, http.StatusBadRequest, "bad_headers")
			return
		}
		headers.Set(k, v)
	}
	u, err := s.validateUpstream(r.Context(), req.URL)
	if err != nil {
		if strings.Contains(err.Error(), "unsupported hls") {
			// Go 首版只支持普通文件；HLS 不宣称 Go 分片加速
			writeSessionError(w, http.StatusBadRequest, "unsupported_hls")
			return
		}
		writeSessionError(w, http.StatusBadRequest, "unsupported_url")
		return
	}

	id := randomSessionID()
	if id == "" {
		writeSessionError(w, http.StatusServiceUnavailable, "session_unavailable")
		return
	}
	s.mu.Lock()
	if s.sessions == nil || r.Context().Err() != nil {
		s.mu.Unlock()
		return
	}
	if len(s.sessions) >= sessionMaxSessions {
		s.mu.Unlock()
		writeSessionError(w, http.StatusTooManyRequests, "too_many_sessions")
		return
	}
	sess := s.newMediaSession(u.String(), headers, int(effective), req.ChunkBytes)
	s.sessions[id] = sess
	s.mu.Unlock()
	writeJSON(w, http.StatusCreated, map[string]any{
		"id":        id,
		"mediaPath": "/v1/media/" + id,
		"expiresInSeconds": int(sessionIdleTTL / time.Second),
	})
}

func randomSessionID() string {
	buf := make([]byte, 24)
	if _, err := rand.Read(buf); err != nil {
		return ""
	}
	return base64.RawURLEncoding.EncodeToString(buf)
}

func (s *sessionServer) handleDelete(w http.ResponseWriter, id string) {
	s.mu.Lock()
	sess := s.sessions[id]
	if sess != nil {
		delete(s.sessions, id)
	}
	s.mu.Unlock()
	if sess == nil {
		writeSessionError(w, http.StatusNotFound, "not_found")
		return
	}
	sess.close()
	writeJSON(w, http.StatusOK, map[string]any{"closed": true})
}

func (s *sessionServer) handleStatus(w http.ResponseWriter, id string) {
	s.mu.Lock()
	sess := s.sessions[id]
	s.mu.Unlock()
	if sess == nil {
		writeSessionError(w, http.StatusNotFound, "not_found")
		return
	}
	sess.touch()
	mode, reason, current, peak := sess.statusSnapshot()
	writeJSON(w, http.StatusOK, map[string]any{
		"mode":              mode,
		"currentConcurrency": current,
		"peakConcurrency":   peak,
		"degradeReason":     reason,
	})
}

func (s *sessionServer) handleMedia(w http.ResponseWriter, r *http.Request, id string) {
	s.mu.Lock()
	sess := s.sessions[id]
	s.mu.Unlock()
	if sess == nil {
		writeSessionError(w, http.StatusNotFound, "lease_not_found")
		return
	}
	sess.touch()
	sess.serveMedia(w, r)
}

// ---------------------------------------------------------------------------
// 上游地址校验与安全连接（含重定向逐跳校验）
// ---------------------------------------------------------------------------

func (s *sessionServer) validateUpstream(ctx context.Context, raw string) (*url.URL, error) {
	if raw == "" || len(raw) > 16<<10 {
		return nil, errors.New("bad url")
	}
	u, err := url.Parse(raw)
	if err != nil {
		return nil, err
	}
	if u.Scheme != "http" && u.Scheme != "https" {
		return nil, errors.New("bad scheme")
	}
	if u.Host == "" || u.User != nil {
		return nil, errors.New("bad host")
	}
	lowerPath := strings.ToLower(u.Path)
	if strings.HasSuffix(lowerPath, ".m3u8") || strings.HasSuffix(lowerPath, ".m3u") {
		return nil, errors.New("unsupported hls")
	}
	if err := s.checkHostAddress(ctx, u.Hostname()); err != nil {
		return nil, err
	}
	return u, nil
}

func (s *sessionServer) checkHostAddress(ctx context.Context, host string) error {
	host = strings.Trim(strings.TrimSpace(host), "[]")
	if host == "" {
		return errors.New("empty host")
	}
	if ip, err := netip.ParseAddr(host); err == nil {
		if !s.allowedAddress(ip) {
			return errors.New("forbidden address")
		}
		return nil
	}
	ctx, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()
	addrs, err := net.DefaultResolver.LookupIPAddr(ctx, host)
	if err != nil || len(addrs) == 0 {
		return errors.New("resolve failed")
	}
	for _, a := range addrs {
		ip, ok := netip.AddrFromSlice(a.IP)
		if !ok || !s.allowedAddress(ip) {
			return errors.New("forbidden address")
		}
	}
	return nil
}

func (s *sessionServer) allowedAddress(ip netip.Addr) bool {
	if !ip.IsValid() {
		return false
	}
	ip = ip.Unmap()
	if s.allowLoop && ip.IsLoopback() {
		return true
	}
	if ip.IsLoopback() || ip.IsPrivate() || ip.IsLinkLocalUnicast() ||
		ip.IsLinkLocalMulticast() || ip.IsMulticast() || ip.IsUnspecified() ||
		ip.IsInterfaceLocalMulticast() {
		return false
	}
	if ip.Is4() {
		b := ip.As4()
		if b[0] == 0 || b[0] >= 224 {
			return false
		}
		if b[0] == 100 && b[1] >= 64 && b[1] <= 127 { // CGNAT
			return false
		}
		if b[0] == 169 && b[1] == 254 {
			return false
		}
		if b[0] == 192 && b[1] == 0 && b[2] == 0 {
			return false
		}
		return true
	}
	// IPv6：拒绝 ULA/NAT64 等特殊段（IsPrivate 已覆盖 fc00::/7）
	if ip.Is6() {
		b := ip.As16()
		// 2001:db8::/32 文档网段、ff00::/8 组播已覆盖
		if b[0] == 0x20 && b[1] == 0x01 && b[2] == 0x0d && b[3] == 0xb8 {
			return false
		}
	}
	return true
}

func (s *sessionServer) safeDialContext(ctx context.Context, network, addr string) (net.Conn, error) {
	host, port, err := net.SplitHostPort(addr)
	if err != nil {
		return nil, err
	}
	host = strings.Trim(host, "[]")
	dialer := &net.Dialer{Timeout: 10 * time.Second, KeepAlive: 30 * time.Second}
	if ip, err := netip.ParseAddr(host); err == nil {
		if !s.allowedAddress(ip) {
			return nil, errors.New("forbidden address")
		}
		return dialer.DialContext(ctx, network, net.JoinHostPort(ip.Unmap().String(), port))
	}
	addrs, err := net.DefaultResolver.LookupIPAddr(ctx, host)
	if err != nil || len(addrs) == 0 {
		return nil, errors.New("resolve failed")
	}
	var chosen netip.Addr
	for _, a := range addrs {
		ip, ok := netip.AddrFromSlice(a.IP)
		if !ok || !s.allowedAddress(ip) {
			return nil, errors.New("forbidden address")
		}
		if !chosen.IsValid() {
			chosen = ip.Unmap()
		}
	}
	if !chosen.IsValid() {
		return nil, errors.New("resolve failed")
	}
	return dialer.DialContext(ctx, network, net.JoinHostPort(chosen.String(), port))
}

func (s *sessionServer) newHTTPClient() (*http.Client, *countingRoundTripper) {
	tr := http.DefaultTransport.(*http.Transport).Clone()
	if base.StreamClient != nil {
		if legacy, ok := base.StreamClient.Transport.(*http.Transport); ok && legacy != nil {
			tr = legacy.Clone()
		}
	}
	tr.DialContext = s.safeDialContext
	tr.Proxy = nil
	if tr.TLSClientConfig != nil {
		tr.TLSClientConfig.InsecureSkipVerify = false
	}
	counter := &countingRoundTripper{base: tr}
	client := &http.Client{
		Transport: counter,
		CheckRedirect: func(req *http.Request, via []*http.Request) error {
			if len(via) >= 5 {
				return errors.New("too many redirects")
			}
			if _, err := s.validateUpstream(req.Context(), req.URL.String()); err != nil {
				return errors.New("unsupported redirect")
			}
			if req.URL.Scheme != "http" && req.URL.Scheme != "https" {
				return errors.New("unsupported redirect scheme")
			}
			// 跨主机重定向不转发凭据/自定义头（只留 UA/Accept/Range/If-Range）
			if len(via) > 0 && !sameOrigin(req.URL, via[0].URL) {
				for name := range req.Header {
					switch strings.ToLower(name) {
					case "user-agent", "accept", "range", "if-range":
					default:
						req.Header.Del(name)
					}
				}
				req.Header.Set("Accept-Encoding", "identity")
			}
			return nil
		},
	}
	return client, counter
}

func sameOrigin(a, b *url.URL) bool {
	return strings.EqualFold(a.Scheme, b.Scheme) &&
		strings.EqualFold(a.Hostname(), b.Hostname()) &&
		effectivePort(a) == effectivePort(b)
}

func effectivePort(u *url.URL) string {
	if p := u.Port(); p != "" {
		return p
	}
	if strings.EqualFold(u.Scheme, "https") {
		return "443"
	}
	return "80"
}

// 并发计数传输层：观测当前/峰值并发（状态接口用，不回显来源）
type countingRoundTripper struct {
	base   *http.Transport
	active atomic.Int64
	peak   atomic.Int64
}

func (c *countingRoundTripper) RoundTrip(req *http.Request) (*http.Response, error) {
	a := c.active.Add(1)
	for {
		p := c.peak.Load()
		if a <= p || c.peak.CompareAndSwap(p, a) {
			break
		}
	}
	resp, err := c.base.RoundTrip(req)
	if err != nil {
		c.active.Add(-1)
		return nil, err
	}
	resp.Body = &countingBody{ReadCloser: resp.Body, c: c}
	return resp, nil
}

type countingBody struct {
	io.ReadCloser
	c    *countingRoundTripper
	once sync.Once
}

func (b *countingBody) Close() error {
	err := b.ReadCloser.Close()
	b.once.Do(func() { b.c.active.Add(-1) })
	return err
}

// ---------------------------------------------------------------------------
// 会话与数据面
// ---------------------------------------------------------------------------

type mediaSession struct {
	url         string
	headers     http.Header
	concurrency int
	chunkBytes  int64
	client      *http.Client
	counter     *countingRoundTripper
	ctx         context.Context
	cancel      context.CancelFunc
	windowTokens chan struct{}

	mu            sync.Mutex
	lastUsed      time.Time
	active        int
	closed        bool
	mode          string // pending / single / concurrent
	degradeReason string
	reqCancels    map[int]context.CancelFunc
	nextReqID     int
}

func (s *sessionServer) newMediaSession(rawURL string, headers http.Header, concurrency int, chunkBytes int64) *mediaSession {
	ctx, cancel := context.WithCancel(context.Background())
	client, counter := s.newHTTPClient()
	return &mediaSession{
		url:           rawURL,
		headers:       headers,
		concurrency:   concurrency,
		chunkBytes:    chunkBytes,
		client:        client,
		counter:       counter,
		ctx:           ctx,
		cancel:        cancel,
		windowTokens:  make(chan struct{}, min(concurrency, int(sessionWindowBytes/chunkBytes))),
		lastUsed:      time.Now(),
		mode:          "pending",
		degradeReason: "none",
		reqCancels:    make(map[int]context.CancelFunc),
	}
}

func (m *mediaSession) touch() {
	m.mu.Lock()
	m.lastUsed = time.Now()
	m.mu.Unlock()
}

func (m *mediaSession) expired(now time.Time) bool {
	m.mu.Lock()
	defer m.mu.Unlock()
	return !m.closed && m.active == 0 && now.Sub(m.lastUsed) > sessionIdleTTL
}

func (m *mediaSession) close() {
	m.mu.Lock()
	if m.closed {
		m.mu.Unlock()
		return
	}
	m.closed = true
	cancels := make([]context.CancelFunc, 0, len(m.reqCancels))
	for _, c := range m.reqCancels {
		cancels = append(cancels, c)
	}
	m.reqCancels = make(map[int]context.CancelFunc)
	m.mu.Unlock()
	m.cancel()
	for _, c := range cancels {
		c()
	}
	m.counter.base.CloseIdleConnections()
}

func (m *mediaSession) addRequest(cancel context.CancelFunc) int {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.nextReqID++
	id := m.nextReqID
	m.reqCancels[id] = cancel
	m.active++
	m.lastUsed = time.Now()
	return id
}

func (m *mediaSession) removeRequest(id int) {
	m.mu.Lock()
	if _, ok := m.reqCancels[id]; ok {
		delete(m.reqCancels, id)
		m.active--
	}
	m.lastUsed = time.Now()
	m.mu.Unlock()
}

func (m *mediaSession) setMode(mode, reason string) {
	m.mu.Lock()
	m.mode = mode
	m.degradeReason = reason
	m.mu.Unlock()
}

func (m *mediaSession) statusSnapshot() (mode, reason string, current, peak int64) {
	m.mu.Lock()
	mode, reason = m.mode, m.degradeReason
	m.mu.Unlock()
	current = m.counter.active.Load()
	peak = m.counter.peak.Load()
	if peak < current {
		peak = current
	}
	return
}

func (m *mediaSession) isClosed() bool {
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.closed
}

func (m *mediaSession) buildOriginHeaders() http.Header {
	origin := make(http.Header)
	for name, values := range m.headers {
		if shouldFilterHeaderName(name) {
			continue
		}
		for _, v := range values {
			if !strings.ContainsAny(v, "\r\n") {
				origin.Add(name, v)
			}
		}
	}
	origin.Set("Accept-Encoding", "identity")
	if origin.Get("User-Agent") == "" {
		origin.Set("User-Agent", base.UserAgent)
	}
	origin.Del("Range")
	origin.Del("If-Range")
	return origin
}

func (m *mediaSession) openUpstream(ctx context.Context, rangeHeader string) (*http.Response, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, m.url, nil)
	if err != nil {
		return nil, err
	}
	req.Header = m.buildOriginHeaders()
	req.Header.Set("Accept-Encoding", "identity")
	if rangeHeader != "" {
		req.Header.Set("Range", rangeHeader)
	}
	return m.client.Do(req)
}

func (m *mediaSession) probeInfo(ctx context.Context) (*originInfo, error) {
	probeCtx, cancel := context.WithTimeout(ctx, 20*time.Second)
	defer cancel()
	resp, err := m.openUpstream(probeCtx, probeRange)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	if !identityEncoded(resp.Header) {
		return nil, errors.New("source encoding unsupported")
	}
	info := normalizeOrigin(resp.Header.Clone(), m.url)
	switch resp.StatusCode {
	case http.StatusPartialContent:
		start, _, total, ok := parseContentRange(resp)
		if !ok || start != 0 || total == 0 {
			return nil, errors.New("probe invalid content-range")
		}
	case http.StatusOK:
		info.ranges = false
		if resp.ContentLength < 0 {
			info.total = -1
		}
	default:
		return nil, errors.New("probe failed")
	}
	return info, nil
}

type idleSessionReader struct{ body io.ReadCloser }

func (r idleSessionReader) Read(p []byte) (int, error) {
	watchdog := time.AfterFunc(idleReadTimeout, func() { _ = r.body.Close() })
	defer watchdog.Stop()
	return r.body.Read(p)
}

// 数据面：只接受已存在租约 + GET/HEAD + 合法 Range，不接受参数替换源。
func (m *mediaSession) serveMedia(w http.ResponseWriter, r *http.Request) {
	if m.isClosed() {
		writeSessionError(w, http.StatusGone, "lease_closed")
		return
	}
	rr := parsePlayerRange(r.Header.Get("Range"))
	ctx, cancel := context.WithCancel(m.ctx)
	defer cancel()
	stopClient := context.AfterFunc(r.Context(), cancel)
	defer stopClient()
	reqID := m.addRequest(cancel)
	defer m.removeRequest(reqID)

	select {
	case m.windowTokens <- struct{}{}:
	case <-ctx.Done():
		return
	}
	leaderReserved := true
	defer func() {
		if leaderReserved {
			<-m.windowTokens
		}
	}()
	if r.Method == http.MethodHead {
		m.serveHead(w, r, ctx, rr)
		return
	}

	chunkLeader := m.concurrency > 1
	var suffixInfo *originInfo
	upstreamRange := "bytes=0-"
	if chunkLeader {
		upstreamRange = fmt.Sprintf("bytes=0-%d", m.chunkBytes-1)
	}
	if rr.present {
		if rr.suffix {
			info, err := m.probeInfo(ctx)
			if err != nil {
				writeSessionError(w, http.StatusBadGateway, "probe_failed")
				return
			}
			suffixInfo = info
			if !info.ranges {
				upstreamRange = ""
			} else if start, _, ok := resolveRange(rr, info.total); ok {
				if chunkLeader {
					end := min(start+m.chunkBytes-1, info.total-1)
					upstreamRange = fmt.Sprintf("bytes=%d-%d", start, end)
				} else {
					upstreamRange = fmt.Sprintf("bytes=%d-", start)
				}
			}
		} else if chunkLeader {
			firstEnd := rr.start + m.chunkBytes - 1
			if rr.exact && rr.end < firstEnd {
				upstreamRange = r.Header.Get("Range")
			} else {
				upstreamRange = fmt.Sprintf("bytes=%d-%d", rr.start, firstEnd)
			}
		} else {
			upstreamRange = r.Header.Get("Range")
		}
	}

	leaderResp, err := m.openUpstream(ctx, upstreamRange)
	if err != nil {
		if m.isClosed() || errors.Is(ctx.Err(), context.Canceled) {
			return
		}
		writeSessionError(w, http.StatusBadGateway, "upstream_failed")
		return
	}
	defer func() { _ = leaderResp.Body.Close() }()
	if suffixInfo != nil && upstreamRange != r.Header.Get("Range") && suffixInfo.ranges {
		if _, _, total, ok := parseContentRange(leaderResp); (ok && total != suffixInfo.rawTotal) || leaderResp.StatusCode == http.StatusRequestedRangeNotSatisfiable {
			_ = leaderResp.Body.Close()
			fresh, err := m.openUpstream(ctx, r.Header.Get("Range"))
			if err != nil {
				writeSessionError(w, http.StatusBadGateway, "upstream_failed")
				return
			}
			leaderResp = fresh
		}
	}
	if leaderResp.StatusCode == http.StatusRequestedRangeNotSatisfiable {
		if cr := leaderResp.Header.Get("Content-Range"); cr != "" {
			w.Header().Set("Content-Range", cr)
		}
		w.WriteHeader(http.StatusRequestedRangeNotSatisfiable)
		return
	}
	if leaderResp.StatusCode != http.StatusOK && leaderResp.StatusCode != http.StatusPartialContent {
		// 不回显上游状态文本（可能含来源地址）；仅给状态码
		w.WriteHeader(leaderResp.StatusCode)
		return
	}
	if !identityEncoded(leaderResp.Header) {
		writeSessionError(w, http.StatusBadGateway, "upstream_encoding")
		return
	}
	info := normalizeOrigin(leaderResp.Header.Clone(), m.url)
	if leaderResp.StatusCode == http.StatusOK {
		info.ranges = false
		m.setMode("single", "no_range")
		sendSingleHeaders(w, leaderResp)
		streamSingle(w, idleSessionReader{leaderResp.Body}, false)
		return
	}
	originStart, originEnd, total, valid := parseContentRange(leaderResp)
	if !valid {
		writeSessionError(w, http.StatusBadGateway, "bad_content_range")
		return
	}
	if total == 0 {
		if (!rr.suffix && originStart != rr.start) || (rr.exact && originEnd > rr.end) {
			writeSessionError(w, http.StatusBadGateway, "range_mismatch")
			return
		}
		m.setMode("single", "empty_range")
		sendSingleHeaders(w, leaderResp)
		streamSingle(w, io.LimitReader(idleSessionReader{leaderResp.Body}, originEnd-originStart+1), false)
		return
	}
	start, end, ok := resolveRange(rr, info.total)
	if !ok {
		send416(w, info.total)
		return
	}
	if originStart != start || (rr.exact && originEnd > min(rr.end, total-1)) {
		writeSessionError(w, http.StatusBadGateway, "range_mismatch")
		return
	}

	threads := m.concurrency
	span := end - start + 1
	feasible := int((span + m.chunkBytes - 1) / m.chunkBytes)
	if feasible < 1 {
		feasible = 1
	}
	if threads > feasible {
		threads = feasible
	}
	partial := rr.present
	reason := "none"
	if chunkLeader && originEnd < end && (info.validator == "" || threads <= 1) {
		// 首段试探只覆盖了一个分块，但本次最终按单流完成：重新拉完整区间
		_ = leaderResp.Body.Close()
		fresh, err := m.openUpstream(ctx, fmt.Sprintf("bytes=%d-", start))
		if err != nil {
			writeSessionError(w, http.StatusBadGateway, "upstream_failed")
			return
		}
		leaderResp = fresh
		if leaderResp.StatusCode == http.StatusRequestedRangeNotSatisfiable {
			if cr := leaderResp.Header.Get("Content-Range"); cr != "" {
				w.Header().Set("Content-Range", cr)
			}
			w.WriteHeader(http.StatusRequestedRangeNotSatisfiable)
			return
		}
		if leaderResp.StatusCode == http.StatusOK {
			if !identityEncoded(leaderResp.Header) {
				writeSessionError(w, http.StatusBadGateway, "upstream_encoding")
				return
			}
			info = normalizeOrigin(leaderResp.Header.Clone(), m.url)
			info.ranges = false
			m.setMode("single", "no_range")
			sendSingleHeaders(w, leaderResp)
			streamSingle(w, idleSessionReader{leaderResp.Body}, false)
			return
		}
		if leaderResp.StatusCode != http.StatusPartialContent || !identityEncoded(leaderResp.Header) {
			writeSessionError(w, http.StatusBadGateway, "upstream_failed")
			return
		}
		os, oe, ot, ok := parseContentRange(leaderResp)
		if !ok || os != start {
			writeSessionError(w, http.StatusBadGateway, "range_mismatch")
			return
		}
		originEnd, total = oe, ot
		info = normalizeOrigin(leaderResp.Header.Clone(), m.url)
		info.total = total
		if originEnd > end {
			originEnd = end
		}
	}
	if info.validator == "" {
		if originEnd < end {
			end, partial = originEnd, true
		}
		threads = 1
		reason = "no_validator"
	} else if threads <= 1 {
		if originEnd < end {
			end, partial = originEnd, true
		}
		threads = 1
		reason = "single_stream"
	}
	if m.concurrency == 1 {
		reason = "single_request"
	}

	if threads <= 1 {
		m.setMode("single", reason)
		sendRangeHeaders(w, info.hdr, info.total, start, end, partial)
		streamSingle(w, io.LimitReader(idleSessionReader{leaderResp.Body}, end-start+1), false)
		return
	}

	m.setMode("concurrent", "none")
	sendRangeHeaders(w, info.hdr, info.total, start, end, partial)
	eng := newEngineWithWindow(ctx, cancel, m.url, m.buildOriginHeaders(), m.client, info, leaderResp, start, end, m.chunkBytes, nil, m.windowTokens)
	leaderReserved = false // 首块额度移交给引擎，在消费或取消时归还。
	eng.start(threads, leaderResp, originEnd)
	defer eng.stop()
	eng.pumpTo(&firstFlushWriter{w: w})
}

func (m *mediaSession) serveHead(w http.ResponseWriter, r *http.Request, ctx context.Context, rr rangeReq) {
	info, err := m.probeInfo(ctx)
	if err != nil {
		writeSessionError(w, http.StatusBadGateway, "probe_failed")
		return
	}
	if !rr.present {
		if !info.ranges || (info.total <= 0) {
			sendSingleHeaders(w, &http.Response{Header: info.hdr, ContentLength: info.total, StatusCode: http.StatusOK})
			return
		}
	}
	start, end, ok := resolveRange(rr, info.total)
	if !ok {
		send416(w, info.total)
		return
	}
	sendRangeHeaders(w, info.hdr, info.total, start, end, rr.present)
}
