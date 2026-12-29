package store

import (
	"context"
	"fmt"
	"maps"
	"math"
	"slices"
	"testing"

	"github.com/jackc/pgx/v5"
)

// alongTwo is a face of person p a little apart: 0.6 alike to their axis,
// and near the two photos with the numbers a and b.
func alongTwo(p, a, b, own int) []float32 {
	v := make([]float32, FaceDims)
	v[p], v[a], v[b] = 0.6, 0.4, 0.4
	v[own] = float32(math.Sqrt(1 - 0.36 - 0.32))
	return v
}

// linkedFaces stores one picture per entry, each face in a group of its own
// at first, with qualities from 0.9 down.
func linkedFaces(t *testing.T, s *Store, pictures ...[][]float32) []string {
	t.Helper()
	ctx := context.Background()
	var shas []string
	for i, vs := range pictures {
		shas = append(shas, storeVectors(t, s, vs...))
		if _, err := s.DB.Exec(ctx, `UPDATE analysis.faces SET quality = $2 - 0.001 * idx WHERE sha256 = $1`, shas[i], 0.9-0.01*float64(i)); err != nil {
			t.Fatal(err)
		}
	}
	apart := testMatch
	apart.Join, apart.JoinOne = 0.9999, 0.9999
	if _, err := s.MatchFaces(ctx, apart, 1000); err != nil {
		t.Fatal(err)
	}
	return shas
}

// faceRows is every face's decisions, to compare.
func faceRows(t *testing.T, s *Store) map[int64]string {
	t.Helper()
	rows, err := s.DB.Query(context.Background(), `SELECT face_id, concat_ws(' ', coalesce(group_id::text, '-'), coalesce(person_id::text, '-'), coalesce(match, '-'),
		coalesce(match_score::text, '-'), coalesce(group_score::text, '-'), searchable, reference, coalesce(middle::text, '-')) FROM analysis.faces`)
	if err != nil {
		t.Fatal(err)
	}
	out := map[int64]string{}
	var id int64
	var row string
	if _, err := pgx.ForEachRow(rows, []any{&id, &row}, func() error { out[id] = row; return nil }); err != nil {
		t.Fatal(err)
	}
	return out
}

func openSuggestions(t *testing.T, s *Store) []int64 {
	t.Helper()
	rows, err := s.DB.Query(context.Background(), `SELECT proposal_id FROM analysis.face_proposals WHERE state = 'open' ORDER BY 1`)
	if err != nil {
		t.Fatal(err)
	}
	ids, err := pgx.CollectRows(rows, pgx.RowTo[int64])
	if err != nil {
		t.Fatal(err)
	}
	return ids
}

func cleanUp(t *testing.T, s *Store, round int) (people []FaceCleanPerson, unsuggested int) {
	t.Helper()
	ctx := context.Background()
	for range 20 {
		st, err := s.CleanFaces(ctx, testMatch, round)
		if err != nil || st.Busy {
			t.Fatalf("%+v %v", st, err)
		}
		if st.Done {
			return people, unsuggested
		}
		people, unsuggested = append(people, *st.Person), unsuggested+st.Unsuggested
		if st.Person.Leave > 0 {
			if again, err := s.CleanFaces(ctx, testMatch, round); err != nil || !again.Busy {
				t.Fatalf("while faces wait: %+v %v, want nothing done", again, err)
			}
		}
		if _, err := s.MatchFaces(ctx, testMatch, 1000); err != nil {
			t.Fatal(err)
		}
	}
	t.Fatal("the clean-up doesn't end")
	return nil, 0
}

func cleanedBack(t *testing.T, s *Store, round int) (back, kept, reopened int) {
	t.Helper()
	for range 20 {
		st, err := s.PutCleanedBack(context.Background(), round)
		if err != nil || st.Busy {
			t.Fatalf("%+v %v", st, err)
		}
		back, kept, reopened = back+st.Back, kept+st.Kept, reopened+st.Reopened
		if st.Done {
			return back, kept, reopened
		}
	}
	t.Fatal("putting back doesn't end")
	return 0, 0, 0
}

// TestCleanFaces: the group of a person named while it held strangers keeps
// its middle, what is like it and the one face our team moved in; the
// others leave the person and are grouped by themselves. The standing faces
// come from the middle, and the suggestions that came from the strangers
// close. The check counts the same and changes nothing; a round runs once,
// and can be put back, but not over a person's hand.
func TestCleanFaces(t *testing.T) {
	s := facesStore(t)
	ctx := context.Background()
	shas := linkedFaces(t, s,
		[][]float32{faceLike(1, 60, 0.999)},                  // 0: the picture they are named by
		[][]float32{photo(1, 61), photo(1, 62)},              // 1: two faces in one picture: two people
		[][]float32{photo(1, 63)}, [][]float32{photo(1, 64)}, // 2, 3
		[][]float32{faceLike(1, 65, 0.65)}, [][]float32{faceLike(1, 66, 0.65)}, [][]float32{faceLike(1, 67, 0.65)}, // 4-6: at the line to 0
		[][]float32{alongTwo(1, 63, 64, 68)},                                            // 7: near 2 and 3 only
		[][]float32{photo(2, 70)}, [][]float32{photo(2, 71)}, [][]float32{photo(3, 72)}, // 8-10: strangers
		[][]float32{photo(4, 73)}, // 11: another look, moved in by our team
		[][]float32{photo(5, 74)}, // 12: a stranger that joins after the naming, the best picture of all
		[][]float32{photo(2, 75)}, // 13: elsewhere, like the stranger
		[][]float32{photo(1, 76)}, // 14: elsewhere, like the person
		[][]float32{photo(3, 77)}, // 15: a group elsewhere, like the other stranger
	)
	g, _, _ := groupOf(t, s, shas[0], 0)
	putInGroup(t, s, g, shas[:11]...)
	mustAct(t, s, FaceAction{Kind: FaceActDefine, Group: g, Name: "Test Person"})
	person := int64(count(t, s, `SELECT person_id FROM analysis.face_groups WHERE group_id = $1`, g))
	mustAct(t, s, FaceAction{Kind: FaceActMove, Face: faceID(t, s, shas[11]), Into: g})
	if _, err := s.DB.Exec(ctx, `UPDATE analysis.faces SET quality = 0.99, match = 'possible', match_score = 0.5 WHERE sha256 = $1`, shas[12]); err != nil {
		t.Fatal(err)
	}
	putInGroup(t, s, g, shas[12])
	if cover := count(t, s, `SELECT cover_face_id FROM analysis.face_groups WHERE group_id = $1`, g); int64(cover) != faceID(t, s, shas[12]) {
		t.Fatal("the group's picture now: want the stranger's, so that the one it was named by counts")
	}
	other, _, _ := groupOf(t, s, shas[15], 0)
	if _, err := s.DB.Exec(ctx, `UPDATE analysis.faces SET match = 'possible', match_score = 0.8 WHERE sha256 = ANY($1)`, []string{shas[13], shas[14]}); err != nil {
		t.Fatal(err)
	}
	if _, err := s.DB.Exec(ctx, `INSERT INTO analysis.face_proposals (kind, face_id, group_id, other_group_id, person_id, score) VALUES
		('possible_match', $1, NULL, NULL, $5, 0.8), ('possible_match', $2, NULL, NULL, $5, 0.8), ('possible_match', $3, NULL, NULL, $5, 0.5),
		('possible_match', NULL, $4, NULL, $5, 0.8), ('merge', NULL, least($4::bigint, $6::bigint), greatest($4::bigint, $6::bigint), NULL, 0.7)`,
		faceID(t, s, shas[13]), faceID(t, s, shas[14]), faceID(t, s, shas[12]), other, person, g); err != nil {
		t.Fatal(err)
	}
	if _, err := s.PublishFaces(ctx, 10000); err != nil {
		t.Fatal(err)
	}
	before, suggested := faceRows(t, s), openSuggestions(t, s)

	want := FaceCleanPerson{No: 1, Of: 1, Groups: 1, Faces: 14, CoverIn: 1, Middle: 7, Near: 1, Decided: 1, Leave: 5, SamePicture: 1,
		Standing: 7, StandingGone: 6, Suggestions: 4, Closing: 4}
	want.Alike[0], want.Alike[14] = 4, 1
	checked, err := s.CheckCleanFaces(ctx, testMatch)
	if err != nil || len(checked) != 1 {
		t.Fatalf("%+v %v", checked, err)
	}
	if checked[0] != want {
		t.Fatalf("checked:\n%+v\nwant\n%+v", checked[0], want)
	}
	if text := checked[0].AlikeText(); text != "0.00:4 0.70:1" {
		t.Fatalf("how alike the leaving ones are: %q", text)
	}
	if !maps.Equal(faceRows(t, s), before) || !slices.Equal(openSuggestions(t, s), suggested) {
		t.Fatal("the check changed something")
	}

	st, err := s.CleanFaces(ctx, testMatch, 1)
	if err != nil || st.Person == nil || *st.Person != want || st.Unsuggested != 1 {
		t.Fatalf("%+v %v, want what was checked and one face elsewhere no longer suggested", st.Person, err)
	}
	stay := func() {
		t.Helper()
		for i, sha := range shas[:12] {
			got, match, p := groupOf(t, s, sha, 0)
			if in := i < 8 || i == 11; in != (got == g) || in != (p != nil && *p == person) || in != (match == FaceLinked) {
				t.Fatalf("picture %d: group %d, match %q, person %v", i, got, match, p)
			}
		}
		if got, _, p := groupOf(t, s, shas[1], 1); got == g || p != nil {
			t.Fatal("the second face of one picture stayed")
		}
	}
	stay()
	if n := count(t, s, `SELECT count(*) FROM analysis.faces WHERE reference AND person_id = $1`, person); n != want.Standing {
		t.Fatalf("%d standing faces, the check said %d", n, want.Standing)
	}
	if n := count(t, s, `SELECT count(*) FROM analysis.faces WHERE reference AND sha256 = ANY($1)`, []string{shas[7], shas[8], shas[11]}); n != 0 {
		t.Fatal("a face outside the middle still stands for the person")
	}
	if got, match, _ := groupOf(t, s, shas[13], 0); match != FaceUnknown || got == 0 {
		t.Fatalf("the face like the stranger: group %d, match %q", got, match)
	}
	if _, match, _ := groupOf(t, s, shas[14], 0); match != FacePossible {
		t.Fatal("the face like the person is no longer suggested")
	}
	if left := openSuggestions(t, s); len(left) != 1 {
		t.Fatalf("suggestions open: %v, want the one of the face like the person", left)
	}
	if n := count(t, s, `SELECT faces FROM analysis.face_groups WHERE group_id = $1 AND cover_face_id = $2`, g, faceID(t, s, shas[0])); n != 9 {
		t.Fatalf("the group counts %d faces with its old picture, want 9", n)
	}
	// Their media go out again once they have a group, and nothing is taken back.
	if n := count(t, s, `SELECT count(DISTINCT m.media_id) FROM analysis.face_publish_queue q JOIN analysis.face_media m ON m.media_id = q.key AND q.topic = 'media'
		WHERE m.sha256 = ANY($1)`, []string{shas[1], shas[8], shas[9], shas[10], shas[12], shas[13]}); n != 6 {
		t.Fatalf("%d of the 6 changed media wait to go out", n)
	}

	if _, err := s.MatchFaces(ctx, testMatch, 1000); err != nil {
		t.Fatal(err)
	}
	stay()
	a, _, _ := groupOf(t, s, shas[8], 0)
	if b, _, _ := groupOf(t, s, shas[9], 0); a == 0 || a != b {
		t.Fatalf("the two faces of one stranger: groups %d and %d", a, b)
	}
	if people, _ := cleanUp(t, s, 1); len(people) != 0 {
		t.Fatalf("the same round again: %+v", people)
	}
	if st, err := s.PublishFaces(ctx, 10000); err != nil || st.Tombstones != 0 {
		t.Fatalf("%+v %v: want no tombstone", st, err)
	}

	if back, kept, reopened := cleanedBack(t, s, 1); back != 6 || kept != 0 || reopened != 4 {
		t.Fatalf("put back: %d faces, %d kept, %d suggestions, want 6, 0 and 4", back, kept, reopened)
	}
	if now := faceRows(t, s); !maps.Equal(now, before) {
		for id, row := range before {
			if now[id] != row {
				t.Errorf("face %d: %s, was %s", id, now[id], row)
			}
		}
		t.Fatal("not as before")
	}
	if now := openSuggestions(t, s); !slices.Equal(now, suggested) {
		t.Fatalf("suggestions open: %v, were %v", now, suggested)
	}
	if n := count(t, s, `SELECT faces FROM analysis.face_groups WHERE group_id = $1`, g); n != 14 {
		t.Fatalf("the group counts %d faces, want 14", n)
	}
	if back, _, _ := cleanedBack(t, s, 1); back != 0 {
		t.Fatal("put back twice")
	}
	if people, _ := cleanUp(t, s, 1); len(people) != 0 {
		t.Fatal("the round put back started again")
	}

	// The next round; then our team names one of the strangers: theirs stay.
	if people, _ := cleanUp(t, s, 2); len(people) != 1 || people[0] != want {
		t.Fatalf("round 2: %+v", people)
	}
	a, _, _ = groupOf(t, s, shas[8], 0)
	mustAct(t, s, FaceAction{Kind: FaceActDefine, Group: a, Name: "Second Person"})
	if people, _ := cleanUp(t, s, 2); len(people) != 0 {
		t.Fatal("a group named after the round was cleaned by it")
	}
	if back, kept, _ := cleanedBack(t, s, 2); back != 3 || kept != 3 {
		t.Fatalf("put back: %d faces, %d kept, want 3 and the 3 of the group our team named", back, kept)
	}
	if got, _, p := groupOf(t, s, shas[8], 0); got != a || p == nil || *p == person {
		t.Fatal("a stranger our team named went back")
	}
	// An erased person takes what is kept about them along.
	mustAct(t, s, FaceAction{Kind: FaceActErasePerson, Person: person})
	if n := count(t, s, `SELECT count(*) FROM analysis.face_cleanups`); n != 0 {
		t.Fatalf("%d rows kept about an erased person", n)
	}
}

// TestCleanLeavesAlone: a group whose middle isn't the face it was named by
// stays as it is, and so does one too small to have a middle; only what our
// team saw stands for the person from then on. A new face like the strangers
// in such a group doesn't join it, though the group's average says yes.
func TestCleanLeavesAlone(t *testing.T) {
	s := facesStore(t)
	ctx := context.Background()
	shas := linkedFaces(t, s,
		[][]float32{photo(1, 60)}, [][]float32{photo(1, 61)}, // the person
		[][]float32{photo(2, 62)}, [][]float32{photo(2, 63)}, [][]float32{photo(2, 64)}, [][]float32{photo(2, 65)}, [][]float32{photo(2, 66)},
		[][]float32{photo(3, 67)}, [][]float32{photo(4, 68)}, // a small group of two
	)
	g, _, _ := groupOf(t, s, shas[0], 0)
	putInGroup(t, s, g, shas[:7]...)
	mustAct(t, s, FaceAction{Kind: FaceActDefine, Group: g, Name: "Test Person"})
	small, _, _ := groupOf(t, s, shas[7], 0)
	putInGroup(t, s, small, shas[7], shas[8])
	mustAct(t, s, FaceAction{Kind: FaceActDefine, Group: small, Name: "Second Person"})
	if st, err := s.PublishFaces(ctx, 10000); err != nil || st.Tombstones != 0 {
		t.Fatalf("%+v %v", st, err)
	}

	people, _ := cleanUp(t, s, 1)
	if len(people) != 2 || people[0].Leave+people[1].Leave != 0 || people[0].CoverOut+people[1].CoverOut != 1 ||
		people[0].NoMiddle+people[1].NoMiddle != 1 || people[0].FacesAlone+people[1].FacesAlone != 9 || people[0].No != 1 || people[1].No != 2 {
		t.Fatalf("%+v", people)
	}
	if n, _ := groupCount(t, s, g); n != 7 {
		t.Fatalf("the group left alone counts %d faces", n)
	}
	if n := count(t, s, `SELECT count(*) FROM analysis.faces WHERE reference AND sha256 = ANY($1)`, []string{shas[0], shas[1], shas[7]}); n != 3 {
		t.Fatalf("%d of the 3 faces seen or like those stand for them", n)
	}
	if n := count(t, s, `SELECT count(*) FROM analysis.faces WHERE reference`); n != 3 {
		t.Fatalf("%d standing faces, want 3", n)
	}
	news := storeVectors(t, s, photo(2, 69))
	mine := storeVectors(t, s, photo(1, 70))
	if _, err := s.MatchFaces(ctx, testMatch, 100); err != nil {
		t.Fatal(err)
	}
	if got, _, _ := groupOf(t, s, news, 0); got == g {
		t.Fatal("a stranger joined the named person's group by its average")
	}
	if got, _, _ := groupOf(t, s, mine, 0); got == g {
		t.Fatal("the person's own face: the group's average is too far from it, as before")
	}

	// A decision about a face starts it afresh.
	mustAct(t, s, FaceAction{Kind: FaceActUnlink, Group: g})
	if n := count(t, s, `SELECT count(*) FROM analysis.faces WHERE middle IS NOT NULL AND group_id = $1`, g); n != 0 {
		t.Fatalf("%d faces keep their place in the middle after the group was unlinked", n)
	}
	if back, kept, _ := cleanedBack(t, s, 1); back != 0 || kept != 0 {
		t.Fatalf("%d back, %d kept", back, kept)
	}
	if n := count(t, s, `SELECT count(*) FROM analysis.faces WHERE middle IS NOT NULL`); n != 0 {
		t.Fatalf("%d faces keep their place in the middle after the round was put back", n)
	}
	if n := count(t, s, `SELECT count(*) FROM analysis.faces WHERE reference AND sha256 = ANY($1)`, []string{shas[7], shas[8]}); n != 2 {
		t.Fatalf("%d of the small group's 2 faces stand for the second person, as before", n)
	}
}

// TestStandingFaces: the best by quality per face model, those outside the
// middle only where a model has no other.
func TestStandingFaces(t *testing.T) {
	var fs []standFace
	for i := range faceReferences + 5 {
		fs = append(fs, standFace{int64(i + 1), "a", float32(i) / 100, i%2 == 0})
	}
	fs = append(fs, standFace{1001, "b", 0.1, true}, standFace{1002, "b", 0.2, true})
	got := standingFaces(fs)
	if want := (faceReferences+5)/2 + 2; len(got) != want {
		t.Fatalf("%d standing faces, want %d", len(got), want)
	}
	for _, id := range got {
		if id < 1000 && id%2 != 0 {
			t.Fatalf("face %d is outside the middle", id)
		}
	}
	if got[0] != int64(faceReferences+4) || !slices.Contains(got, 1001) || !slices.Contains(got, 1002) {
		t.Fatalf("%v", got)
	}
}

// BenchmarkFaceMiddle: a large group's middle, of 6,000 faces.
func BenchmarkFaceMiddle(b *testing.B) {
	fs := make([]cleanFace, 6000)
	for i := range fs {
		fs[i] = cleanFace{id: int64(i), vector: photo(1+i%50/49, 60+i%60), picture: fmt.Sprint(i)}
	}
	for b.Loop() {
		faceMiddle(fs, 0.62, 0.45)
	}
}
