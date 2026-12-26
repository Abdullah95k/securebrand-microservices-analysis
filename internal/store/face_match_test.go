package store

import (
	"context"
	"fmt"
	"math"
	"slices"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"

	analysisv1 "github.com/abdullah95k/securebrand-contracts/gen/go/securebrand/analysis/v1"
)

// TestChooseFaceGroup: two near faces in a group and its average at the
// line; one near face, at its own line, for a group of one face or of
// copies of one picture; never a group with another face of the same
// picture. The highest average wins, the others are merge proposals.
func TestChooseFaceGroup(t *testing.T) {
	p := FaceMatchParams{Join: 0.6, JoinOne: 0.7, JoinMean: 0.45}
	nb := []faceNeighbour{{1, 0.9}, {1, 0.8}, {2, 0.7}, {3, 0.6}, {3, 0.3}, {4, 0.95}, {4, 0.9}, {6, 0.65}, {7, 0.66}, {7, 0.65}, {8, 0.99}, {8, 0.98}}
	groups := map[int64]faceGroupInfo{
		1: {Faces: 5, Mean: 0.7},
		2: {Faces: 1, Mean: 0.7},                     // one face: one near face is enough, at 0.7
		3: {Faces: 4, Mean: 0.8},                     // only one near face at 0.6
		4: {Faces: 9, Mean: 0.4},                     // unlike most of its faces: a mixed group, or a chain of look-alikes
		5: {Faces: 1, Mean: 0.99},                    // no near face
		6: {Faces: 1, Mean: 0.65},                    // one face, under its line
		7: {Faces: 4, Mean: 0.65, Copies: true},      // one picture four times: under its line too
		8: {Faces: 3, Mean: 0.98, SamePicture: true}, // holds another face of this picture
	}
	g, others, same := chooseFaceGroup(nb, groups, p)
	if g != 1 || len(others) != 1 || others[0] != 2 || !same {
		t.Fatalf("chose %d, others %v, same picture %v: want 1 (tie on the average, lower number first), others [2], true", g, others, same)
	}
	if g, _, same := chooseFaceGroup([]faceNeighbour{{7, 0.9}, {7, 0.9}}, map[int64]faceGroupInfo{}, p); g != 0 || same {
		t.Fatal("a group that isn't live (merged, empty) chosen")
	}
	if g, _, _ := chooseFaceGroup(nil, groups, p); g != 0 {
		t.Fatal("no neighbours: want a new group")
	}
}

// TestFaceLines: the join lines rise with the faces stored, above 100,000.
func TestFaceLines(t *testing.T) {
	p := FaceMatchParams{Join: 0.62, JoinOne: 0.7, JoinRise: 0.05, JoinMean: 0.45}
	for _, c := range []struct {
		faces     float64
		join, one float32
	}{{-1, 0.62, 0.7}, {5000, 0.62, 0.7}, {100_000, 0.62, 0.7}, {1_000_000, 0.67, 0.75}, {10_000_000, 0.72, 0.8}, {1e30, 1, 1}} {
		got := p.at(c.faces)
		if math.Abs(float64(got.Join-c.join)) > 1e-5 || math.Abs(float64(got.JoinOne-c.one)) > 1e-5 || got.JoinMean != p.JoinMean {
			t.Errorf("%v faces: %+v, want join %v, join_one %v", c.faces, got, c.join, c.one)
		}
	}
}

// personFace is a face of test person p: its own axis, with a little of
// another (k) so no two faces are the same; about 0.99 alike within a
// person, 0 across.
func personFace(p, k int) []float32 {
	v := make([]float32, FaceDims)
	v[p] = 1
	v[64+k%64] = 0.1
	n := float32(math.Sqrt(1.01))
	for i := range v {
		v[i] /= n
	}
	return v
}

// testFileN numbers the test files, so each has its own SHA-256.
var testFileN int

// storePeople stores one file per entry, each with faces of the given
// people, linked to a media item of its own.
func storePeople(t *testing.T, s *Store, files ...[]int) []string {
	t.Helper()
	var shas []string
	for i, people := range files {
		testFileN++
		sha := fmt.Sprintf("%064x", testFileN)
		f := FaceFile{SHA256: sha, Status: FacesChecked, Detector: "yunet-2023mar", Embedder: "sface-2021dec", Width: 100, Height: 100,
			Frames: 1, Found: len(people), Kept: len(people)}
		var faces []StoredFace
		for j, p := range people {
			faces = append(faces, StoredFace{Index: j, Box: [4]float32{1, 2, 3, 4}, Score: 0.9, Sharpness: 100, Quality: 0.5 + float32(j)/10,
				Embedder: "sface-2021dec", Vector: personFace(p, i*3+j), CropKey: fmt.Sprintf("%s/%d.jpg", sha, j)})
		}
		if _, err := s.StoreFaces(context.Background(), f, faces, faceJob(fmt.Sprintf("m%d", testFileN), "fb:post:1", "fb:page:1")); err != nil {
			t.Fatal(err)
		}
		shas = append(shas, sha)
	}
	return shas
}

var testMatch = FaceMatchParams{Link: 0.5, Possible: 0.4, Join: 0.62, JoinOne: 0.7, JoinMean: 0.45, JoinRise: 0.05, Merge: 0.65,
	Neighbours: 10, SingleDays: 90}

// groupOf reads a face's group, match and person by its file and place.
func groupOf(t *testing.T, s *Store, sha string, idx int) (group int64, match string, person *int64) {
	t.Helper()
	if err := s.DB.QueryRow(context.Background(), `SELECT coalesce(group_id, 0), coalesce(match, ''), person_id FROM analysis.faces
		WHERE sha256 = $1 AND idx = $2`, sha, idx).Scan(&group, &match, &person); err != nil {
		t.Fatal(err)
	}
	return group, match, person
}

// TestMatchFaces: faces of one person end in one unknown group, others
// start their own; a face like a known person's reference face is a
// possible match (a proposal), or linked with auto_link; a second round
// finds nothing left.
func TestMatchFaces(t *testing.T) {
	s := facesStore(t)
	ctx := context.Background()
	shas := storePeople(t, s, []int{1, 2}, []int{1}, []int{1}, []int{3})
	if n, _ := s.UnmatchedFaces(ctx); n != 5 {
		t.Fatalf("%d unmatched, want 5", n)
	}
	st, err := s.MatchFaces(ctx, testMatch, 100)
	if err != nil {
		t.Fatal(err)
	}
	if st.Faces != 5 || st.New != 3 || st.Joined != 2 || st.Outcomes[[2]string{"new", "none"}] != 3 || st.Outcomes[[2]string{"joined", "none"}] != 2 {
		t.Fatalf("stats %+v: want 5 faces, 3 new groups, 2 joined", st)
	}
	a, m, _ := groupOf(t, s, shas[0], 0)
	b, _, _ := groupOf(t, s, shas[1], 0)
	c, _, _ := groupOf(t, s, shas[2], 0)
	two, _, _ := groupOf(t, s, shas[0], 1)
	three, _, _ := groupOf(t, s, shas[3], 0)
	if a == 0 || a != b || a != c || m != FaceUnknown || two == a || three == a || three == two {
		t.Fatalf("groups %d %d %d (person 1), %d (2), %d (3), match %q", a, b, c, two, three, m)
	}
	var faces int
	var cover int64
	var hasCentre bool
	if err := s.DB.QueryRow(ctx, `SELECT faces, cover_face_id, centre IS NOT NULL FROM analysis.face_groups WHERE group_id = $1`, a).
		Scan(&faces, &cover, &hasCentre); err != nil || faces != 3 || !hasCentre || cover == 0 {
		t.Fatalf("group %d: %d faces, cover %d, centre %v (%v)", a, faces, cover, hasCentre, err)
	}
	if st, err := s.MatchFaces(ctx, testMatch, 100); err != nil || st.Faces != 0 {
		t.Fatalf("second round %+v %v", st, err)
	}

	// A known person, with person 2's face as a reference.
	var pid int64
	if err := s.DB.QueryRow(ctx, `INSERT INTO analysis.persons (person_id, name) VALUES (7, 'Person Two') RETURNING person_id`).Scan(&pid); err != nil {
		t.Fatal(err)
	}
	if _, err := s.DB.Exec(ctx, `UPDATE analysis.faces SET reference = true, person_id = $1 WHERE sha256 = $2 AND idx = 1`, pid, shas[0]); err != nil {
		t.Fatal(err)
	}
	more := storePeople(t, s, []int{2})
	st, err = s.MatchFaces(ctx, testMatch, 100)
	if err != nil || st.Possible != 1 || st.Linked != 0 || st.Joined != 1 {
		t.Fatalf("possible: %+v %v", st, err)
	}
	g, m, p := groupOf(t, s, more[0], 0)
	if m != FacePossible || p != nil || g != two {
		t.Fatalf("person 2's new face: %q, person %v, group %d: want possible, none, group %d", m, p, g, two)
	}
	var proposals int
	_ = s.DB.QueryRow(ctx, `SELECT count(*) FROM analysis.face_proposals WHERE kind = 'possible_match' AND person_id = $1 AND state = 'open'`, pid).Scan(&proposals)
	if proposals != 1 {
		t.Fatalf("%d possible-match proposals, want 1", proposals)
	}
	auto := testMatch
	auto.AutoLink = true
	more = storePeople(t, s, []int{2, 2})
	if st, err = s.MatchFaces(ctx, auto, 100); err != nil || st.Linked != 2 {
		t.Fatalf("auto_link: %+v %v", st, err)
	}
	if _, m, p := groupOf(t, s, more[0], 0); m != FaceLinked || p == nil || *p != pid {
		t.Fatalf("with auto_link: %q, person %v", m, p)
	}
}

// faceLike is a face this alike to person p's own axis, and to nobody
// else: k is an axis of its own.
func faceLike(p, k int, alike float64) []float32 {
	v := make([]float32, FaceDims)
	v[p], v[k] = float32(alike), float32(math.Sqrt(1-alike*alike))
	return v
}

// storeVectors stores one picture with these faces.
func storeVectors(t *testing.T, s *Store, vs ...[]float32) string {
	t.Helper()
	testFileN++
	sha := fmt.Sprintf("%064x", testFileN)
	f := FaceFile{SHA256: sha, Status: FacesChecked, Detector: "yunet-2023mar", Embedder: "sface-2021dec", Width: 100, Height: 100,
		Frames: 1, Found: len(vs), Kept: len(vs)}
	var faces []StoredFace
	for j, v := range vs {
		faces = append(faces, StoredFace{Index: j, Box: [4]float32{1, 2, 3, 4}, Score: 0.9, Sharpness: 100, Quality: 0.5,
			Embedder: "sface-2021dec", Vector: v, CropKey: fmt.Sprintf("%s/%d.jpg", sha, j)})
	}
	if _, err := s.StoreFaces(context.Background(), f, faces, faceJob(fmt.Sprintf("m%d", testFileN), "fb:post:1", "fb:page:1")); err != nil {
		t.Fatal(err)
	}
	return sha
}

// TestMatchFacesOfOnePicture: two faces of one picture never share a
// group, however alike, and their groups are never proposed for a merge.
func TestMatchFacesOfOnePicture(t *testing.T) {
	s := facesStore(t)
	ctx := context.Background()
	first := storePeople(t, s, []int{1}, []int{1}, []int{1})
	if st, err := s.MatchFaces(ctx, testMatch, 100); err != nil || st.New != 1 || st.Joined != 2 {
		t.Fatalf("%+v %v", st, err)
	}
	twice := storePeople(t, s, []int{1, 1}) // a collage, or a wrong likeness
	st, err := s.MatchFaces(ctx, testMatch, 100)
	if err != nil || st.Joined != 1 || st.New != 1 || st.SamePicture != 1 || st.MergeProposals != 0 {
		t.Fatalf("two alike faces of one picture: %+v %v, want one joined, one apart", st, err)
	}
	g, _, _ := groupOf(t, s, first[0], 0)
	a, _, _ := groupOf(t, s, twice[0], 0)
	b, _, _ := groupOf(t, s, twice[0], 1)
	if a != g || b == g {
		t.Fatalf("groups %d and %d, want %d and another", a, b, g)
	}
	if st, err := s.ProposeFaces(ctx, testMatch); err != nil || st.Merge != 0 {
		t.Fatalf("%+v %v: want no merge of two people of one picture", st, err)
	}
	// The other one's group may take the next picture's face as well.
	if n := count(t, s, `SELECT count(*) FROM (SELECT 1 FROM analysis.faces GROUP BY sha256, frame_ms, group_id HAVING count(*) > 1) x`); n != 0 {
		t.Fatalf("%d pictures with two faces in one group", n)
	}
}

// TestMixedGroupTakesNobody: a face near two faces of a group of many
// people, and as close to its centre as everybody is, starts its own
// group: what counts is its average likeness to all of them.
func TestMixedGroupTakesNobody(t *testing.T) {
	s := facesStore(t)
	ctx := context.Background()
	// A group of 20 people, 0.3 alike, as the old rule made them: made by
	// hand here, no rule would.
	var ids []int64
	for p := 1; p <= 20; p++ {
		sha := storeVectors(t, s, faceLike(0, p, math.Sqrt(0.3)))
		ids = append(ids, faceID(t, s, sha))
	}
	apart := testMatch
	apart.Join, apart.JoinOne = 0.999, 0.999
	if st, err := s.MatchFaces(ctx, apart, 100); err != nil || st.New != 20 {
		t.Fatalf("%+v %v", st, err)
	}
	g := int64(count(t, s, `SELECT min(group_id) FROM analysis.face_groups`))
	if err := pgx.BeginFunc(ctx, s.DB, func(tx pgx.Tx) error {
		if _, err := tx.Exec(ctx, `UPDATE analysis.faces SET group_id = $2 WHERE face_id = ANY($1)`, ids, g); err != nil {
			return err
		}
		return refreshFaceGroups(ctx, tx, []int64{g})
	}); err != nil {
		t.Fatal(err)
	}
	// Two more photos of person 1 (0.8 alike to the first), which start
	// their own group, and a third, which joins them.
	one := faceLike(0, 1, math.Sqrt(0.3))
	near := func(k int) []float32 {
		v := make([]float32, FaceDims)
		for i := range v {
			v[i] = one[i] * 0.9
		}
		v[k] = float32(math.Sqrt(1 - 0.81))
		return v
	}
	var centre float64
	if err := s.DB.QueryRow(ctx, `SELECT 1 - (centre <=> $2::halfvec) FROM analysis.face_groups WHERE group_id = $1`, g, VectorLiteral(near(70))).
		Scan(&centre); err != nil || centre < 0.45 {
		t.Fatalf("%.2f alike to the centre (%v): the old rule would not take it", centre, err)
	}
	shas := []string{storeVectors(t, s, near(70)), storeVectors(t, s, near(71)), storeVectors(t, s, near(72))}
	if st, err := s.MatchFaces(ctx, testMatch, 100); err != nil || st.New != 1 || st.Joined != 2 {
		t.Fatalf("%+v %v, want one new group of three", st, err)
	}
	for _, sha := range shas {
		if got, _, _ := groupOf(t, s, sha, 0); got == g {
			t.Fatal("the mixed group took one more")
		}
	}
}

// TestCopiesCountOnce: a group of copies of one picture takes a face only
// at the line of a one-face group, and is proposed for a merge with
// another such group only there.
func TestCopiesCountOnce(t *testing.T) {
	s := facesStore(t)
	ctx := context.Background()
	for range 3 {
		storeVectors(t, s, faceLike(0, 1, 1))
	}
	if st, err := s.MatchFaces(ctx, testMatch, 100); err != nil || st.New != 1 || st.Joined != 2 {
		t.Fatalf("copies: %+v %v, want one group", st, err)
	}
	for range 2 {
		storeVectors(t, s, faceLike(0, 2, 0.68)) // near all three, but they are one picture
	}
	if st, err := s.MatchFaces(ctx, testMatch, 100); err != nil || st.New != 1 || st.Joined != 1 {
		t.Fatalf("under join_one: %+v %v, want a group of their own", st, err)
	}
	if st, err := s.ProposeFaces(ctx, testMatch); err != nil || st.Merge != 0 {
		t.Fatalf("under join_one: %+v %v, want no merge proposed", st, err)
	}
	storeVectors(t, s, faceLike(0, 3, 0.75))
	if st, err := s.MatchFaces(ctx, testMatch, 100); err != nil || st.New != 0 || st.Joined != 1 {
		t.Fatalf("at join_one: %+v %v, want it to join", st, err)
	}
}

// TestProposeFaces: groups whose centres are alike are proposed for a
// merge (once), a group like a known person for a possible match, and old
// one-face groups leave the search index, yet a new face still finds one
// by its centre, and its old face is searched again.
func TestProposeFaces(t *testing.T) {
	s := facesStore(t)
	ctx := context.Background()
	strict := testMatch
	strict.Join, strict.JoinOne = 0.999, 0.999 // every face starts its own group
	shas := storePeople(t, s, []int{1}, []int{1}, []int{5})
	if st, err := s.MatchFaces(ctx, strict, 100); err != nil || st.New != 3 {
		t.Fatalf("%+v %v", st, err)
	}
	var pid int64
	if err := s.DB.QueryRow(ctx, `INSERT INTO analysis.persons (person_id, name) VALUES (7, 'Person Five') RETURNING person_id`).Scan(&pid); err != nil {
		t.Fatal(err)
	}
	// Person five's reference face, kept out of the groups' way.
	ref := storePeople(t, s, []int{5})
	if _, err := s.DB.Exec(ctx, `UPDATE analysis.faces SET reference = true, person_id = $1, match = 'linked' WHERE sha256 = $2`, pid, ref[0]); err != nil {
		t.Fatal(err)
	}
	st, err := s.ProposeFaces(ctx, testMatch)
	if err != nil || st.Groups != 3 || st.Merge != 1 || st.Possible != 1 {
		t.Fatalf("proposals %+v %v: want 3 groups looked at, 1 merge, 1 possible match", st, err)
	}
	g1, _, _ := groupOf(t, s, shas[0], 0)
	g2, _, _ := groupOf(t, s, shas[1], 0)
	var kind string
	if err := s.DB.QueryRow(ctx, `SELECT kind FROM analysis.face_proposals WHERE group_id = $1 AND other_group_id = $2 AND state = 'open'`,
		min(g1, g2), max(g1, g2)).Scan(&kind); err != nil || kind != "merge" {
		t.Fatalf("merge proposal %q %v", kind, err)
	}
	if st, err := s.ProposeFaces(ctx, strict); err != nil || st.Groups != 0 {
		t.Fatalf("again with nothing changed: %+v %v", st, err)
	}
	// Old one-face groups leave the index...
	if _, err := s.DB.Exec(ctx, `UPDATE analysis.face_groups SET last_seen_at = now() - interval '100 days' WHERE group_id IN ($1, $2)`, g1, g2); err != nil {
		t.Fatal(err)
	}
	if st, err := s.ProposeFaces(ctx, strict); err != nil || st.Unsearchable != 2 {
		t.Fatalf("old singles: %+v %v: want 2 faces out of the index", st, err)
	}
	// ...but a new face of their person still finds one by its centre,
	// and with two faces the old one is searched again.
	more := storePeople(t, s, []int{1})
	if st, err := s.MatchFaces(ctx, testMatch, 100); err != nil || st.Joined != 1 {
		t.Fatalf("a new face of an old single: %+v %v: want joined", st, err)
	}
	g, _, _ := groupOf(t, s, more[0], 0)
	if g != g1 && g != g2 {
		t.Fatalf("joined group %d, want %d or %d", g, g1, g2)
	}
	if n := count(t, s, `SELECT count(*) FROM analysis.faces WHERE group_id = $1 AND searchable`, g); n != 2 {
		t.Fatalf("%d searchable faces in group %d, want 2", n, g)
	}
}

// TestUndoReopensSuggestions: once the acceptance or the rejection of a
// suggestion is undone, the same suggestion is open again, here and in its
// record, with no trace of the decision; the jobs make no second one, and it
// can be decided again.
func TestUndoReopensSuggestions(t *testing.T) {
	s := facesStore(t)
	ctx := context.Background()
	apart := testMatch
	apart.Join, apart.JoinOne, apart.Merge = 0.999, 0.999, 1.1 // every face its own group, no merges
	shas := storePeople(t, s, []int{1}, []int{1}, []int{5}, []int{5})
	if st, err := s.MatchFaces(ctx, apart, 100); err != nil || st.New != 4 {
		t.Fatalf("%+v %v", st, err)
	}
	var g [4]int64
	for i, sha := range shas {
		g[i], _, _ = groupOf(t, s, sha, 0)
	}
	mustAct(t, s, FaceAction{Kind: FaceActDefine, Group: g[0], Name: "Person One"})
	if n, err := s.ProposePersons(ctx, apart); err != nil || n != 1 {
		t.Fatalf("%d matches proposed (%v), want 1", n, err)
	}
	if _, err := s.DB.Exec(ctx, `INSERT INTO analysis.face_proposals (kind, group_id, other_group_id, score) VALUES ('merge', $1, $2, 0.6)`,
		min(g[2], g[3]), max(g[2], g[3])); err != nil {
		t.Fatal(err)
	}
	for _, kind := range []string{"possible_match", "merge"} {
		id := int64(count(t, s, `SELECT coalesce(max(proposal_id), 0) FROM analysis.face_proposals WHERE kind = $1 AND state = 'open'`, kind))
		record := func(want analysisv1.FaceProposalState, decided bool) {
			t.Helper()
			err := pgx.BeginFunc(ctx, s.DB, func(tx pgx.Tx) error {
				recs, _, err := proposalRecords(ctx, tx, []int64{id})
				if err != nil {
					return err
				}
				m, _ := recs[id].(*analysisv1.FaceProposal)
				if m.GetState() != want || (m.GetDecidedAt() != nil) != decided || !decided && m.GetDecidedByActionId() != "" {
					t.Fatalf("%s: record %v", kind, m)
				}
				return nil
			})
			if err != nil {
				t.Fatal(err)
			}
		}
		for _, d := range []struct {
			act   string
			state analysisv1.FaceProposalState
		}{
			{FaceActAccept, analysisv1.FaceProposalState_FACE_PROPOSAL_STATE_ACCEPTED},
			{FaceActReject, analysisv1.FaceProposalState_FACE_PROPOSAL_STATE_REJECTED},
			{FaceActAccept, analysisv1.FaceProposalState_FACE_PROPOSAL_STATE_ACCEPTED},
		} {
			mustAct(t, s, FaceAction{Kind: d.act, Proposal: id})
			record(d.state, true)
			mustAct(t, s, FaceAction{Kind: FaceActUndo, Undo: lastActionID()})
			record(analysisv1.FaceProposalState_FACE_PROPOSAL_STATE_OPEN, false)
			if _, err := s.ProposeFaces(ctx, apart); err != nil {
				t.Fatal(err)
			}
			if _, err := s.ProposePersons(ctx, apart); err != nil {
				t.Fatal(err)
			}
			if n := count(t, s, `SELECT count(*) FROM analysis.face_proposals WHERE kind = $1`, kind); n != 1 {
				t.Fatalf("%s, %s undone: %d suggestions, want the one", kind, d.act, n)
			}
		}
		// Settled another way since: the rejection can't be undone until
		// that is.
		mustAct(t, s, FaceAction{Kind: FaceActReject, Proposal: id})
		reject := lastActionID()
		settle := FaceAction{Kind: FaceActMerge, Group: g[2], Into: g[3]}
		if kind == "possible_match" {
			settle = FaceAction{Kind: FaceActDefine, Group: g[1], Name: "Person Two"}
		}
		mustAct(t, s, settle)
		settled := lastActionID()
		_, err := act(t, s, FaceAction{Kind: FaceActUndo, Undo: reject})
		refused(t, err, kind+" settled another way")
		mustAct(t, s, FaceAction{Kind: FaceActUndo, Undo: settled})
		mustAct(t, s, FaceAction{Kind: FaceActUndo, Undo: reject})
		record(analysisv1.FaceProposalState_FACE_PROPOSAL_STATE_OPEN, false)
	}
}

// TestProposePersons: naming somebody brings the groups like them that were
// held, and looked at, before; each once. What our team rejected stays
// away, and undoing the naming takes the open matches with it.
func TestProposePersons(t *testing.T) {
	s := facesStore(t)
	ctx := context.Background()
	strict := testMatch
	strict.Join, strict.JoinOne = 0.999, 0.999 // every face starts its own group
	strict.Merge = 1.1                         // only possible matches here
	shas := storePeople(t, s, []int{1}, []int{1}, []int{1}, []int{5})
	if st, err := s.MatchFaces(ctx, strict, 100); err != nil || st.New != 4 {
		t.Fatalf("%+v %v", st, err)
	}
	if st, err := s.ProposeFaces(ctx, strict); err != nil || st.Groups != 4 || st.Possible != 0 {
		t.Fatalf("nobody known yet: %+v %v", st, err)
	}
	var g [4]int64
	for i, sha := range shas {
		g[i], _, _ = groupOf(t, s, sha, 0)
	}
	propose := func(want int, when string) {
		t.Helper()
		if n, err := s.ProposePersons(ctx, strict); err != nil || n != want {
			t.Fatalf("%s: %d proposals %v, want %d", when, n, err, want)
		}
	}
	open := func(person int64) []int64 {
		t.Helper()
		rows, err := s.DB.Query(ctx, `SELECT group_id FROM analysis.face_proposals
			WHERE state = 'open' AND kind = 'possible_match' AND person_id = $1 ORDER BY group_id`, person)
		if err != nil {
			t.Fatal(err)
		}
		ids, err := pgx.CollectRows(rows, pgx.RowTo[int64])
		if err != nil {
			t.Fatal(err)
		}
		return ids
	}
	propose(0, "nobody known")

	def := mustAct(t, s, FaceAction{ID: "name", Kind: FaceActDefine, Group: g[0], Name: "Person One"})
	propose(2, "just named")
	if got := open(def.Person); !slices.Equal(got, []int64{g[1], g[2]}) {
		t.Fatalf("proposed groups %v, want %v: the two like them, not the other", got, g[1:3])
	}
	propose(0, "again")

	// Undone, their open matches go; with the naming restored, the same
	// ones are open again.
	mustAct(t, s, FaceAction{ID: "undo", Kind: FaceActUndo, Undo: "name"})
	if got := open(def.Person); len(got) != 0 {
		t.Fatalf("naming undone: %v still open", got)
	}
	propose(0, "naming undone")
	mustAct(t, s, FaceAction{Kind: FaceActUndo, Undo: "undo"})
	if got := open(def.Person); !slices.Equal(got, []int64{g[1], g[2]}) {
		t.Fatalf("naming restored: %v open, want %v", got, g[1:3])
	}
	propose(0, "naming restored")

	// One rejected, one confirmed: the confirmed group's face is compared
	// too, and doesn't bring the rejected group back. Nor does the
	// proposals job when that group changes.
	proposal := func(group int64) (id int64) {
		t.Helper()
		if err := s.DB.QueryRow(ctx, `SELECT proposal_id FROM analysis.face_proposals WHERE state = 'open' AND group_id = $1`, group).Scan(&id); err != nil {
			t.Fatal(err)
		}
		return id
	}
	mustAct(t, s, FaceAction{Kind: FaceActReject, Proposal: proposal(g[1])})
	mustAct(t, s, FaceAction{Kind: FaceActAccept, Proposal: proposal(g[2])})
	propose(0, "one rejected, one confirmed")
	if n := count(t, s, `SELECT count(*) FROM analysis.face_compared`); n != 2 {
		t.Fatalf("%d faces compared, want 2: both of the person's", n)
	}
	if _, err := s.DB.Exec(ctx, `UPDATE analysis.face_groups SET changed_at = now() + interval '1 second' WHERE group_id = $1`, g[1]); err != nil {
		t.Fatal(err)
	}
	if st, err := s.ProposeFaces(ctx, strict); err != nil || st.Groups < 1 || st.Possible != 0 {
		t.Fatalf("the rejected group changed: %+v %v, want no new match", st, err)
	}
}

// TestProposeFacesInSteps: the job looks at more groups than one step
// takes, doesn't wait for one the matcher is changing (it is looked at
// next time), and doesn't propose a merge our team rejected again.
func TestProposeFacesInSteps(t *testing.T) {
	s := facesStore(t)
	ctx := context.Background()
	strict := testMatch
	strict.Join, strict.JoinOne = 0.999, 0.999
	files := make([][]int, proposeBatch+20)
	for i := range files {
		files[i] = []int{i % 60}
	}
	storePeople(t, s, files...)
	if st, err := s.MatchFaces(ctx, strict, 1000); err != nil || st.New != len(files) {
		t.Fatalf("%+v %v", st, err)
	}
	// These people are all equally unlike each other, which gives the
	// approximate index nothing to follow: it missed up to 11 of the 60
	// pairs. Real faces aren't like that. Without it the search is exact.
	if _, err := s.DB.Exec(ctx, `DROP INDEX analysis.face_groups_centre`); err != nil {
		t.Fatal(err)
	}
	tx, err := s.DB.Begin(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = tx.Rollback(ctx) }()
	if _, err := tx.Exec(ctx, `UPDATE analysis.face_groups SET faces = faces WHERE group_id = (SELECT min(group_id) FROM analysis.face_groups)`); err != nil {
		t.Fatal(err)
	}
	wait, cancel := context.WithTimeout(ctx, 30*time.Second)
	defer cancel()
	if st, err := s.ProposeFaces(wait, testMatch); err != nil || st.Groups != len(files) || st.Merge != 60 {
		t.Fatalf("%+v %v: want %d groups and 60 merges", st, err, len(files))
	}
	if err := tx.Rollback(ctx); err != nil {
		t.Fatal(err)
	}
	if st, err := s.ProposeFaces(ctx, testMatch); err != nil || st.Groups != 1 {
		t.Fatalf("next time: %+v %v, want the one group being changed before", st, err)
	}
	var id, a int64
	if err := s.DB.QueryRow(ctx, `SELECT proposal_id, group_id FROM analysis.face_proposals WHERE state = 'open' ORDER BY 1 LIMIT 1`).Scan(&id, &a); err != nil {
		t.Fatal(err)
	}
	mustAct(t, s, FaceAction{Kind: FaceActReject, Proposal: id})
	if _, err := s.DB.Exec(ctx, `UPDATE analysis.face_groups SET changed_at = now() + interval '1 second' WHERE group_id = $1`, a); err != nil {
		t.Fatal(err)
	}
	if st, err := s.ProposeFaces(ctx, testMatch); err != nil || st.Groups < 1 || st.Merge != 0 {
		t.Fatalf("a rejected merge: %+v %v, want none again", st, err)
	}
}

// TestEraseFacesRefreshesGroups: an erasure recounts the groups of the
// faces it removes; a group left with none keeps its number, without a
// centre, and its proposals go stale; proposals about erased faces go.
func TestEraseFacesRefreshesGroups(t *testing.T) {
	s := facesStore(t)
	ctx := context.Background()
	shas := storePeople(t, s, []int{1}, []int{1}, []int{2})
	if _, err := s.MatchFaces(ctx, testMatch, 100); err != nil {
		t.Fatal(err)
	}
	g1, _, _ := groupOf(t, s, shas[0], 0)
	g2, _, _ := groupOf(t, s, shas[2], 0)
	if _, err := s.DB.Exec(ctx, `INSERT INTO analysis.face_proposals (kind, group_id, other_group_id, score) VALUES ('merge', $1, $2, 0.6)`,
		min(g1, g2), max(g1, g2)); err != nil {
		t.Fatal(err)
	}
	if _, err := s.DB.Exec(ctx, `INSERT INTO analysis.face_proposals (kind, face_id, score)
		SELECT 'possible_match', face_id, 0.45 FROM analysis.faces WHERE sha256 = $1`, shas[1]); err != nil {
		t.Fatal(err)
	}
	erase := func(sha string) map[string]int64 {
		t.Helper()
		var stats map[string]int64
		if err := pgx.BeginFunc(ctx, s.DB, func(tx pgx.Tx) error {
			var err error
			stats, err = eraseFaces(ctx, tx, "sha256 = $1", sha)
			return err
		}); err != nil {
			t.Fatal(err)
		}
		return stats
	}
	if st := erase(shas[1]); st["face_groups"] != 1 {
		t.Fatalf("stats %v", st)
	}
	var faces int
	var centre *string
	if err := s.DB.QueryRow(ctx, `SELECT faces, centre::text FROM analysis.face_groups WHERE group_id = $1`, g1).Scan(&faces, &centre); err != nil ||
		faces != 1 || centre == nil {
		t.Fatalf("group %d after one face erased: %d faces, centre %v (%v)", g1, faces, centre, err)
	}
	if n := count(t, s, `SELECT count(*) FROM analysis.face_proposals WHERE kind = 'possible_match'`); n != 0 {
		t.Fatal("a proposal about an erased face remains")
	}
	erase(shas[2])
	if err := s.DB.QueryRow(ctx, `SELECT faces, centre::text FROM analysis.face_groups WHERE group_id = $1`, g2).Scan(&faces, &centre); err != nil ||
		faces != 0 || centre != nil {
		t.Fatalf("group %d emptied: %d faces, centre %v (%v)", g2, faces, centre, err)
	}
	var state string
	_ = s.DB.QueryRow(ctx, `SELECT state FROM analysis.face_proposals WHERE kind = 'merge'`).Scan(&state)
	if state != "stale" {
		t.Fatalf("merge proposal with an emptied group: %q, want stale", state)
	}
}
