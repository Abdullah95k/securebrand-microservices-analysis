package store

import (
	"context"
	"fmt"
	"slices"
	"testing"
	"time"

	"github.com/abdullah95k/securebrand-contracts/conformance"
	analysisv1 "github.com/abdullah95k/securebrand-contracts/gen/go/securebrand/analysis/v1"
	"github.com/jackc/pgx/v5"
	"google.golang.org/protobuf/proto"

	"github.com/abdullah95k/securebrand-microservices-analysis/internal/core"
	"github.com/abdullah95k/securebrand-microservices-analysis/internal/topics"
)

// takeFaceOutcomes takes the outcomes queued, in order, each checked
// against the contract and keyed by its action.
func takeFaceOutcomes(t *testing.T, s *Store) []*analysisv1.FaceActionOutcome {
	t.Helper()
	rows, err := s.DB.Query(context.Background(), `DELETE FROM analysis.outbox WHERE topic = $1 RETURNING id, key, payload`,
		topics.AnalysisFaceActionOutcomes)
	if err != nil {
		t.Fatal(err)
	}
	type row struct {
		id  int64
		key string
		b   []byte
	}
	got, err := pgx.CollectRows(rows, func(r pgx.CollectableRow) (row, error) {
		var x row
		return x, r.Scan(&x.id, &x.key, &x.b)
	})
	if err != nil {
		t.Fatal(err)
	}
	slices.SortFunc(got, func(a, b row) int { return int(a.id - b.id) })
	var out []*analysisv1.FaceActionOutcome
	for _, x := range got {
		var m analysisv1.FaceActionOutcome
		if err := proto.Unmarshal(x.b, &m); err != nil {
			t.Fatal(err)
		}
		if err := conformance.FaceActionOutcome(&m, conformance.Options{Production: true}); err != nil {
			t.Fatalf("outcome %s: %v", x.key, err)
		}
		if x.key != m.GetActionId() {
			t.Fatalf("outcome keyed %q, for %q", x.key, m.GetActionId())
		}
		out = append(out, &m)
	}
	return out
}

func oneFaceOutcome(t *testing.T, s *Store) *analysisv1.FaceActionOutcome {
	t.Helper()
	got := takeFaceOutcomes(t, s)
	if len(got) != 1 {
		t.Fatalf("%d outcomes queued, want 1", len(got))
	}
	return got[0]
}

func checkFaceOutcome(t *testing.T, m *analysisv1.FaceActionOutcome, id string, result analysisv1.FaceActionResult,
	reason analysisv1.FaceActionRefusal) {
	t.Helper()
	if m.GetActionId() != id || m.GetEventId() != id+":outcome" || m.GetResult() != result || m.GetReason() != reason {
		t.Fatalf("outcome %v, want %s %v %v", m, id, result, reason)
	}
}

// TestFaceRefusalClasses: each refusal has its class; an entity's user's
// action naming a face outside its media is refused out of scope first,
// whatever else is wrong with it (contracts v1.13.0).
func TestFaceRefusalClasses(t *testing.T) {
	s := facesStore(t)
	ctx := context.Background()
	const src = "tt:account:1"
	job := func(media, owner string) core.MediaJob {
		return core.MediaJob{MediaID: media, OwnerContentID: owner, Platform: "tiktok", SourceID: src, Kind: "image", Role: "content"}
	}
	in := storeJob(t, s, 1, job("tt:media:in", "tt:post:1"))
	out := storeJob(t, s, 2, job("tt:media:out", src)) // the source's own picture: our team's
	other := storeJob(t, s, 3, job("tt:media:in2", "tt:post:2"))
	out2 := storeJob(t, s, 4, job("tt:media:out2", src))
	if _, err := s.MatchFaces(ctx, testMatch, 100); err != nil {
		t.Fatal(err)
	}
	for _, q := range []string{`INSERT INTO analysis.clients (client_id, name) VALUES ('acme', 'Acme')`,
		`INSERT INTO analysis.client_sources (client_id, source_id) VALUES ('acme', '` + src + `')`} {
		if _, err := s.DB.Exec(ctx, q); err != nil {
			t.Fatal(err)
		}
	}
	gIn, _, _ := groupOf(t, s, in, 0)
	gOut, _, _ := groupOf(t, s, out, 0)
	gOther, _, _ := groupOf(t, s, other, 0)
	p := mustAct(t, s, FaceAction{Kind: FaceActDefine, Group: gOther, Name: "Known"}).Person
	q := mustAct(t, s, FaceAction{Kind: FaceActPersonAdd, Name: "Another"}).Person
	user := FaceActor{ID: "portal:u1", Role: FaceRoleEntity, Entity: "acme"}

	// Our team's action on another face outside, for an undo.
	mustAct(t, s, FaceAction{Kind: FaceActNotFace, Face: faceID(t, s, out2)})
	undoOut := lastActionID()

	for _, c := range []struct {
		name string
		a    FaceAction
		want string
	}{
		{"no group", FaceAction{Kind: FaceActLink, Group: 999999, Person: p}, RefusedNotFound},
		{"no person", FaceAction{Kind: FaceActLink, Group: gIn, Person: 999999}, RefusedNotFound},
		{"no proposal", FaceAction{Kind: FaceActAccept, Proposal: 999999}, RefusedNotFound},
		{"no action to undo", FaceAction{Kind: FaceActUndo, Undo: "test:none"}, RefusedNotFound},
		{"into itself", FaceAction{Kind: FaceActMerge, Groups: []int64{gIn}, Into: gIn}, RefusedInvalid},
		{"linked already", FaceAction{Kind: FaceActLink, Group: gOther, Person: q}, RefusedConflict},
		{"merging people", FaceAction{Kind: FaceActMergePersons, Person: p, IntoPerson: q, Actor: user}, RefusedNotAllowed},
		{"seeding", FaceAction{Kind: FaceActDefine, Group: gIn, Name: "X", Account: "tt:account:9", Actor: user}, RefusedNotAllowed},
		{"our team's action undone", FaceAction{Kind: FaceActUndo, Undo: undoOut, Actor: user}, RefusedOutOfScope},
		// The entity's own face: the class as it is.
		{"its face, no person", FaceAction{Kind: FaceActLink, Group: gIn, Person: 999999, Actor: user}, RefusedNotFound},
		{"its face, linked already", FaceAction{Kind: FaceActLink, Group: gOther, Person: q, Actor: user}, RefusedConflict},
		// A face outside: out of scope first.
		{"outside, no person", FaceAction{Kind: FaceActLink, Group: gOut, Person: 999999, Actor: user}, RefusedOutOfScope},
		{"outside, seeding", FaceAction{Kind: FaceActDefine, Group: gOut, Name: "X", Account: "tt:account:9", Actor: user}, RefusedOutOfScope},
		{"outside, malformed", FaceAction{Kind: FaceActMove, Face: faceID(t, s, out), Actor: user}, RefusedOutOfScope},
		{"outside", FaceAction{Kind: FaceActNotFace, Faces: []int64{faceID(t, s, in), faceID(t, s, out)}, Actor: user}, RefusedOutOfScope},
	} {
		_, err := act(t, s, c.a)
		if got := FaceRefusalClass(err); got != c.want {
			t.Errorf("%s: %q (%v), want %q", c.name, got, err, c.want)
		}
	}
	if FaceRefusalClass(nil) != "" || FaceRefusalClass(errFacesNotSetUp) != "" || FaceRefusalClass(context.Canceled) != "" {
		t.Fatal("not refusals classed")
	}
	// A proposal decided already.
	if _, err := s.DB.Exec(ctx, `INSERT INTO analysis.face_proposals (kind, group_id, person_id, score, state)
		VALUES ('possible_match', $1, $2, 0.9, 'rejected')`, gIn, p); err != nil {
		t.Fatal(err)
	}
	var prop int64
	if err := s.DB.QueryRow(ctx, `SELECT max(proposal_id) FROM analysis.face_proposals`).Scan(&prop); err != nil {
		t.Fatal(err)
	}
	if _, err := act(t, s, FaceAction{Kind: FaceActAccept, Proposal: prop}); FaceRefusalClass(err) != RefusedNotOpen {
		t.Errorf("a proposal decided: %v", err)
	}
}

// TestFaceOutcomes: a portal action is answered once, its first outcome
// sent again unchanged whenever it is read again; one decided before
// outcomes were kept is given one from what was kept; a record failing the
// contract is answered invalid. No outcome for an action never decided.
func TestFaceOutcomes(t *testing.T) {
	s := facesStore(t)
	ctx := context.Background()
	shas := storePeople(t, s, []int{1}, []int{2})
	if _, err := s.MatchFaces(ctx, testMatch, 100); err != nil {
		t.Fatal(err)
	}
	g0, _, _ := groupOf(t, s, shas[0], 0)
	g1, _, _ := groupOf(t, s, shas[1], 0)
	const (
		applied = "00000000-0000-4000-8000-000000000001"
		refusal = "00000000-0000-4000-8000-000000000002"
		before  = "00000000-0000-4000-8000-000000000003"
		oldOrg  = "00000000-0000-4000-8000-000000000004"
		oldID   = "00000000-0000-4000-8000-000000000005"
		notYet  = "00000000-0000-4000-8000-000000000006"
		record  = "00000000-0000-4000-8000-000000000007"
		never   = "00000000-0000-4000-8000-000000000008"
	)
	APPLIED, REFUSED := analysisv1.FaceActionResult_FACE_ACTION_RESULT_APPLIED, analysisv1.FaceActionResult_FACE_ACTION_RESULT_REFUSED
	none := analysisv1.FaceActionRefusal_FACE_ACTION_REFUSAL_UNSPECIFIED

	// Applied, answered in the same transaction.
	mustAct(t, s, FaceAction{ID: applied, Kind: FaceActDefine, Group: g0, Name: "One", Answer: true})
	first := oneFaceOutcome(t, s)
	checkFaceOutcome(t, first, applied, APPLIED, none)
	// Read again: the same outcome, unchanged.
	if ok, err := s.ResendFaceOutcome(ctx, applied); err != nil || !ok {
		t.Fatalf("resend: %v %v", ok, err)
	}
	if again := oneFaceOutcome(t, s); !proto.Equal(again, first) {
		t.Fatalf("sent again %v, first %v", again, first)
	}

	// Refused with its class.
	r := FaceRefusal{ActionID: refusal, Action: "link", OccurredAt: time.Now(), UserID: "u1", Role: "staff_team", Reason: "refused",
		Class: RefusedConflict}
	if err := s.RefuseFaceAction(ctx, r); err != nil {
		t.Fatal(err)
	}
	checkFaceOutcome(t, oneFaceOutcome(t, s), refusal, REFUSED, analysisv1.FaceActionRefusal_FACE_ACTION_REFUSAL_CONFLICT)

	// Decided before outcomes were kept: applied (an action without an
	// answer), refused by an organisation's user, a malformed ID, and one
	// refused as not built (never decided).
	mustAct(t, s, FaceAction{ID: before, Kind: FaceActDefine, Group: g1, Name: "Two"})
	if got := takeFaceOutcomes(t, s); len(got) != 0 {
		t.Fatalf("an action not to answer answered: %v", got)
	}
	for id, v := range map[string][2]string{oldOrg: {"org_member", "refused"}, oldID: {"staff_team", "invalid_id"},
		notYet: {"org_member", notBuilt}} {
		if _, err := s.DB.Exec(ctx, `INSERT INTO analysis.face_action_refusals
			(action_id, action, occurred_at, actor_user_id, actor_role, actor_entity_id, reason, refused_at)
			VALUES ($1, 'link', now(), 'u1', $2, 'org:1', $3, now() - interval '1 day')`, id, v[0], v[1]); err != nil {
			t.Fatal(err)
		}
	}
	for id, want := range map[string]analysisv1.FaceActionRefusal{before: none,
		oldOrg: analysisv1.FaceActionRefusal_FACE_ACTION_REFUSAL_OUT_OF_SCOPE, oldID: analysisv1.FaceActionRefusal_FACE_ACTION_REFUSAL_INVALID} {
		if ok, err := s.ResendFaceOutcome(ctx, id); err != nil || !ok {
			t.Fatalf("%s: %v %v", id, ok, err)
		}
		m := oneFaceOutcome(t, s)
		result := REFUSED
		if id == before {
			result = APPLIED
		}
		checkFaceOutcome(t, m, id, result, want)
		if id != before && time.Since(m.GetDecidedAt().AsTime()) < 23*time.Hour {
			t.Fatalf("%s: decided %v, want when it was refused", id, m.GetDecidedAt().AsTime())
		}
		// Kept: the next time it is the same.
		if ok, err := s.ResendFaceOutcome(ctx, id); err != nil || !ok {
			t.Fatal(err)
		}
		if again := oneFaceOutcome(t, s); !proto.Equal(again, m) {
			t.Fatalf("%s: sent again %v, first %v", id, again, m)
		}
	}
	for _, id := range []string{notYet, never} {
		if ok, err := s.ResendFaceOutcome(ctx, id); err != nil || ok {
			t.Fatalf("%s decided: %v %v", id, ok, err)
		}
	}
	if got := takeFaceOutcomes(t, s); len(got) != 0 {
		t.Fatalf("undecided ones answered: %v", got)
	}
	// One refused as not built, refused now: answered.
	r = FaceRefusal{ActionID: notYet, Action: "link", OccurredAt: time.Now(), UserID: "u1", Role: "org_member", Reason: "refused",
		Class: RefusedNotFound}
	if err := s.RefuseFaceAction(ctx, r); err != nil {
		t.Fatal(err)
	}
	checkFaceOutcome(t, oneFaceOutcome(t, s), notYet, REFUSED, analysisv1.FaceActionRefusal_FACE_ACTION_REFUSAL_NOT_FOUND)

	// A record failing the contract: invalid, once; for an action answered
	// before, its first outcome.
	for range 2 {
		if err := s.RefuseFaceRecord(ctx, record); err != nil {
			t.Fatal(err)
		}
		checkFaceOutcome(t, oneFaceOutcome(t, s), record, REFUSED, analysisv1.FaceActionRefusal_FACE_ACTION_REFUSAL_INVALID)
	}
	if err := s.RefuseFaceRecord(ctx, applied); err != nil {
		t.Fatal(err)
	}
	if again := oneFaceOutcome(t, s); !proto.Equal(again, first) {
		t.Fatalf("a bad record for an applied action: %v", again)
	}
	if n := count(t, s, `SELECT count(*) FROM analysis.face_action_outcomes`); n != 7 {
		t.Fatalf("%d outcomes kept, want 7", n)
	}
}

// TestFaceGroupScore (contracts v1.19.0): each face's record says how alike
// it is to the group's other faces on average, 0 when it is alone; and the
// answer to a move without a target names the group it made, that of a move
// into a group none.
func TestFaceGroupScore(t *testing.T) {
	s := facesStore(t)
	ctx := context.Background()
	// Three photos of one person, 0.81 alike, and a stranger.
	var shas []string
	for i, v := range [][]float32{photo(1, 60), photo(1, 61), photo(1, 62), photo(2, 63)} {
		shas = append(shas, contractFile(t, s, fmt.Sprintf("fb:media:%d", i), "image", FaceFile{Width: 100, Height: 100, Frames: 1, Found: 1},
			StoredFace{Box: [4]float32{20, 10, 40, 50}, Vector: v}))
	}
	apart := testMatch
	apart.Join, apart.JoinOne = 0.999, 0.999
	if st, err := s.MatchFaces(ctx, apart, 100); err != nil || st.New != 4 {
		t.Fatalf("%+v %v", st, err)
	}
	g, _, _ := groupOf(t, s, shas[0], 0)
	putInGroup(t, s, g, shas...)
	scores := func(ps []facePub) map[string]float32 {
		out := map[string]float32{}
		for _, p := range ps {
			m := p.msg.(*analysisv1.MediaFaces)
			out[m.GetMediaId()] = m.GetFaces()[0].GetGroupScore()
		}
		return out
	}
	got := scores(takeMediaPubs(t, s))
	if len(got) != 4 || !near(got["fb:media:0"], 0.54) || !near(got["fb:media:1"], 0.54) || got["fb:media:3"] != 0 {
		t.Fatalf("scores %v, want 0.54 for one person's three photos and 0 for the stranger", got)
	}

	// The stranger moved out: only its own record goes again.
	act := FaceAction{ID: "5d2b0e3f-8c4a-4f6b-9d7e-000000000001", Kind: FaceActMove, Face: faceID(t, s, shas[3]), FromGroup: g, NewGroup: true, Answer: true}
	made := mustAct(t, s, act).Group
	if o := oneFaceOutcome(t, s); o.GetGroupId() != fmt.Sprintf("fg:%d", made) || made == g {
		t.Fatalf("the answer names group %q, want fg:%d", o.GetGroupId(), made)
	}
	if got := scores(takeMediaPubs(t, s)); len(got) != 1 || got["fb:media:3"] != 0 {
		t.Fatalf("after the move: %v, want the moved face's record only, alone in its group", got)
	}
	act.ID, act.FromGroup, act.NewGroup, act.Into = "5d2b0e3f-8c4a-4f6b-9d7e-000000000002", made, false, g
	mustAct(t, s, act)
	if o := oneFaceOutcome(t, s); o.GetGroupId() != "" {
		t.Fatalf("a move into a group: the answer names %q", o.GetGroupId())
	}
	// One face said not to be the person its group is linked to makes one too.
	person := mustAct(t, s, FaceAction{Kind: FaceActDefine, Group: g, Name: "Test Person"}).Person
	const id = "5d2b0e3f-8c4a-4f6b-9d7e-000000000003"
	r := mustAct(t, s, FaceAction{ID: id, Kind: FaceActUnlink, Face: faceID(t, s, shas[3]), Person: person, Answer: true})
	if o := oneFaceOutcome(t, s); o.GetGroupId() != fmt.Sprintf("fg:%d", r.Group) {
		t.Fatalf("an unlinked face: the answer names %q, want fg:%d", o.GetGroupId(), r.Group)
	}
	// Read again, the same answer.
	if _, err := s.ResendFaceOutcome(ctx, id); err != nil {
		t.Fatal(err)
	}
	if o := oneFaceOutcome(t, s); o.GetGroupId() != fmt.Sprintf("fg:%d", r.Group) {
		t.Fatalf("sent again: %q", o.GetGroupId())
	}
}
