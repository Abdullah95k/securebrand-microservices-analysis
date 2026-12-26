package store

import (
	"context"
	"fmt"
	"testing"
	"time"
)

// TestFaceActionsSeveral: what the portal's actions add to the engine
// (REQ-028 F5): several groups merged in one action and several faces
// marked in one, each undone at once; a move checked against the group
// the face comes from; an unlink checked against the person; a defined
// person's portal reference, one person each; refused portal actions
// kept once.
func TestFaceActionsSeveral(t *testing.T) {
	s := facesStore(t)
	ctx := context.Background()
	shas := storePeople(t, s, []int{1}, []int{2}, []int{3}, []int{4})
	if _, err := s.MatchFaces(ctx, testMatch, 100); err != nil {
		t.Fatal(err)
	}
	var g [4]int64
	for i, sha := range shas {
		g[i], _, _ = groupOf(t, s, sha, 0)
	}
	if g[0] == g[1] || g[1] == g[2] || g[2] == g[3] || g[0] == g[3] {
		t.Fatalf("groups %v: want four", g)
	}

	// Two groups into a third, in one action; one undo takes both back.
	mustAct(t, s, FaceAction{Kind: FaceActMerge, Groups: []int64{g[1], g[2]}, Into: g[0]})
	mergeID := lastActionID()
	if n, _ := groupCount(t, s, g[0]); n != 3 {
		t.Fatalf("the kept group has %d faces, want 3", n)
	}
	for _, id := range g[1:3] {
		if n, st := groupCount(t, s, id); n != 0 || st != "merged" {
			t.Fatalf("group %d after the merge: %d faces, %s", id, n, st)
		}
	}
	mustAct(t, s, FaceAction{Kind: FaceActUndo, Undo: mergeID})
	for _, id := range g[:3] {
		if n, st := groupCount(t, s, id); n != 1 || st != "open" {
			t.Fatalf("group %d after the undo: %d faces, %s", id, n, st)
		}
	}
	_, err := act(t, s, FaceAction{Kind: FaceActMerge, Groups: []int64{g[1], g[0]}, Into: g[0]})
	refused(t, err, "merge a group into itself")

	// The portal's reference for a new person: one person each.
	const ref = "7d0f3c52-6a1e-4c8b-9f4d-2b1e5a7c9d10"
	p2 := mustAct(t, s, FaceAction{Kind: FaceActDefine, Group: g[1], Name: "Person Two", PersonRef: ref}).Person
	if n := count(t, s, `SELECT count(*) FROM analysis.persons WHERE person_id = $1 AND person_ref = $2`, p2, ref); n != 1 {
		t.Fatal("person_ref not kept with the person")
	}
	_, err = act(t, s, FaceAction{Kind: FaceActDefine, Group: g[3], Name: "Person Four", PersonRef: ref})
	refused(t, err, "a second person for one reference")
	_, err = act(t, s, FaceAction{Kind: FaceActDefine, Group: g[3], Name: "Person Four", PersonRef: "not-a-uuid"})
	refused(t, err, "a reference that isn't a UUID")
	p3 := mustAct(t, s, FaceAction{Kind: FaceActDefine, Group: g[2], Name: "Person Three"}).Person
	if n := count(t, s, `SELECT count(*) FROM analysis.persons`); n != 2 {
		t.Fatalf("%d persons, want 2", n)
	}

	// Groups linked to different people don't merge, whichever comes
	// first.
	_, err = act(t, s, FaceAction{Kind: FaceActMerge, Groups: []int64{g[1], g[2]}, Into: g[0]})
	refused(t, err, "merge groups of two people")

	// An unlink names the person the group is linked to.
	_, err = act(t, s, FaceAction{Kind: FaceActUnlink, Group: g[1], Person: p3})
	refused(t, err, "unlink from a person the group isn't linked to")
	mustAct(t, s, FaceAction{Kind: FaceActUnlink, Group: g[1], Person: p2})

	// A move names the group the face is in.
	var f0, f3 int64
	for sha, f := range map[string]*int64{shas[0]: &f0, shas[3]: &f3} {
		if err := s.DB.QueryRow(ctx, `SELECT face_id FROM analysis.faces WHERE sha256 = $1`, sha).Scan(f); err != nil {
			t.Fatal(err)
		}
	}
	_, err = act(t, s, FaceAction{Kind: FaceActMove, Face: f0, FromGroup: g[3], NewGroup: true})
	refused(t, err, "move a face from a group it isn't in")
	mustAct(t, s, FaceAction{Kind: FaceActMove, Face: f0, FromGroup: g[0], Into: g[3]})
	if n, _ := groupCount(t, s, g[3]); n != 2 {
		t.Fatalf("group %d has %d faces after the move, want 2", g[3], n)
	}

	// Two faces marked in one action; one undo takes both back.
	mustAct(t, s, FaceAction{Kind: FaceActNotFace, Faces: []int64{f0, f3}})
	markID := lastActionID()
	if n := count(t, s, `SELECT count(*) FROM analysis.faces WHERE match = 'not_face' AND group_id IS NULL`); n != 2 {
		t.Fatalf("%d faces marked, want 2", n)
	}
	mustAct(t, s, FaceAction{Kind: FaceActUndo, Undo: markID})
	if n, _ := groupCount(t, s, g[3]); n != 2 {
		t.Fatalf("group %d has %d faces after the undo, want 2", g[3], n)
	}

	// A refused portal action is kept once, and answered: read again, it
	// is answered again without trying.
	r := FaceRefusal{ActionID: "0f5b8e2a-3c4d-4e6f-8a9b-1c2d3e4f5a6b", Action: "link", OccurredAt: time.Now(), UserID: "u1",
		Role: "org_member", Entity: "org:1", Reason: "refused", Class: RefusedNotFound}
	for range 2 {
		if err := s.RefuseFaceAction(ctx, r); err != nil {
			t.Fatal(err)
		}
	}
	if ok, err := s.ResendFaceOutcome(ctx, r.ActionID); err != nil || !ok {
		t.Fatalf("refused before: %v %v", ok, err)
	}
	if ok, err := s.ResendFaceOutcome(ctx, "1f5b8e2a-3c4d-4e6f-8a9b-1c2d3e4f5a6b"); err != nil || ok {
		t.Fatalf("never refused: %v %v", ok, err)
	}

	// One refused as not built (part 1) is tried again; refused now, it
	// takes the new reason.
	r.ActionID, r.Reason = "2f5b8e2a-3c4d-4e6f-8a9b-1c2d3e4f5a6b", "not_built"
	if err := s.RefuseFaceAction(ctx, r); err != nil {
		t.Fatal(err)
	}
	if ok, err := s.ResendFaceOutcome(ctx, r.ActionID); err != nil || ok {
		t.Fatalf("not built counts as refused: %v %v", ok, err)
	}
	r.Reason = "refused"
	if err := s.RefuseFaceAction(ctx, r); err != nil {
		t.Fatal(err)
	}
	if ok, err := s.ResendFaceOutcome(ctx, r.ActionID); err != nil || !ok {
		t.Fatalf("refused after not built: %v %v", ok, err)
	}
	if n := count(t, s, `SELECT count(*) FROM analysis.face_action_refusals WHERE action_id = $1 AND reason = 'refused'`, r.ActionID); n != 1 {
		t.Fatal("the refusal didn't take the new reason")
	}
}

// TestFacesNotSetUp: before the media role makes the face tables, an
// action is refused as not set up, which the portal's consumer tries
// again rather than keeping as refused.
func TestFacesNotSetUp(t *testing.T) {
	s := testStore(t)
	_, err := s.FaceAct(context.Background(), FaceAction{ID: "a1", Kind: FaceActNotFace, Face: 1, Actor: FaceActor{ID: "tester", Role: FaceRoleTeam}})
	if !FacesNotSetUp(err) {
		t.Fatalf("got %v, want faces not set up", err)
	}
	if FacesNotSetUp(refuse(RefusedNotFound, "no face 1")) {
		t.Fatal("another refusal taken for faces not set up")
	}
}

// faceAt reads a face's id by its file and place.
func faceAt(t *testing.T, s *Store, sha string, idx int) int64 {
	t.Helper()
	var id int64
	if err := s.DB.QueryRow(context.Background(), `SELECT face_id FROM analysis.faces WHERE sha256 = $1 AND idx = $2`, sha, idx).Scan(&id); err != nil {
		t.Fatal(err)
	}
	return id
}

// TestFaceActionsOneFace: the portal's actions on single faces and on
// people (REQ-028 F5 part 2, the master's answers of 20 Dec; since 26 Dec a
// face given to a person leaves its group). One face linked to a person
// goes into the person's group; unlinked, out into a new unknown group.
// Faces defined as a person are linked together. A move from a person to
// another relinks the face. A person merged into another hands over every
// link and open proposal and is withdrawn, pointing to them; one undo puts
// it all back. A definition seeded from an account does both in one action.
func TestFaceActionsOneFace(t *testing.T) {
	s := facesStore(t)
	ctx := context.Background()
	shas := storePeople(t, s, []int{1}, []int{1}, []int{3}, []int{4}, []int{5})
	if _, err := s.MatchFaces(ctx, testMatch, 100); err != nil {
		t.Fatal(err)
	}
	a, _, _ := groupOf(t, s, shas[0], 0)
	if g, _, _ := groupOf(t, s, shas[1], 0); g != a {
		t.Fatalf("person 1's faces in groups %d and %d, want one", a, g)
	}
	c, _, _ := groupOf(t, s, shas[2], 0)
	fa, fa2, fc, fd, fe := faceAt(t, s, shas[0], 0), faceAt(t, s, shas[1], 0), faceAt(t, s, shas[2], 0), faceAt(t, s, shas[3], 0), faceAt(t, s, shas[4], 0)
	p1 := mustAct(t, s, FaceAction{Kind: FaceActDefine, Group: a, Name: "Person One"}).Person

	// One face linked to the person goes into the person's group.
	mustAct(t, s, FaceAction{Kind: FaceActLink, Face: fc, Person: p1})
	if g, m, p := groupOf(t, s, shas[2], 0); g != a || m != FaceLinked || p == nil || *p != p1 {
		t.Fatalf("linked face: group %d (want %d), %q, %v", g, a, m, p)
	}
	if n, st := groupCount(t, s, c); n != 0 || st != "open" {
		t.Fatalf("the group it was in: %d faces, %s; want empty and open", n, st)
	}
	_, err := act(t, s, FaceAction{Kind: FaceActLink, Face: fc, Person: p1})
	refused(t, err, "link a linked face")
	_, err = act(t, s, FaceAction{Kind: FaceActUnlink, Face: fd, Person: p1})
	refused(t, err, "unlink a face from a person it isn't linked to")
	// Unlinked, it goes out of the person's group into a new one.
	c = mustAct(t, s, FaceAction{Kind: FaceActUnlink, Face: fc, Person: p1}).Group
	if g, m, p := groupOf(t, s, shas[2], 0); g != c || g == a || m != FaceUnknown || p != nil {
		t.Fatalf("unlinked face: group %d, %q, %v", g, m, p)
	}

	// A face of a group linked to the person leaves the group; undo puts
	// it back.
	res := mustAct(t, s, FaceAction{Kind: FaceActUnlink, Face: fa2, Person: p1})
	outID := lastActionID()
	if g, m, p := groupOf(t, s, shas[1], 0); g != res.Group || g == a || m != FaceUnknown || p != nil {
		t.Fatalf("face out of the person's group: group %d, %q, %v", g, m, p)
	}
	if n, _ := groupCount(t, s, a); n != 1 {
		t.Fatalf("the person's group has %d faces, want 1", n)
	}
	mustAct(t, s, FaceAction{Kind: FaceActUndo, Undo: outID})
	if g, m, p := groupOf(t, s, shas[1], 0); g != a || m != FaceLinked || p == nil || *p != p1 {
		t.Fatalf("after the undo: group %d, %q, %v", g, m, p)
	}

	// Faces defined as a new person: together in one of their own groups,
	// which they fill alone, and which is the person's now.
	const ref = "3e2d1c0b-9a8f-4e7d-8c6b-5a4f3e2d1c0b"
	p2 := mustAct(t, s, FaceAction{Kind: FaceActDefine, Faces: []int64{fc, fd}, Name: "Person Two", PersonRef: ref}).Person
	g2, _, _ := groupOf(t, s, shas[2], 0)
	for _, sha := range shas[2:4] {
		if g, m, p := groupOf(t, s, sha, 0); g != g2 || m != FaceLinked || p == nil || *p != p2 {
			t.Fatalf("defined face: group %d (want %d), %q, %v", g, g2, m, p)
		}
	}
	if n, st := groupCount(t, s, g2); n != 2 || st != "linked" {
		t.Fatalf("the defined faces' group: %d faces, %s; want 2, linked", n, st)
	}
	_, err = act(t, s, FaceAction{Kind: FaceActDefine, Faces: []int64{fa}, Name: "Person Three"})
	refused(t, err, "define a linked face")

	// A move from one person to another.
	_, err = act(t, s, FaceAction{Kind: FaceActMove, Face: fd, FromPerson: p1, IntoPerson: p2})
	refused(t, err, "move a face from a person it isn't linked to")
	mustAct(t, s, FaceAction{Kind: FaceActMove, Face: fd, FromPerson: p2, IntoPerson: p1})
	if g, m, p := groupOf(t, s, shas[3], 0); g != a || m != FaceLinked || p == nil || *p != p1 {
		t.Fatalf("moved face: group %d (want %d), %q %v", g, a, m, p)
	}

	// Person two merged into person one, with an open proposal.
	e, _, _ := groupOf(t, s, shas[4], 0)
	if _, err := s.DB.Exec(ctx, `INSERT INTO analysis.face_proposals (kind, group_id, person_id, score) VALUES ('possible_match', $1, $2, 0.45)`,
		e, p2); err != nil {
		t.Fatal(err)
	}
	_, err = act(t, s, FaceAction{Kind: FaceActMergePersons, Person: p2, IntoPerson: p1, Actor: FaceActor{ID: "u1", Role: FaceRoleEntity, Entity: "acme"}})
	refused(t, err, "an entity's user merging people")
	mustAct(t, s, FaceAction{Kind: FaceActMergePersons, Person: p2, IntoPerson: p1})
	mergeID := lastActionID()
	if _, _, p := groupOf(t, s, shas[2], 0); p == nil || *p != p1 {
		t.Fatalf("person two's face after the merge: %v, want person one", p)
	}
	if n := count(t, s, `SELECT count(*) FROM analysis.persons WHERE person_id = $1 AND withdrawn_at IS NOT NULL AND merged_into = $2`, p2, p1); n != 1 {
		t.Fatal("person two isn't withdrawn into person one")
	}
	if n := count(t, s, `SELECT count(*) FROM analysis.face_proposals WHERE state = 'open' AND group_id = $1 AND person_id = $2`, e, p1); n != 1 {
		t.Fatal("the open proposal isn't person one's")
	}
	_, err = act(t, s, FaceAction{Kind: FaceActLink, Face: fe, Person: p2})
	refused(t, err, "link to a merged person")
	mustAct(t, s, FaceAction{Kind: FaceActUndo, Undo: mergeID})
	if _, _, p := groupOf(t, s, shas[2], 0); p == nil || *p != p2 {
		t.Fatalf("person two's face after the undo: %v", p)
	}
	if n := count(t, s, `SELECT count(*) FROM analysis.persons WHERE person_id = $1 AND withdrawn_at IS NULL AND merged_into IS NULL`, p2); n != 1 {
		t.Fatal("person two isn't back")
	}
	if n := count(t, s, `SELECT count(*) FROM analysis.face_proposals WHERE state = 'open' AND group_id = $1 AND person_id = $2`, e, p2); n != 1 {
		t.Fatal("person two's proposal isn't open again")
	}
	if n := count(t, s, `SELECT count(*) FROM analysis.face_proposals WHERE state = 'open' AND group_id = $1 AND person_id = $2`, e, p1); n != 0 {
		t.Fatal("person one's copy of the proposal is still open")
	}

	// A definition seeded from the person's own account, in one action.
	testFileN++
	sha := fmt.Sprintf("%064x", testFileN)
	if _, err := s.StoreFaces(ctx, FaceFile{SHA256: sha, Status: FacesChecked, Detector: "yunet-2023mar", Embedder: "sface-2021dec", Width: 100,
		Height: 100, Frames: 1, Found: 1, Kept: 1}, []StoredFace{{Box: [4]float32{1, 2, 3, 4}, Score: 0.9, Sharpness: 100, Quality: 0.7,
		Embedder: "sface-2021dec", Vector: personFace(5, 9), CropKey: sha + "/0.jpg"}}, faceJob("pp8", "fb:page:8", "fb:page:8")); err != nil {
		t.Fatal(err)
	}
	if _, err := s.MatchFaces(ctx, testMatch, 100); err != nil {
		t.Fatal(err)
	}
	if _, err := s.DB.Exec(ctx, `INSERT INTO analysis.clients (client_id, name) VALUES ('acme', 'Acme');
		INSERT INTO analysis.client_sources (client_id, source_id) VALUES ('acme', 'fb:page:8')`); err != nil {
		t.Fatal(err)
	}
	_, err = act(t, s, FaceAction{Kind: FaceActDefine, Faces: []int64{fe}, Name: "Page Owner", Account: "fb:page:8",
		Actor: FaceActor{ID: "u1", Role: FaceRoleEntity, Entity: "acme"}})
	refused(t, err, "an entity's user seeding")
	seeded := mustAct(t, s, FaceAction{Kind: FaceActDefine, Faces: []int64{fe}, Name: "Page Owner", Account: "fb:page:8"})
	seedID := lastActionID()
	if n := count(t, s, `SELECT count(*) FROM analysis.persons WHERE person_id = $1 AND account_id = 'fb:page:8'`, seeded.Person); n != 1 {
		t.Fatal("the defined person isn't seeded from the account")
	}
	if n := count(t, s, `SELECT count(*) FROM analysis.face_proposals WHERE kind = 'seed' AND state = 'open' AND person_id = $1`, seeded.Person); n != 1 {
		t.Fatalf("%d seed proposals, want the account's one face", n)
	}
	mustAct(t, s, FaceAction{Kind: FaceActUndo, Undo: seedID})
	if n := count(t, s, `SELECT count(*) FROM analysis.face_proposals WHERE kind = 'seed' AND state = 'open'`); n != 0 {
		t.Fatalf("%d seed proposals open after the undo, want 0", n)
	}
	if _, m, p := groupOf(t, s, shas[4], 0); m == FaceLinked || p != nil {
		t.Fatalf("the defined face after the undo: %q %v", m, p)
	}
}

// TestFacesLeaveMixedGroup (the master, 26 Dec): the faces our team gives to
// a person out of a mixed group leave it, together and into one group of that
// person's, so they no longer count in its average; one undo puts all back.
// The next ones go to the same group, and an accepted match does too. An
// entity's user's link moves nothing until our team confirms it. Two faces of
// one picture are never one person.
func TestFacesLeaveMixedGroup(t *testing.T) {
	s := facesStore(t)
	ctx := context.Background()
	shas := storePeople(t, s, []int{1}, []int{1}, []int{1}, []int{2}, []int{2}, []int{3, 4})
	if _, err := s.MatchFaces(ctx, testMatch, 100); err != nil {
		t.Fatal(err)
	}
	mixed, _, _ := groupOf(t, s, shas[3], 0)
	putInGroup(t, s, mixed, shas[:5]...)
	var f [5]int64
	for i := range f {
		f[i] = faceAt(t, s, shas[i], 0)
	}
	// alike is how alike person 1's third face is to the group on average.
	alike := func() (v float64) {
		t.Helper()
		if err := s.DB.QueryRow(ctx, `SELECT -(g.vsum <#> f.vector::vector) / g.faces FROM analysis.face_groups g, analysis.faces f
			WHERE g.group_id = $1 AND f.face_id = $2`, mixed, f[2]).Scan(&v); err != nil {
			t.Fatal(err)
		}
		return v
	}
	where := func(want int64, person int64, idx ...int) {
		t.Helper()
		for _, i := range idx {
			g, _, p := groupOf(t, s, shas[i], 0)
			if g != want || ptrID(p) != person {
				t.Fatalf("face %d: group %d, person %d; want group %d, person %d", i, g, ptrID(p), want, person)
			}
		}
	}
	before := alike()

	p1 := mustAct(t, s, FaceAction{ID: "named", Kind: FaceActDefine, Faces: []int64{f[0], f[1]}, Name: "Person One"}).Person
	own, _, _ := groupOf(t, s, shas[0], 0)
	if own == mixed {
		t.Fatal("the named faces are still in the mixed group")
	}
	where(own, p1, 0, 1)
	where(mixed, 0, 2, 3, 4)
	if n, st := groupCount(t, s, own); n != 2 || st != "linked" {
		t.Fatalf("the person's group: %d faces, %s", n, st)
	}
	if n, st := groupCount(t, s, mixed); n != 3 || st != "open" {
		t.Fatalf("the mixed group: %d faces, %s", n, st)
	}
	if now := alike(); now > before-0.1 {
		t.Fatalf("person 1 is still %.2f alike to the mixed group (%.2f before)", now, before)
	}
	if n := count(t, s, `SELECT count(*) FROM analysis.face_taken_out WHERE group_id = $1`, mixed); n != 2 {
		t.Fatalf("%d faces kept as taken out of the mixed group, want 2", n)
	}

	// One undo: all back, the group it made empty and nobody's.
	mustAct(t, s, FaceAction{ID: "back", Kind: FaceActUndo, Undo: "named"})
	where(mixed, 0, 0, 1, 2, 3, 4)
	if n, st := groupCount(t, s, own); n != 0 || st != "open" {
		t.Fatalf("the group it made, after the undo: %d faces, %s", n, st)
	}
	if now := alike(); now < before-0.001 || now > before+0.001 {
		t.Fatalf("after the undo %.3f alike, want %.3f", now, before)
	}
	mustAct(t, s, FaceAction{Kind: FaceActUndo, Undo: "back"})
	where(own, p1, 0, 1)

	// The next face goes to the same group: moved there, or its match accepted.
	mustAct(t, s, FaceAction{ID: "third", Kind: FaceActMove, Face: f[2], IntoPerson: p1})
	where(own, p1, 0, 1, 2)
	mustAct(t, s, FaceAction{Kind: FaceActUndo, Undo: "third"})
	where(mixed, 0, 2)
	if n, st := groupCount(t, s, own); n != 2 || st != "linked" {
		t.Fatalf("the person's group after the undo of a move: %d faces, %s", n, st)
	}
	if _, err := s.DB.Exec(ctx, `INSERT INTO analysis.face_proposals (kind, face_id, person_id, score) VALUES ('possible_match', $1, $2, 0.6)`, f[2], p1); err != nil {
		t.Fatal(err)
	}
	mustAct(t, s, FaceAction{Kind: FaceActAccept, Proposal: openProposal(t, s, "possible_match", f[2], 0, p1)})
	where(own, p1, 0, 1, 2)

	// An entity's user: linked, but in its group until our team confirms.
	if _, err := s.DB.Exec(ctx, `INSERT INTO analysis.clients (client_id, name) VALUES ('acme', 'Acme');
		INSERT INTO analysis.client_sources (client_id, source_id) VALUES ('acme', 'fb:page:1')`); err != nil {
		t.Fatal(err)
	}
	p2 := mustAct(t, s, FaceAction{Kind: FaceActDefine, Faces: []int64{f[3]}, Name: "Person Two",
		Actor: FaceActor{ID: "u1", Role: FaceRoleEntity, Entity: "acme"}}).Person
	where(mixed, p2, 3)
	mustAct(t, s, FaceAction{Kind: FaceActAccept, Proposal: openProposal(t, s, faceConfirmLink, f[3], 0, p2)})
	two, _, _ := groupOf(t, s, shas[3], 0)
	if n, st := groupCount(t, s, two); two == mixed || n != 1 || st != "linked" {
		t.Fatalf("the confirmed face: group %d, %d faces, %s", two, n, st)
	}
	// The last face of the mixed group fills it alone: the person's group is
	// the larger one all the same, so they stay in one.
	mustAct(t, s, FaceAction{Kind: FaceActLink, Face: f[4], Person: p2})
	where(two, p2, 3, 4)

	// Two faces of one picture.
	_, err := act(t, s, FaceAction{Kind: FaceActDefine, Faces: []int64{faceAt(t, s, shas[5], 0), faceAt(t, s, shas[5], 1)}, Name: "Two People"})
	refused(t, err, "two faces of one picture as one person")
	mustAct(t, s, FaceAction{Kind: FaceActLink, Face: faceAt(t, s, shas[5], 0), Person: p1})
	mustAct(t, s, FaceAction{Kind: FaceActLink, Face: faceAt(t, s, shas[5], 1), Person: p1})
	if n := count(t, s, `SELECT count(DISTINCT group_id) FROM analysis.faces WHERE sha256 = $1`, shas[5]); n != 2 {
		t.Fatalf("two faces of one picture in %d group, want each in its own", n)
	}
}
