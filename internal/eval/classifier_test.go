package eval

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

// classifierServer answers every text with the same item, and keeps what
// it was sent.
func classifierServer(t *testing.T, item string, got *[]string) *Classifier {
	t.Helper()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var in struct {
			Texts []string `json:"texts"`
		}
		if err := json.NewDecoder(r.Body).Decode(&in); err != nil || r.URL.Path != "/v1/classify" {
			t.Errorf("%s: %v", r.URL.Path, err)
		}
		*got = append(*got, in.Texts...)
		_, _ = io.WriteString(w, `{"items":[`+strings.TrimSuffix(strings.Repeat(item+",", len(in.Texts)), ",")+`]}`)
	}))
	t.Cleanup(srv.Close)
	return &Classifier{URL: srv.URL + "/"}
}

func TestClassifyYesNo(t *testing.T) {
	var sent []string
	for _, hate := range []bool{true, false} {
		label := map[bool]string{true: "yes", false: "no"}[hate]
		res, heads, err := classifierServer(t, `{"hate":{"label":"`+label+`","score":0.9},"sarcasm":{"label":"yes","score":0.6}}`, &sent).Classify(context.Background(), []string{"نص"})
		if err != nil || len(heads) != 2 || res[0].Hate != hate || !res[0].Sarcasm || res[0].Spam {
			t.Errorf("%s: %+v, %v, %v", label, res, heads, err)
		}
	}
}

func TestRunClassifier(t *testing.T) {
	var sent []string
	c := classifierServer(t, `{"sentiment":{"label":"negative","score":0.9},"spam":{"label":"no","score":0.8}}`, &sent)
	items := []Item{
		{ID: "1", Kind: "comment", Text: "الخدمة تعبانة 07701234567", Label: &Label{Sentiment: "negative", Intent: "complaint"}},
		{ID: "2", Kind: "reply", Text: "صح", Label: &Label{Sentiment: "positive"}},
		{ID: "3", Kind: "comment", Text: "ممتاز", Label: &Label{Sentiment: "negative", Spam: true}},
		{ID: "4", Kind: "post", Text: "منشور", Label: &Label{Sentiment: "neutral"}},
	}
	var b bytes.Buffer
	cfg := RunConfig{Provider: "classifier", Model: "camelbert-test", GroupSize: 2, MaskPII: true}
	if err := RunClassifier(context.Background(), c, items, cfg, json.NewEncoder(&b)); err != nil {
		t.Fatal(err)
	}
	if len(sent) != 3 || strings.Contains(strings.Join(sent, " "), "0770") {
		t.Errorf("sent %q: want the 3 comments, without the phone number", sent)
	}
	reqs, err := DecodeRequests(&b)
	if err != nil || len(reqs) != 2 {
		t.Fatalf("%d requests, %v", len(reqs), err)
	}
	s := Score(items, reqs)[0]
	if s.Items != 3 || !near(s.Coverage, 1) || !near(s.Spam.R, 0) || !near(s.SentF1, 0.4) {
		t.Errorf("scores %+v", s)
	}
	var rep bytes.Buffer
	WriteReport(&rep, []Scores{s})
	rows := strings.Split(rep.String(), "\n")
	// Sentiment is scored; the labels it doesn't give are dashes, not zeros.
	if !strings.Contains(rows[2], "| 3 | 100.0 | 40.0 (") || strings.Count(rows[2], "| – ") != 9 {
		t.Errorf("first table: %s", rows[2])
	}
	if !strings.Contains(rows[6], "| – | – | 0.0 | – | – |") {
		t.Errorf("second table: %s", rows[6])
	}
}

func TestClassifierRefusesBadAnswers(t *testing.T) {
	for _, item := range []string{
		`{}`,
		`{"sentiment":{"label":"angry","score":0.9}}`,
		`{"sentiment":{"label":"negative","score":9}}`,
		`{"spam":{"label":"true","score":0.9}}`,
		`{"mood":{"label":"negative","score":0.9}}`,
	} {
		var sent []string
		if _, _, err := classifierServer(t, item, &sent).Classify(context.Background(), []string{"نص"}); err == nil {
			t.Errorf("accepted %s", item)
		} else if strings.Contains(err.Error(), "نص") {
			t.Errorf("the error repeats the text: %v", err)
		}
	}
}
