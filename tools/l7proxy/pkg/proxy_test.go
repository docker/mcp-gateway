package pkg

import (
	"bufio"
	"context"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"

	"github.com/valyala/fasthttp"
)

// newRequestCtx parses a raw request head the way the proxy's server does.
func newRequestCtx(t *testing.T, head string) *fasthttp.RequestCtx {
	t.Helper()
	ctx := &fasthttp.RequestCtx{}
	if err := ctx.Request.Read(bufio.NewReader(strings.NewReader(head + "\r\n\r\n"))); err != nil {
		t.Fatal(err)
	}
	return ctx
}

func TestTargetHost(t *testing.T) {
	// http_proxy clients send forwarded requests in absolute form, which
	// omits the scheme's default port, and CONNECT requests in authority form.
	tests := []struct {
		head string
		want string
	}{
		{"GET http://example.com/ HTTP/1.1", "example.com:80"},
		{"GET http://example.com:8080/path HTTP/1.1", "example.com:8080"},
		{"GET https://example.com/ HTTP/1.1", "example.com:443"},
		{"GET http://[::1]/ HTTP/1.1", "[::1]:80"},
		{"GET http://[::1]:8080/ HTTP/1.1", "[::1]:8080"},
		{"CONNECT example.com:443 HTTP/1.1\r\nHost: example.com:443", "example.com:443"},
	}
	for _, tt := range tests {
		t.Run(tt.head, func(t *testing.T) {
			if got := targetHost(newRequestCtx(t, tt.head)); got != tt.want {
				t.Errorf("targetHost() = %q, want %q", got, tt.want)
			}
		})
	}
}

func TestNewProxyServerSkipsEmptyEntries(t *testing.T) {
	if got := NewProxyServer("").allowedHosts; len(got) != 0 {
		t.Errorf("allowed hosts for an empty list = %v, want none", got)
	}
	got := NewProxyServer("example.com:80, example.org:443,").allowedHosts
	if len(got) != 2 || !got["example.com:80"] || !got["example.org:443"] {
		t.Errorf("allowed hosts = %v, want example.com:80 and example.org:443", got)
	}
}

func TestHandleRequestDeniesDefaultPortNotAllowed(t *testing.T) {
	p := NewProxyServer("example.com:443")
	ctx := newRequestCtx(t, "GET http://example.com/ HTTP/1.1")

	p.handleRequest(ctx)

	if got := ctx.Response.StatusCode(); got != http.StatusForbidden {
		t.Errorf("status = %d, want %d", got, http.StatusForbidden)
	}
}

func TestProxyForwardsPlainHTTPRequests(t *testing.T) {
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		_, _ = io.WriteString(w, "hello")
	}))
	defer upstream.Close()
	upstreamURL, err := url.Parse(upstream.URL)
	if err != nil {
		t.Fatal(err)
	}

	ln, err := (&net.ListenConfig{}).Listen(t.Context(), "tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer ln.Close()
	go func() { _ = NewProxyServer(upstreamURL.Host).Run(context.Background(), ln) }()

	client := &http.Client{Transport: &http.Transport{
		Proxy:             http.ProxyURL(&url.URL{Scheme: "http", Host: ln.Addr().String()}),
		DisableKeepAlives: true,
	}}

	get := func(rawURL string) *http.Response {
		t.Helper()
		req, err := http.NewRequestWithContext(t.Context(), http.MethodGet, rawURL, nil)
		if err != nil {
			t.Fatal(err)
		}
		resp, err := client.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		return resp
	}

	resp := get(upstream.URL)
	body, _ := io.ReadAll(resp.Body)
	resp.Body.Close()
	if resp.StatusCode != http.StatusOK || string(body) != "hello" {
		t.Errorf("allowed host: got %d %q, want 200 \"hello\"", resp.StatusCode, body)
	}

	resp = get("http://not-allowed.invalid/")
	resp.Body.Close()
	if resp.StatusCode != http.StatusForbidden {
		t.Errorf("other host: got %d, want %d", resp.StatusCode, http.StatusForbidden)
	}
}
