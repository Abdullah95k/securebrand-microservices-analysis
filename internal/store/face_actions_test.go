package store

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/abdullah95k/securebrand-microservices-analysis/internal/config"
	"github.com/abdullah95k/securebrand-microservices-analysis/internal/core"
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

	shown, err := s.ShowFaces(ctx, FaceActor{ID: "tester", Role: FaceRoleTeam}, a, 0, 10)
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
// media only, undoes its entity's actions only, and can't seed or erase.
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
	_, err = act(t, s, FaceAction{Kind: FaceActUndo, Undo: defineID, Actor: FaceActor{ID: "u3", Role: FaceRoleEntity, Entity: "beta"}})
	refused(t, err, "undo another entity's action")
	// Another user of the same entity may (portal.face_actions.v1).
	mustAct(t, s, FaceAction{Kind: FaceActUndo, Undo: defineID, Actor: FaceActor{ID: "u2", Role: FaceRoleEntity, Entity: "acme"}})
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

// TestFaceEraseMergedPeople: erasing a person takes everyone merged into
// them too, directly or through another, and what the kept actions say
// about all of them: names, the account one was seeded from, notes. Another
// person's name stays, also in an action that moved an erased person's face.
func TestFaceEraseMergedPeople(t *testing.T) {
	s := facesStore(t)
	s.ErasureMode, s.ErasureKey = config.ErasureApply, []byte(strings.Repeat("k", 32))
	ctx := context.Background()
	shas := storePeople(t, s, []int{1}, []int{2}, []int{3}, []int{4}, []int{4})
	if _, err := s.MatchFaces(ctx, testMatch, 100); err != nil {
		t.Fatal(err)
	}
	define := func(i int, name string) int64 {
		g, _, _ := groupOf(t, s, shas[i], 0)
		return mustAct(t, s, FaceAction{ID: "def-" + name, Kind: FaceActDefine, Group: g, Name: name, Note: "about " + name}).Person
	}
	first, second, live := define(0, "Gone One"), define(1, "Gone Two"), define(2, "Gone Three")
	other := define(3, "Stays")
	mustAct(t, s, FaceAction{Kind: FaceActMergePersons, Person: first, IntoPerson: second, Note: "Gone One is Gone Two"})
	mustAct(t, s, FaceAction{Kind: FaceActMergePersons, Person: second, IntoPerson: live, Note: "Gone Two is Gone Three"})
	moved := faceID(t, s, shas[1])
	mustAct(t, s, FaceAction{ID: "moved", Kind: FaceActMove, Face: moved, FromPerson: live, IntoPerson: other, Note: "not Gone Three"})
	if _, err := s.DB.Exec(ctx, `UPDATE analysis.face_actions SET targets = targets || '{"account": "fb:page:7"}',
		changes = jsonb_set(changes, ARRAY['persons', $1, '1', 'a'], '"fb:page:7"') WHERE action_id = 'def-Gone Two'`, fmt.Sprint(second)); err != nil {
		t.Fatal(err)
	}
	if _, err := s.DB.Exec(ctx, `DELETE FROM analysis.face_publish_queue`); err != nil {
		t.Fatal(err)
	}
	stats, err := s.ErasePersonal(ctx, core.PersonalErasure{RequestID: "p1", Subject: core.ErasurePerson,
		SubjectID: fmt.Sprintf("person:%d", live)}, ContractConsumer)
	if err != nil || stats["persons"] != 3 || stats["faces"] != 2 {
		t.Fatalf("erased %v %v, want 3 person records and the 2 faces left to them", stats, err)
	}
	for q, want := range map[string]int{
		`SELECT count(*) FROM analysis.persons WHERE name LIKE $1`:                                                                0,
		`SELECT count(*) FROM analysis.face_actions a WHERE a.targets::text LIKE $1 OR a.changes::text LIKE $1 OR a.note LIKE $1`: 0,
		`SELECT count(*) FROM analysis.face_actions a WHERE $1 <> '' AND (a.targets::text || a.changes::text) LIKE '%fb:page:7%'`: 0,
		`SELECT count(*) FROM analysis.face_actions WHERE $1 <> ''`:                                                               7,
		`SELECT count(*) FROM analysis.persons WHERE $1 <> '' AND name = 'Stays'`:                                                 1,
		`SELECT count(*) FROM analysis.face_actions WHERE $1 <> '' AND targets->>'name' = 'Stays' AND note = 'about Stays'`:       1,
		`SELECT count(DISTINCT key) FROM analysis.face_publish_queue WHERE $1 <> '' AND topic = 'person' AND key = ANY('` +
			fmt.Sprintf("{%d,%d,%d}", first, second, live) + `'::text[])`: 3,
	} {
		if n := count(t, s, q, "%Gone%"); n != want {
			t.Fatalf("%s: %d, want %d", q, n, want)
		}
	}
	if _, m, p := groupOf(t, s, shas[1], 0); m != FaceLinked || p == nil || *p != other {
		t.Fatalf("the face moved to the other person: %q %v", m, p)
	}
}

// TestPersonNumbers: a person's number comes from the DEFINE's person_ref,
// so it is the same on another database; a number is given once: not to
// another person_ref, nor again after the person was erased, nor when an
// erasure named it before the DEFINE was read (after a restore).
func TestPersonNumbers(t *testing.T) {
	const ref = "0d3c7a52-6f0e-4c1b-9a77-2f1f4be0c9d1"
	ctx := context.Background()
	for range 2 {
		s := facesStore(t)
		mustAct(t, s, FaceAction{Kind: FaceActPersonAdd, Name: "Somebody"})
		if p := mustAct(t, s, FaceAction{Kind: FaceActPersonAdd, Name: "Person One", PersonRef: ref}).Person; p != 5734437062649366 {
			t.Fatalf("person %d, want the number of the person_ref", p)
		}
	}
	s := facesStore(t)
	s.ErasureMode, s.ErasureKey = config.ErasureApply, []byte(strings.Repeat("k", 32))
	erase := func(request string, person int64) {
		t.Helper()
		if _, err := s.ErasePersonal(ctx, core.PersonalErasure{RequestID: request, Subject: core.ErasurePerson,
			SubjectID: fmt.Sprintf("person:%d", person)}, ContractConsumer); err != nil {
			t.Fatal(err)
		}
	}
	conflict := func(what, ref string) {
		t.Helper()
		_, err := act(t, s, FaceAction{Kind: FaceActPersonAdd, Name: "Again", PersonRef: ref})
		if FaceRefusalClass(err) != RefusedConflict {
			t.Fatalf("%s: %v, want a conflict", what, err)
		}
	}
	erase("p1", mustAct(t, s, FaceAction{Kind: FaceActPersonAdd, Name: "Person One", PersonRef: ref}).Person)
	conflict("an erased person defined again", ref)
	const unread = "00000000-0000-4000-8000-000000000001"
	erase("p2", core.PersonNumber(unread))
	conflict("a person erased before the definition was read", unread)
	const taken = "9a8b7c6d-5e4f-4a3b-8c2d-1e0f9a8b7c6d"
	if _, err := s.DB.Exec(ctx, `INSERT INTO analysis.person_numbers (person_id) VALUES ($1)`, core.PersonNumber(taken)); err != nil {
		t.Fatal(err)
	}
	conflict("a number that is another person's", taken)
	if n := count(t, s, `SELECT count(*) FROM analysis.persons`); n != 0 {
		t.Fatalf("%d people, want none", n)
	}
}

// TestFaceActionOnLaterThings: an action read again after a restore, when
// the face, group or proposal it names was made since it was taken (the
// same number, given again to something else), is refused as not found and
// changes nothing. One taken after they were made applies, also when the
// portal's clock is a little behind.
func TestFaceActionOnLaterThings(t *testing.T) {
	s := facesStore(t)
	ctx := context.Background()
	shas := storePeople(t, s, []int{1}, []int{2}, []int{3})
	if _, err := s.MatchFaces(ctx, testMatch, 100); err != nil {
		t.Fatal(err)
	}
	g0, _, _ := groupOf(t, s, shas[0], 0)
	g1, _, _ := groupOf(t, s, shas[1], 0)
	face := faceID(t, s, shas[0])
	person := mustAct(t, s, FaceAction{Kind: FaceActPersonAdd, Name: "Person One"}).Person
	var prop int64
	if err := s.DB.QueryRow(ctx, `INSERT INTO analysis.face_proposals (kind, group_id, person_id, score) VALUES ('possible_match', $1, $2, 0.5)
		RETURNING proposal_id`, g0, person).Scan(&prop); err != nil {
		t.Fatal(err)
	}
	before := time.Now().Add(-time.Hour)
	for what, a := range map[string]FaceAction{
		"define a group":     {Kind: FaceActDefine, Group: g0, Name: "Wrong"},
		"define a face":      {Kind: FaceActDefine, Faces: []int64{face}, Name: "Wrong"},
		"link a face":        {Kind: FaceActLink, Face: face, Person: person},
		"merge groups":       {Kind: FaceActMerge, Groups: []int64{g0}, Into: g1},
		"not a face":         {Kind: FaceActNotFace, Faces: []int64{face}},
		"accept a proposal":  {Kind: FaceActAccept, Proposal: prop},
		"reject a proposal":  {Kind: FaceActReject, Proposal: prop},
		"move to a new one":  {Kind: FaceActMove, Face: face, FromGroup: g0, NewGroup: true},
		"unlink a group":     {Kind: FaceActUnlink, Group: g0},
		"move into a person": {Kind: FaceActMove, Face: face, IntoPerson: person},
	} {
		a.At = before
		if _, err := act(t, s, a); FaceRefusalClass(err) != RefusedNotFound || !strings.Contains(err.Error(), "made after") {
			t.Fatalf("%s: %v, want it refused as not found", what, err)
		}
	}
	if n := count(t, s, `SELECT count(*) FROM analysis.faces WHERE person_id IS NOT NULL OR match <> 'unknown'`); n != 0 {
		t.Fatalf("%d faces changed", n)
	}
	mustAct(t, s, FaceAction{Kind: FaceActLink, Group: g0, Person: person, At: time.Now().Add(-madeBeforeSlack / 2)})
}

// TestFaceEraseSeedAccount: erasing the account a person was seeded from
// (filed as fbs names it) keeps the person, and takes the account's ID from
// their record, the suggestions and the kept action.
func TestFaceEraseSeedAccount(t *testing.T) {
	s := facesStore(t)
	s.ErasureMode, s.ErasureKey = config.ErasureApply, []byte(strings.Repeat("k", 32))
	ctx := context.Background()
	sha := storeAt(t, s, "fb:page:7", 7)
	if _, err := s.MatchFaces(ctx, testMatch, 100); err != nil {
		t.Fatal(err)
	}
	if _, err := s.DB.Exec(ctx, `UPDATE analysis.face_media SET owner_content_id = source_id WHERE sha256 = $1`, sha); err != nil {
		t.Fatal(err)
	}
	if _, err := s.DB.Exec(ctx, `INSERT INTO analysis.clients (client_id, name) VALUES ('acme', 'Acme')`); err != nil {
		t.Fatal(err)
	}
	if _, err := s.DB.Exec(ctx, `INSERT INTO analysis.client_sources (client_id, source_id) VALUES ('acme', 'fb:page:7')`); err != nil {
		t.Fatal(err)
	}
	res := mustAct(t, s, FaceAction{ID: "seed", Kind: FaceActSeed, Account: "fb:page:7", Name: "Page Owner"})
	const traces = `SELECT (SELECT count(*) FROM analysis.persons WHERE account_id = $1)
		+ (SELECT count(*) FROM analysis.face_proposals WHERE account_id = $1)
		+ (SELECT count(*) FROM analysis.face_actions a WHERE a.targets::text LIKE '%' || $1 || '%')
		+ (SELECT count(*) FROM analysis.face_actions a WHERE a.changes::text LIKE '%' || $1 || '%')`
	if n := count(t, s, traces, "fb:page:7"); n != 4 {
		t.Fatalf("the account is in %d places before, want 4", n)
	}
	if _, err := s.ErasePersonal(ctx, core.PersonalErasure{RequestID: "a1", Subject: core.ErasureAccount, Platform: "fb",
		SubjectID: "fb:account:7", ReplacementID: "fb:account:erased:abcdefgh12345678"}, ContractConsumer); err != nil {
		t.Fatal(err)
	}
	if n := count(t, s, traces, "fb:page:7"); n != 0 {
		t.Fatalf("the account is still in %d places", n)
	}
	if n := count(t, s, `SELECT count(*) FROM analysis.persons WHERE person_id = $1 AND name = 'Page Owner'`, res.Person); n != 1 {
		t.Fatal("the person went: only their link to the account should")
	}
}

func containsName(s string) bool {
	return strings.Contains(s, "To Erase") || strings.Contains(s, `"name"`)
}

// storeAt stores one file with a face of each given test person, in a
// media item of the given account.
func storeAt(t *testing.T, s *Store, source string, people ...int) string {
	t.Helper()
	testFileN++
	sha := fmt.Sprintf("%064x", testFileN)
	f := FaceFile{SHA256: sha, Status: FacesChecked, Detector: "yunet-2023mar", Embedder: "sface-2021dec", Width: 100, Height: 100,
		Frames: 1, Found: len(people), Kept: len(people)}
	var faces []StoredFace
	for j, p := range people {
		faces = append(faces, StoredFace{Index: j, Box: [4]float32{1, 2, 3, 4}, Score: 0.9, Sharpness: 100, Quality: 0.5,
			Embedder: "sface-2021dec", Vector: personFace(p, testFileN*3+j), CropKey: fmt.Sprintf("%s/%d.jpg", sha, j)})
	}
	if _, err := s.StoreFaces(context.Background(), f, faces, faceJob(fmt.Sprintf("m%d", testFileN), "fb:post:x", source)); err != nil {
		t.Fatal(err)
	}
	return sha
}

func faceID(t *testing.T, s *Store, sha string) int64 {
	t.Helper()
	return int64(count(t, s, `SELECT face_id FROM analysis.faces WHERE sha256 = $1 AND idx = 0`, sha))
}

func openProposal(t *testing.T, s *Store, kind string, face, group, person int64) int64 {
	t.Helper()
	return int64(count(t, s, `SELECT coalesce(max(proposal_id), 0) FROM analysis.face_proposals WHERE state = 'open' AND kind = $1
		AND coalesce(face_id, 0) = $2 AND coalesce(group_id, 0) = $3 AND person_id = $4`, kind, face, group, person))
}

// TestFaceEntityLinks (the master, 20 Dec): an entity's user's link counts
// in that entity's own view at once and waits for our team to confirm it;
// until then it makes no reference face, matches nothing new, and other
// entities see no link. Confirmed, it does. Only our team confirms; an
// entity's rejection is no calibration label.
func TestFaceEntityLinks(t *testing.T) {
	s := facesStore(t)
	ctx := context.Background()
	a1 := storeAt(t, s, "fb:page:1", 1)
	storeAt(t, s, "fb:page:1", 1)
	b1 := storeAt(t, s, "fb:page:1", 2)
	if _, err := s.MatchFaces(ctx, testMatch, 100); err != nil {
		t.Fatal(err)
	}
	if _, err := s.DB.Exec(ctx, `INSERT INTO analysis.clients (client_id, name) VALUES ('acme', 'Acme'), ('beta', 'Beta')`); err != nil {
		t.Fatal(err)
	}
	if _, err := s.DB.Exec(ctx, `INSERT INTO analysis.client_sources (client_id, source_id) VALUES ('acme', 'fb:page:1'), ('beta', 'fb:page:9')`); err != nil {
		t.Fatal(err)
	}
	acme := FaceActor{ID: "u1", Role: FaceRoleEntity, Entity: "acme"}
	beta := FaceActor{ID: "u2", Role: FaceRoleEntity, Entity: "beta"}
	team := FaceActor{ID: "tester", Role: FaceRoleTeam}
	gA, _, _ := groupOf(t, s, a1, 0)
	refs := func(p int64) int {
		return count(t, s, `SELECT count(*) FROM analysis.faces WHERE reference AND person_id = $1`, p)
	}

	// Acme's user defines the group: linked at once, to confirm.
	p1 := mustAct(t, s, FaceAction{Kind: FaceActDefine, Group: gA, Name: "Person One", Actor: acme}).Person
	defineID := lastActionID()
	if n := count(t, s, `SELECT count(*) FROM analysis.faces WHERE group_id = $1 AND person_id = $2 AND link_entity = 'acme'`, gA, p1); n != 2 || refs(p1) != 0 {
		t.Fatalf("after acme's define: %d faces linked by acme, %d reference faces: want 2 and 0", n, refs(p1))
	}
	confirm := openProposal(t, s, faceConfirmLink, 0, gA, p1)
	if confirm == 0 {
		t.Fatal("no confirm_link proposal for our team")
	}
	if ps, err := s.OpenFaceProposals(ctx, faceConfirmLink, 10); err != nil || len(ps) != 1 || ps[0].Entity != "acme" {
		t.Fatalf("proposals %+v %v", ps, err)
	}

	// A new face of theirs in beta's media joins the group but isn't a
	// possible match: the link isn't confirmed.
	x1 := storeAt(t, s, "fb:page:9", 1)
	if _, err := s.MatchFaces(ctx, testMatch, 100); err != nil {
		t.Fatal(err)
	}
	if g, m, p := groupOf(t, s, x1, 0); g != gA || m != FaceUnknown || p != nil {
		t.Fatalf("beta's new face: group %d (want %d), %q, %v: want unknown", g, gA, m, p)
	}
	if n := count(t, s, `SELECT count(*) FROM analysis.face_proposals WHERE kind = 'possible_match' AND face_id = $1`, faceID(t, s, x1)); n != 0 {
		t.Fatalf("%d possible matches from an unconfirmed link", n)
	}

	// The views.
	show := func(v FaceActor, group, person int64) FaceShown {
		t.Helper()
		x, err := s.ShowFaces(ctx, v, group, person, 10)
		if err != nil {
			t.Fatal(err)
		}
		return x
	}
	if x := show(beta, gA, 0); x.Person != 0 || x.State != "open" || x.Faces != 1 || x.Linked != 0 || x.LinkEntity != "" {
		t.Fatalf("beta sees %+v: want its one face, no link", x)
	}
	if x := show(acme, gA, 0); x.Person != p1 || x.LinkEntity != "acme" || x.Faces != 2 || x.Linked != 2 || x.Unconfirmed != 2 {
		t.Fatalf("acme sees %+v: want its link on its 2 faces", x)
	}
	if x := show(team, gA, 0); x.Faces != 3 || x.Linked != 2 || x.Unconfirmed != 2 || len(x.Crops) != 3 {
		t.Fatalf("our team sees %+v", x)
	}
	if x := show(beta, 0, p1); x.Faces != 0 || len(x.Crops) != 0 {
		t.Fatalf("beta sees person one's %+v: want nothing", x)
	}
	if x := show(acme, 0, p1); x.Faces != 2 || x.Crops[0].LinkEntity != "acme" {
		t.Fatalf("acme sees person one's %+v", x)
	}

	// Only our team confirms; then they are reference faces.
	_, err := act(t, s, FaceAction{Kind: FaceActAccept, Proposal: confirm, Actor: acme})
	refused(t, err, "an entity's user confirming")
	mustAct(t, s, FaceAction{Kind: FaceActAccept, Proposal: confirm, Actor: team})
	if refs(p1) != 2 {
		t.Fatalf("%d reference faces after our team confirmed, want 2", refs(p1))
	}
	if x := show(beta, gA, 0); x.Person != p1 || x.Faces != 1 {
		t.Fatalf("beta sees %+v after the confirmation: want the link", x)
	}
	_, err = act(t, s, FaceAction{Kind: FaceActUndo, Undo: defineID, Actor: acme})
	refused(t, err, "undoing a link our team confirmed since")

	// Now a new face of theirs is a possible match; beta's user rejects
	// it (no calibration label: an entity's).
	x2 := storeAt(t, s, "fb:page:9", 1)
	if _, err := s.MatchFaces(ctx, testMatch, 100); err != nil {
		t.Fatal(err)
	}
	pm := openProposal(t, s, "possible_match", faceID(t, s, x2), 0, p1)
	if pm == 0 {
		t.Fatal("no possible match after the confirmation")
	}
	mustAct(t, s, FaceAction{Kind: FaceActReject, Proposal: pm, Actor: beta})

	// Acme's user accepts a possible match in the confirmed group: that
	// face waits for our team; undone, its proposal goes stale.
	a3 := storeAt(t, s, "fb:page:1", 1)
	if _, err := s.MatchFaces(ctx, testMatch, 100); err != nil {
		t.Fatal(err)
	}
	pm = openProposal(t, s, "possible_match", faceID(t, s, a3), 0, p1)
	mustAct(t, s, FaceAction{Kind: FaceActAccept, Proposal: pm, Actor: acme})
	acceptID := lastActionID()
	confirm = openProposal(t, s, faceConfirmLink, 0, gA, p1)
	if confirm == 0 || refs(p1) != 2 {
		t.Fatalf("after acme's accept: confirm proposal %d, %d reference faces: want one, and 2", confirm, refs(p1))
	}
	mustAct(t, s, FaceAction{Kind: FaceActUndo, Undo: acceptID, Actor: acme})
	if n := count(t, s, `SELECT count(*) FROM analysis.face_proposals WHERE proposal_id = $1 AND state = 'stale'`, confirm); n != 1 {
		t.Fatal("the confirm proposal of an undone link isn't stale")
	}
	// Accepted again and confirmed: a face of a group our team linked
	// already.
	mustAct(t, s, FaceAction{Kind: FaceActAccept, Proposal: pm, Actor: acme})
	mustAct(t, s, FaceAction{Kind: FaceActAccept, Proposal: openProposal(t, s, faceConfirmLink, 0, gA, p1), Actor: team})
	if refs(p1) != 3 {
		t.Fatalf("%d reference faces, want 3", refs(p1))
	}

	// One face linked apart from its group: its own proposal; our team
	// rejects it, and it stays acme's, no reference face.
	fb := faceID(t, s, b1)
	if _, err := s.DB.Exec(ctx, `INSERT INTO analysis.face_proposals (kind, face_id, person_id, score) VALUES ('possible_match', $1, $2, 0.4)`,
		fb, p1); err != nil {
		t.Fatal(err)
	}
	mustAct(t, s, FaceAction{Kind: FaceActAccept, Proposal: openProposal(t, s, "possible_match", fb, 0, p1), Actor: acme})
	confirm = openProposal(t, s, faceConfirmLink, fb, 0, p1)
	if confirm == 0 {
		t.Fatal("no confirm proposal for one face")
	}
	mustAct(t, s, FaceAction{Kind: FaceActReject, Proposal: confirm, Actor: team})
	if _, m, p := groupOf(t, s, b1, 0); m != FaceLinked || p == nil || *p != p1 || refs(p1) != 3 {
		t.Fatalf("after our team's rejection: %q %v, %d reference faces: want still acme's link, 3", m, p, refs(p1))
	}
	// Acme sees it, marked "not confirmed by SecureBrand"; the rejection
	// is kept with who made it, and can be undone.
	rejectID := lastActionID()
	notConfirmed := func(want bool) {
		t.Helper()
		x := show(acme, 0, p1)
		for _, c := range x.Crops {
			if c.Face == fb {
				if c.Rejected != want || c.LinkEntity != "acme" || (x.NotConfirmed == 1) != want {
					t.Fatalf("acme sees face %d as %+v (%d not confirmed): want rejected %v", fb, c, x.NotConfirmed, want)
				}
				return
			}
		}
		t.Fatalf("acme doesn't see its face %d: %+v", fb, x)
	}
	notConfirmed(true)
	if n := count(t, s, `SELECT count(*) FROM analysis.face_actions WHERE action_id = $1 AND kind = 'reject' AND actor_id = 'tester'`, rejectID); n != 1 {
		t.Fatal("the rejection isn't kept with who made it")
	}
	mustAct(t, s, FaceAction{Kind: FaceActUndo, Undo: rejectID, Actor: team})
	notConfirmed(false)
	if openProposal(t, s, faceConfirmLink, fb, 0, p1) != confirm {
		t.Fatal("undoing the rejection doesn't reopen its proposal")
	}
	mustAct(t, s, FaceAction{Kind: FaceActReject, Proposal: confirm, Actor: team})
	notConfirmed(true)

	// A group's link rejected: the group and its faces are marked.
	gB, _, _ := groupOf(t, s, b1, 0)
	p2 := mustAct(t, s, FaceAction{Kind: FaceActDefine, Group: gB, Name: "Person Two", Actor: acme}).Person
	mustAct(t, s, FaceAction{Kind: FaceActReject, Proposal: openProposal(t, s, faceConfirmLink, 0, gB, p2), Actor: team})
	if x := show(acme, gB, 0); x.Person != p2 || !x.Rejected || x.NotConfirmed != 1 || !x.Crops[0].Rejected {
		t.Fatalf("acme sees its rejected group as %+v", x)
	}
	if refs(p2) != 0 {
		t.Fatal("a rejected link made reference faces")
	}

	// The calibration takes only confirmed links and our team's
	// rejections.
	c, err := s.CalibrateFaces(ctx, "", 100)
	if err != nil || c.Persons != 1 || c.Same != 3 || c.Hard != 0 {
		t.Fatalf("calibration %+v %v: want 1 person, 3 pairs (its 3 confirmed faces), no hard case", c, err)
	}
}
