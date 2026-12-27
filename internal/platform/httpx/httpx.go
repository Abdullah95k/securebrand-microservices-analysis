// Package httpx makes the clients for outside services survive a connection
// that hangs: one that no longer brings anything but isn't closed either.
// Over HTTP/2 all requests to a service share one connection. When it hung,
// every request on it ran into its time limit, new ones joined it, and that
// went on until the kernel gave it up, after about 15 minutes (27 December
// 2026, the vectors).
package httpx

import (
	"net/http"
	"time"
)

const (
	// quiet is how long a shared connection may bring nothing before it is
	// asked for a sign of life, answer how long that may take. Together they
	// stay under every client's time limit.
	quiet  = 30 * time.Second
	answer = 15 * time.Second
)

// CheckShared makes Go's default client, which the model providers' clients
// use, give up a shared connection that hangs. Call it before the first
// request.
func CheckShared() {
	if t, ok := http.DefaultTransport.(*http.Transport); ok {
		check(t, quiet, answer)
	}
}

func check(t *http.Transport, quiet, answer time.Duration) {
	t.HTTP2 = &http.HTTP2Config{SendPingTimeout: quiet, PingTimeout: answer}
}

// Own gives a client whose requests each have a connection of their own
// (HTTP/1.1), n of which are kept for the next ones. A connection that hangs
// holds up one request, and its time limit ends both.
func Own(n int) *http.Client {
	only1 := new(http.Protocols)
	only1.SetHTTP1(true)
	return &http.Client{Transport: &http.Transport{Proxy: http.ProxyFromEnvironment, Protocols: only1,
		MaxIdleConns: n, MaxIdleConnsPerHost: n, IdleConnTimeout: 90 * time.Second, TLSHandshakeTimeout: 10 * time.Second}}
}
