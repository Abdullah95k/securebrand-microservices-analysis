package eval

import (
	"testing"

	"github.com/abdullah95k/securebrand-microservices-analysis/internal/core"
)

func TestResume(t *testing.T) {
	cfg := RunConfig{Provider: "own", Model: "m", GroupSize: 2}
	ok := func(id string) Prediction { return Prediction{ID: id, Result: &core.Result{Sentiment: "negative"}} }
	lost := func(id string) Prediction { return Prediction{ID: id, Missing: true} }
	reqs := []Request{
		{Provider: "own", Model: "m", GroupSize: 2, Items: []Prediction{ok("1"), lost("2")}},
		{Provider: "own", Model: "m", GroupSize: 2, Error: "connection refused", Items: []Prediction{lost("2"), lost("3")}},
		{Provider: "own", Model: "m", GroupSize: 2, Refused: true, Items: []Prediction{lost("4")}},
		{Provider: "own", Model: "m", GroupSize: 1, Items: []Prediction{{ID: "img", Media: &core.MediaResult{}}}},
		{Provider: "own", Model: "other", GroupSize: 2, Items: []Prediction{ok("5")}},
	}
	items := []Item{{ID: "1"}, {ID: "2"}, {ID: "3"}, {ID: "4"}, {ID: "5"}, {ID: "img"}}
	left := Unanswered(items, reqs, cfg)
	if len(left) != 3 || left[0].ID != "2" || left[1].ID != "3" || left[2].ID != "5" {
		t.Errorf("left %+v", left)
	}

	// The second try: 2 and 3 are answered, so the failed request is dropped.
	mine := append([]Request{}, reqs[:4]...)
	if got := withoutRetried(mine); len(got) != 4 {
		t.Errorf("dropped a failed request that wasn't sent again: %d left", len(got))
	}
	mine = append(mine, Request{Provider: "own", Model: "m", GroupSize: 2, Items: []Prediction{ok("2"), ok("3")}})
	if got := withoutRetried(mine); len(got) != 4 || got[1].Error != "" {
		t.Errorf("after the second try: %+v", got)
	}
}
