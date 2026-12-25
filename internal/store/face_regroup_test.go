package store

import (
	"context"
	"slices"
	"testing"

	"github.com/jackc/pgx/v5"
)

// putInGroup moves faces into one group, as the rules before 26 Dec would
// have: no rule does it now.
func putInGroup(t *testing.T, s *Store, group int64, shas ...string) {
	t.Helper()
	ctx := context.Background()
	groups := []int64{group}
	for _, sha := range shas {
		g, _, _ := groupOf(t, s, sha, 0)
		groups = addIDs(groups, g)
	}
	if err := pgx.BeginFunc(ctx, s.DB, func(tx pgx.Tx) error {
		if _, err := tx.Exec(ctx, `UPDATE analysis.faces SET group_id = $2 WHERE sha256 = ANY($1)`, shas, group); err != nil {
			return err
		}
		return refreshFaceGroups(ctx, tx, groups)
	}); err != nil {
		t.Fatal(err)
	}
}

// photo is one more photo of person p, 0.8 alike to the others (k: a
// number of its own).
func photo(p, k int) []float32 { return faceLike(p, k, 0.9) }

func regroup(t *testing.T, s *Store, round int) (faces, groups, suggestions int) {
	t.Helper()
	ctx := context.Background()
	for range 20 {
		st, err := s.RegroupFaces(ctx, testMatch, round, 4)
		if err != nil || st.Busy {
			t.Fatalf("%+v %v", st, err)
		}
		faces, groups, suggestions = faces+st.Faces, groups+st.Groups, suggestions+st.Suggestions
		if st.Done {
			return faces, groups, suggestions
		}
		if st.Faces > 0 {
			if again, err := s.RegroupFaces(ctx, testMatch, round, 4); err != nil || !again.Busy || again.Faces != 0 {
				t.Fatalf("while faces wait: %+v %v, want nothing done", again, err)
			}
		}
		p := testMatch
		p.Round = round
		if _, err := s.MatchFaces(ctx, p, 1000); err != nil {
			t.Fatal(err)
		}
	}
	t.Fatal("the regrouping doesn't end")
	return 0, 0, 0
}

func putBack(t *testing.T, s *Store, round int) (faces, kept int) {
	t.Helper()
	for range 20 {
		st, err := s.PutFacesBack(context.Background(), round, 2)
		if err != nil || st.Busy {
			t.Fatalf("%+v %v", st, err)
		}
		faces, kept = faces+st.Faces, kept+st.Kept
		if st.Done {
			return faces, kept
		}
	}
	t.Fatal("putting back doesn't end")
	return 0, 0
}

// TestRegroupFaces: mixed groups of the old rules are taken apart and
// grouped by today's; the number keeps the face people know it by; what a
// person named, merged or decided stays whole; a round runs once, and can
// be put back, but not over a person's hand. Nothing is deleted, and no
// tombstone goes out.
func TestRegroupFaces(t *testing.T) {
	s := facesStore(t)
	ctx := context.Background()
	apart := testMatch
	apart.Join, apart.JoinOne = 0.999, 0.999
	// 0-2 one person, 3-5 another, mixed in one group; 6 and 7 two people
	// in a group our team named; 9 and 10 two people whose suggested merge
	// with the mixed group is open; 8 and 11 two people, 11 one our team
	// said is not that named person; 12 to 14 alone.
	var shas []string
	for i, v := range [][]float32{photo(1, 60), photo(1, 61), photo(1, 62), photo(2, 63), photo(2, 64), photo(2, 65),
		photo(3, 66), photo(4, 67), photo(5, 68), photo(6, 69), photo(7, 70), photo(3, 71),
		photo(8, 72), photo(9, 73), photo(10, 74)} {
		shas = append(shas, storeVectors(t, s, v))
		if _, err := s.DB.Exec(ctx, `UPDATE analysis.faces SET quality = $2, created_at = now() - make_interval(days => $3) WHERE sha256 = $1`,
			shas[i], 0.9-0.01*float64(i), 30-i); err != nil {
			t.Fatal(err)
		}
	}
	if st, err := s.MatchFaces(ctx, apart, 100); err != nil || st.New != len(shas) {
		t.Fatalf("%+v %v", st, err)
	}
	g := make([]int64, len(shas))
	where := func() []int64 {
		out := make([]int64, len(shas))
		for i, sha := range shas {
			out[i], _, _ = groupOf(t, s, sha, 0)
		}
		return out
	}
	copy(g, where())
	mixed, named := g[1], g[6] // the mixed group's number isn't its best face's
	putInGroup(t, s, mixed, shas[:6]...)
	putInGroup(t, s, named, shas[6], shas[7])
	putInGroup(t, s, g[9], shas[9], shas[10])
	if _, err := s.DB.Exec(ctx, `UPDATE analysis.face_groups SET first_seen_at = now() - interval '90 days' WHERE group_id = $1`, mixed); err != nil {
		t.Fatal(err)
	}
	mustAct(t, s, FaceAction{Kind: FaceActDefine, Group: named, Name: "Test Person"})
	person := int64(count(t, s, `SELECT person_id FROM analysis.face_groups WHERE group_id = $1`, named))
	face11 := faceID(t, s, shas[11])
	var rejected int64
	if err := s.DB.QueryRow(ctx, `INSERT INTO analysis.face_proposals (kind, face_id, person_id, score) VALUES ('possible_match', $1, $2, 0.7) RETURNING proposal_id`,
		face11, person).Scan(&rejected); err != nil {
		t.Fatal(err)
	}
	mustAct(t, s, FaceAction{Kind: FaceActReject, Proposal: rejected})
	putInGroup(t, s, g[8], shas[8], shas[11]) // two people: the face our team rejected is taken out of it
	if _, err := s.DB.Exec(ctx, `INSERT INTO analysis.face_proposals (kind, group_id, other_group_id, score)
		VALUES ('merge', $1, $2, 0.9), ('merge', $3, $4, 0.5), ('merge', $3, $5, 0.9)`,
		min(mixed, g[9]), max(mixed, g[9]), g[12], g[13], g[14]); err != nil {
		t.Fatal(err)
	}
	before := where()

	faces, groups, suggestions := regroup(t, s, 1)
	if faces != 7 || groups != 3 || suggestions != 2 {
		t.Fatalf("%d faces of %d groups, %d suggestions closed: want 5+1+1 of 3, 2", faces, groups, suggestions)
	}
	now := where()
	if now[0] != mixed || now[1] != mixed || now[2] != mixed {
		t.Fatalf("the first person: groups %v, want all in %d, the number of its best face", now[:3], mixed)
	}
	if now[3] == mixed || now[4] != now[3] || now[5] != now[3] {
		t.Fatalf("the second person: groups %v, want one of their own", now[3:6])
	}
	if now[6] != named || now[7] != named {
		t.Fatalf("a group our team named was taken apart: %v", now[6:8])
	}
	if now[8] == now[11] || now[9] == now[10] || now[9] != g[9] {
		t.Fatalf("the pairs of strangers: %v", now[8:])
	}
	if n := count(t, s, `SELECT count(*) FROM analysis.face_proposals WHERE state = 'open' AND kind = 'possible_match' AND face_id = $1`, face11); n != 0 {
		t.Fatal("a match our team rejected was proposed again")
	}
	if n := count(t, s, `SELECT count(*) FROM analysis.face_proposals WHERE state = 'open' AND kind = 'merge'`); n != 1 {
		t.Fatalf("%d merges open, want the one over the line between two groups left alone", n)
	}
	if d := count(t, s, `SELECT extract(day FROM now() - first_seen_at)::int FROM analysis.face_groups WHERE group_id = $1`, mixed); d != 30 {
		t.Fatalf("first seen %d days ago, want 30: its first face", d)
	}
	if faces, groups, _ := regroup(t, s, 1); faces != 0 || groups != 0 {
		t.Fatalf("the same round again: %d faces of %d groups, want none", faces, groups)
	}

	if faces, kept := putBack(t, s, 1); faces != 7 || kept != 0 {
		t.Fatalf("put back: %d faces, %d kept", faces, kept)
	}
	for i, was := range before {
		if got := where()[i]; got != was {
			t.Fatalf("face %d is in %d, was in %d", i, got, was)
		}
	}
	if n := count(t, s, `SELECT faces FROM analysis.face_groups WHERE group_id = $1`, mixed); n != 6 {
		t.Fatalf("the mixed group counts %d faces, want 6", n)
	}
	if n := count(t, s, `SELECT count(*) FROM analysis.face_groups WHERE faces = 0 AND group_id = $1`, now[3]); n != 1 {
		t.Fatal("the group made meanwhile: want it kept, empty")
	}

	// The next round, and a person's hand on one of its groups: that one
	// stays as it is.
	if faces, _, _ := regroup(t, s, 2); faces != 7 {
		t.Fatalf("round 2: %d faces", faces)
	}
	now = where()
	mustAct(t, s, FaceAction{Kind: FaceActDefine, Group: now[3], Name: "Second Person"})
	if faces, kept := putBack(t, s, 2); faces != 4 || kept != 3 {
		t.Fatalf("put back: %d faces, %d kept, want 4 and the named group's 3", faces, kept)
	}
	if got := where(); got[3] != now[3] || got[4] != now[3] || got[5] != now[3] || got[2] != mixed {
		t.Fatalf("groups %v", got[:6])
	}
	st, err := s.PublishFaces(ctx, 1000)
	if err != nil || st.Tombstones != 0 {
		t.Fatalf("%+v %v: want no tombstone", st, err)
	}
	// An erased face takes what is kept about it along.
	if _, err := s.DB.Exec(ctx, `DELETE FROM analysis.face_files WHERE sha256 = $1`, shas[1]); err != nil {
		t.Fatal(err)
	}
	if n := count(t, s, `SELECT count(*) FROM analysis.face_regroups WHERE round = 1`); n != 6 {
		t.Fatalf("%d rows kept of round 1, want 6", n)
	}
}

// TestTakenOutStaysOut: a face moved out of a group, and a group or face no
// longer linked to a person, are never suggested for them again, nor
// touched by a regrouping; undone, they may be again. Actions from before
// the table count too.
func TestTakenOutStaysOut(t *testing.T) {
	s := facesStore(t)
	ctx := context.Background()
	apart := testMatch
	apart.Join, apart.JoinOne = 0.999, 0.999
	var shas []string
	for i, v := range [][]float32{photo(1, 60), photo(1, 61), photo(1, 62), photo(1, 63), photo(1, 64)} {
		shas = append(shas, storeVectors(t, s, v))
		if _, err := s.DB.Exec(ctx, `UPDATE analysis.faces SET quality = $2 WHERE sha256 = $1`, shas[i], 0.9-0.01*float64(i)); err != nil {
			t.Fatal(err)
		}
	}
	if st, err := s.MatchFaces(ctx, apart, 100); err != nil || st.New != len(shas) {
		t.Fatalf("%+v %v", st, err)
	}
	a, _, _ := groupOf(t, s, shas[0], 0)
	c, _, _ := groupOf(t, s, shas[4], 0)
	putInGroup(t, s, a, shas[:4]...)
	// open says how many merges of these two are suggested after a look at
	// every group.
	open := func(a, b int64) int {
		t.Helper()
		if _, err := s.DB.Exec(ctx, `UPDATE analysis.face_groups SET proposed_at = NULL`); err != nil {
			t.Fatal(err)
		}
		if _, err := s.ProposeFaces(ctx, testMatch); err != nil {
			t.Fatal(err)
		}
		return count(t, s, `SELECT count(*) FROM analysis.face_proposals WHERE state = 'open' AND kind = 'merge' AND group_id = $1 AND other_group_id = $2`,
			min(a, b), max(a, b))
	}
	f3 := faceID(t, s, shas[3])
	out := mustAct(t, s, FaceAction{Kind: FaceActMove, Face: f3, FromGroup: a, NewGroup: true}).Group
	moved := lastActionID()
	if open(a, out) != 0 || open(a, c) != 1 {
		t.Fatal("want no suggestion for the face taken out, and one for the group left alone")
	}
	// The old group goes into another: its number counts as that one.
	mustAct(t, s, FaceAction{Kind: FaceActMerge, Group: a, Into: c})
	if open(c, out) != 0 {
		t.Fatal("suggested again under the number the old group went into")
	}
	mustAct(t, s, FaceAction{Kind: FaceActUndo, Undo: lastActionID()})
	if faces, _, _ := regroup(t, s, 1); faces != 0 {
		t.Fatalf("%d faces of groups a person worked on taken apart", faces)
	}
	// The same from the actions kept before the table was there.
	if _, err := s.DB.Exec(ctx, `DROP TABLE analysis.face_taken_out`); err != nil {
		t.Fatal(err)
	}
	if err := s.EnsureFaces(ctx); err != nil {
		t.Fatal(err)
	}
	if n := count(t, s, `SELECT count(*) FROM analysis.face_taken_out WHERE face_id = $1 AND group_id = $2`, f3, a); n != 1 {
		t.Fatalf("%d rows read from the actions kept, want 1", n)
	}
	mustAct(t, s, FaceAction{Kind: FaceActUndo, Undo: moved})
	if g, _, _ := groupOf(t, s, shas[3], 0); g != a {
		t.Fatalf("undone: group %d, want %d", g, a)
	}

	// People: a face said not to be this person, and a group unlinked.
	person := mustAct(t, s, FaceAction{Kind: FaceActDefine, Group: a, Name: "Test Person"}).Person
	possible := func(group int64) int {
		t.Helper()
		if _, err := s.DB.Exec(ctx, `UPDATE analysis.face_groups SET proposed_at = NULL`); err != nil {
			t.Fatal(err)
		}
		if _, err := s.DB.Exec(ctx, `DELETE FROM analysis.face_compared`); err != nil {
			t.Fatal(err)
		}
		if _, err := s.ProposeFaces(ctx, testMatch); err != nil {
			t.Fatal(err)
		}
		if _, err := s.ProposePersons(ctx, testMatch); err != nil {
			t.Fatal(err)
		}
		return count(t, s, `SELECT count(*) FROM analysis.face_proposals WHERE state = 'open' AND kind = 'possible_match' AND group_id = $1 AND person_id = $2`, group, person)
	}
	out = mustAct(t, s, FaceAction{Kind: FaceActUnlink, Face: f3, Person: person}).Group
	if possible(out) != 0 || possible(c) != 1 {
		t.Fatal("want no suggestion for the face that isn't that person, and one for the group nobody said anything about")
	}
	mustAct(t, s, FaceAction{Kind: FaceActLink, Group: c, Person: person})
	mustAct(t, s, FaceAction{Kind: FaceActUnlink, Group: c})
	if possible(c) != 0 {
		t.Fatal("a group unlinked from a person was suggested for them again")
	}
}

// TestMoveSeveralFaces: one move takes several faces, all or none, into one
// new group, another group or a person, and one undo takes all of it back.
func TestMoveSeveralFaces(t *testing.T) {
	s := facesStore(t)
	ctx := context.Background()
	apart := testMatch
	apart.Join, apart.JoinOne = 0.999, 0.999
	var shas []string
	var faces []int64
	for i := range 5 {
		shas = append(shas, storeVectors(t, s, photo(1, 60+i)))
		faces = append(faces, faceID(t, s, shas[i]))
	}
	if st, err := s.MatchFaces(ctx, apart, 100); err != nil || st.New != len(shas) {
		t.Fatalf("%+v %v", st, err)
	}
	a, _, _ := groupOf(t, s, shas[0], 0)
	other, _, _ := groupOf(t, s, shas[4], 0)
	putInGroup(t, s, a, shas[:4]...)
	in := func() (out []int64) {
		for _, sha := range shas {
			g, _, _ := groupOf(t, s, sha, 0)
			out = append(out, g)
		}
		return out
	}
	want := func(what string, w ...int64) {
		t.Helper()
		if got := in(); !slices.Equal(got, w) {
			t.Fatalf("%s: groups %v, want %v", what, got, w)
		}
	}

	_, err := act(t, s, FaceAction{Kind: FaceActMove, Faces: []int64{faces[2], faces[4]}, FromGroup: a, NewGroup: true})
	refused(t, err, "one of them isn't in that group")
	want("refused", a, a, a, a, other)
	out := mustAct(t, s, FaceAction{Kind: FaceActMove, Faces: []int64{faces[2], faces[3]}, FromGroup: a, NewGroup: true}).Group
	want("moved", a, a, out, out, other)
	if n, _ := groupCount(t, s, out); n != 2 {
		t.Fatalf("the new group counts %d faces, want 2", n)
	}
	mustAct(t, s, FaceAction{Kind: FaceActUndo, Undo: lastActionID()})
	want("undone", a, a, a, a, other)
	mustAct(t, s, FaceAction{Kind: FaceActMove, Faces: []int64{faces[1], faces[2]}, FromGroup: a, Into: other})
	want("into another group", a, other, other, a, other)
	person := mustAct(t, s, FaceAction{Kind: FaceActPersonAdd, Name: "Test Person"}).Person
	mustAct(t, s, FaceAction{Kind: FaceActMove, Faces: []int64{faces[1], faces[2]}, FromGroup: other, IntoPerson: person})
	if n := count(t, s, `SELECT count(*) FROM analysis.faces WHERE person_id = $1 AND match = 'linked'`, person); n != 2 {
		t.Fatalf("%d faces linked to the person, want 2", n)
	}
	_, err = act(t, s, FaceAction{Kind: FaceActMove, Faces: make201(), NewGroup: true})
	refused(t, err, "more than one move takes")
}

func make201() (ids []int64) {
	for i := range maxMovedFaces + 1 {
		ids = append(ids, int64(i+1))
	}
	return ids
}
