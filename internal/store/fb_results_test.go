package store

import (
	"context"
	"fmt"
	"maps"
	"strings"
	"testing"
	"time"

	"github.com/abdullah95k/securebrand-contracts/conformance"
	analysisv1 "github.com/abdullah95k/securebrand-contracts/gen/go/securebrand/analysis/v1"

	"github.com/abdullah95k/securebrand-microservices-analysis/internal/config"
	"github.com/abdullah95k/securebrand-microservices-analysis/internal/core"
	"github.com/abdullah95k/securebrand-microservices-analysis/internal/testenv"
	"github.com/abdullah95k/securebrand-microservices-analysis/internal/topics"
)

const (
	fbPhoto   = "6f1c2d3e-0000-5000-8000-000000000001" // in a post of the followed page 9
	fbComment = "6f1c2d3e-0000-5000-8000-000000000002" // in a comment on it
	fbOwnPic  = "6f1c2d3e-0000-5000-8000-000000000003" // the page's own picture
	fbPersons = "6f1c2d3e-0000-5000-8000-000000000004" // a commenter's own picture
	fbNoPost  = "6f1c2d3e-0000-5000-8000-000000000005" // in a post without a number
	fbNoPage  = "6f1c2d3e-0000-5000-8000-000000000006" // of an account without one
)

// fbResultFiles stores a post of page 9 and a comment on it by account 77,
// and finishes the files above, as fbs announces them.
func fbResultFiles(t *testing.T, s *Store) {
	t.Helper()
	ctx := context.Background()
	at := time.Now().UTC().Add(-2 * time.Hour)
	page := core.Account{ID: "fb:account:9", Platform: "facebook", Handle: "page", DisplayName: "The Page"}
	person := core.Account{ID: "fb:account:77", Platform: "facebook", DisplayName: "A Person"}
	post := &core.Item{ContentID: "fb:post:3", Platform: "facebook", Kind: core.KindPost, SourceID: page.ID, SourceName: page.DisplayName,
		AuthorID: page.ID, AuthorKey: []byte(page.ID), AuthorIsSource: true, CreatedAt: at, ObservedAt: at, Text: "عرض جديد",
		Status: core.StatusVisible, Version: 1, Accounts: []core.Account{page}}
	comment := &core.Item{ContentID: "fb:comment:4", Platform: "facebook", Kind: core.KindComment, ThreadID: post.ContentID, ParentID: post.ContentID,
		SourceID: page.ID, SourceName: page.DisplayName, AuthorID: person.ID, AuthorKey: []byte(person.ID), CreatedAt: at, ObservedAt: at,
		Text: "صورة من عندي", Status: core.StatusVisible, Version: 1, Accounts: []core.Account{person}}
	if _, err := s.Ingest(ctx, []*core.Item{post, comment}, plan); err != nil {
		t.Fatal(err)
	}
	for _, j := range []core.MediaJob{
		{MediaID: fbPhoto, OwnerContentID: post.ContentID, SourceID: "fb:page:9", Kind: "photo"},
		{MediaID: fbComment, OwnerContentID: comment.ContentID, SourceID: "fb:page:9", Kind: "comment_photo"},
		{MediaID: fbOwnPic, OwnerContentID: "fb:page:9", SourceID: "fb:page:9", Kind: "profile_pic", Role: "profile_picture"},
		{MediaID: fbPersons, OwnerContentID: "fb:page:77", SourceID: "fb:page:77", Kind: "profile_pic", Role: "profile_picture"},
		{MediaID: fbNoPost, OwnerContentID: "fb:post:0", SourceID: "fb:page:9", Kind: "photo"},
		{MediaID: fbNoPage, OwnerContentID: "fb:post:3", SourceID: "fb:page:0", Kind: "photo"},
	} {
		j.Platform, j.Bucket, j.Key, j.AckFormat = "facebook", "b", j.MediaID, "fb"
		if _, err := s.InsertMediaJobs(ctx, []*core.MediaJob{&j}, "analysis"); err != nil {
			t.Fatal(err)
		}
		if err := s.FinishMedia(ctx, MediaResult{Job: j, OwnerTime: at, Consumer: "analysis",
			Result: core.MediaResult{Description: "صورة", Sentiment: "neutral", Logos: []core.Logo{{ID: "asiacell", Name: "Asiacell", Confidence: 0.9}}},
			Prov: core.Provenance{Provider: "p", Model: "m", PromptVersion: "v", TaxonomyVersion: "t", SchemaVersion: "s", Route: core.RouteImage,
				Lane: "batch", AnalyzedAt: time.Now()}}); err != nil {
			t.Fatal(err)
		}
	}
}

func fbSent(t *testing.T, s *Store) map[string]*analysisv1.MediaAnalysis {
	t.Helper()
	out := map[string]*analysisv1.MediaAnalysis{}
	for _, m := range outboxOf(t, s, topics.AnalysisMedia, func() *analysisv1.MediaAnalysis { return &analysisv1.MediaAnalysis{} }) {
		if err := conformance.MediaAnalysis(m, conformance.Options{}); err != nil {
			t.Errorf("%s: %v", m.GetMediaId(), err)
		}
		if out[m.GetMediaId()] != nil {
			t.Errorf("%s sent twice", m.GetMediaId())
		}
		out[m.GetMediaId()] = m
	}
	return out
}

func checkFBSent(t *testing.T, sent map[string]*analysisv1.MediaAnalysis) {
	t.Helper()
	if len(sent) != 3 {
		t.Fatalf("%d results sent, want the post's, the comment's and the page's own: %v", len(sent), sent)
	}
	for id, owner := range map[string]string{fbPhoto: "fb:post:3", fbComment: "fb:comment:4", fbOwnPic: "fb:account:9"} {
		m := sent["fb:media:"+id]
		if m.GetOwnerId() != owner || m.GetAccountId() != "fb:account:9" || m.GetPlatform() != "fb" || m.GetAccountName() != "The Page" {
			t.Errorf("%s: %+v", id, m)
		}
	}
	if m := sent["fb:media:"+fbComment]; m.GetAuthorId() != "fb:account:77" || m.GetAuthorName() != "A Person" {
		t.Errorf("the comment's picture has author %q %q", m.GetAuthorId(), m.GetAuthorName())
	}
}

var fbOutcomes = map[string]int{FBSent: 3, FBNotFollowed: 1, FBNoOwnerID: 1, FBNoAccountID: 1}

// With publish on, a new result of fbs's own file goes out under the
// contract's IDs, or is left out and counted.
func TestFBResultsPublished(t *testing.T) {
	s := testStore(t)
	s.FBResults = true
	got := map[string]int{}
	s.FBResult = func(o string, n int) { got[o] += n }
	fbResultFiles(t, s)
	checkFBSent(t, fbSent(t, s))
	if !maps.Equal(got, fbOutcomes) {
		t.Errorf("outcomes %v, want %v", got, fbOutcomes)
	}
	// Nothing is left for publish_stored.
	if n, err := s.PublishStoredFB(context.Background(), 100); err != nil || len(n) != 0 {
		t.Errorf("stored ones after that: %v %v", n, err)
	}
}

// Off, nothing goes out; what was stored meanwhile goes out once, in
// batches, however often it runs, and the acknowledgements stay as they were.
func TestFBResultsStored(t *testing.T) {
	s := testStore(t)
	ctx := context.Background()
	fbResultFiles(t, s)
	if n := count(t, s, `SELECT count(*) FROM analysis.outbox WHERE topic = $1`, topics.AnalysisMedia); n != 0 {
		t.Fatalf("%d results sent with the switch off", n)
	}
	acks := count(t, s, `SELECT count(*) FROM analysis.outbox`)
	waiting, err := s.StoredFBWaiting(ctx)
	if err != nil || !maps.Equal(waiting, map[string]int64{"photo": 3, "comment_photo": 1, "profile_pic": 2}) {
		t.Fatalf("waiting %v %v", waiting, err)
	}
	versions := count(t, s, `SELECT sum(version) FROM analysis.media_analyses`)
	got := map[string]int{}
	for i := range 5 {
		n, err := s.PublishStoredFB(ctx, 4)
		if err != nil {
			t.Fatal(err)
		}
		sum := 0
		for o, k := range n {
			got[o] += k
			sum += k
		}
		if want := []int{4, 2, 0, 0, 0}[i]; sum != want {
			t.Errorf("run %d looked at %d, want %d", i+1, sum, want)
		}
	}
	checkFBSent(t, fbSent(t, s))
	if !maps.Equal(got, fbOutcomes) {
		t.Errorf("outcomes %v, want %v", got, fbOutcomes)
	}
	if n := count(t, s, `SELECT sum(version) FROM analysis.media_analyses`); n != versions {
		t.Error("sending changed the versions")
	}
	if n := count(t, s, `SELECT count(*) FROM analysis.outbox`); n != acks+3 {
		t.Errorf("%d records in the outbox, want the %d acknowledgements and 3 results", n, acks)
	}
	if waiting, err = s.StoredFBWaiting(ctx); err != nil || len(waiting) != 0 {
		t.Errorf("still waiting: %v %v", waiting, err)
	}
}

// Applied erasures reach what was sent: the page's own picture's record that
// waits goes, its other files go out again under the replacement, with a
// higher version and without its name. The commenter's erasure sends their
// comment's picture again without them. What was never sent stays unsent.
func TestFBResultsErased(t *testing.T) {
	for _, sent := range []bool{true, false} {
		s := testStore(t)
		testenv.VersionsFromOne(t, s.DB)
		s.ErasureKey, s.ErasureMode, s.FBResults = []byte(strings.Repeat("k", 32)), config.ErasureApply, sent
		ctx := context.Background()
		fbResultFiles(t, s)
		for id, rep := range map[string]string{"fb:account:9": "fb:account:erased:r9", "fb:account:77": "fb:account:erased:r77"} {
			if _, err := s.ErasePersonal(ctx, core.PersonalErasure{EventID: "ev" + id, RequestID: "req" + id, Subject: core.ErasureAccount,
				Platform: "fb", SubjectID: id, ReplacementID: rep, OrderRef: "D-098/1"}, ContractConsumer); err != nil {
				t.Fatal(err)
			}
		}
		got := fbSent(t, s)
		if !sent {
			if len(got) != 0 {
				t.Errorf("an erasure sent results that never went out: %v", got)
			}
			// Sent afterwards, nothing names either account.
			if _, err := s.PublishStoredFB(ctx, 100); err != nil {
				t.Fatal(err)
			}
			got = fbSent(t, s)
		}
		if len(got) != 2 || got["fb:media:"+fbOwnPic] != nil {
			t.Fatalf("sent before %t: after the erasures: %v, want the post's and the comment's picture", sent, got)
		}
		for id, m := range got {
			if m.GetAccountId() != "fb:account:erased:r9" || m.GetAccountName()+m.GetAccountHandle()+m.GetAuthorName() != "" ||
				strings.Contains(m.String(), "fb:account:77") || (sent && m.GetProvenance().GetAnalysisVersion() < 2) {
				t.Errorf("sent before %t: %s: %+v", sent, id, m)
			}
		}
		if m := got["fb:media:"+fbComment]; m.GetAuthorId() != "fb:account:erased:r77" {
			t.Errorf("the comment's picture has author %q", m.GetAuthorId())
		}
	}
}

// TestFBFacesPublished: the faces of fbs's own files go on
// analysis.media_faces.v1 under the contract's IDs, for posts, comments and
// the followed page's own picture; a commenter's own is left out, and so is
// one without a page's number. Those found before publishing was on go once
// they are queued, each once. Their groups count them only once they went
// out. Turned off again, what went out is kept up to date and nothing new
// goes. An erasure takes the page's own picture back.
func TestFBFacesPublished(t *testing.T) {
	s := facesStore(t)
	s.ErasureKey, s.ErasureMode = []byte(strings.Repeat("k", 32)), config.ErasureApply
	ctx := context.Background()
	fbResultFiles(t, s)
	add := func(id string, n int) {
		t.Helper()
		var j core.MediaJob
		if err := s.DB.QueryRow(ctx, `SELECT media_id, owner_content_id, platform, source_id, kind, coalesce(role, '') FROM analysis.media_jobs WHERE media_id = $1`, id).
			Scan(&j.MediaID, &j.OwnerContentID, &j.Platform, &j.SourceID, &j.Kind, &j.Role); err != nil {
			t.Fatal(err)
		}
		testFileN++
		sha := fmt.Sprintf("%064x", testFileN)
		if _, err := s.StoreFaces(ctx, FaceFile{SHA256: sha, Status: FacesChecked, Detector: "d", Embedder: "sface-2021dec", Width: 100, Height: 100, Frames: 1, Found: 1, Kept: 1},
			[]StoredFace{{Box: [4]float32{10, 10, 40, 40}, Score: 0.9, Sharpness: 100, Quality: 0.7, Embedder: "sface-2021dec", Vector: personFace(n, 1), CropKey: sha + "/0.jpg"}}, j); err != nil {
			t.Fatal(err)
		}
	}
	round := func() map[string]*facePub {
		t.Helper()
		if _, err := s.MatchFaces(ctx, testMatch, 100); err != nil {
			t.Fatal(err)
		}
		out := map[string]*facePub{}
		for range 2 { // the groups go again once their files did
			for _, p := range takePubs(t, s, topics.AnalysisMediaFaces, topics.AnalysisFaceGroups) {
				out[p.key] = &p
			}
		}
		return out
	}
	for i, id := range []string{fbPhoto, fbComment, fbOwnPic, fbPersons, fbNoPage} {
		add(id, 20+i)
	}
	media := func(ps map[string]*facePub) (n int) {
		for k := range ps {
			if strings.HasPrefix(k, "fb:media:") || !strings.Contains(k, ":") {
				n++
			}
		}
		return n
	}
	if ps := round(); media(ps) != 0 || len(ps) == 0 {
		t.Fatalf("publishing off: %d media records, %d in all: want 0 and the groups", media(ps), len(ps))
	}
	if n, err := s.StoredFBFacesWaiting(ctx); err != nil || n != 5 {
		t.Fatalf("waiting: %d %v, want 5", n, err)
	}

	s.FBResults = true
	if n, err := s.QueueStoredFBFaces(ctx, 100); err != nil || n != 5 {
		t.Fatalf("queued: %d %v, want 5", n, err)
	}
	if n, err := s.QueueStoredFBFaces(ctx, 100); err != nil || n != 0 {
		t.Fatalf("queued twice: %d %v", n, err)
	}
	ps := round()
	groups := 0
	for k, p := range ps {
		if g, ok := p.msg.(*analysisv1.FaceGroup); ok {
			groups++
			if g.GetMedia() != 1 || g.GetCoverFaceId() == "" {
				t.Fatalf("group %s: %v, want its file counted", k, g)
			}
		}
	}
	if media(ps) != 3 || groups != 3 {
		t.Fatalf("%d media records and %d groups again, want 3 and 3", media(ps), groups)
	}
	first := ps["fb:media:"+fbPhoto].msg.(*analysisv1.MediaFaces).GetVersion()
	for id, owner := range map[string][2]string{fbPhoto: {"fb:post:3", "post"}, fbComment: {"fb:comment:4", "comment"}, fbOwnPic: {"fb:account:9", "account"}} {
		p := ps["fb:media:"+id]
		if p == nil {
			t.Fatalf("%s: no record", id)
		}
		m := p.msg.(*analysisv1.MediaFaces)
		if m.GetMediaId() != "fb:media:"+id || m.GetOwnerId() != owner[0] || m.GetOwnerKind() != owner[1] || m.GetAccountId() != "fb:account:9" ||
			m.GetPlatform() != "fb" || len(m.GetFaces()) != 1 {
			t.Fatalf("%s: %v", id, m)
		}
	}
	left := map[string]string{fbPersons: FBNotFollowed, fbNoPage: FBNoAccountID}
	for id, want := range left {
		var got string
		if err := s.DB.QueryRow(ctx, `SELECT coalesce(fb_result, '') FROM analysis.face_media WHERE media_id = $1`, id).Scan(&got); err != nil || got != want {
			t.Fatalf("%s: %q %v, want %s", id, got, err, want)
		}
	}
	if n, err := s.QueueStoredFBFaces(ctx, 100); err != nil || n != 0 {
		t.Fatalf("looked at, queued again: %d %v", n, err)
	}
	if ps := round(); len(ps) != 0 {
		t.Fatalf("nothing changed: %d records", len(ps))
	}

	// Off again: what went out stays right; a new file stays in.
	s.FBResults = false
	if _, err := s.DB.Exec(ctx, `UPDATE analysis.faces f SET match_score = 0.41 FROM analysis.face_media m WHERE m.sha256 = f.sha256 AND m.media_id = $1`, fbPhoto); err != nil {
		t.Fatal(err)
	}
	add(fbNoPost, 40)
	ps = round()
	if p := ps["fb:media:"+fbPhoto]; p == nil || p.msg == nil || p.msg.(*analysisv1.MediaFaces).GetVersion() <= first || media(ps) != 1 {
		t.Fatalf("off again: %d media records, the photo's %+v: want it alone, at a later version", media(ps), p)
	}

	// The page's erasure: its own picture's record is taken back, its post's
	// file goes again under the replacement.
	const repl = "fb:account:erased:0000000000000000000009"
	if _, err := s.ErasePersonal(ctx, core.PersonalErasure{EventID: "ev-faces", RequestID: "req-faces", Subject: core.ErasureAccount, Platform: "fb",
		SubjectID: "fb:account:9", ReplacementID: repl, OrderRef: "D-098/1"}, ContractConsumer); err != nil {
		t.Fatal(err)
	}
	ps = round()
	if p := ps["fb:media:"+fbOwnPic]; p == nil || p.msg != nil {
		t.Fatalf("the erased page's own picture: %+v, want a tombstone", p)
	}
	if p := ps["fb:media:"+fbPhoto]; p == nil || p.msg == nil || p.msg.(*analysisv1.MediaFaces).GetAccountId() != repl {
		t.Fatalf("the erased page's photo: %+v, want the replacement", p)
	}
}
