package pipeline_test

import (
	"context"
	"fmt"
	"slices"
	"strings"
	"testing"
	"time"

	"google.golang.org/protobuf/proto"

	"github.com/abdullah95k/securebrand-contracts/conformance"
	analysisv1 "github.com/abdullah95k/securebrand-contracts/gen/go/securebrand/analysis/v1"

	"github.com/abdullah95k/securebrand-microservices-analysis/internal/core"
	"github.com/abdullah95k/securebrand-microservices-analysis/internal/entities"
	"github.com/abdullah95k/securebrand-microservices-analysis/internal/pipeline"
	"github.com/abdullah95k/securebrand-microservices-analysis/internal/textnorm"
	"github.com/abdullah95k/securebrand-microservices-analysis/internal/topics"
)

func namedRegistry() *entities.Registry {
	return entities.New([]entities.Entity{
		{ID: "ministry", Name: "Ministry of Light", NameAR: "وزارة الضياء", Type: "organization"},
		{ID: "singer", Name: "Sami Example", NameAR: "سامي المثال", Type: "person_public"},
		{ID: "zain", Name: "Zain Iraq", NameAR: "زين العراق", Type: "brand", Tracked: true},
	}, nil, nil)
}

// TestNamedOfATaggedPerson: whoever is tagged may only have the name of a public
// person; a tagged brand is the brand.
func TestNamedOfATaggedPerson(t *testing.T) {
	p := &pipeline.Pipeline{}
	p.SetEntities(namedRegistry())
	for text, want := range map[string]string{
		"شكرا [سامي المثال]":               "",
		"شكرا [سامي المثال] سامي المثال":   "singer",
		"سامي المثال":                      "singer",
		"شكرا [زين العراق]":                "zain",
		"[سامي المثال] من وزارة الضياء":    "ministry",
		"سامي [احمد] المثال":               "",
		"[سامي] المثال":                    "",
		"لا احد هنا":                       "",
		"[زين العراق] و[سامي المثال] معا":  "zain",
		"وزارة الضياء وزين العراق واسيا":   "ministry zain",
		"وزارة [الضياء] ليست اسما واحدا ":  "ministry",
		"كلمة واحدة مثل زين او الضياء فقط": "",
	} {
		it := &core.Item{Platform: "facebook"}
		for text != "" {
			before, tag, ok := strings.Cut(text, "[")
			it.Text += before
			if !ok {
				break
			}
			name, rest, _ := strings.Cut(tag, "]")
			it.RemoveSpans = append(it.RemoveSpans, textnorm.Span{Start: len(it.Text), End: len(it.Text) + len(name)})
			it.Text += name
			text = rest
		}
		var got []string
		for _, e := range p.Named(it, "") {
			got = append(got, e.ID)
		}
		if g := strings.Join(got, " "); g != want {
			t.Errorf("%q: %q, want %q", it.Text, g, want)
		}
	}
}

// TestNamedEntitiesPublished (contracts v1.21.0): a result carries the names of
// our list that stand in its text, also when the model gave none, but not the
// name of the page it is on. Sent again with another reason, it still has them,
// and says as before which followed names it has and why it was read.
func TestNamedEntitiesPublished(t *testing.T) {
	e := setup(t, nil)
	e.p.Cfg.Urgent.TrackedEntities = true
	e.s.CommentShare, e.s.CommentTop = 0.5, 3
	ctx := context.Background()
	at := time.Now().UTC().Add(-time.Hour).Truncate(time.Second)
	drawn := ""
	for i := 0; drawn == ""; i++ {
		if id := fmt.Sprintf("fb:comment:%d", i); core.InSample(id, e.s.CommentShare) {
			drawn = id
		}
	}
	it := &core.Item{ContentID: drawn, Platform: "facebook", Kind: core.KindComment, SourceID: "fb:account:1", SourceName: "وزارة الضياء", ThreadID: "fb:post:1",
		ParentID: "fb:post:1", AuthorID: "fb:account:2", AuthorKey: []byte("fb:account:2"), CreatedAt: at, ObservedAt: at, Version: 1, Status: core.StatusVisible,
		Counted: true, Text: "يا وزارة الضياء وين سامي المثال وزين العراق"}
	e.ingest(t, it)                  // drawn: nobody follows a name in it yet,
	e.p.SetEntities(namedRegistry()) // and then somebody does
	read := func() {
		t.Helper()
		if err := e.p.SubmitBatches(ctx); err != nil {
			t.Fatal(err)
		}
		if err := e.p.PollBatches(ctx); err != nil {
			t.Fatal(err)
		}
		if _, err := e.p.RealtimeOnce(ctx); err != nil {
			t.Fatal(err)
		}
	}
	last := func() *analysisv1.ItemAnalysis {
		t.Helper()
		var b []byte
		if err := e.s.DB.QueryRow(ctx, `SELECT payload FROM analysis.outbox WHERE topic = $1 AND key = $2 ORDER BY id DESC LIMIT 1`, topics.AnalysisResult, drawn).Scan(&b); err != nil {
			t.Fatal(err)
		}
		var m analysisv1.ItemAnalysis
		if err := proto.Unmarshal(b, &m); err != nil {
			t.Fatal(err)
		}
		if err := conformance.ItemAnalysis(&m, conformance.Options{}); err != nil {
			t.Error(err)
		}
		return &m
	}
	e.s.Found, e.s.Named = e.p.Found, e.p.Named
	read()
	check := func(when, reason string, m *analysisv1.ItemAnalysis) {
		t.Helper()
		var got []string
		for _, n := range m.GetNamedEntities() {
			got = append(got, n.GetEntityId()+"/"+n.GetName()+"/"+n.GetType())
		}
		if want := []string{"singer/Sami Example/person_public", "zain/Zain Iraq/brand"}; !slices.Equal(got, want) {
			t.Errorf("%s: names %v, want %v", when, got, want)
		}
		if m.GetReadReason() != reason || m.GetRouting() != "tracked_entity" || !slices.Equal(m.GetMatchedEntityIds(), []string{"zain"}) {
			t.Errorf("%s: reason %q, routing %q, followed %v", when, m.GetReadReason(), m.GetRouting(), m.GetMatchedEntityIds())
		}
	}
	first := last()
	check("read", core.ReadSample, first)

	if _, err := e.s.UpsertCommentCounts(ctx, []core.CommentCounts{{ContentID: drawn, PostID: "fb:post:1", Platform: "facebook", Score: 9, ObservedAt: at.Add(time.Minute)}}); err != nil {
		t.Fatal(err)
	}
	run, err := e.s.RankComments(ctx, 3, 1, 10, e.p.Plan)
	if err != nil || run.Resent != 1 {
		t.Fatalf("%+v, %v: want it sent again", run, err)
	}
	again := last()
	check("sent again", core.ReadTop, again)
	if a, b := first.GetProvenance().GetAnalysisVersion(), again.GetProvenance().GetAnalysisVersion(); b <= a {
		t.Errorf("version %d after %d", b, a)
	}
	for i, m := range again.GetEntities() {
		if w := first.GetEntities()[i]; m.GetMatchedBy() != w.GetMatchedBy() || m.GetMatchScore() != w.GetMatchScore() {
			t.Errorf("name %d: found by %s, before by %s", i, m.GetMatchedBy(), w.GetMatchedBy())
		}
	}
}
