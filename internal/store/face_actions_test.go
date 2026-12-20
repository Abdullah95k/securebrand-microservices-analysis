package store

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"testing"
)

var testActN int

// act takes a face action as our team, with a new id, unless the action
// gives its own.
func act(t *testing.T, s *Store, a FaceAction) (FaceActionResult, error) {
	t.Helper()
	if a.ID == "" {
		testActN++
		a.ID = fmt.Sprintf("test:%d", testActN)
	}
	if a.Actor.ID == "" {
		a.Actor = FaceActor{ID: "tester", Role: FaceRoleTeam}
	}
	return s.FaceAct(context.Background(), a)
}

func mustAct(t *testing.T, s *Store, a FaceAction) FaceActionResult {
	t.Helper()
	res, err := act(t, s, a)
	if err != nil {
		t.Fatalf("%s: %v", a.Kind, err)
	}
	return res
}

func refused(t *testing.T, err error, what string) {
	t.Helper()
	if !errors.Is(err, ErrFaceAction) {
		t.Fatalf("%s: got %v, want a refusal", what, err)
	}
}

func groupCount(t *testing.T, s *Store, group int64) (faces int, state string) {
	t.Helper()
	if err := s.DB.QueryRow(context.Background(), `SELECT faces, state FROM analysis.face_groups WHERE group_id = $1`, group).
		Scan(&faces, &state); err != nil {
		t.Fatal(err)
	}
	return faces, state
}

func lastActionID() string { return fmt.Sprintf("test:%d", testActN) }

// TestFaceActions: our team defines a group as a person (its faces become
// reference faces), a new face of theirs is a possible match and is
// accepted, faces are moved and marked, groups merged and unlinked, and
// each is undone (and an undo undone), while an undo that later actions
// would contradict is refused. Every action is kept; replaying one
// changes nothing.
func TestFaceActions(t *testing.T) {
	s := facesStore(t)
	ctx := context.Background()
	shas := storePeople(t, s, []int{1, 2}, []int{1}, []int{1}, []int{3})
	if _, err := s.MatchFaces(ctx, testMatch, 100); err != nil {
		t.Fatal(err)
	}
	a, _, _ := groupOf(t, s, shas[0], 0)
	b, _, _ := groupOf(t, s, shas[0], 1)
	c, _, _ := groupOf(t, s, shas[3], 0)

	// Define A as a person.
	def := FaceAction{ID: "define-a", Kind: FaceActDefine, Group: a, Name: "Person One", Note: "seen in the news"}
	res := mustAct(t, s, def)
	p1 := res.Person
	if p1 == 0 || res.Changed == 0 {
		t.Fatalf("define: %+v", res)
	}
	if _, m, p := groupOf(t, s, shas[1], 0); m != FaceLinked || p == nil || *p != p1 {
		t.Fatalf("after define: %q %v", m, p)
	}
	if n := count(t, s, `SELECT count(*) FROM analysis.faces WHERE reference AND person_id = $1`, p1); n != 3 {
		t.Fatalf("%d reference faces, want 3", n)
	}
	if again := mustAct(t, s, def); !again.Replayed {
		t.Fatalf("replayed define: %+v", again)
	}
	if n := count(t, s, `SELECT count(*) FROM analysis.persons`); n != 1 {
		t.Fatalf("%d persons after a replay, want 1", n)
	}
	_, err := act(t, s, FaceAction{Kind: FaceActLink, Group: a, Person: p1})
	refused(t, err, "link a linked group")

	// A new face of person 1 joins A: a possible match, accepted.
	more := storePeople(t, s, []int{1})
	if _, err := s.MatchFaces(ctx, testMatch, 100); err != nil {
		t.Fatal(err)
	}
	g, m, p := groupOf(t, s, more[0], 0)
	if g != a || m != FacePossible || p != nil {
		t.Fatalf("new face: group %d (A %d), %q, %v", g, a, m, p)
	}
	props, err := s.OpenFaceProposals(ctx, "possible_match", 10)
	if err != nil || len(props) != 1 || props[0].Person != p1 || props[0].PersonName != "Person One" {
		t.Fatalf("proposals %+v %v", props, err)
	}
	mustAct(t, s, FaceAction{Kind: FaceActAccept, Proposal: props[0].ID})
	if _, m, p := groupOf(t, s, more[0], 0); m != FaceLinked || p == nil || *p != p1 {
		t.Fatalf("accepted: %q %v", m, p)
	}
	_, err = act(t, s, FaceAction{Kind: FaceActAccept, Proposal: props[0].ID})
	refused(t, err, "accept twice")

	// Move a face out to a new group, then undo, then undo the undo.
	var moved int64
	if err := s.DB.QueryRow(ctx, `SELECT face_id FROM analysis.faces WHERE sha256 = $1 AND idx = 0`, shas[2]).Scan(&moved); err != nil {
		t.Fatal(err)
	}
	mv := mustAct(t, s, FaceAction{Kind: FaceActMove, Face: moved, NewGroup: true})
	moveID := lastActionID()
	if g, m, p := groupOf(t, s, shas[2], 0); g != mv.Group || g == a || m != FaceUnknown || p != nil {
		t.Fatalf("moved: group %d, %q, %v", g, m, p)
	}
	if n, _ := groupCount(t, s, a); n != 3 {
		t.Fatalf("A has %d faces after the move, want 3", n)
	}
	mustAct(t, s, FaceAction{Kind: FaceActUndo, Undo: moveID})
	undoID := lastActionID()
	if g, m, p := groupOf(t, s, shas[2], 0); g != a || m != FaceLinked || p == nil || *p != p1 {
		t.Fatalf("move undone: group %d, %q, %v", g, m, p)
	}
	if n, _ := groupCount(t, s, a); n != 4 {
		t.Fatalf("A has %d faces after the undo, want 4", n)
	}
	_, err = act(t, s, FaceAction{Kind: FaceActUndo, Undo: moveID})
	refused(t, err, "undo twice")
	mustAct(t, s, FaceAction{Kind: FaceActUndo, Undo: undoID})
	if g, _, _ := groupOf(t, s, shas[2], 0); g != mv.Group {
		t.Fatalf("undo undone: group %d, want %d again", g, mv.Group)
	}

	// Merge B into C, and undo it.
	mustAct(t, s, FaceAction{Kind: FaceActMerge, Group: b, Into: c})
	mergeID := lastActionID()
	if n, st := groupCount(t, s, b); n != 0 || st != "merged" {
		t.Fatalf("B after the merge: %d faces, %s", n, st)
	}
	if n, _ := groupCount(t, s, c); n != 2 {
		t.Fatalf("C has %d faces, want 2", n)
	}
	mustAct(t, s, FaceAction{Kind: FaceActUndo, Undo: mergeID})
	if n, st := groupCount(t, s, b); n != 1 || st != "open" {
		t.Fatalf("B after undo: %d faces, %s", n, st)
	}

	// Not a face: out of its group, out of the index.
	var cface int64
	if err := s.DB.QueryRow(ctx, `SELECT face_id FROM analysis.faces WHERE sha256 = $1`, shas[3]).Scan(&cface); err != nil {
		t.Fatal(err)
	}
	mustAct(t, s, FaceAction{Kind: FaceActNotFace, Face: cface})
	if g, m, _ := groupOf(t, s, shas[3], 0); g != 0 || m != FaceNotFace {
		t.Fatalf("not a face: group %d, %q", g, m)
	}
	if n, _ := groupCount(t, s, c); n != 0 {
		t.Fatalf("C has %d faces, want 0", n)
	}
	_, err = act(t, s, FaceAction{Kind: FaceActMove, Face: cface, Into: b})
	refused(t, err, "move a face marked not a face")

	// Unlink A: its faces aren't the person's any more, and no longer
	// reference faces; undo links them again.
	mustAct(t, s, FaceAction{Kind: FaceActUnlink, Group: a})
	unlinkID := lastActionID()
	if n := count(t, s, `SELECT count(*) FROM analysis.faces WHERE group_id = $1 AND match = 'linked'`, a); n != 0 {
		t.Fatalf("%d faces still linked after unlink", n)
	}
	if n := count(t, s, `SELECT count(*) FROM analysis.faces WHERE reference`); n != 0 {
		t.Fatalf("%d reference faces after unlink", n)
	}
	mustAct(t, s, FaceAction{Kind: FaceActUndo, Undo: unlinkID})
	if n := count(t, s, `SELECT count(*) FROM analysis.faces WHERE reference AND person_id = $1`, p1); n != 3 {
		t.Fatalf("%d reference faces after undoing the unlink, want 3", n)
	}

	// Undoing the definition now would leave the accepted face's person
	// withdrawn under it: refused.
	_, err = act(t, s, FaceAction{Kind: FaceActUndo, Undo: "define-a"})
	refused(t, err, "undo define with a face linked since")

	shown, err := s.ShowFaces(ctx, a, 0, 10)
	if err != nil || shown.Person != p1 || shown.PersonName != "Person One" || shown.Faces != 3 || len(shown.Crops) != 3 || shown.Crops[0].CropKey == "" {
		t.Fatalf("show A: %+v %v", shown, err)
	}
	log, err := s.FaceActions(ctx, 50)
	if err != nil || len(log) != 10 {
		t.Fatalf("%d actions kept, want 10 (%v)", len(log), err)
	}
	for _, x := range log {
		if x.ID == moveID && (x.UndoneBy != undoID || x.Undoable) {
			t.Fatalf("the move in the log: %+v", x)
		}
		if x.ID == "define-a" && (x.Targets["name"] != "Person One" || x.Note != "seen in the news" || x.Actor != "tester") {
			t.Fatalf("the definition in the log: %+v", x)
		}
	}
}

// TestFaceActionsEntity: an entity's user acts on faces in its entity's
// media only, undoes only its own actions, and can't seed or erase.
func TestFaceActionsEntity(t *testing.T) {
	s := facesStore(t)
	ctx := context.Background()
	shas := storePeople(t, s, []int{1}, []int{2})
	// A third file, from an account another client monitors.
	testFileN++
	other := fmt.Sprintf("%064x", testFileN)
	f := FaceFile{SHA256: other, Status: FacesChecked, Detector: "yunet-2023mar", Embedder: "sface-2021dec", Width: 100, Height: 100,
		Frames: 1, Found: 1, Kept: 1}
	if _, err := s.StoreFaces(ctx, f, []StoredFace{{Box: [4]float32{1, 2, 3, 4}, Score: 0.9, Sharpness: 100, Quality: 0.5,
		Embedder: "sface-2021dec", Vector: personFace(9, 1), CropKey: other + "/0.jpg"}}, faceJob("mx", "fb:post:9", "fb:page:9")); err != nil {
		t.Fatal(err)
	}
	if _, err := s.MatchFaces(ctx, testMatch, 100); err != nil {
		t.Fatal(err)
	}
	if _, err := s.DB.Exec(ctx, `INSERT INTO analysis.clients (client_id, name) VALUES ('acme', 'Acme'), ('beta', 'Beta')`); err != nil {
		t.Fatal(err)
	}
	if _, err := s.DB.Exec(ctx, `INSERT INTO analysis.client_sources (client_id, source_id) VALUES ('acme', 'fb:page:1'), ('beta', 'fb:page:9')`); err != nil {
		t.Fatal(err)
	}
	ga, _, _ := groupOf(t, s, shas[0], 0)
	gb, _, _ := groupOf(t, s, shas[1], 0)
	gx, _, _ := groupOf(t, s, other, 0)
	user := FaceActor{ID: "u1", Role: FaceRoleEntity, Entity: "acme"}

	res := mustAct(t, s, FaceAction{Kind: FaceActDefine, Group: ga, Name: "A Person", Actor: user})
	defineID := lastActionID()
	_, err := act(t, s, FaceAction{Kind: FaceActMerge, Group: gx, Into: gb, Actor: user})
	refused(t, err, "merge a group from another entity's media")
	_, err = act(t, s, FaceAction{Kind: FaceActLink, Group: gx, Person: res.Person, Actor: user})
	refused(t, err, "link a group from another entity's media")
	_, err = act(t, s, FaceAction{Kind: FaceActSeed, Account: "fb:page:1", Person: res.Person, Actor: user})
	refused(t, err, "seed as an entity's user")
	_, err = act(t, s, FaceAction{Kind: FaceActErasePerson, Person: res.Person, Actor: user})
	refused(t, err, "erase as an entity's user")
	_, err = act(t, s, FaceAction{Kind: FaceActUndo, Undo: defineID, Actor: FaceActor{ID: "u2", Role: FaceRoleEntity, Entity: "acme"}})
	refused(t, err, "undo another user's action")
	mustAct(t, s, FaceAction{Kind: FaceActUndo, Undo: defineID, Actor: user})
	var withdrawn bool
	if err := s.DB.QueryRow(ctx, `SELECT withdrawn_at IS NOT NULL FROM analysis.persons WHERE person_id = $1`, res.Person).Scan(&withdrawn); err != nil || !withdrawn {
		t.Fatalf("person after undoing its definition: withdrawn %v (%v), want kept and withdrawn", withdrawn, err)
	}
	_, err = act(t, s, FaceAction{Kind: FaceActLink, Group: gb, Person: res.Person})
	refused(t, err, "link to a withdrawn person")
	// Our team acts anywhere.
	mustAct(t, s, FaceAction{Kind: FaceActMerge, Group: gx, Into: gb})
}

// TestFaceSeed: a person seeded from a monitored account gets that
// account's profile-picture faces as possible matches to confirm; an
// account nobody monitors is refused.
func TestFaceSeed(t *testing.T) {
	s := facesStore(t)
	ctx := context.Background()
	testFileN++
	sha := fmt.Sprintf("%064x", testFileN)
	f := FaceFile{SHA256: sha, Status: FacesChecked, Detector: "yunet-2023mar", Embedder: "sface-2021dec", Width: 100, Height: 100,
		Frames: 1, Found: 1, Kept: 1}
	if _, err := s.StoreFaces(ctx, f, []StoredFace{{Box: [4]float32{1, 2, 3, 4}, Score: 0.9, Sharpness: 100, Quality: 0.7,
		Embedder: "sface-2021dec", Vector: personFace(7, 1), CropKey: sha + "/0.jpg"}}, faceJob("pp7", "fb:page:7", "fb:page:7")); err != nil {
		t.Fatal(err)
	}
	if _, err := s.MatchFaces(ctx, testMatch, 100); err != nil {
		t.Fatal(err)
	}
	_, err := act(t, s, FaceAction{Kind: FaceActSeed, Account: "fb:page:7", Name: "Page Owner"})
	refused(t, err, "seed from an account nobody monitors")
	_, err = act(t, s, FaceAction{Kind: FaceActSeed, Account: "fb:post:7", Name: "Page Owner"})
	refused(t, err, "seed from a post")
	if _, err := s.DB.Exec(ctx, `INSERT INTO analysis.clients (client_id, name) VALUES ('acme', 'Acme')`); err != nil {
		t.Fatal(err)
	}
	if _, err := s.DB.Exec(ctx, `INSERT INTO analysis.client_sources (client_id, source_id) VALUES ('acme', 'fb:page:7')`); err != nil {
		t.Fatal(err)
	}
	res := mustAct(t, s, FaceAction{Kind: FaceActSeed, Account: "fb:page:7", Name: "Page Owner"})
	var account string
	if err := s.DB.QueryRow(ctx, `SELECT account_id FROM analysis.persons WHERE person_id = $1`, res.Person).Scan(&account); err != nil || account != "fb:page:7" {
		t.Fatalf("seeded person's account %q %v", account, err)
	}
	if _, m, _ := groupOf(t, s, sha, 0); m != FacePossible {
		t.Fatalf("the picture's face: %q, want possible", m)
	}
	props, err := s.OpenFaceProposals(ctx, "seed", 10)
	if err != nil || len(props) != 1 || props[0].Person != res.Person {
		t.Fatalf("seed proposals %+v %v", props, err)
	}
	mustAct(t, s, FaceAction{Kind: FaceActAccept, Proposal: props[0].ID})
	if n := count(t, s, `SELECT count(*) FROM analysis.faces WHERE reference AND person_id = $1`, res.Person); n != 1 {
		t.Fatalf("%d reference faces after confirming, want 1", n)
	}
}

// TestFaceErasePersonAction: "erase a person" deletes their faces, crops,
// links and record, can't be undone, and clears the name the definition
// kept; undoing the definition is refused, its faces being gone.
func TestFaceErasePersonAction(t *testing.T) {
	s := facesStore(t)
	ctx := context.Background()
	shas := storePeople(t, s, []int{1}, []int{1}, []int{2})
	if _, err := s.MatchFaces(ctx, testMatch, 100); err != nil {
		t.Fatal(err)
	}
	g, _, _ := groupOf(t, s, shas[0], 0)
	res := mustAct(t, s, FaceAction{ID: "def", Kind: FaceActDefine, Group: g, Name: "To Erase", Note: "a note naming them"})
	_, err := act(t, s, FaceAction{Kind: FaceActErasePerson, Person: 999999})
	refused(t, err, "erase nobody")
	er := mustAct(t, s, FaceAction{ID: "erase", Kind: FaceActErasePerson, Person: res.Person})
	if er.Erased["faces"] != 2 || er.Erased["persons"] != 1 {
		t.Fatalf("erased %v", er.Erased)
	}
	if n := count(t, s, `SELECT count(*) FROM analysis.face_crop_deletes WHERE $1 > 0`, 1); n != 2 {
		t.Fatalf("%d crops queued for deletion, want 2", n)
	}
	if n := count(t, s, `SELECT count(*) FROM analysis.faces`); n != 1 {
		t.Fatalf("%d faces left, want the other person's", n)
	}
	var targets, note string
	if err := s.DB.QueryRow(ctx, `SELECT targets::text, note FROM analysis.face_actions WHERE action_id = 'def'`).Scan(&targets, &note); err != nil {
		t.Fatal(err)
	}
	if note != "" || containsName(targets) {
		t.Fatalf("the definition still names them: %s / %q", targets, note)
	}
	_, err = act(t, s, FaceAction{Kind: FaceActUndo, Undo: "def"})
	refused(t, err, "undo a definition whose faces are erased")
	_, err = act(t, s, FaceAction{Kind: FaceActUndo, Undo: "erase"})
	refused(t, err, "undo an erasure")
}

func containsName(s string) bool {
	return strings.Contains(s, "To Erase") || strings.Contains(s, `"name"`)
}
