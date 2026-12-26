package provider

import (
	"context"
	"errors"
	"io"
	"os"
	"testing"
)

// TestBatchFile: requests go to disk one at a time, one that can't be written
// leaves no trace, the batch can be sent again after an error from its start,
// and no file is left behind while it is open.
func TestBatchFile(t *testing.T) {
	dir := t.TempDir()
	var sent []string
	fail := errors.New("down")
	b, err := NewBatchFile(dir, "[", "]", func(r Request) ([]byte, error) {
		if r.ID == "bad" {
			return nil, errors.New("bad request")
		}
		return []byte(`"` + r.ID + `"`), nil
	}, func(_ context.Context, body io.Reader, size int64, requests int) (string, error) {
		raw, err := io.ReadAll(body)
		if err != nil {
			return "", err
		}
		if int64(len(raw)) != size || requests != 3 {
			t.Errorf("%d bytes and %d requests announced, %d bytes sent", size, requests, len(raw))
		}
		sent = append(sent, string(raw))
		if len(sent) == 1 {
			return "", fail
		}
		return "batch_1", nil
	})
	if err != nil {
		t.Fatal(err)
	}
	if left, err := os.ReadDir(dir); err != nil || len(left) != 0 {
		t.Fatalf("left in the directory: %v, %v", left, err)
	}
	for _, id := range []string{"a", "bad", "bb", "c"} {
		if err := b.Add(Request{ID: id}); (err != nil) != (id == "bad") {
			t.Fatalf("add %s: %v", id, err)
		}
	}
	if b.Len() != 3 || b.Size() != int64(len(`["a","bb","c"`)) {
		t.Fatalf("%d requests, %d bytes", b.Len(), b.Size())
	}
	if _, err := b.Submit(context.Background()); !errors.Is(err, fail) {
		t.Fatalf("first try: %v", err)
	}
	if id, err := b.Submit(context.Background()); err != nil || id != "batch_1" {
		t.Fatalf("second try: %s, %v", id, err)
	}
	for _, s := range sent {
		if s != `["a","bb","c"]` {
			t.Fatalf("sent %s", s)
		}
	}
	if err := b.Close(); err != nil {
		t.Fatal(err)
	}
}
