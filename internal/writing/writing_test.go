package writing

import (
	"context"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"
)

func TestRead(t *testing.T) {
	status, answer, looks := 200, `{"reader":"stand-in","text":"خصم كبير\n50%","width":4}`, 0
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.Method + " " + r.URL.Path {
		case "GET /healthz":
			if looks++; looks < 2 {
				w.WriteHeader(503)
			}
		case "POST /v1/text":
			if b, _ := io.ReadAll(r.Body); string(b) != "a picture" {
				t.Errorf("sent %q", b)
			}
			w.WriteHeader(status)
			_, _ = io.WriteString(w, answer)
		default:
			t.Errorf("%s %s", r.Method, r.URL.Path)
		}
	}))
	defer srv.Close()
	c, ctx := &Client{URL: srv.URL + "/"}, context.Background()
	if err := c.Wait(ctx, 10*time.Second); err != nil || looks != 2 {
		t.Errorf("wait: %v after %d looks", err, looks)
	}
	if r, err := c.Read(ctx, []byte("a picture")); err != nil || r.Reader != "stand-in" || r.Text != "خصم كبير\n50%" {
		t.Errorf("%+v, %v", r, err)
	}
	status = 415
	if _, err := c.Read(ctx, []byte("a picture")); !errors.Is(err, ErrUnreadable) {
		t.Errorf("not an image: %v", err)
	}
	for _, bad := range []struct {
		status int
		answer string
	}{{500, `{}`}, {200, `{"text":"x"}`}, {200, `<html>`}} {
		status, answer = bad.status, bad.answer
		if _, err := c.Read(ctx, []byte("a picture")); err == nil || errors.Is(err, ErrUnreadable) {
			t.Errorf("%v: %v", bad, err)
		}
	}
	if err := (&Client{URL: "http://127.0.0.1:1"}).Wait(ctx, 10*time.Millisecond); err == nil {
		t.Error("no server, and no error")
	}
}
