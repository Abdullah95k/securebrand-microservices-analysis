package main

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// ownServer plays the three kinds of model server.
func ownServer(t *testing.T) string {
	t.Helper()
	mux := http.NewServeMux()
	mux.HandleFunc("POST /v1/audio/transcriptions", func(w http.ResponseWriter, r *http.Request) {
		if err := r.ParseMultipartForm(1 << 20); err != nil || r.FormValue("model") != "whisper-test" || r.FormValue("language") != "ar" {
			t.Errorf("transcription form: %v %v", err, r.Form)
		}
		_, _ = io.WriteString(w, `{"text":"الشبكة تعبانة"}`)
	})
	mux.HandleFunc("POST /embed", func(w http.ResponseWriter, r *http.Request) {
		var in struct {
			Inputs []string `json:"inputs"`
		}
		if err := json.NewDecoder(r.Body).Decode(&in); err != nil {
			t.Error(err)
		}
		out := make([][]float32, len(in.Inputs))
		for i, s := range in.Inputs {
			out[i] = []float32{0, 1}
			if strings.HasPrefix(s, "x") {
				out[i] = []float32{1, 0}
			}
		}
		_ = json.NewEncoder(w).Encode(out)
	})
	mux.HandleFunc("POST /v1/classify", func(w http.ResponseWriter, _ *http.Request) {
		_, _ = io.WriteString(w, `{"items":[{"sentiment":{"label":"negative","score":0.9}}]}`)
	})
	srv := httptest.NewServer(mux)
	t.Cleanup(srv.Close)
	return srv.URL
}

func write(t *testing.T, dir, name, text string) string {
	t.Helper()
	p := filepath.Join(dir, name)
	if err := os.WriteFile(p, []byte(text), 0o600); err != nil {
		t.Fatal(err)
	}
	return p
}

func TestCompareCommands(t *testing.T) {
	ctx, url, dir := context.Background(), ownServer(t), t.TempDir()
	write(t, dir, "a.mp3", "sound")
	clips := write(t, dir, "clips.jsonl", `{"id":"a","audio":"a.mp3","text":"الشبكه تعبانه","seconds":5}`)
	out := func(n string) string { return filepath.Join(dir, n) }
	if err := speech(ctx, []string{"--clips", clips, "--out", out("t.jsonl"), "--url", url + "/v1", "--model", "whisper-test"}); err != nil {
		t.Fatal(err)
	}
	if b, err := os.ReadFile(out("t.jsonl")); err != nil || !strings.Contains(string(b), `"system":"whisper-test"`) || strings.Contains(string(b), "error") {
		t.Errorf("transcripts %s, %v", b, err)
	}
	if err := speechReport([]string{"--clips", clips, out("t.jsonl")}); err != nil {
		t.Error(err)
	}
	pairs := write(t, dir, "pairs.jsonl", `{"id":"1","a":"x1","b":"x2","same":"story"}`+"\n"+`{"id":"2","a":"x1","b":"y","same":"different"}`)
	if err := retrieval(ctx, []string{"--pairs", pairs, "--out", out("r.jsonl"), "--url", url, "--model", "e"}); err != nil {
		t.Error(err)
	}
	gold := write(t, dir, "gold.jsonl", `{"id":"1","kind":"comment","text":"تعبانة","label":{"sentiment":"negative","labelled_at":"2026-12-22T00:00:00Z"}}`)
	if err := classify(ctx, []string{"--gold", gold, "--out", out("c.jsonl"), "--url", url, "--model", "c"}); err != nil {
		t.Error(err)
	}
	if b, err := os.ReadFile(out("c.jsonl")); err != nil || !strings.Contains(string(b), `"fields":["sentiment"]`) {
		t.Errorf("classifier results %s, %v", b, err)
	}
	for _, n := range []string{"t.jsonl", "r.jsonl", "c.jsonl"} {
		if st, err := os.Stat(out(n)); err != nil || st.Mode().Perm() != 0o600 {
			t.Errorf("%s: %v %v", n, st, err)
		}
	}
}

// Clips, pairs and results hold people's words: never in a checkout.
func TestCompareRefusesTheRepository(t *testing.T) {
	dir := t.TempDir()
	if err := os.Mkdir(filepath.Join(dir, ".git"), 0o700); err != nil {
		t.Fatal(err)
	}
	in := write(t, dir, "in.jsonl", `{"id":"a","audio":"a.mp3"}`)
	out := filepath.Join(t.TempDir(), "o.jsonl")
	ctx := context.Background()
	for name, err := range map[string]error{
		"speech":    speech(ctx, []string{"--clips", in, "--out", out, "--url", "http://127.0.0.1:1", "--model", "m"}),
		"retrieval": retrieval(ctx, []string{"--pairs", in, "--out", out, "--url", "http://127.0.0.1:1", "--model", "m"}),
	} {
		if err == nil || !strings.Contains(err.Error(), "git checkout") {
			t.Errorf("%s: %v", name, err)
		}
	}
	if _, err := appendTo(filepath.Join(dir, "results.jsonl")); err == nil {
		t.Error("wrote results into a checkout")
	}
}
