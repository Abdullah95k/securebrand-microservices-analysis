package pipeline

import (
	"math"
	"testing"

	"github.com/abdullah95k/securebrand-microservices-analysis/internal/core"
)

func TestMoves(t *testing.T) {
	of := func(mood string) *core.Result { return &core.Result{Sentiment: mood, Topics: []string{"a.b"}} }
	a, b := of("neutral"), of("positive")
	d := Moves([]Reread{
		{1, a, a, b}, // changes
		{1, a, a, a},
		{2, a, b, b}, // as far from the one usual reading as they are from each other
		{3, a, a, b},
	}, FieldMood)
	// The changes are 1, 0, -0.5 and 1: 0.375 on average, off by 0.25, -0.875
	// and 0.625 in the three requests.
	margin := 2 * math.Sqrt((0.25*0.25+0.875*0.875+0.625*0.625)*3/2) / 4
	if d.Texts != 4 || d.Noise != 0.25 || d.Way != 0.625 || math.Abs(d.Margin-margin) > 1e-9 {
		t.Errorf("%+v, margin %v wanted", d, margin)
	}
	if d := Moves([]Reread{{1, a, a, b}}, FieldTopicInCommon); d.Noise != 0 || d.Way != 0 || !math.IsInf(d.Margin, 1) {
		t.Errorf("one request says something about chance: %+v", d)
	}
	if d := Moves(nil, FieldMood); d.Texts != 0 || d.Margin != 0 {
		t.Errorf("%+v of nothing", d)
	}
}
