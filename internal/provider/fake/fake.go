// Package fake is a deterministic provider for tests and the local stack:
// it answers text requests from a small keyword lexicon and the request's
// entity hints, media requests with a fixed description, and supports
// batches and transcription. It never calls the network.
package fake

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/abdullah95k/securebrand-microservices-analysis/internal/provider"
	"github.com/abdullah95k/securebrand-microservices-analysis/internal/textnorm"
)

// Provider is the fake provider. Hooks let tests inject behaviour.
type Provider struct {
	name string
	// Fail, when set, is called before answering; a non-nil error is
	// returned instead of an answer.
	Fail func(req provider.Request) error
	// Refuse, when set, makes the provider refuse matching requests.
	Refuse func(req provider.Request) bool
	// Media, when set, answers the image and video requests.
	Media func(req provider.Request) string
	// Drop, when set, leaves item i out of a text answer.
	Drop func(i int) bool
	// Named, when set, answers whether a post is about a name of its text, and
	// whether that name's line is there at all (prompt.Form.Named; not set:
	// about each).
	Named func(id string) (about, ok bool)
	// Transcribing, when set, runs inside Transcribe (tests hold a
	// transcription open with it); its error is returned.
	Transcribing func(ctx context.Context) error
	// Speech, when set, is what Transcribe returns.
	Speech string
	// Hear, when set, answers Transcribe (maxTokens 0) and TranscribePiece.
	Hear func(audio []byte, filename string, maxTokens int) (text string, full bool, err error)
	// Collecting, when set, runs inside BatchResults (tests hold a batch's
	// collection open with it); its error is returned.
	Collecting func(ctx context.Context) error
	// Unfinished, when set, makes BatchDone report the batches it matches
	// as still running.
	Unfinished func(id string) bool
	// Submitting, when set, runs before a batch is taken (its size is 0
	// unless it comes as a file); a non-nil error is returned instead.
	Submitting func(size int64, requests int) error

	mu      sync.Mutex
	batches map[string][]provider.Request
	calls   int
	seq     int
}

// New creates a fake provider.
func New(name string) *Provider {
	if name == "" {
		name = "fake"
	}
	return &Provider{name: name, batches: map[string][]provider.Request{}}
}

// Name is the provider name.
func (p *Provider) Name() string { return p.name }

// Calls returns how many requests were answered (real time and batched).
func (p *Provider) Calls() int {
	p.mu.Lock()
	defer p.mu.Unlock()
	return p.calls
}

// Complete answers one request.
func (p *Provider) Complete(_ context.Context, req provider.Request) (*provider.Response, error) {
	p.mu.Lock()
	p.calls++
	p.mu.Unlock()
	if p.Fail != nil {
		if err := p.Fail(req); err != nil {
			return nil, err
		}
	}
	r := &provider.Response{ID: req.ID, Model: req.Model, StopReason: "end_turn", Latency: time.Millisecond}
	if p.Refuse != nil && p.Refuse(req) {
		r.Refused, r.StopReason = true, "refusal"
		return r, nil
	}
	switch {
	case req.SchemaName == "topic_decisions":
		r.Text = curationAnswer(req)
	case req.SchemaName == "entity_decisions":
		r.Text = entityCurationAnswer(req)
	case req.SchemaName == "keyword_variants":
		r.Text = keywordsAnswer(req)
	case len(req.Images) > 0 || req.SchemaName == "media":
		if r.Text = mediaAnswer(req); p.Media != nil {
			r.Text = p.Media(req)
		}
	default:
		r.Text = p.textAnswer(req)
	}
	r.Usage = provider.Usage{InputTokens: len(req.User) / 3, CacheReadTokens: len(req.System) / 3, OutputTokens: len(r.Text) / 3}
	return r, nil
}

type item struct {
	I     int    `json:"i"`
	Kind  string `json:"kind"`
	Text  string `json:"text"`
	Hints []hint `json:"hints"`
	Shown []hint `json:"shows_hints"`
	Page  []hint `json:"page_hints"`
}

type hint struct {
	ID        string `json:"id"`
	Name      string `json:"name"`
	Ambiguous bool   `json:"ambiguous"`
}

// maySkip reports whether an answer may leave empty fields out.
func maySkip(schema map[string]any) bool {
	var doc struct {
		Properties struct {
			Items struct {
				Items struct {
					Required []string `json:"required"`
				} `json:"items"`
			} `json:"items"`
		} `json:"properties"`
	}
	b, _ := json.Marshal(schema)
	_ = json.Unmarshal(b, &doc)
	required := doc.Properties.Items.Items.Required
	return len(required) > 0 && !slices.Contains(required, "flags")
}

// pageHints are what the registry found in the name of the page a thread, or
// the whole request, belongs to.
func pageHints(user string) (out []hint) {
	_, rest, ok := strings.Cut(user, "\npage_hints: ")
	if ok {
		line, _, _ := strings.Cut(rest, "\n")
		_ = json.Unmarshal([]byte(line), &out)
	}
	return out
}

var (
	positive = []string{"شكرا", "حلو", "ممتاز", "احسن", "جميل", "عاشت", "رائع", "زين جدا", "good", "great", "love", "thanks"}
	negative = []string{"زباله", "سيء", "خايس", "فاشل", "ماكو", "انقطاع", "نصب", "حرامي", "bad", "worst", "scam", "terrible"}
)

func (p *Provider) textAnswer(req provider.Request) string {
	var items []item
	// A request can hold several threads, each with its own page and items.
	for rest := req.User; ; {
		context, after, ok := strings.Cut(rest, "<items>")
		list, next, closed := strings.Cut(after, "</items>")
		if !ok || !closed {
			break
		}
		var its []item
		_ = json.Unmarshal([]byte(strings.TrimSpace(list)), &its)
		for i := range its {
			its[i].Page = append(its[i].Page, pageHints(context)...)
		}
		items, rest = append(items, its...), next
	}
	out := []map[string]any{}
	kw := wantsKeywords(req.Schema)
	skip := maySkip(req.Schema)
	named := asksNamed(req.Schema)
	whole := !asksNames(req.Schema)
	for _, it := range items {
		if p.Drop != nil && p.Drop(it.I) {
			continue
		}
		norm := textnorm.Normalize(it.Text)
		sent, score := "neutral", 0
		pos, neg := contains(norm, positive), contains(norm, negative)
		switch {
		case pos && neg:
			sent, score = "mixed", 0
		case pos:
			sent, score = "positive", 70
		case neg:
			sent, score = "negative", -70
		}
		intent := "other"
		switch {
		case neg:
			intent = "complaint"
		case pos:
			intent = "praise"
		case strings.Contains(it.Text, "?") || strings.Contains(it.Text, "؟"):
			intent = "question"
		}
		ents := []map[string]any{}
		lines := []map[string]any{} // one for each clear name of the text, when asked
		for _, h := range slices.Concat(it.Hints, it.Shown) {
			if named && !h.Ambiguous && slices.Contains(it.Hints, h) {
				if p.Named == nil {
					lines = append(lines, map[string]any{"id": h.ID, "about": true, "sent": sent, "score": score, "aspect": "general"})
				} else if about, ok := p.Named(h.ID); ok {
					lines = append(lines, map[string]any{"id": h.ID, "about": about, "sent": sent, "score": score, "aspect": "general"})
				}
				continue
			}
			if h.Ambiguous {
				// Like the model: a generic title without Iraqi context is
				// someone else, listed as written without the id.
				if strings.Contains(it.Text, "رئيس الوزراء") {
					ents = append(ents, map[string]any{"name": "رئيس الوزراء", "type": "position", "id": "", "sent": sent, "score": score, "aspect": "general"})
				}
				continue
			}
			ents = append(ents, map[string]any{"name": h.Name, "type": "brand", "id": h.ID, "sent": sent, "score": score, "aspect": "general"})
		}
		// Like the model: a page speaking of "our network" means its own brand.
		if strings.Contains(it.Text, "شبكتنا") {
			for _, h := range it.Page {
				ents = append(ents, map[string]any{"name": h.Name, "type": "brand", "id": h.ID, "sent": sent, "score": score, "aspect": "general"})
			}
		}
		lng := "ar-iq"
		if norm == "" {
			lng = "none"
		} else if isLatin(norm) {
			lng = "en"
		}
		// Markers for tests: a missing topic, an ad, a scam.
		newTopics := []map[string]any{}
		if strings.Contains(it.Text, "شح المياه") {
			newTopics = append(newTopics, map[string]any{"en": "Water shortage", "ar": "شح المياه", "parent": "services"})
		}
		flags := []string{}
		if strings.Contains(it.Text, "إعلان") {
			flags = append(flags, "ad_paid")
		}
		if strings.Contains(norm, textnorm.Normalize("نصب")) {
			flags = append(flags, "fraud_scam")
		}
		ans := map[string]any{
			"i": it.I, "lng": lng, "sent": sent, "score": score, "conf": 80, "ents": ents, "topics": []string{"other"},
			"new_topics": newTopics, "intent": intent, "emotion": "none", "tox": "none", "flags": flags, "ppl": 0,
		}
		if kw {
			ans["kw"] = []string{"fake"}
		}
		if named {
			ans["named"] = lines
		}
		if whole { // nothing else is in its schema (prompt.Form.Whole)
			for _, k := range []string{"lng", "ents", "new_topics", "tox", "ppl", "kw"} {
				delete(ans, k)
			}
		}
		if skip {
			for _, k := range []string{"emotion", "tox", "ppl"} {
				delete(ans, k)
			}
			if len(newTopics) == 0 {
				delete(ans, "new_topics")
			}
			if len(flags) == 0 {
				delete(ans, "flags")
			}
		}
		out = append(out, ans)
	}
	b, _ := json.Marshal(map[string]any{"items": out})
	return string(b)
}

func mediaAnswer(req provider.Request) string {
	ans := map[string]any{
		"logos": []any{}, "ocr": "", "desc": fmt.Sprintf("An image (%d attached).", len(req.Images)), "labels": []string{"image"},
		"people": 0, "sent": "neutral", "score": 0, "conf": 50, "ents": []any{}, "topics": []string{"other"}, "flags": []string{},
	}
	if schema, _ := json.Marshal(req.Schema); strings.Contains(string(schema), `"post":`) { // about the whole post, too
		ans["post"] = map[string]any{"sent": "neutral", "score": 0, "conf": 50, "topics": []string{"other"}, "intent": "information", "emotion": "none", "flags": []string{}}
	}
	b, _ := json.Marshal(ans)
	return string(b)
}

// curationAnswer approves every candidate of a topic curation request.
func curationAnswer(req provider.Request) string {
	var cands []struct {
		ID, EN, AR, Parent string
	}
	start, end := strings.Index(req.User, "<candidates>"), strings.LastIndex(req.User, "</candidates>")
	if start >= 0 && end > start {
		_ = json.Unmarshal([]byte(strings.TrimSpace(req.User[start+len("<candidates>"):end])), &cands)
	}
	ds := []map[string]any{}
	for _, c := range cands {
		ds = append(ds, map[string]any{"id": c.ID, "action": "approve", "into": "", "en": c.EN, "ar": c.AR, "parent": c.Parent})
	}
	b, _ := json.Marshal(map[string]any{"decisions": ds})
	return string(b)
}

// keywordsAnswer gives each keyword one variant: its hashtag (spaces as
// underscores).
func keywordsAnswer(req provider.Request) string {
	var kws []struct {
		ID, Keyword, Language string
	}
	start, end := strings.Index(req.User, "<keywords>"), strings.LastIndex(req.User, "</keywords>")
	if start >= 0 && end > start {
		_ = json.Unmarshal([]byte(strings.TrimSpace(req.User[start+len("<keywords>"):end])), &kws)
	}
	out := []map[string]any{}
	for _, k := range kws {
		lang := k.Language
		if lang != "ar" && lang != "ar-Latn" && lang != "ckb" && lang != "kmr" && lang != "en" {
			lang = "ar"
		}
		v := map[string]any{"spelling": "#" + strings.ReplaceAll(k.Keyword, " ", "_"), "language": lang, "kind": "hashtag",
			"ambiguous": false, "confidence": 90}
		out = append(out, map[string]any{"id": k.ID, "variants": []map[string]any{v}})
	}
	b, _ := json.Marshal(map[string]any{"keywords": out})
	return string(b)
}

// entityCurationAnswer approves every candidate whose name has a Latin
// letter (id from the name), merges "اسيا سيل" into asiacell, and rejects
// the rest (as a private person would be). "وزارة النفط" is new to it as the
// Iraqi Ministry of Oil, unless it is shown the ministry-of-oil.
func entityCurationAnswer(req provider.Request) string {
	var cands []struct {
		Key, Name, Type string
		Similar         []string `json:"similar_entities"`
	}
	start, end := strings.Index(req.User, "<candidates>"), strings.LastIndex(req.User, "</candidates>")
	if start >= 0 && end > start {
		_ = json.Unmarshal([]byte(strings.TrimSpace(req.User[start+len("<candidates>"):end])), &cands)
	}
	ds := []map[string]any{}
	for _, c := range cands {
		d := map[string]any{"key": c.Key, "action": "reject", "into": "", "id": "", "name": "", "name_ar": "", "type": "other", "public_figure": false}
		switch {
		case strings.Contains(c.Name, "اسيا"):
			d["action"], d["into"] = "merge", "asiacell"
		case c.Name == "وزارة النفط" && slices.ContainsFunc(c.Similar, func(s string) bool { return strings.HasPrefix(s, "ministry-of-oil:") }):
			d["action"], d["into"], d["name_ar"] = "merge", "ministry-of-oil", c.Name
		case c.Name == "وزارة النفط":
			d["action"], d["id"], d["name"], d["name_ar"], d["type"] = "approve", "iraqi-ministry-of-oil", "Iraqi Ministry of Oil", c.Name, c.Type
		case isLatin(textnorm.Normalize(c.Name)):
			d["action"], d["id"], d["name"], d["type"] = "approve", strings.ReplaceAll(strings.ToLower(c.Name), " ", "-"), c.Name, c.Type
			d["public_figure"] = c.Type == "person_public"
		}
		ds = append(ds, d)
	}
	b, _ := json.Marshal(map[string]any{"decisions": ds})
	return string(b)
}

// wantsKeywords reports whether the request's schema asks for "kw" (the
// post route).
func wantsKeywords(schema map[string]any) bool {
	b, _ := json.Marshal(schema)
	return strings.Contains(string(b), `"kw":`)
}

// asksNames reports whether the request's schema asks for names at all.
func asksNames(schema map[string]any) bool {
	b, _ := json.Marshal(schema)
	return strings.Contains(string(b), `"ents":`)
}

// asksNamed reports whether the request's schema asks about each name of a
// post's text.
func asksNamed(schema map[string]any) bool {
	b, _ := json.Marshal(schema)
	return strings.Contains(string(b), `"named":`)
}

func contains(norm string, words []string) bool {
	for _, w := range words {
		if strings.Contains(norm, textnorm.Normalize(w)) {
			return true
		}
	}
	return false
}

func isLatin(s string) bool {
	for _, r := range s {
		if r >= 0x0600 && r <= 0x06FF {
			return false
		}
	}
	return true
}

// SubmitBatch stores the requests; the batch is done at once.
func (p *Provider) SubmitBatch(_ context.Context, reqs []provider.Request) (string, error) {
	if p.Submitting != nil {
		if err := p.Submitting(0, len(reqs)); err != nil {
			return "", err
		}
	}
	return p.take(reqs), nil
}

func (p *Provider) take(reqs []provider.Request) string {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.seq++
	id := fmt.Sprintf("fakebatch_%d", p.seq)
	p.batches[id] = append([]provider.Request(nil), reqs...)
	return id
}

// NewBatchFile starts a batch in a file; it is done as soon as it is sent.
func (p *Provider) NewBatchFile(dir string) (*provider.BatchFile, error) {
	return provider.NewBatchFile(dir, "[", "]",
		func(req provider.Request) ([]byte, error) { return json.Marshal(req) },
		func(_ context.Context, body io.Reader, size int64, requests int) (string, error) {
			if p.Submitting != nil {
				if err := p.Submitting(size, requests); err != nil {
					return "", err
				}
			}
			var reqs []provider.Request
			if err := json.NewDecoder(body).Decode(&reqs); err != nil {
				return "", fmt.Errorf("fake: batch file: %w", err)
			}
			return p.take(reqs), nil
		})
}

// BatchDone is true for known batches, unless Unfinished says otherwise.
func (p *Provider) BatchDone(_ context.Context, id string) (bool, error) {
	p.mu.Lock()
	defer p.mu.Unlock()
	if _, ok := p.batches[id]; !ok {
		return false, fmt.Errorf("fake: unknown batch %s", id)
	}
	if p.Unfinished != nil && p.Unfinished(id) {
		return false, nil
	}
	return true, nil
}

// BatchStatus reports a known batch as ended, every request succeeded.
func (p *Provider) BatchStatus(_ context.Context, id string) (provider.BatchStatus, error) {
	p.mu.Lock()
	defer p.mu.Unlock()
	reqs, ok := p.batches[id]
	if !ok {
		return provider.BatchStatus{}, fmt.Errorf("fake: unknown batch %s", id)
	}
	return provider.BatchStatus{Status: "ended", Succeeded: int64(len(reqs))}, nil
}

// BatchResults answers every request of the batch.
func (p *Provider) BatchResults(ctx context.Context, id string) ([]provider.BatchResult, error) {
	p.mu.Lock()
	reqs, ok := p.batches[id]
	p.mu.Unlock()
	if !ok {
		return nil, fmt.Errorf("fake: unknown batch %s", id)
	}
	if p.Collecting != nil {
		if err := p.Collecting(ctx); err != nil {
			return nil, err
		}
	}
	out := make([]provider.BatchResult, 0, len(reqs))
	for _, r := range reqs {
		resp, err := p.Complete(ctx, r)
		out = append(out, provider.BatchResult{ID: r.ID, Response: resp, Err: err})
	}
	return out, nil
}

// Transcribe returns a fixed transcript.
func (p *Provider) Transcribe(ctx context.Context, audio []byte, filename, language string) (string, error) {
	text, _, err := p.TranscribePiece(ctx, audio, filename, language, 0)
	return text, err
}

// TranscribePiece returns the same for each piece.
func (p *Provider) TranscribePiece(ctx context.Context, audio []byte, filename, _ string, maxTokens int) (string, bool, error) {
	if p.Transcribing != nil {
		if err := p.Transcribing(ctx); err != nil {
			return "", false, err
		}
	}
	if p.Hear != nil {
		return p.Hear(audio, filename, maxTokens)
	}
	if p.Speech != "" {
		return p.Speech, false, nil
	}
	return fmt.Sprintf("نص تجريبي (%d bytes)", len(audio)), false, nil
}
