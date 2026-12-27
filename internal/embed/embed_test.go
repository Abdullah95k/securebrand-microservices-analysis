package embed_test

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"reflect"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/abdullah95k/securebrand-microservices-analysis/internal/config"
	"github.com/abdullah95k/securebrand-microservices-analysis/internal/core"
	"github.com/abdullah95k/securebrand-microservices-analysis/internal/embed"
	"github.com/abdullah95k/securebrand-microservices-analysis/internal/provider"
	"github.com/abdullah95k/securebrand-microservices-analysis/internal/store"
	"github.com/abdullah95k/securebrand-microservices-analysis/internal/testenv"
	"github.com/abdullah95k/securebrand-microservices-analysis/internal/textnorm"
)

// TestClientCallsEmbed: the client asks text-embeddings-inference's /embed
// for normalised, truncated vectors, one per text in order, and refuses an
// answer of the wrong count or an error status.
func TestClientCallsEmbed(t *testing.T) {
	var got map[string]any
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/embed" || r.Method != http.MethodPost {
			http.Error(w, "no", http.StatusNotFound)
			return
		}
		_ = json.NewDecoder(r.Body).Decode(&got)
		inputs := got["inputs"].([]any)
		if len(inputs) == 3 {
			http.Error(w, `{"error":"overloaded"}`, http.StatusTooManyRequests)
			return
		}
		out := make([][]float32, len(inputs))
		for i := range inputs {
			out[i] = []float32{float32(i), 1}
		}
		if len(inputs) == 2 {
			out = out[:1]
		}
		_ = json.NewEncoder(w).Encode(out)
	}))
	defer srv.Close()
	c := &embed.Client{URL: srv.URL + "/"}
	v, tokens, err := c.Embed(context.Background(), []string{"بغداد"})
	if err != nil || len(v) != 1 || v[0][1] != 1 || tokens != 0 {
		t.Fatalf("one text: %v %v", v, err)
	}
	if got["normalize"] != true || got["truncate"] != true {
		t.Fatalf("request %v, want normalize and truncate", got)
	}
	if _, _, err := c.Embed(context.Background(), []string{"a", "b"}); err == nil || !strings.Contains(err.Error(), "1 vectors for 2 texts") {
		t.Fatalf("short answer: %v", err)
	}
	if _, _, err := c.Embed(context.Background(), []string{"a", "b", "c"}); err == nil || !strings.Contains(err.Error(), "status 429") {
		t.Fatalf("error status: %v", err)
	}
}

// TestClientBytes: our own server answers in base64, as asked; a vector cut
// off in the middle of a number is refused.
func TestClientBytes(t *testing.T) {
	answer := `["AACAPwAAAL8=", "AAAAAAAAgD8="]` // 1, -0.5 and 0, 1
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var got map[string]any
		_ = json.NewDecoder(r.Body).Decode(&got)
		if got["encoding_format"] != "base64" {
			t.Errorf("request %v, want base64", got)
		}
		_, _ = w.Write([]byte(answer))
	}))
	defer srv.Close()
	c := &embed.Client{URL: srv.URL}
	v, _, err := c.Embed(context.Background(), []string{"a", "b"})
	if want := [][]float32{{1, -0.5}, {0, 1}}; err != nil || !reflect.DeepEqual(v, want) {
		t.Fatalf("%v %v, want %v", v, err, want)
	}
	answer = `["AACAPwAAAL8=", "AAAA"]`
	if _, _, err := c.Embed(context.Background(), []string{"a", "b"}); err == nil {
		t.Fatal("a vector of 3 bytes is taken")
	}
}

// fake gives a text a 4-value vector from its first letter, and can fail;
// it bills 10 tokens a text.
type fake struct {
	fail  error
	dims  int
	texts []string
}

func (f *fake) Embed(_ context.Context, texts []string) ([][]float32, int, error) {
	f.texts = append(f.texts, texts...)
	if f.fail != nil {
		return nil, 0, f.fail
	}
	out := make([][]float32, len(texts))
	for i, t := range texts {
		v := make([]float32, f.dims)
		v[int([]rune(t)[0])%f.dims] = 1
		out[i] = v
	}
	return out, 10 * len(texts), nil
}

func setup(t *testing.T) *store.Store {
	t.Helper()
	db := testenv.Postgres(t)
	ctx := context.Background()
	if err := store.Migrate(ctx, db); err != nil {
		t.Fatal(err)
	}
	loc, _ := time.LoadLocation("Asia/Baghdad")
	s := store.New(db, loc)
	s.EmbedEnabled = true
	if err := s.EnsureEmbeddings(ctx, 4, ""); errors.Is(err, store.ErrNoVector) {
		t.Skipf("no pgvector in the test database: %v", err)
	} else if err != nil {
		t.Fatal(err)
	}
	return s
}

func analyse(t *testing.T, s *store.Store, it *core.Item) {
	t.Helper()
	ctx := context.Background()
	if _, err := s.Ingest(ctx, []*core.Item{it}, func(*core.Item) store.Plan {
		return store.Plan{Route: core.RouteComment, Lane: core.LaneBatch, Priority: core.PriorityNormal}
	}); err != nil {
		t.Fatal(err)
	}
	if _, err := s.WriteResults(ctx, []store.ItemResult{{Item: *it, Route: core.RouteComment, InputHash: it.InputHash(),
		Result: core.Result{Sentiment: "neutral"}, Prov: core.Provenance{Provider: "p", Model: "m", AnalyzedAt: time.Now()}}}, store.RequestOutcome{}); err != nil {
		t.Fatal(err)
	}
}

func cfg() config.AnalysisEmbed {
	return config.AnalysisEmbed{Enabled: true, URL: "x", Model: "test-model", Dims: 4, Batch: 10, MaxChars: 100, Lease: time.Minute, Timeout: time.Minute}
}

// TestWorkerEmbedsAnalysedItems: an analysed comment is queued, embedded
// and stored by its model; the nearest stored item to a vector is found
// through the index's operator; an edit queues it again; an item with no
// text left is taken off the queue with its vector; a failed request or a
// vector of the wrong length puts the batch back, nothing stored.
func TestWorkerEmbedsAnalysedItems(t *testing.T) {
	s := setup(t)
	ctx := context.Background()
	at := time.Now().UTC().Add(-time.Hour).Truncate(time.Second)
	mk := func(id, text string) *core.Item {
		return &core.Item{ContentID: id, Platform: "facebook", Kind: core.KindComment, SourceID: "fb:account:1", ThreadID: "fb:post:1",
			ParentID: "fb:post:1", CreatedAt: at, ObservedAt: at, Text: text, Status: core.StatusVisible}
	}
	analyse(t, s, mk("fb:comment:1", "بغداد اليوم"))
	analyse(t, s, mk("fb:comment:2", "اربيل"))
	if n, _, _ := s.EmbedQueue(ctx); n != 2 {
		t.Fatalf("%d queued, want 2", n)
	}
	f := &fake{dims: 4}
	w := &embed.Worker{Store: s, Embedder: f, Cfg: cfg()}
	if n, err := w.Once(ctx); err != nil || n != 2 {
		t.Fatalf("embedded %d (%v)", n, err)
	}
	if n, _, _ := s.EmbedQueue(ctx); n != 0 {
		t.Fatalf("%d left in the queue", n)
	}
	var model string
	if err := s.DB.QueryRow(ctx, `SELECT model FROM analysis.embeddings WHERE content_id = 'fb:comment:1'`).Scan(&model); err != nil || model != "test-model" {
		t.Fatalf("stored model %q (%v)", model, err)
	}
	// The nearest item to comment 2's vector is comment 2.
	var nearest string
	if err := s.DB.QueryRow(ctx, `SELECT content_id FROM analysis.embeddings
		ORDER BY embedding <=> (SELECT embedding FROM analysis.embeddings WHERE content_id = 'fb:comment:2') LIMIT 1`).Scan(&nearest); err != nil || nearest != "fb:comment:2" {
		t.Fatalf("nearest %q (%v)", nearest, err)
	}
	// An edit, analysed again, is embedded again.
	edit := mk("fb:comment:1", "موصل")
	edit.Version = 2
	analyse(t, s, edit)
	if n, err := w.Once(ctx); err != nil || n != 1 {
		t.Fatalf("re-embedded %d (%v)", n, err)
	}
	if f.texts[len(f.texts)-1] != "موصل" {
		t.Fatalf("embedded %q, want the edited text", f.texts[len(f.texts)-1])
	}
	// No text left (redacted): off the queue, vector removed.
	if _, err := s.DB.Exec(ctx, `UPDATE analysis.content_items SET text = NULL, status = 'redacted' WHERE content_id = 'fb:comment:2'`); err != nil {
		t.Fatal(err)
	}
	if _, err := s.DB.Exec(ctx, `INSERT INTO analysis.embed_queue (content_id, created_at) VALUES ('fb:comment:2', $1)`, at); err != nil {
		t.Fatal(err)
	}
	if n, err := w.Once(ctx); err != nil || n != 1 {
		t.Fatalf("dropped %d (%v)", n, err)
	}
	var left int
	if err := s.DB.QueryRow(ctx, `SELECT count(*) FROM analysis.embeddings WHERE content_id = 'fb:comment:2'`).Scan(&left); err != nil || left != 0 {
		t.Fatalf("a redacted item's vector kept (%d, %v)", left, err)
	}
	// A failed request, then the wrong length: put back, nothing stored.
	analyse(t, s, mk("fb:comment:3", "كربلاء"))
	for _, bad := range []*fake{{dims: 4, fail: errors.New("server down")}, {dims: 3}} {
		bw := &embed.Worker{Store: s, Embedder: bad, Cfg: cfg()}
		if _, err := bw.Once(ctx); err == nil {
			t.Fatalf("%+v: no error", bad)
		}
		var queued int
		var leased bool
		if err := s.DB.QueryRow(ctx, `SELECT count(*), bool_and(lease_until > now()) FROM analysis.embed_queue WHERE content_id = 'fb:comment:3'`).
			Scan(&queued, &leased); err != nil || queued != 1 || !leased {
			t.Fatalf("%+v: queued %d, held %v (%v); want it back in the queue for a while", bad, queued, leased, err)
		}
		if _, err := s.DB.Exec(ctx, `UPDATE analysis.embed_queue SET lease_until = NULL`); err != nil {
			t.Fatal(err)
		}
	}
	if err := s.DB.QueryRow(ctx, `SELECT count(*) FROM analysis.embeddings WHERE content_id = 'fb:comment:3'`).Scan(&left); err != nil || left != 0 {
		t.Fatalf("a failed batch stored a vector (%d, %v)", left, err)
	}
	// An erased account's items keep their vectors (owner D-098: the text
	// stays), under its replacement ID.
	s.ErasureMode = config.ErasureApply
	s.ErasureKey = []byte(strings.Repeat("k", 32))
	if _, err := s.ErasePersonal(ctx, core.PersonalErasure{RequestID: "r1", Subject: core.ErasureAccount, Platform: "fb",
		SubjectID: "fb:account:1", ReplacementID: "fb:account:erased:r1"}, "analysis"); err != nil {
		t.Fatal(err)
	}
	var vecs, under int
	if err := s.DB.QueryRow(ctx, `SELECT count(*), count(*) FILTER (WHERE source_id = 'fb:account:erased:r1') FROM analysis.embeddings`).
		Scan(&vecs, &under); err != nil || vecs == 0 || under != vecs {
		t.Fatalf("after the account's erasure: %d vectors, %d under the replacement ID (%v)", vecs, under, err)
	}
}

// TestEnsureEmbeddings: setting up again changes nothing; a model of
// another length, or another model's vectors already stored, is refused
// rather than mixed in (nothing is overwritten).
func TestEnsureEmbeddings(t *testing.T) {
	s := setup(t)
	ctx := context.Background()
	if err := s.EnsureEmbeddings(ctx, 4, "test-model"); err != nil {
		t.Fatalf("again: %v", err)
	}
	if err := s.EnsureEmbeddings(ctx, 1024, ""); err == nil || !strings.Contains(err.Error(), "holds vectors of 4 values") {
		t.Fatalf("another length: %v", err)
	}
	at := time.Now().UTC().Add(-time.Hour).Truncate(time.Second)
	analyse(t, s, &core.Item{ContentID: "fb:comment:7", Platform: "facebook", Kind: core.KindComment, SourceID: "fb:page:1",
		ThreadID: "fb:post:1", ParentID: "fb:post:1", CreatedAt: at, ObservedAt: at, Text: "نص", Status: core.StatusVisible})
	if _, err := (&embed.Worker{Store: s, Embedder: &fake{dims: 4}, Cfg: cfg()}).Once(ctx); err != nil {
		t.Fatal(err)
	}
	if err := s.EnsureEmbeddings(ctx, 4, "test-model"); err != nil {
		t.Fatalf("the same model: %v", err)
	}
	if err := s.EnsureEmbeddings(ctx, 4, "text-embedding-3-large"); !errors.Is(err, store.ErrOtherModel) {
		t.Fatalf("another model's vectors stored: %v", err)
	}
	var view bool
	if err := s.DB.QueryRow(ctx, `SELECT to_regclass('agent.item_embeddings') IS NOT NULL`).Scan(&view); err != nil || !view {
		t.Fatalf("agent view: %v %v", view, err)
	}
}

// TestNotQueuedWhenOff: with embeddings off, analysed items aren't queued.
func TestNotQueuedWhenOff(t *testing.T) {
	s := setup(t)
	s.EmbedEnabled = false
	at := time.Now().UTC().Add(-time.Hour).Truncate(time.Second)
	analyse(t, s, &core.Item{ContentID: "fb:comment:9", Platform: "facebook", Kind: core.KindComment, SourceID: "fb:page:1",
		ThreadID: "fb:post:1", ParentID: "fb:post:1", CreatedAt: at, ObservedAt: at, Text: "نص", Status: core.StatusVisible})
	if n, _, _ := s.EmbedQueue(context.Background()); n != 0 {
		t.Fatalf("%d queued with embeddings off", n)
	}
}

// TestOpenAIClient: the OpenAI client posts to /embeddings with the model,
// the dimensions asked and the key as a bearer token, places the vectors
// by their index, returns the tokens billed, and reports an error status
// with its known code, never the key and nothing else of the answer, which
// may repeat a text.
func TestOpenAIClient(t *testing.T) {
	var got map[string]any
	var auth string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/v1/embeddings" || r.Method != http.MethodPost {
			http.Error(w, "no", http.StatusNotFound)
			return
		}
		auth = r.Header.Get("Authorization")
		_ = json.NewDecoder(r.Body).Decode(&got)
		inputs := got["input"].([]any)
		if len(inputs) == 3 {
			w.WriteHeader(http.StatusTooManyRequests)
			_, _ = w.Write([]byte(`{"error":{"message":"Rate limit reached for a secret text","type":"requests","code":null}}`))
			return
		}
		if len(inputs) == 4 { // as FastAPI refuses a request
			w.WriteHeader(http.StatusUnprocessableEntity)
			_, _ = w.Write([]byte(`{"detail":[{"type":"a secret text","input":"a secret text"},{"type":"string_too_long","loc":["body","input",0],"input":"a secret text"}]}`))
			return
		}
		if len(inputs) == 5 {
			w.WriteHeader(http.StatusBadGateway)
			_, _ = w.Write([]byte("a secret text"))
			return
		}
		if got["encoding_format"] == "base64" { // 1, 0 and 0, 1 in 32 bits
			_, _ = w.Write([]byte(`{"data":[{"index":0,"embedding":"AACAPwAAAAA="},{"index":1,"embedding":"AAAAAAAAgD8="}],"usage":{"prompt_tokens":7,"total_tokens":7}}`))
			return
		}
		// Out of order, as the API may answer.
		_, _ = w.Write([]byte(`{"data":[{"index":1,"embedding":[0,1]},{"index":0,"embedding":[1,0]}],"usage":{"prompt_tokens":7,"total_tokens":7}}`))
	}))
	defer srv.Close()
	c := &embed.OpenAI{BaseURL: srv.URL + "/v1/", APIKey: "sk-test", Model: "text-embedding-3-large", Dims: 2}
	v, tokens, err := c.Embed(context.Background(), []string{"بغداد", "Erbil"})
	if err != nil || len(v) != 2 || v[0][0] != 1 || v[1][1] != 1 || tokens != 7 {
		t.Fatalf("two texts: %v, %d tokens (%v)", v, tokens, err)
	}
	if auth != "Bearer sk-test" || got["model"] != "text-embedding-3-large" || got["dimensions"] != float64(2) || got["encoding_format"] != "float" {
		t.Fatalf("request %v, auth %q", got, auth)
	}
	if in := got["input"].([]any); in[0] != "بغداد" {
		t.Errorf("a text that is kept goes as it is: %v", in)
	}
	for n, want := range map[int]string{3: "embed: status 429 (requests)", 4: "embed: status 422 (string_too_long)", 5: "embed: status 502"} {
		var se *embed.StatusError
		if _, _, err := c.Embed(context.Background(), make([]string, n)); err == nil || err.Error() != want || !errors.As(err, &se) {
			t.Errorf("error status: %v, want %s", err, want)
		}
	}
	// As bytes, and with the instruction before a search.
	c.Bytes, c.Prefix = true, "Instruct: find it\nQuery:"
	v, _, err = c.Embed(context.Background(), []string{"بغداد", "Erbil"})
	if err != nil || len(v) != 2 || len(v[0]) != 2 || v[0][0] != 1 || v[1][1] != 1 {
		t.Fatalf("as bytes: %v (%v)", v, err)
	}
	if in := got["input"].([]any); in[0] != "Instruct: find it\nQuery:بغداد" || in[1] != "Instruct: find it\nQuery:Erbil" {
		t.Errorf("searches: %v", in)
	}
}

// TestWorkerOutsideProvider: with an outside provider, text goes out as
// Outbound prepares it, each answered request is logged on the embed
// route with its cost, and when the budget refuses, the batch waits in the
// queue and nothing is sent.
func TestWorkerOutsideProvider(t *testing.T) {
	s := setup(t)
	ctx := context.Background()
	at := time.Now().UTC().Add(-time.Hour).Truncate(time.Second)
	analyse(t, s, &core.Item{ContentID: "fb:comment:5", Platform: "facebook", Kind: core.KindComment, SourceID: "fb:page:1",
		ThreadID: "fb:post:1", ParentID: "fb:post:1", CreatedAt: at, ObservedAt: at, Text: "اتصل 07701234567", Status: core.StatusVisible})
	c := cfg()
	c.Provider, c.Model = "openai", "text-embedding-3-large"
	f := &fake{dims: 4}
	allow := false
	var asked float64
	w := &embed.Worker{Store: s, Embedder: f, Cfg: c,
		Outbound: func(text string, _ []textnorm.Span) string { return textnorm.MaskPII(text) },
		Allow: func(_ context.Context, route string, est float64) (bool, error) {
			if route != core.RouteEmbed {
				t.Errorf("budget asked for route %q", route)
			}
			asked = est
			return allow, nil
		},
		Pricing: provider.Pricing{"text-embedding-3-large": {Input: 0.13}}}
	if _, err := w.Once(ctx); err == nil || len(f.texts) != 0 {
		t.Fatalf("budget refused: sent %v (%v)", f.texts, err)
	}
	if asked <= 0 {
		t.Fatalf("estimate %v", asked)
	}
	var leased bool
	if err := s.DB.QueryRow(ctx, `SELECT lease_until > now() + interval '5 minutes' FROM analysis.embed_queue WHERE content_id = 'fb:comment:5'`).
		Scan(&leased); err != nil || !leased {
		t.Fatalf("not held back after the refusal (%v, %v)", leased, err)
	}
	if _, err := s.DB.Exec(ctx, `UPDATE analysis.embed_queue SET lease_until = NULL`); err != nil {
		t.Fatal(err)
	}
	allow = true
	if n, err := w.Once(ctx); err != nil || n != 1 {
		t.Fatalf("embedded %d (%v)", n, err)
	}
	if len(f.texts) != 1 || strings.Contains(f.texts[0], "07701234567") {
		t.Fatalf("sent %q, want it as Outbound made it", f.texts)
	}
	var route, prov, model, status string
	var tokens int
	var cost float64
	if err := s.DB.QueryRow(ctx, `SELECT route, provider, model, status, input_tokens, cost_usd::float8 FROM analysis.provider_requests`).
		Scan(&route, &prov, &model, &status, &tokens, &cost); err != nil {
		t.Fatal(err)
	}
	if route != core.RouteEmbed || prov != "openai" || model != "text-embedding-3-large" || status != "done" || tokens != 10 || cost != 10*0.13/1e6 {
		t.Fatalf("logged %s %s %s %s %d tokens $%v", route, prov, model, status, tokens, cost)
	}
	spend, err := s.SpendByRoute(ctx, at.Add(-time.Hour))
	if err != nil || len(spend) != 1 || spend[0].Route != core.RouteEmbed || spend[0].Done != cost {
		t.Fatalf("the day's spend: %+v (%v)", spend, err)
	}
}

func TestShort(t *testing.T) {
	if got := embed.Short([]float32{0.1, -0.2, 0.05, 0.9}, 3); !slices.Equal(got, []int8{64, -127, 32}) {
		t.Errorf("cut to 3, by the largest of the 3: %v", got)
	}
	if got := embed.Short([]float32{0, 0}, 1024); !slices.Equal(got, []int8{0, 0}) {
		t.Errorf("no direction: %v", got)
	}
}
