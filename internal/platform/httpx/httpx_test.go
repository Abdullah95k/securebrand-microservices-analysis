package httpx

import (
	"context"
	"crypto/tls"
	"crypto/x509"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

// line stands between a client and a server, and can make the connections
// there are hang: they stay open and bring nothing more.
type line struct {
	addr  string
	mu    sync.Mutex
	conns []*atomic.Bool
}

func newLine(t *testing.T, to string) *line {
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = ln.Close() })
	l := &line{addr: ln.Addr().String()}
	go func() {
		for {
			c, err := ln.Accept()
			if err != nil {
				return
			}
			s, err := net.Dial("tcp", to)
			if err != nil {
				_ = c.Close()
				return
			}
			hung := new(atomic.Bool)
			l.mu.Lock()
			l.conns = append(l.conns, hung)
			l.mu.Unlock()
			pass := func(dst, src net.Conn) {
				b := make([]byte, 32<<10)
				for {
					n, err := src.Read(b)
					if err != nil {
						_ = dst.Close()
						return
					}
					if !hung.Load() {
						_, _ = dst.Write(b[:n])
					}
				}
			}
			go pass(s, c)
			go pass(c, s)
		}
	}()
	return l
}

func (l *line) hang() (n int) {
	l.mu.Lock()
	defer l.mu.Unlock()
	for _, c := range l.conns {
		c.Store(true)
	}
	return len(l.conns)
}

// Requests go on when the connections there are hang.
func TestHungConnection(t *testing.T) {
	srv := httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		time.Sleep(20 * time.Millisecond)
		_, _ = io.WriteString(w, r.Proto)
	}))
	srv.EnableHTTP2 = true
	srv.StartTLS()
	t.Cleanup(srv.Close)
	roots := x509.NewCertPool()
	roots.AddCert(srv.Certificate())
	trust := &tls.Config{RootCAs: roots, ServerName: "example.com"}

	const limit = 1200 * time.Millisecond
	// round sends n requests side by side; it gives how many were answered.
	round := func(c *http.Client, l *line, proto string, n int) int {
		var wg sync.WaitGroup
		var ok atomic.Int32
		for range n {
			wg.Go(func() {
				ctx, cancel := context.WithTimeout(context.Background(), limit)
				defer cancel()
				req, _ := http.NewRequestWithContext(ctx, http.MethodGet, "https://"+l.addr, nil)
				resp, err := c.Do(req)
				if err != nil {
					return
				}
				defer func() { _ = resp.Body.Close() }()
				if b, err := io.ReadAll(resp.Body); err == nil && string(b) == proto {
					ok.Add(1)
				}
			})
		}
		wg.Wait()
		return int(ok.Load())
	}
	shared := func() *http.Transport {
		return &http.Transport{TLSClientConfig: trust.Clone(), ForceAttemptHTTP2: true}
	}
	checked := shared()
	check(checked, limit/4, limit/4)
	own := Own(8)
	own.Transport.(*http.Transport).TLSClientConfig = trust.Clone()
	for _, c := range []struct {
		name, proto string
		client      *http.Client
		conns       int  // at the start
		goesOn      bool // after the hang
	}{
		{"shared", "HTTP/2.0", &http.Client{Transport: shared()}, 1, false},
		{"shared and checked", "HTTP/2.0", &http.Client{Transport: checked}, 1, true},
		{"own", "HTTP/1.1", own, 8, true},
	} {
		t.Run(c.name, func(t *testing.T) {
			l := newLine(t, srv.Listener.Addr().String())
			t.Cleanup(c.client.CloseIdleConnections)
			if n := round(c.client, l, c.proto, 1) + round(c.client, l, c.proto, 8); n != 9 {
				t.Fatalf("%d of 9 answered at the start", n)
			}
			if n := l.hang(); n != c.conns {
				t.Errorf("%d connections, not %d", n, c.conns)
			}
			_ = round(c.client, l, c.proto, 8) // it may run into the limit
			n := round(c.client, l, c.proto, 8)
			if want := map[bool]int{true: 8, false: 0}[c.goesOn]; n != want {
				t.Errorf("%d of 8 answered after the connections hung, not %d", n, want)
			}
		})
	}
}

// The Claude client works with a copy of the default transport.
func TestCheckShared(t *testing.T) {
	d := http.DefaultTransport.(*http.Transport)
	before := d.HTTP2
	t.Cleanup(func() { d.HTTP2 = before })
	CheckShared()
	if c := d.Clone().HTTP2; c == nil || c.SendPingTimeout != quiet || c.PingTimeout != answer {
		t.Errorf("the copy has %+v", c)
	}
}
