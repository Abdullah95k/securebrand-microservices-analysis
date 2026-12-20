package store

import (
	"context"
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

	// A refused portal action is kept once.
	r := FaceRefusal{ActionID: "0f5b8e2a-3c4d-4e6f-8a9b-1c2d3e4f5a6b", Action: "link", OccurredAt: time.Now(), UserID: "u1",
		Role: "org_member", Entity: "org:1", Reason: "refused"}
	for range 2 {
		if err := s.RefuseFaceAction(ctx, r); err != nil {
			t.Fatal(err)
		}
	}
	if ok, err := s.FaceActionRefused(ctx, r.ActionID); err != nil || !ok {
		t.Fatalf("refused before: %v %v", ok, err)
	}
	if ok, err := s.FaceActionRefused(ctx, "1f5b8e2a-3c4d-4e6f-8a9b-1c2d3e4f5a6b"); err != nil || ok {
		t.Fatalf("never refused: %v %v", ok, err)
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
	if FacesNotSetUp(refuse("no face 1")) {
		t.Fatal("another refusal taken for faces not set up")
	}
}
