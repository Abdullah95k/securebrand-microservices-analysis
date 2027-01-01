package eval

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"slices"
	"strings"
	"time"

	"github.com/abdullah95k/securebrand-microservices-analysis/internal/core"
	"github.com/abdullah95k/securebrand-microservices-analysis/internal/prompt"
	"github.com/abdullah95k/securebrand-microservices-analysis/internal/provider"
	"github.com/abdullah95k/securebrand-microservices-analysis/internal/textnorm"
)

var yesNo = []string{"yes", "no"}

// Heads are the labels a comment classifier may give, with the values of
// each. They are the analysis's own (internal/prompt).
var Heads = map[string][]string{
	"sentiment": prompt.Sentiments,
	"intent":    prompt.Intents,
	"emotion":   prompt.Emotions,
	"toxicity":  prompt.Toxicities,
	"lang":      prompt.Langs,
	"dialect":   prompt.Dialects,
	"sarcasm":   yesNo,
	"hate":      yesNo,
	"spam":      yesNo,
	"urgent":    yesNo,
}

// Classifier calls a comment classifier server of our own:
//
//	POST /v1/classify  {"texts": ["...", "..."]}
//	200                {"items": [{"sentiment": {"label": "negative", "score": 0.93}, "spam": {"label": "no", "score": 0.99}}, ...]}
//
// One item per text, in order, each with the same heads (Heads); score is
// the server's confidence in the label, 0 to 1. "posts" may come with the
// texts, as many: what each text was written under ("" for nothing).
type Classifier struct {
	URL  string
	HTTP *http.Client
}

type headAnswer struct {
	Label string  `json:"label"`
	Score float64 `json:"score"`
}

// Classify labels texts and says which heads the server has.
func (c *Classifier) Classify(ctx context.Context, texts []string) ([]core.Result, []string, error) {
	return c.ClassifyUnder(ctx, texts, nil)
}

// ClassifyUnder labels texts that the server reads together with what each
// was written under. Without posts it is Classify.
func (c *Classifier) ClassifyUnder(ctx context.Context, texts, posts []string) ([]core.Result, []string, error) {
	in := map[string]any{"texts": texts}
	if posts != nil {
		in["posts"] = posts
	}
	body, err := json.Marshal(in)
	if err != nil {
		return nil, nil, err
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, strings.TrimRight(c.URL, "/")+"/v1/classify", bytes.NewReader(body))
	if err != nil {
		return nil, nil, err
	}
	req.Header.Set("Content-Type", "application/json")
	hc := c.HTTP
	if hc == nil {
		hc = http.DefaultClient
	}
	resp, err := hc.Do(req)
	if err != nil {
		return nil, nil, fmt.Errorf("classify: %w", err)
	}
	defer func() { _ = resp.Body.Close() }()
	b, err := io.ReadAll(io.LimitReader(resp.Body, 32<<20))
	if err != nil {
		return nil, nil, fmt.Errorf("classify: %w", err)
	}
	if resp.StatusCode != http.StatusOK {
		// The status alone: an answer may repeat the texts.
		return nil, nil, fmt.Errorf("classify: status %d", resp.StatusCode)
	}
	var out struct {
		Items []map[string]headAnswer `json:"items"`
	}
	if err := json.Unmarshal(b, &out); err != nil {
		return nil, nil, fmt.Errorf("classify: answer: %w", err)
	}
	if len(out.Items) != len(texts) || len(texts) == 0 {
		return nil, nil, fmt.Errorf("classify: %d answers for %d texts", len(out.Items), len(texts))
	}
	heads := sortedKeys(out.Items[0])
	if len(heads) == 0 {
		return nil, nil, fmt.Errorf("classify: an answer without labels")
	}
	res := make([]core.Result, len(texts))
	for i, it := range out.Items {
		if len(it) != len(heads) {
			return nil, nil, fmt.Errorf("classify: answer %d has other labels than the first", i)
		}
		res[i] = core.Result{Toxicity: "none"}
		for _, h := range heads {
			a, ok := it[h]
			values, known := Heads[h]
			if !ok || !known {
				return nil, nil, fmt.Errorf("classify: answer %d: label %q is unknown, or missing", i, h)
			}
			if !slices.Contains(values, a.Label) || a.Score < 0 || a.Score > 1 {
				return nil, nil, fmt.Errorf("classify: answer %d: %s %q (score %v) isn't one of %v", i, h, a.Label, a.Score, values)
			}
			setHead(&res[i], h, a)
		}
	}
	return res, heads, nil
}

func setHead(r *core.Result, head string, a headAnswer) {
	switch head {
	case "sentiment":
		// Confidence is the sentiment's, as for the AI models (calibrate).
		r.Sentiment, r.Confidence = a.Label, a.Score
	case "intent":
		r.Intent = a.Label
	case "emotion":
		r.Emotion = a.Label
	case "toxicity":
		r.Toxicity = a.Label
	case "lang":
		r.Lang = a.Label
	case "dialect":
		r.Dialect = a.Label
	case "sarcasm":
		r.Sarcasm = a.Label == "yes"
	case "hate":
		r.Hate = a.Label == "yes"
	case "spam":
		r.Spam = a.Label == "yes"
	case "urgent":
		r.Urgent = a.Label == "yes"
	}
}

// RunClassifier labels the comments of items with a classifier and writes
// one Request record per request, as Run does, so the same report compares
// it with the AI models on the same labels. Posts and images are left out.
func RunClassifier(ctx context.Context, c *Classifier, items []Item, cfg RunConfig, out *json.Encoder) error {
	var comments []Item
	for _, it := range items {
		if it.Kind == core.KindComment || it.Kind == core.KindReply {
			comments = append(comments, it)
		}
	}
	size := max(cfg.GroupSize, 1)
	for start := 0; start < len(comments); start += size {
		chunk := comments[start:min(start+size, len(comments))]
		texts := make([]string, len(chunk))
		for i, it := range chunk {
			texts[i] = it.Text
			if cfg.MaskPII {
				texts[i] = textnorm.MaskPII(it.Text)
			}
		}
		began := time.Now()
		res, heads, err := c.Classify(ctx, texts)
		rec := Request{Provider: cfg.Provider, Model: cfg.Model, Lane: "realtime", GroupSize: cfg.GroupSize,
			LatencyMS: time.Since(began).Milliseconds(), Usage: provider.Usage{}, Fields: heads}
		if err != nil {
			if ctx.Err() != nil {
				return ctx.Err()
			}
			rec.Error = err.Error()
		}
		for i, it := range chunk {
			p := Prediction{ID: it.ID, Missing: err != nil}
			if err == nil {
				p.Result = &res[i]
			}
			rec.Items = append(rec.Items, p)
		}
		if err := out.Encode(rec); err != nil {
			return err
		}
	}
	return nil
}
