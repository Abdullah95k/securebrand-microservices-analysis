package prompt

import (
	"fmt"
	"slices"
	"testing"

	"github.com/abdullah95k/securebrand-microservices-analysis/internal/core"
	"github.com/abdullah95k/securebrand-microservices-analysis/internal/entities"
)

// Of more names than are kept, a client's stay first, then the others of our
// list, and what is cut is counted.
func TestTooManyNames(t *testing.T) {
	reg := entities.New([]entities.Entity{{ID: "client", Name: "Client", Type: "brand", Tracked: true}, {ID: "known", Name: "Known", Type: "brand"}}, nil, nil)
	var in []entityOut
	for i := range MaxEntities + 3 {
		in = append(in, entityOut{Name: fmt.Sprintf("New %d", i), Type: "brand", Sent: core.SentimentNeutral})
	}
	in = slices.Insert(in, MaxEntities, entityOut{Name: "known", ID: "known", Type: "brand", Sent: core.SentimentNeutral})
	in = append(in, entityOut{Name: "client", ID: "client", Type: "brand", Sent: core.SentimentNegative}, entityOut{Name: "New 0", Type: "brand"})
	names := func(es []core.Entity) (out []string) {
		for _, e := range es {
			out = append(out, e.Name)
		}
		return out
	}
	var p Problems
	out, _ := Entities(in, reg, 0, &p)
	want := []string{"Known", "Client"}
	for i := MaxEntities - 3; i >= 0; i-- {
		want = slices.Insert(want, 0, fmt.Sprintf("New %d", i))
	}
	if got := names(out); !slices.Equal(got, want) {
		t.Errorf("kept %v, want %v", got, want)
	}
	if p.CutNames != 5 || p.CutListed != 0 {
		t.Errorf("counted %d cut, %d of our list", p.CutNames, p.CutListed)
	}

	// With more of our list than are kept, the client's stays.
	var ents []entities.Entity
	in = nil
	for i := range MaxEntities + 2 {
		id := fmt.Sprintf("e%d", i)
		ents = append(ents, entities.Entity{ID: id, Name: id, Type: "brand", Tracked: i == MaxEntities+1})
		in = append(in, entityOut{Name: id, ID: id, Type: "brand", Sent: core.SentimentNeutral})
	}
	p = Problems{}
	out, _ = Entities(in, entities.New(ents, nil, nil), 0, &p)
	if got := names(out); len(got) != MaxEntities || got[MaxEntities-1] != fmt.Sprintf("e%d", MaxEntities+1) || got[0] != "e0" {
		t.Errorf("kept %v", got)
	}
	if p.CutNames != 2 || p.CutListed != 2 {
		t.Errorf("counted %d cut, %d of our list", p.CutNames, p.CutListed)
	}

	// As many as are kept: nothing is cut.
	p = Problems{}
	if out, _ = Entities(in[:MaxEntities], nil, 0, &p); len(out) != MaxEntities || p.CutNames != 0 {
		t.Errorf("%d names, %d cut", len(out), p.CutNames)
	}
}
