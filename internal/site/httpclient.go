package site

import (
	"context"
	"crypto/tls"
	"errors"
	"math/rand"
	"net"
	"net/http"
	"net/url"
	"os"
	"strings"
	"sync"
	"time"

	utls "github.com/refraction-networking/utls"
	"golang.org/x/net/http2"
)

const defaultSiteRetryAttempts = 4

type siteHTTPClientOptions struct {
	Jar          http.CookieJar
	Direct       bool
	DisableHTTP2 bool
}

func newSiteHTTPClient(timeout time.Duration, opts siteHTTPClientOptions) *http.Client {
	// Shared utls dialer: Chrome-like TLS fingerprint via HelloChrome_Auto.
	// Some site WAFs (Tengine / JA3-style) reject Go's default client hello
	// even when the User-Agent looks like Chrome.
	utlsDial := func(ctx context.Context, network, addr string, _ *tls.Config) (net.Conn, error) {
		dialer := &net.Dialer{Timeout: timeout}
		raw, err := dialer.DialContext(ctx, network, addr)
		if err != nil {
			return nil, err
		}
		host, _, err := net.SplitHostPort(addr)
		if err != nil {
			host = addr
		}
		nextProtos := []string{"h2", "http/1.1"}
		if opts.DisableHTTP2 {
			nextProtos = []string{"http/1.1"}
		}
		uc := utls.UClient(raw, &utls.Config{
			ServerName: host,
			NextProtos: nextProtos,
		}, utls.HelloChrome_Auto)
		if err := uc.Handshake(); err != nil {
			raw.Close()
			return nil, err
		}
		return uc, nil
	}

	// Resolve proxying (env vars unless Direct).
	proxyFunc := http.ProxyFromEnvironment
	if opts.Direct {
		proxyFunc = nil
	} else {
		proxyURL := os.Getenv("HTTP_PROXY")
		if proxyURL == "" {
			proxyURL = os.Getenv("http_proxy")
		}
		if proxyURL == "" {
			proxyURL = os.Getenv("HTTPS_PROXY")
		}
		if proxyURL == "" {
			proxyURL = os.Getenv("https_proxy")
		}
		if proxyURL != "" {
			if pu, err := url.Parse(proxyURL); err == nil {
				proxyFunc = http.ProxyURL(pu)
			}
		}
	}

	// HTTP/1.1 (+ plaintext) channel. net/http's DialTLSContext takes three
	// args; wrap the four-arg utls dialer (which also serves http2.Transport).
	h1 := http.DefaultTransport.(*http.Transport).Clone()
	h1.Proxy = proxyFunc
	h1.DialTLSContext = func(ctx context.Context, network, addr string) (net.Conn, error) {
		return utlsDial(ctx, network, addr, nil)
	}

	// HTTP/2 channel.
	h2 := &http2.Transport{
		DialTLSContext: utlsDial,
	}

	return &http.Client{
		Timeout: timeout,
		Jar:     opts.Jar,
		Transport: &siteTransport{
			h1:           h1,
			h2:           h2,
			disableHTTP2: opts.DisableHTTP2,
			h2Hosts:      make(map[string]bool),
		},
	}
}

// siteTransport routes each HTTPS request to the HTTP/2 or HTTP/1.1 channel
// based on the protocol the server negotiates via ALPN (detected once per
// host). Both channels share the utls Chrome-fingerprint dialer, so the TLS
// fingerprint stays browser-like regardless of the negotiated HTTP version.
type siteTransport struct {
	h1           *http.Transport
	h2           *http2.Transport
	disableHTTP2 bool

	mu      sync.Mutex
	h2Hosts map[string]bool
}

func (t *siteTransport) RoundTrip(req *http.Request) (*http.Response, error) {
	scheme := req.URL.Scheme
	if scheme == "" {
		scheme = "https"
	}
	addr := req.URL.Host
	if !strings.Contains(addr, ":") {
		if scheme == "http" {
			addr += ":80"
		} else {
			addr += ":443"
		}
	}

	// Plaintext HTTP or HTTP/2 disabled: HTTP/1.1 channel.
	if scheme != "https" || t.disableHTTP2 {
		return t.h1.RoundTrip(req)
	}

	host, _, err := net.SplitHostPort(addr)
	if err != nil {
		host = addr
	}

	// Detect the server's preferred protocol once per host.
	t.mu.Lock()
	useH2, known := t.h2Hosts[host]
	t.mu.Unlock()
	if !known {
		dialer := &net.Dialer{}
		raw, err := dialer.DialContext(req.Context(), "tcp", addr)
		if err != nil {
			return nil, err
		}
		uc := utls.UClient(raw, &utls.Config{
			ServerName: host,
			NextProtos: []string{"h2", "http/1.1"},
		}, utls.HelloChrome_Auto)
		if err := uc.Handshake(); err != nil {
			raw.Close()
			return nil, err
		}
		useH2 = uc.ConnectionState().NegotiatedProtocol == "h2"
		uc.Close()
		t.mu.Lock()
		t.h2Hosts[host] = useH2
		t.mu.Unlock()
	}

	if useH2 {
		return t.h2.RoundTrip(req)
	}
	return t.h1.RoundTrip(req)
}

func shouldRetrySiteRequest(err error) bool {
	if err == nil {
		return false
	}
	if errors.Is(err, context.DeadlineExceeded) {
		return true
	}

	message := strings.ToLower(err.Error())
	switch {
	case strings.Contains(message, "context deadline exceeded"),
		strings.Contains(message, "client.timeout"),
		strings.Contains(message, "timeout awaiting headers"),
		strings.Contains(message, "http 403"),
		strings.Contains(message, "http 408"),
		strings.Contains(message, "http 425"),
		strings.Contains(message, "http 429"),
		strings.Contains(message, "http 500"),
		strings.Contains(message, "http 502"),
		strings.Contains(message, "http 503"),
		strings.Contains(message, "http 504"),
		strings.Contains(message, "unexpected eof"),
		strings.Contains(message, " eof"),
		strings.Contains(message, "connection reset"),
		strings.Contains(message, "forcibly closed"),
		strings.Contains(message, "actively refused"):
		return true
	default:
		return false
	}
}

func siteRetryDelay(attempt int) time.Duration {
	if attempt < 0 {
		attempt = 0
	}
	return time.Duration(attempt+1) * time.Second
}

// siteRetryBackoff 计算重试前的等待时长。
// 429（站点限流）必须比其它错误退避更久并叠加随机抖动：并发下载时多个请求会同时
// 被限流，若用固定间隔，它们会一起重试并再次撞上同一个限流窗口，抖动可以错开重试时刻。
// 声明为变量便于单测注入短退避，避免测试真实等待。
var siteRetryBackoff = func(err error, attempt int) time.Duration {
	if attempt < 0 {
		attempt = 0
	}
	if err != nil && strings.Contains(strings.ToLower(err.Error()), "http 429") {
		delay := time.Duration(2<<uint(attempt)) * time.Second
		return delay + time.Duration(rand.Int63n(int64(1500*time.Millisecond)))
	}
	return siteRetryDelay(attempt)
}

// getWithSiteRetry 通用抓取重试：各渠道共用，避免每个站点各写一份退避逻辑。
// fetch 返回 nil 错误即成功；可重试错误（限流 / 5xx / 网络抖动）按退避策略重试。
func getWithSiteRetry(ctx context.Context, fetch func() (string, error), attempts int) (string, error) {
	return retryWithSiteBackoff(ctx, fetch, attempts, shouldRetrySiteRequest)
}

// getWithSiteRetryIf 与 getWithSiteRetry 相同，但允许站点自定义"是否重试"的判定
// （例如某些站点的 403 表示明确拒绝，重试无意义）。
func getWithSiteRetryIf(ctx context.Context, fetch func() (string, error), attempts int, retryable func(error) bool) (string, error) {
	return retryWithSiteBackoff(ctx, fetch, attempts, retryable)
}

// retryWithSiteBackoff 通用重试的泛型实现，也供章节级重试使用（返回类型不限字符串）。
func retryWithSiteBackoff[T any](ctx context.Context, fetch func() (T, error), attempts int, retryable func(error) bool) (T, error) {
	if attempts <= 0 {
		attempts = defaultSiteRetryAttempts
	}
	if retryable == nil {
		retryable = shouldRetrySiteRequest
	}
	var zero T
	var lastErr error
	for attempt := 0; attempt < attempts; attempt++ {
		result, err := fetch()
		if err == nil {
			return result, nil
		}
		lastErr = err
		if !retryable(err) {
			return zero, err
		}
		if ctx.Err() != nil || attempt == attempts-1 {
			return zero, err
		}
		if sleepErr := sleepWithContext(ctx, siteRetryBackoff(err, attempt)); sleepErr != nil {
			return zero, sleepErr
		}
	}
	return zero, lastErr
}

func sleepWithContext(ctx context.Context, delay time.Duration) error {
	if delay <= 0 {
		return ctx.Err()
	}

	timer := time.NewTimer(delay)
	defer timer.Stop()

	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-timer.C:
		return nil
	}
}

func shouldFallbackMissingChapter(err error) bool {
	if err == nil {
		return false
	}
	if shouldRetrySiteRequest(err) {
		return true
	}
	message := strings.ToLower(err.Error())
	return strings.Contains(message, "http 404") ||
		strings.Contains(message, "http 405") ||
		strings.Contains(message, "http 410") ||
		strings.Contains(message, "http 520")
}
