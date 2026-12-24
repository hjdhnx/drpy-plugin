package main

import (
	// 标准库

	"bytes"
	"context"
	"crypto/subtle"
	"embed"
	"encoding/base64"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"math/rand"
	"net/http"
	"net/http/cookiejar"
	handleUrl "net/url"
	"os"
	"os/signal"
	"regexp"
	"runtime"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"time"

	// 本地包
	"MediaProxy/base"

	// 第三方库
	"github.com/go-resty/resty/v2"
	"github.com/patrickmn/go-cache"
	"github.com/sirupsen/logrus"
)

//go:embed static
var indexHTML embed.FS

var mediaCache = cache.New(4*time.Hour, 10*time.Minute)
var authKey string
var enableContentTypeGuess bool

const (
	AppVersion = "V1.1.1 20261224"

	// pieceSize 有序队列的数据块大小，也是内存池的基本单元
	pieceSize = int64(128 * 1024)
	// probeRange 探测请求的 Range（仅用于 HEAD 与冷缓存的后缀 Range 场景）
	probeRange = "bytes=0-1023"
	// idleReadTimeout 分段下载读空闲看门狗：超过该时长没有任何数据则强断重试
	idleReadTimeout = 30 * time.Second
	// segMaxAttempts 单个分段的最大尝试次数
	segMaxAttempts = 5
	// minSegSize / maxSegSize 分段大小的硬限制
	minSegSize = int64(128 * 1024)
	maxSegSize = int64(32 * 1024 * 1024)
)

// 引擎可调参数（由命令行 flag 初始化）
var (
	maxThreads     = 16                     // 自动线程档的上限
	windowMB       = 16                     // 预读窗口（MB）：已下载但未被播放器消费的最大数据量
	segSizeDefault = int64(2 * 1024 * 1024) // 默认分段大小
	retryBaseDelay = 500 * time.Millisecond // 重试退避基数（测试时可调小）
	cacheTTL       = 1800 * time.Second
)

// 预编译正则，避免每个请求重复编译
var (
	rangeRegex        = regexp.MustCompile(`^bytes= *([0-9]+) *- *([0-9]*)$`)
	suffixRegex       = regexp.MustCompile(`^bytes= *-([0-9]+)$`)
	contentRangeRegex = regexp.MustCompile(`^bytes ([0-9]+)-([0-9]+)/([0-9]+|\*)$`)
	totalRegex        = regexp.MustCompile(`.*/([0-9]+)`)
	rgRangeRegex      = regexp.MustCompile(`[0-9]+-([0-9]+)`)
	filenameRegex     = regexp.MustCompile(`^.*filename="([^"]+)".*$`)
)

// pieceBufPool 数据块内存池，多路播放时显著降低 GC 压力
var pieceBufPool = sync.Pool{New: func() any {
	return make([]byte, pieceSize)
}}

// ---------------------------------------------------------------------------
// 播放器 Range 解析
// ---------------------------------------------------------------------------

type rangeReq struct {
	present   bool // 有合法的单区间 Range（含开放结尾）
	full      bool // 无 Range / 多区间 / 无法解析：按全量 200 处理
	start     int64
	end       int64 // -1 表示开放结尾
	exact     bool  // 显式指定了结尾
	suffix    bool  // bytes=-N 后缀形式
	suffixLen int64
}

func parsePlayerRange(requestRange string) rangeReq {
	if requestRange == "" {
		return rangeReq{full: true}
	}
	if m := suffixRegex.FindStringSubmatch(requestRange); m != nil {
		n, _ := strconv.ParseInt(m[1], 10, 64)
		return rangeReq{present: true, suffix: true, suffixLen: n, end: -1}
	}
	if m := rangeRegex.FindStringSubmatch(requestRange); m != nil {
		start, _ := strconv.ParseInt(m[1], 10, 64)
		rr := rangeReq{present: true, start: start, end: -1}
		if len(m) > 2 && m[2] != "" {
			end, _ := strconv.ParseInt(m[2], 10, 64)
			rr.end = end
			rr.exact = true
		}
		return rr
	}
	// 多区间等无法解析的形式：按全量返回（与旧版行为一致）
	return rangeReq{full: true}
}

// resolveRange 结合文件总大小计算实际要服务的字节区间（闭区间）
func resolveRange(rr rangeReq, total int64) (start, end int64, ok bool) {
	if total <= 0 {
		return 0, 0, false
	}
	if rr.suffix {
		start = total - rr.suffixLen
		if start < 0 {
			start = 0
		}
		end = total - 1
	} else {
		start = rr.start
		end = total - 1
		if rr.exact && rr.end < total {
			end = rr.end
		}
	}
	if start < 0 {
		start = 0
	}
	if start > end || start >= total {
		return 0, 0, false
	}
	return start, end, true
}

// ---------------------------------------------------------------------------
// 源站信息探测与缓存
// ---------------------------------------------------------------------------

type originInfo struct {
	hdr       http.Header
	total     int64
	rawTotal  int64
	ranges    bool
	validator string // 强 ETag 或 Last-Modified；空值表示不能安全拼接响应
}

func originValidator(h http.Header) string {
	if etag := strings.TrimSpace(h.Get("ETag")); len(etag) >= 2 && etag[0] == '"' && etag[len(etag)-1] == '"' && !strings.ContainsRune(etag[1:len(etag)-1], '"') {
		return etag
	}
	modified, lmErr := http.ParseTime(h.Get("Last-Modified"))
	date, dateErr := http.ParseTime(h.Get("Date"))
	// RFC 9110: 缓存看到 Date 比 Last-Modified 晚至少 60 秒，才可将日期用作强验证器。
	if lmErr == nil && dateErr == nil && date.Sub(modified) >= time.Minute {
		return modified.UTC().Format(http.TimeFormat)
	}
	return ""
}

func originCacheKey(url string, headers http.Header) string {
	var b strings.Builder
	b.WriteString(url)
	b.WriteByte(0)
	_ = headers.Write(&b)
	return b.String()
}

// normalizeOrigin 从源站响应头提取总大小、Range 支持情况，并做兼容性修正。
// 会就地修改 hdr（调用方传入深拷贝）。
func normalizeOrigin(hdr http.Header, url string) *originInfo {
	total := int64(0)
	cr := hdr.Get("Content-Range")
	if m := totalRegex.FindStringSubmatch(cr); m != nil {
		total, _ = strconv.ParseInt(m[1], 10, 64)
	}
	if total <= 0 {
		total, _ = strconv.ParseInt(hdr.Get("Content-Length"), 10, 64)
	}

	rawTotal := total
	// 检查是否受限于网盘试看(如迅雷 rg=0-82432800)参数
	if total > 0 {
		if parsed, err := handleUrl.Parse(url); err == nil {
			if rg := parsed.Query().Get("rg"); rg != "" {
				if m := rgRangeRegex.FindStringSubmatch(rg); m != nil {
					rgEnd, _ := strconv.ParseInt(m[1], 10, 64)
					if rgEnd > 0 && rgEnd < total {
						total = rgEnd + 1
						if cr != "" {
							hdr.Set("Content-Range", totalRegex.ReplaceAllString(cr, fmt.Sprintf("/%d", total)))
						}
						hdr.Set("Content-Length", strconv.FormatInt(total, 10))
						logrus.Debugf("检测到 URL 包含试看范围限制 rg=%s，将文件总大小修正为: %d", rg, total)
					}
				}
			}
		}
	}

	// Content-Type 策略与旧版一致：默认删除让播放器强制嗅探，
	// 网盘的 fext=mp4 可能是假的（实际是 mkv 等），强行设置会导致拖拽卡死
	ct := hdr.Get("Content-Type")
	if ct == "" || ct == "application/octet-stream" {
		if enableContentTypeGuess {
			if g := guessContentType(url, hdr.Get("Content-Disposition")); g != "" {
				hdr.Set("Content-Type", g)
			} else {
				hdr.Del("Content-Type")
			}
		} else {
			hdr.Del("Content-Type")
		}
	}

	if total > 0 {
		hdr.Set("Content-Length", strconv.FormatInt(total, 10))
	}
	ranges := cr != "" || hdr.Get("Accept-Ranges") != ""
	return &originInfo{hdr: hdr, total: total, rawTotal: rawTotal, ranges: ranges, validator: originValidator(hdr)}
}

func cacheOrigin(key string, info *originInfo) {
	if info.total > 0 && !strings.Contains(strings.ToLower(info.hdr.Get("Cache-Control")), "no-store") &&
		!strings.Contains(info.hdr.Get("Vary"), "*") && info.hdr.Get("Set-Cookie") == "" {
		mediaCache.Set(key, info, cacheTTL)
	}
}

func getCachedOrigin(key string) *originInfo {
	if v, found := mediaCache.Get(key); found {
		if info, ok := v.(*originInfo); ok {
			return info
		}
	}
	return nil
}

// probeAndCache 仅用于 HEAD 请求与冷缓存的后缀 Range：发一个小 Range 请求拿响应头。
// 常规 GET 的冷启动由引擎 leader 直接承担，不再有独立的探测请求。
func probeAndCache(ctx context.Context, url, key string, headers http.Header, jar *cookiejar.Jar) (*originInfo, error) {
	probeCtx, cancel := context.WithTimeout(ctx, 30*time.Second)
	defer cancel()
	req, err := http.NewRequestWithContext(probeCtx, http.MethodGet, url, nil)
	if err != nil {
		return nil, err
	}
	req.Header = headers.Clone()
	req.Header.Set("Range", probeRange)
	client := *base.StreamClient
	client.Jar = jar
	resp, err := client.Do(req)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	if !identityEncoded(resp.Header) {
		return nil, errors.New("源站未返回 identity 编码")
	}
	info := normalizeOrigin(resp.Header.Clone(), url)
	switch resp.StatusCode {
	case http.StatusPartialContent:
		start, _, total, ok := parseContentRange(resp)
		if !ok || start != 0 || total == 0 {
			return nil, errors.New("源站探测未返回有效总长度")
		}
	case http.StatusOK:
		info.ranges = false
		if resp.ContentLength < 0 {
			info.total = -1
		}
	default:
		return nil, fmt.Errorf("%s", resp.Status)
	}
	cacheOrigin(key, info)
	return info, nil
}

// ---------------------------------------------------------------------------
// leader-follower 流式分段下载引擎
// ---------------------------------------------------------------------------

var (
	errRangeNotSatisfiable   = errors.New("range not satisfiable")
	errRepresentationChanged = errors.New("origin representation changed")
)

type segment struct {
	start, end int64
	next       int64 // 已入队字节的下一偏移
	pieces     chan queuedPiece
	head       chan struct{} // 被提升为当前队首时关闭
	err        error         // 所有者协程在 close(pieces) 之前写入
}

type queuedPiece struct {
	data  []byte
	token bool
}

type fatalError struct{ code int }

func (f *fatalError) Error() string { return fmt.Sprintf("源站返回不可恢复状态 %d", f.code) }

type retryableStatus struct {
	code  int
	after time.Duration // Retry-After
}

func (r *retryableStatus) Error() string { return fmt.Sprintf("源站限流状态 %d", r.code) }

func errAfter(err error) time.Duration {
	var rs *retryableStatus
	if errors.As(err, &rs) {
		return rs.after
	}
	return 0
}

type engine struct {
	ctx    context.Context
	cancel context.CancelFunc

	url, finalURL string
	headers       http.Header // 已清洗的转发请求头（不含 Range）
	client        *http.Client
	total         int64 // 原始 Content-Range 总长
	validator     string

	end, nextStart, segSize int64
	tokens                 chan struct{} // 旧入口的预读片窗口
	rangeSlots             chan struct{} // 安全会话共享：请求前预留整块，消费后归还

	mu     sync.Mutex
	cond   *sync.Cond
	segs   []*segment
	failed bool // 不再领取后段；仍交付失败之前的连续数据
	wg     sync.WaitGroup
}

func newEngine(ctx context.Context, cancel context.CancelFunc, url string, headers http.Header, client *http.Client, info *originInfo, first *http.Response, start, end, segSize, windowBytes int64) *engine {
	return newEngineWithWindow(ctx, cancel, url, headers, client, info, first,
		start, end, segSize, make(chan struct{}, max(1, int(windowBytes/pieceSize))), nil)
}

// 安全会话预留的是完整 Range 段；旧接口仍沿用自己的预读片窗口。
func newEngineWithWindow(ctx context.Context, cancel context.CancelFunc, url string, headers http.Header, client *http.Client, info *originInfo, first *http.Response, start, end, segSize int64, tokens, rangeSlots chan struct{}) *engine {
	e := &engine{
		ctx: ctx, cancel: cancel,
		url: url, finalURL: first.Request.URL.String(), headers: headers, client: client,
		total: info.rawTotal, validator: info.validator,
		end: end, nextStart: start, segSize: segSize,
		tokens: tokens, rangeSlots: rangeSlots,
	}
	e.cond = sync.NewCond(&e.mu)
	return e
}

func (e *engine) claim(maxEnd int64) *segment {
	e.mu.Lock()
	defer e.mu.Unlock()
	if e.failed || e.nextStart > e.end {
		return nil
	}
	start := e.nextStart
	end := start + min(e.segSize-1, e.end-start, maxEnd-start)
	seg := &segment{start: start, end: end, next: start, pieces: make(chan queuedPiece, 2), head: make(chan struct{})}
	e.nextStart = end + 1
	e.segs = append(e.segs, seg)
	e.cond.Signal()
	return seg
}

func (e *engine) start(threads int, firstResp *http.Response, firstEnd int64) {
	leader := e.claim(firstEnd)
	e.wg.Add(threads)
	go func() {
		defer e.wg.Done()
		e.downloadSegment(leader, firstResp)
		if threads == 1 {
			e.runFollowers()
		}
	}()
	for i := 1; i < threads; i++ {
		go func() {
			defer e.wg.Done()
			e.runFollowers()
		}()
	}
}

func (e *engine) runFollowers() {
	for e.ctx.Err() == nil {
		if e.rangeSlots != nil {
			select {
			case e.rangeSlots <- struct{}{}:
			case <-e.ctx.Done():
				return
			}
		}
		seg := e.claim(e.end)
		if seg == nil {
			e.releaseRange()
			return
		}
		e.downloadSegment(seg, nil)
	}
}

func (e *engine) releaseRange() {
	if e.rangeSlots != nil {
		<-e.rangeSlots
	}
}

func (e *engine) stop() {
	e.cancel()
	e.wg.Wait()
	for _, seg := range e.segs {
		for p := range seg.pieces {
			if p.token {
				<-e.tokens
			}
			pieceBufPool.Put(p.data[:0])
		}
		e.releaseRange()
	}
}

// pumpTo 从请求协程按序写下游。窗口中后段积压不阻塞队首，断流不跳过缺口。
func (e *engine) pumpTo(w *firstFlushWriter) {
	wake := context.AfterFunc(e.ctx, func() {
		e.mu.Lock()
		e.cond.Broadcast()
		e.mu.Unlock()
	})
	defer wake()
	for {
		e.mu.Lock()
		for len(e.segs) == 0 && e.nextStart <= e.end && !e.failed && e.ctx.Err() == nil {
			e.cond.Wait()
		}
		if len(e.segs) == 0 || e.ctx.Err() != nil {
			e.mu.Unlock()
			return
		}
		seg := e.segs[0]
		close(seg.head)
		e.mu.Unlock()

		for p := range seg.pieces {
			_, err := w.Write(p.data)
			pieceBufPool.Put(p.data[:0])
			if p.token {
				<-e.tokens
			}
			if err != nil {
				return
			}
		}
		if seg.err != nil {
			if e.ctx.Err() == nil && !errors.Is(seg.err, errRangeNotSatisfiable) {
				if e.rangeSlots != nil {
					logrus.Debug("安全会话分段中止")
				} else {
					logrus.Debugf("分段 %d-%d 终止: %v", seg.start, seg.end, seg.err)
				}
			}
			return
		}
		e.mu.Lock()
		e.segs[0] = nil
		e.segs = e.segs[1:]
		e.mu.Unlock()
		e.releaseRange()
	}
}

func (e *engine) downloadSegment(seg *segment, firstResp *http.Response) {
	defer close(seg.pieces)
	for attempt := 1; ; attempt++ {
		var err error
		if attempt == 1 && firstResp != nil {
			err = e.streamBody(seg, firstResp.Body, true)
		} else {
			err = e.attemptSegment(seg)
		}
		if err == nil {
			return
		}
		var terminal *fatalError
		if attempt == segMaxAttempts || e.validator == "" || errors.As(err, &terminal) || errors.Is(err, errRangeNotSatisfiable) ||
			errors.Is(err, errRepresentationChanged) || !e.backoffSleep(attempt, errAfter(err)) {
			seg.err = err
			e.mu.Lock()
			e.failed = true
			e.cond.Signal()
			e.mu.Unlock()
			return
		}
	}
}

func (e *engine) backoffSleep(attempt int, after time.Duration) bool {
	d := retryBaseDelay << (attempt - 1)
	if d > 8*time.Second {
		d = 8 * time.Second
	}
	if after > d {
		d = after
		if d > 30*time.Second {
			d = 30 * time.Second
		}
	}
	d += time.Duration(rand.Int63n(250)) * time.Millisecond
	t := time.NewTimer(d)
	defer t.Stop()
	select {
	case <-e.ctx.Done():
		return false
	case <-t.C:
		return true
	}
}

func parseRetryAfter(v string) time.Duration {
	v = strings.TrimSpace(v)
	if v == "" {
		return 0
	}
	if sec, err := strconv.Atoi(v); err == nil && sec > 0 {
		return time.Duration(sec) * time.Second
	}
	return 0
}

func (e *engine) attemptSegment(seg *segment) error {
	req, err := http.NewRequestWithContext(e.ctx, http.MethodGet, e.url, nil)
	if err != nil {
		return err
	}
	req.Header = e.headers.Clone()
	req.Header.Set("Range", fmt.Sprintf("bytes=%d-%d", seg.next, seg.end))
	req.Header.Set("If-Range", e.validator)
	resp, err := e.client.Do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	switch {
	case resp.StatusCode == http.StatusRequestedRangeNotSatisfiable:
		return errRangeNotSatisfiable
	case resp.StatusCode == http.StatusTooManyRequests || resp.StatusCode >= 500:
		return &retryableStatus{code: resp.StatusCode, after: parseRetryAfter(resp.Header.Get("Retry-After"))}
	case resp.StatusCode == http.StatusOK:
		return errRepresentationChanged
	case resp.StatusCode != http.StatusPartialContent:
		return &fatalError{code: resp.StatusCode}
	}
	start, end, total, ok := parseContentRange(resp)
	if !ok || total != e.total || resp.Request.URL.String() != e.finalURL || originValidator(resp.Header) != e.validator {
		return errRepresentationChanged
	}
	if start != seg.next || end != seg.end {
		return fmt.Errorf("源站返回的分段区间错误: %s", resp.Header.Get("Content-Range"))
	}
	return e.streamBody(seg, resp.Body, false)
}

func parseContentRange(resp *http.Response) (start, end, total int64, ok bool) {
	m := contentRangeRegex.FindStringSubmatch(resp.Header.Get("Content-Range"))
	if m == nil || !identityEncoded(resp.Header) {
		return 0, 0, 0, false
	}
	start, errStart := strconv.ParseInt(m[1], 10, 64)
	end, errEnd := strconv.ParseInt(m[2], 10, 64)
	if m[3] != "*" {
		total, _ = strconv.ParseInt(m[3], 10, 64)
		if total <= end {
			return 0, 0, 0, false
		}
	}
	ok = errStart == nil && errEnd == nil && start <= end && end < int64(^uint64(0)>>1) &&
		(resp.ContentLength < 0 || resp.ContentLength == end-start+1)
	return
}

func identityEncoded(h http.Header) bool {
	return h.Get("Content-Encoding") == "" || strings.EqualFold(h.Get("Content-Encoding"), "identity")
}

// streamBody 首个非空 Read 即入队，其余合并为原来的 128KB 块；仅对实际 Read 启动看门狗。
func (e *engine) streamBody(seg *segment, body io.ReadCloser, first bool) error {
	defer body.Close()
	buf := pieceBufPool.Get().([]byte)[:pieceSize]
	defer func() { pieceBufPool.Put(buf[:0]) }()
	filled := 0
	for {
		want := int(min(pieceSize, seg.end-seg.next+1))
		watchdog := time.AfterFunc(idleReadTimeout, func() { body.Close() })
		n, rerr := body.Read(buf[filled:want])
		watchdog.Stop()
		filled += n
		if filled > 0 && (first || filled == want || rerr != nil) {
			if err := e.pushPiece(seg, buf[:filled]); err != nil {
				return err
			}
			seg.next += int64(filled)
			buf = pieceBufPool.Get().([]byte)[:pieceSize]
			first, filled = false, 0
		}
		if seg.next > seg.end {
			return nil
		}
		if rerr != nil {
			return rerr
		}
	}
}

func (e *engine) pushPiece(seg *segment, b []byte) error {
	p := queuedPiece{data: b}
	if e.rangeSlots == nil {
		// 旧模式的队首可跳出预读窗口，不与后段争令牌。
		select {
		case <-seg.head:
		default:
			select {
			case <-seg.head:
			case e.tokens <- struct{}{}:
				p.token = true
			case <-e.ctx.Done():
				return e.ctx.Err()
			}
		}
	}
	select {
	case seg.pieces <- p:
		return nil
	case <-e.ctx.Done():
		if p.token {
			<-e.tokens
		}
		return e.ctx.Err()
	}
}

// pickThreads 计算线程数：URL thread 参数优先（1-32），否则按区间大小自动分档
func pickThreads(span int64, segSize int64, userThread string) int {
	n := int64(0)
	if userThread != "" {
		n, _ = strconv.ParseInt(userThread, 10, 64)
		if n > 32 {
			logrus.Debugf("请求线程数(%d)过大，限制为32以防止被封禁", n)
			n = 32
		}
	}
	if n <= 0 {
		switch {
		case span <= 8<<20:
			n = 2
		case span <= 64<<20:
			n = 6
		case span <= 256<<20:
			n = 12
		default:
			n = int64(maxThreads)
		}
		if n > int64(maxThreads) {
			n = int64(maxThreads)
		}
	}
	if feas := (span + segSize - 1) / segSize; n > feas {
		n = feas
	}
	if n < 1 {
		n = 1
	}
	return int(n)
}

// ---------------------------------------------------------------------------
// 响应头组装
// ---------------------------------------------------------------------------

func shouldSkipCopyHeader(key string) bool {
	switch strings.ToLower(key) {
	case "connection", "proxy-connection", "keep-alive", "transfer-encoding",
		"content-encoding", "content-length", "content-range":
		return true
	}
	return false
}

func sendRangeHeaders(w http.ResponseWriter, origin http.Header, total, start, end int64, partial bool) {
	h := w.Header()
	for k, v := range origin {
		if shouldSkipCopyHeader(k) {
			continue
		}
		h.Set(k, strings.Join(v, ","))
	}
	h.Del("Pragma")
	h.Del("Expires")
	h.Set("Cache-Control", "public, max-age=31536000")
	h.Set("Connection", "keep-alive")
	h.Set("Accept-Ranges", "bytes")
	if partial {
		h.Set("Content-Range", fmt.Sprintf("bytes %d-%d/%d", start, end, total))
		h.Set("Content-Length", strconv.FormatInt(end-start+1, 10))
		w.WriteHeader(http.StatusPartialContent)
	} else {
		h.Del("Content-Range")
		h.Set("Content-Length", strconv.FormatInt(total, 10))
		w.WriteHeader(http.StatusOK)
	}
}

func send416(w http.ResponseWriter, total int64) {
	w.Header().Set("Content-Range", fmt.Sprintf("bytes */%d", total))
	w.WriteHeader(http.StatusRequestedRangeNotSatisfiable)
}

func isClientAbort(err error) bool {
	if err == nil {
		return false
	}
	return strings.Contains(err.Error(), "write on closed pipe") ||
		strings.Contains(err.Error(), "client disconnected") ||
		strings.Contains(err.Error(), "forcibly closed") ||
		errors.Is(err, syscall.EPIPE) ||
		errors.Is(err, syscall.ECONNRESET)
}

type firstFlushWriter struct {
	w     http.ResponseWriter
	wrote bool
}

func (s *firstFlushWriter) Write(b []byte) (int, error) {
	n, err := s.w.Write(b)
	if err == nil && n > 0 && !s.wrote {
		s.wrote = true
		if flushErr := http.NewResponseController(s.w).Flush(); !errors.Is(flushErr, http.ErrNotSupported) {
			err = flushErr
		}
	}
	return n, err
}

// streamSingle 不跨上游响应拼接。首读立即写出，后续按原块大小合并。
func streamSingle(w http.ResponseWriter, body io.Reader, logDetails bool) {
	out := &firstFlushWriter{w: w}
	buf := make([]byte, 32*1024)
	for !out.wrote {
		n, err := body.Read(buf)
		if n > 0 {
			if _, writeErr := out.Write(buf[:n]); writeErr != nil {
				return
			}
		}
		if err != nil {
			return
		}
	}
	if _, err := io.CopyBuffer(out, body, buf); err != nil && logDetails && !isClientAbort(err) {
		logrus.Debugf("单流转发出错: %v", err)
	}
}

func sendSingleHeaders(w http.ResponseWriter, resp *http.Response) {
	h := w.Header()
	for k, v := range resp.Header {
		if !shouldSkipCopyHeader(k) {
			h[k] = v
		}
	}
	h.Set("Cache-Control", "public, max-age=31536000")
	h.Set("Connection", "keep-alive")
	if resp.ContentLength >= 0 {
		h.Set("Content-Length", strconv.FormatInt(resp.ContentLength, 10))
	}
	if cr := resp.Header.Get("Content-Range"); cr != "" {
		h.Set("Content-Range", cr)
	}
	w.WriteHeader(resp.StatusCode)
}

// ---------------------------------------------------------------------------
// 请求处理
// ---------------------------------------------------------------------------

func guessContentType(url string, contentDisposition string) string {
	var fileName string
	contentDisposition = strings.ToLower(contentDisposition)
	if contentDisposition != "" {
		if filenameRegex.MatchString(contentDisposition) {
			fileName = filenameRegex.ReplaceAllString(contentDisposition, "$1")
		}
	} else {
		lastSlashIndex := strings.LastIndex(url, "/")
		queryIndex := strings.Index(url, "?")
		if queryIndex == -1 {
			fileName = url[lastSlashIndex+1:]
		} else {
			fileName = url[lastSlashIndex+1 : queryIndex]
		}
	}

	contentType := ""
	urlLower := strings.ToLower(url)
	if strings.HasSuffix(fileName, ".webm") || strings.Contains(urlLower, "fext=webm") || strings.Contains(urlLower, ".webm") {
		contentType = "video/webm"
	} else if strings.HasSuffix(fileName, ".avi") || strings.Contains(urlLower, "fext=avi") || strings.Contains(urlLower, ".avi") {
		contentType = "video/x-msvideo"
	} else if strings.HasSuffix(fileName, ".wmv") || strings.Contains(urlLower, "fext=wmv") || strings.Contains(urlLower, ".wmv") {
		contentType = "video/x-ms-wmv"
	} else if strings.HasSuffix(fileName, ".flv") || strings.Contains(urlLower, "fext=flv") || strings.Contains(urlLower, ".flv") {
		contentType = "video/x-flv"
	} else if strings.HasSuffix(fileName, ".mov") || strings.Contains(urlLower, "fext=mov") || strings.Contains(urlLower, ".mov") {
		contentType = "video/quicktime"
	} else if strings.HasSuffix(fileName, ".mkv") || strings.Contains(urlLower, "fext=mkv") || strings.Contains(urlLower, ".mkv") {
		contentType = "video/x-matroska"
	} else if strings.HasSuffix(fileName, ".ts") || strings.Contains(urlLower, "fext=ts") || strings.Contains(urlLower, ".ts") {
		contentType = "video/mp2t"
	} else if strings.HasSuffix(fileName, ".mpeg") || strings.HasSuffix(fileName, ".mpg") {
		contentType = "video/mpeg"
	} else if strings.HasSuffix(fileName, ".3gpp") || strings.HasSuffix(fileName, ".3gp") {
		contentType = "video/3gpp"
	} else if strings.HasSuffix(fileName, ".mp4") || strings.HasSuffix(fileName, ".m4s") || strings.Contains(urlLower, "fext=mp4") || strings.Contains(urlLower, ".mp4") {
		contentType = "video/mp4"
	}
	return contentType
}

func authOK(got string) bool {
	if authKey == "" {
		return true
	}
	return subtle.ConstantTimeCompare([]byte(got), []byte(authKey)) == 1
}

func handleMethod(w http.ResponseWriter, req *http.Request) {
	switch req.Method {
	case http.MethodGet, http.MethodHead:
		logrus.Info("正在 GET/HEAD 请求")
		if req.URL.RawQuery == "" {
			if req.Method == http.MethodGet {
				indexContent, err := indexHTML.ReadFile("static/index.html")
				if err == nil {
					w.Header().Set("Content-Type", "text/html; charset=utf-8")
					w.Write(indexContent)
				} else {
					w.Header().Set("Content-Type", "text/plain; charset=utf-8")
					w.Write([]byte(fmt.Sprintf("欢迎使用drpyS专用多线程媒体代理服务，由道长于2026年开发\n版本: %s", AppVersion)))
				}
			}
		} else {
			handleGetMethod(w, req)
		}
	default:
		logrus.Infof("正在处理 %v 请求", req.Method)
		handleOtherMethod(w, req)
	}
}

func shouldFilterHeaderName(key string) bool {
	if len(strings.TrimSpace(key)) == 0 {
		return false
	}
	key = strings.ToLower(key)
	// 保留 Range 的转发；过滤 if-range 防止源站因时间戳不匹配返回全量
	return key == "host" || key == "http-client-ip" || key == "remote-addr" || key == "accept-encoding" || key == "if-range"
}

func handleGetMethod(w http.ResponseWriter, req *http.Request) {
	logrus.Debugf("当前活跃的协程数量: %d", runtime.NumGoroutine())

	query := req.URL.Query()
	url := query.Get("url")
	strForm := query.Get("form")
	strHeader := query.Get("headers")
	if strHeader == "" {
		strHeader = query.Get("header")
	}
	strAuth := query.Get("auth")
	strThread := query.Get("thread")
	strSegSize := query.Get("size")
	if strSegSize == "" {
		strSegSize = query.Get("chunkSize")
	}

	if !authOK(strAuth) {
		http.Error(w, "无效的认证参数", http.StatusUnauthorized)
		return
	}

	if url == "" {
		http.Error(w, "缺少url参数", http.StatusBadRequest)
		return
	}
	if strForm == "base64" {
		bytesUrl, err := base64.StdEncoding.DecodeString(url)
		if err != nil {
			http.Error(w, fmt.Sprintf("无效的 Base64 Url: %v", err), http.StatusBadRequest)
			return
		}
		url = string(bytesUrl)
	}

	if strHeader != "" {
		if strForm == "base64" {
			bytesStrHeader, err := base64.StdEncoding.DecodeString(strHeader)
			if err != nil {
				http.Error(w, fmt.Sprintf("无效的Base64 Headers: %v", err), http.StatusBadRequest)
				return
			}
			strHeader = string(bytesStrHeader)
		}
		var headers map[string]string
		if err := json.Unmarshal([]byte(strHeader), &headers); err != nil {
			http.Error(w, fmt.Sprintf("Header Json格式化错误: %v", err), http.StatusInternalServerError)
			return
		}
		for key, value := range headers {
			req.Header.Set(key, value)
		}
	}

	// 清洗转发头：强制 identity 禁止源站 gzip（否则分片数据大小不匹配）
	originHeaders := make(http.Header)
	for name, value := range req.Header {
		if !shouldFilterHeaderName(name) {
			originHeaders[name] = value
		}
	}
	originHeaders.Set("Accept-Encoding", "identity")

	playerRange := req.Header.Get("Range")
	rr := parsePlayerRange(playerRange)
	originHeaders.Del("Range")
	if originHeaders.Get("User-Agent") == "" {
		originHeaders.Set("User-Agent", base.UserAgent)
	}
	key := originCacheKey(url, originHeaders)
	jar, _ := cookiejar.New(nil)

	if req.Method == http.MethodHead {
		info := getCachedOrigin(key)
		if info == nil {
			var err error
			info, err = probeAndCache(req.Context(), url, key, originHeaders, jar)
			if err != nil {
				http.Error(w, fmt.Sprintf("下载链接失败: %v", err), http.StatusBadGateway)
				return
			}
		}
		if !info.ranges || info.total <= 0 && !rr.present {
			sendSingleHeaders(w, &http.Response{Header: info.hdr, ContentLength: info.total, StatusCode: http.StatusOK})
			return
		}
		start, end, ok := resolveRange(rr, info.total)
		if !ok {
			send416(w, info.total)
			return
		}
		sendRangeHeaders(w, info.hdr, info.total, start, end, rr.present)
		return
	}

	// 常规 GET 不依赖旧缓存决定对播放器承诺的长度/版本。首个请求覆盖所需完整区间，
	// 这样无强验证器的源也能以同一次响应流式转发，不需探测或跨响应拼接。
	upstreamRange := "bytes=0-"
	if rr.present {
		upstreamRange = playerRange
	}
	var suffixInfo *originInfo
	if rr.suffix {
		suffixInfo = getCachedOrigin(key)
		if suffixInfo == nil {
			var err error
			suffixInfo, err = probeAndCache(req.Context(), url, key, originHeaders, jar)
			if err != nil {
				http.Error(w, fmt.Sprintf("下载链接失败: %v", err), http.StatusBadGateway)
				return
			}
		}
		if !suffixInfo.ranges {
			upstreamRange = ""
		} else if start, _, ok := resolveRange(rr, suffixInfo.total); ok {
			upstreamRange = fmt.Sprintf("bytes=%d-", start)
		}
	}

	ctx, cancel := context.WithCancel(req.Context())
	defer cancel()
	lc := *base.StreamClient
	lc.Jar = jar
	open := func(rangeHeader string) (*http.Response, error) {
		leaderReq, err := http.NewRequestWithContext(ctx, http.MethodGet, url, nil)
		if err != nil {
			return nil, err
		}
		leaderReq.Header = originHeaders.Clone()
		if rangeHeader != "" {
			leaderReq.Header.Set("Range", rangeHeader)
		}
		return lc.Do(leaderReq)
	}
	leaderResp, err := open(upstreamRange)
	if err != nil {
		http.Error(w, fmt.Sprintf("下载链接失败: %v", err), http.StatusBadGateway)
		return
	}
	defer func() { leaderResp.Body.Close() }()
	if suffixInfo != nil && upstreamRange != playerRange && suffixInfo.ranges {
		_, _, total, ok := parseContentRange(leaderResp)
		if (ok && total != suffixInfo.rawTotal) || leaderResp.StatusCode == http.StatusRequestedRangeNotSatisfiable {
			// 探测与数据之间长度变化：只使用源站重新求值的后缀区间。
			leaderResp.Body.Close()
			fresh, err := open(playerRange)
			if err != nil {
				http.Error(w, fmt.Sprintf("下载链接失败: %v", err), http.StatusBadGateway)
				return
			}
			leaderResp = fresh
		}
	}
	if leaderResp.StatusCode == http.StatusRequestedRangeNotSatisfiable {
		w.Header().Set("Content-Range", leaderResp.Header.Get("Content-Range"))
		w.WriteHeader(http.StatusRequestedRangeNotSatisfiable)
		return
	}
	if leaderResp.StatusCode != http.StatusOK && leaderResp.StatusCode != http.StatusPartialContent {
		http.Error(w, leaderResp.Status, leaderResp.StatusCode)
		return
	}
	if !identityEncoded(leaderResp.Header) {
		http.Error(w, "源站未返回 identity 编码", http.StatusBadGateway)
		return
	}
	info := normalizeOrigin(leaderResp.Header.Clone(), url)
	if leaderResp.StatusCode == http.StatusOK {
		info.ranges = false
		cacheOrigin(key, info)
		sendSingleHeaders(w, leaderResp)
		streamSingle(w, leaderResp.Body, true)
		return
	}

	originStart, originEnd, total, valid := parseContentRange(leaderResp)
	if !valid {
		http.Error(w, "源站返回无效 Content-Range", http.StatusBadGateway)
		return
	}
	if total == 0 {
		if !rr.suffix && originStart != rr.start || rr.exact && originEnd > rr.end {
			http.Error(w, "源站返回的区间与请求不符", http.StatusBadGateway)
			return
		}
		sendSingleHeaders(w, leaderResp)
		streamSingle(w, io.LimitReader(leaderResp.Body, originEnd-originStart+1), true)
		return
	}

	start, end, ok := resolveRange(rr, info.total)
	if !ok {
		send416(w, info.total)
		return
	}
	if originStart != start || rr.exact && originEnd > min(rr.end, total-1) {
		http.Error(w, "源站返回的区间与请求不符", http.StatusBadGateway)
		return
	}
	cacheOrigin(key, info)
	segSize := resolveSegSize(strSegSize)
	threads := pickThreads(end-start+1, segSize, strThread)
	partial := rr.present
	if info.validator == "" {
		if originEnd < end {
			// 不伪装成完整响应，也不另起一个无法确认同版本的请求。
			end, partial = originEnd, true
		}
		segSize, threads = end-start+1, 1
	} else if threads == 1 {
		segSize = end - start + 1 // 单线程直接用已有响应，不无故关闭重开。
	}
	sendRangeHeaders(w, info.hdr, info.total, start, end, partial)
	eng := newEngine(ctx, cancel, url, originHeaders, &lc, info, leaderResp, start, end, segSize, int64(windowMB)*1024*1024)
	eng.start(threads, leaderResp, originEnd)
	defer eng.stop()
	eng.pumpTo(&firstFlushWriter{w: w})
}

// resolveSegSize 解析 URL 的 size/chunkSize 参数（兼容旧版的 K/M/B 单位格式）
func resolveSegSize(strSegSize string) int64 {
	if strSegSize == "" {
		return segSizeDefault
	}
	s := strings.ToUpper(strSegSize)
	var val int64
	switch {
	case strings.HasSuffix(s, "KB"):
		val, _ = strconv.ParseInt(strings.TrimSuffix(s, "KB"), 10, 64)
		val *= 1024
	case strings.HasSuffix(s, "K"):
		val, _ = strconv.ParseInt(strings.TrimSuffix(s, "K"), 10, 64)
		val *= 1024
	case strings.HasSuffix(s, "MB"):
		val, _ = strconv.ParseInt(strings.TrimSuffix(s, "MB"), 10, 64)
		val *= 1024 * 1024
	case strings.HasSuffix(s, "M"):
		val, _ = strconv.ParseInt(strings.TrimSuffix(s, "M"), 10, 64)
		val *= 1024 * 1024
	case strings.HasSuffix(s, "B"):
		val, _ = strconv.ParseInt(strings.TrimSuffix(s, "B"), 10, 64)
	default:
		// 纯数字，默认单位为 KB（与旧版一致）
		val, _ = strconv.ParseInt(s, 10, 64)
		val *= 1024
	}
	if val > maxSegSize {
		val = maxSegSize
	}
	if val < minSegSize {
		val = minSegSize
	}
	return val
}

func handleOtherMethod(w http.ResponseWriter, req *http.Request) {
	defer req.Body.Close()

	query := req.URL.Query()
	url := query.Get("url")
	strForm := query.Get("form")
	strHeader := query.Get("headers")
	strAuth := query.Get("auth")

	if !authOK(strAuth) {
		http.Error(w, "无效的认证参数", http.StatusUnauthorized)
		return
	}

	if url == "" {
		http.Error(w, "缺少 url 参数", http.StatusBadRequest)
		return
	}
	if strForm == "base64" {
		bytesUrl, err := base64.StdEncoding.DecodeString(url)
		if err != nil {
			http.Error(w, fmt.Sprintf("无效的 Base64 Url: %v", err), http.StatusBadRequest)
			return
		}
		url = string(bytesUrl)
	}

	var headers map[string]string
	if strHeader != "" {
		if strForm == "base64" {
			bytesStrHeader, err := base64.StdEncoding.DecodeString(strHeader)
			if err != nil {
				http.Error(w, fmt.Sprintf("无效的Base64 Headers: %v", err), http.StatusBadRequest)
				return
			}
			strHeader = string(bytesStrHeader)
		}
		if err := json.Unmarshal([]byte(strHeader), &headers); err != nil {
			http.Error(w, fmt.Sprintf("Header Json格式化错误: %v", err), http.StatusInternalServerError)
			return
		}
		for key, value := range headers {
			req.Header.Set(key, value)
		}
	}
	newHeader := make(map[string][]string)
	for name, value := range req.Header {
		if !shouldFilterHeaderName(name) {
			newHeader[name] = value
		}
	}
	newHeader["Accept-Encoding"] = []string{"identity"}

	jar, _ := cookiejar.New(nil)
	if cookies := req.Cookies(); len(cookies) > 0 {
		if u, err := handleUrl.Parse(req.URL.String()); err == nil {
			jar.SetCookies(u, cookies)
		}
	}

	var reqBody []byte
	if req.Body != nil {
		reqBody, _ = io.ReadAll(req.Body)
	}

	// Clone 出独立实例再改超时，避免并发请求互相污染全局配置
	cl := base.RestyClient.Clone().SetTimeout(10 * time.Second).SetRetryCount(2).SetCookieJar(jar)
	r := cl.R().
		SetBody(reqBody).
		SetHeaderMultiValues(newHeader)

	var resp *resty.Response
	var err error
	switch req.Method {
	case http.MethodPost:
		resp, err = r.Post(url)
	case http.MethodPut:
		resp, err = r.Put(url)
	case http.MethodOptions:
		resp, err = r.Options(url)
	case http.MethodDelete:
		resp, err = r.Delete(url)
	case http.MethodPatch:
		resp, err = r.Patch(url)
	default:
		http.Error(w, fmt.Sprintf("无效的Method: %v", req.Method), http.StatusBadRequest)
		return
	}

	if err != nil {
		http.Error(w, fmt.Sprintf("%v 链接 %v 失败: %v", req.Method, url, err), http.StatusInternalServerError)
		return
	}
	if resp.StatusCode() < 200 || resp.StatusCode() >= 400 {
		http.Error(w, resp.Status(), resp.StatusCode())
		return
	}

	w.Header().Set("Connection", "close")
	for name, values := range resp.Header() {
		w.Header().Set(name, strings.Join(values, ","))
	}
	w.WriteHeader(resp.StatusCode())
	io.Copy(w, bytes.NewReader(resp.Body()))
}

func main() {
	// 定义命令行参数
	dns := flag.String("dns", "8.8.8.8", "DNS解析 IP:port")
	port := flag.String("port", "5575", "服务器端口")
	debug := flag.Bool("debug", false, "Debug模式")
	auth := flag.String("auth", "", "认证密钥")
	guessType := flag.Bool("guess-type", false, "是否根据URL强制猜测并设置 Content-Type (可能导致 MPV 等播放器拖拽失败，默认不启用)")
	threadsFlag := flag.Int("threads", 16, "自动线程档的上限（URL 传 thread 可覆盖，硬上限 32）")
	windowFlag := flag.Int("window", 16, "预读窗口大小(MB)：已下载但未被播放器消费的最大数据量")
	segFlag := flag.String("seg", "2M", "多线程分段大小(支持 K/M/B 单位，纯数字默认 KB)，越大请求越少")

	// 帮助和版本信息
	showHelp := flag.Bool("h", false, "显示帮助信息")
	showHelpLong := flag.Bool("help", false, "显示帮助信息")
	showVersion := flag.Bool("v", false, "显示版本信息")
	showVersionLong := flag.Bool("version", false, "显示版本信息")

	// 自定义 Usage
	flag.Usage = func() {
		fmt.Fprintf(os.Stderr, "drpyS专用多线程媒体代理服务 %s\n\n", AppVersion)
		fmt.Fprintf(os.Stderr, "用法:\n")
		fmt.Fprintf(os.Stderr, "  %s [参数]\n\n", os.Args[0])
		fmt.Fprintf(os.Stderr, "参数列表:\n")
		flag.PrintDefaults()
	}

	flag.Parse()

	if *showHelp || *showHelpLong {
		flag.Usage()
		return
	}

	if *showVersion || *showVersionLong {
		fmt.Printf("drpyS专用多线程媒体代理服务 %s\n", AppVersion)
		return
	}

	// 忽略 SIGPIPE 信号
	signal.Ignore(syscall.SIGPIPE)

	// 设置日志输出和级别
	logrus.SetOutput(os.Stdout)
	if *debug {
		logrus.SetLevel(logrus.DebugLevel)
		logrus.Info("已开启Debug模式")
	} else {
		logrus.SetLevel(logrus.InfoLevel)
	}

	if *threadsFlag < 1 {
		*threadsFlag = 1
	}
	if *threadsFlag > 32 {
		*threadsFlag = 32
	}
	if *windowFlag < 1 {
		*windowFlag = 1
	}
	maxThreads = *threadsFlag
	windowMB = *windowFlag
	segSizeDefault = resolveSegSize(*segFlag)

	logrus.Infof("服务器运行在 %s 端口. (threads<=%d, window=%dMB, seg=%dKB)", *port, maxThreads, windowMB, segSizeDefault/1024)

	// 设置全局变量
	authKey = *auth
	enableContentTypeGuess = *guessType
	base.DnsResolverIP = *dns
	base.InitClient()
	// 本机安全会话（宿主注入控制密钥/就绪元数据时才启动；旧监听器不注册
	// 任何 /v1 路由，old 参数/端口行为保持不变）。
	if sessions := startSessionFromEnv(); sessions != nil {
		defer sessions.stopServer()
	}
	var server = http.Server{
		Addr:              ":" + *port,
		Handler:           http.HandlerFunc(handleMethod),
		ReadHeaderTimeout: 30 * time.Second,
	}
	// 注意：不要设置 WriteTimeout，长时间拖住的播放流会被掐断
	server.ListenAndServe()
}
