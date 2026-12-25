package faceactions

import (
	"context"
	"errors"
	"fmt"
	"reflect"
	"slices"
	"testing"
	"time"

	"github.com/abdullah95k/securebrand-contracts/conformance"
	portalv1 "github.com/abdullah95k/securebrand-contracts/gen/go/securebrand/portal/v1"
	"google.golang.org/protobuf/types/known/timestamppb"

	"github.com/abdullah95k/securebrand-microservices-analysis/internal/store"
)

const actionID = "4c1a9d2e-7b3f-4e5a-8c6d-0e1f2a3b4c5d"

func staff(t portalv1.FaceActionType, edit func(*portalv1.FaceAction)) *portalv1.FaceAction {
	m := &portalv1.FaceAction{EventId: "e1", ActionId: actionID, Action: t, OccurredAt: timestamppb.New(time.Unix(1700000000, 0)),
		ActorUserId: "u1", ActorRole: portalv1.ActorRole_ACTOR_ROLE_STAFF_TEAM, ActorEntityId: conformance.StaffEntity,
		Surface: "staff_console", ClientBuild: "b1"}
	if edit != nil {
		edit(m)
	}
	return m
}

// TestMap: each action type becomes the engine's action, with the
// actor's role; an ID the contract doesn't check is invalid_id. Every
// mapped record passes the contract.
func TestMap(t *testing.T) {
	team := store.FaceActor{ID: "portal:u1", Role: store.FaceRoleTeam}
	for _, c := range []struct {
		name   string
		m      *portalv1.FaceAction
		want   store.FaceAction
		reason string
	}{
		{"link a group", staff(portalv1.FaceActionType_FACE_ACTION_TYPE_LINK, func(m *portalv1.FaceAction) {
			m.GroupIds, m.PersonId = []string{"fg:3"}, "person:9"
		}), store.FaceAction{Kind: store.FaceActLink, Group: 3, Person: 9}, ""},
		{"unlink a group", staff(portalv1.FaceActionType_FACE_ACTION_TYPE_UNLINK, func(m *portalv1.FaceAction) {
			m.GroupIds, m.PersonId = []string{"fg:3"}, "person:9"
		}), store.FaceAction{Kind: store.FaceActUnlink, Group: 3, Person: 9}, ""},
		{"define a group", staff(portalv1.FaceActionType_FACE_ACTION_TYPE_DEFINE, func(m *portalv1.FaceAction) {
			m.GroupIds, m.PersonRef, m.DisplayName = []string{"fg:3"}, "9a8b7c6d-5e4f-4a3b-8c2d-1e0f9a8b7c6d", " Person Three "
		}), store.FaceAction{Kind: store.FaceActDefine, Group: 3, Name: "Person Three", PersonRef: "9a8b7c6d-5e4f-4a3b-8c2d-1e0f9a8b7c6d"}, ""},
		{"merge groups", staff(portalv1.FaceActionType_FACE_ACTION_TYPE_MERGE_GROUPS, func(m *portalv1.FaceAction) {
			m.GroupIds, m.TargetGroupId = []string{"fg:3", "fg:4"}, "fg:5"
		}), store.FaceAction{Kind: store.FaceActMerge, Groups: []int64{3, 4}, Into: 5}, ""},
		{"move to a group", staff(portalv1.FaceActionType_FACE_ACTION_TYPE_MOVE, func(m *portalv1.FaceAction) {
			m.FaceIds, m.FromGroupId, m.TargetGroupId = []string{"face:8"}, "fg:3", "fg:5"
		}), store.FaceAction{Kind: store.FaceActMove, Face: 8, FromGroup: 3, Into: 5}, ""},
		{"move to a new group", staff(portalv1.FaceActionType_FACE_ACTION_TYPE_MOVE, func(m *portalv1.FaceAction) {
			m.FaceIds, m.FromGroupId = []string{"face:8"}, "fg:3"
		}), store.FaceAction{Kind: store.FaceActMove, Face: 8, FromGroup: 3, NewGroup: true}, ""},
		{"not faces", staff(portalv1.FaceActionType_FACE_ACTION_TYPE_NOT_A_FACE, func(m *portalv1.FaceAction) {
			m.FaceIds = []string{"face:8", "face:9"}
		}), store.FaceAction{Kind: store.FaceActNotFace, Faces: []int64{8, 9}}, ""},
		{"accept", staff(portalv1.FaceActionType_FACE_ACTION_TYPE_ACCEPT, func(m *portalv1.FaceAction) { m.ProposalId = "prop:21" }),
			store.FaceAction{Kind: store.FaceActAccept, Proposal: 21}, ""},
		{"reject with a reason", staff(portalv1.FaceActionType_FACE_ACTION_TYPE_REJECT, func(m *portalv1.FaceAction) {
			m.ProposalId, m.Reason = "prop:21", "different_person"
		}), store.FaceAction{Kind: store.FaceActReject, Proposal: 21, Note: "different_person"}, ""},
		{"undo", staff(portalv1.FaceActionType_FACE_ACTION_TYPE_UNDO, func(m *portalv1.FaceAction) {
			m.UndoneActionId = "5d2b0e3f-8c4a-4f6b-9d7e-1f2a3b4c5d6e"
		}), store.FaceAction{Kind: store.FaceActUndo, Undo: "5d2b0e3f-8c4a-4f6b-9d7e-1f2a3b4c5d6e"}, ""},
		{"a proposal ID that isn't prop:<n>", staff(portalv1.FaceActionType_FACE_ACTION_TYPE_ACCEPT, func(m *portalv1.FaceAction) {
			m.ProposalId = "21"
		}), store.FaceAction{Kind: store.FaceActAccept, Proposal: -1}, InvalidID},
		{"a group number too large", staff(portalv1.FaceActionType_FACE_ACTION_TYPE_MERGE_GROUPS, func(m *portalv1.FaceAction) {
			m.GroupIds, m.TargetGroupId = []string{"fg:99999999999999999999"}, "fg:5"
		}), store.FaceAction{Kind: store.FaceActMerge, Groups: []int64{-1}, Into: 5}, InvalidID},
		{"link a face", staff(portalv1.FaceActionType_FACE_ACTION_TYPE_LINK, func(m *portalv1.FaceAction) {
			m.FaceIds, m.PersonId = []string{"face:8"}, "person:9"
		}), store.FaceAction{Kind: store.FaceActLink, Face: 8, Person: 9}, ""},
		{"unlink a face", staff(portalv1.FaceActionType_FACE_ACTION_TYPE_UNLINK, func(m *portalv1.FaceAction) {
			m.FaceIds, m.PersonId = []string{"face:8"}, "person:9"
		}), store.FaceAction{Kind: store.FaceActUnlink, Face: 8, Person: 9}, ""},
		{"define faces, seeded", staff(portalv1.FaceActionType_FACE_ACTION_TYPE_DEFINE, func(m *portalv1.FaceAction) {
			m.FaceIds, m.PersonRef, m.DisplayName = []string{"face:8", "face:9"}, "9a8b7c6d-5e4f-4a3b-8c2d-1e0f9a8b7c6d", "Person"
			m.SeedAccountId = "fb:account:4"
		}), store.FaceAction{Kind: store.FaceActDefine, Faces: []int64{8, 9}, Name: "Person", PersonRef: "9a8b7c6d-5e4f-4a3b-8c2d-1e0f9a8b7c6d",
			Account: "fb:account:4"}, ""},
		{"move from a group to a person", staff(portalv1.FaceActionType_FACE_ACTION_TYPE_MOVE, func(m *portalv1.FaceAction) {
			m.FaceIds, m.FromGroupId, m.TargetPersonId = []string{"face:8"}, "fg:3", "person:9"
		}), store.FaceAction{Kind: store.FaceActMove, Face: 8, FromGroup: 3, IntoPerson: 9}, ""},
		{"move from a person to a new group", staff(portalv1.FaceActionType_FACE_ACTION_TYPE_MOVE, func(m *portalv1.FaceAction) {
			m.FaceIds, m.FromPersonId = []string{"face:8"}, "person:9"
		}), store.FaceAction{Kind: store.FaceActMove, Face: 8, FromPerson: 9, NewGroup: true}, ""},
		{"merge people", staff(portalv1.FaceActionType_FACE_ACTION_TYPE_MERGE_PERSONS, func(m *portalv1.FaceAction) {
			m.PersonId, m.TargetPersonId = "person:9", "person:10"
		}), store.FaceAction{Kind: store.FaceActMergePersons, Person: 9, IntoPerson: 10}, ""},
	} {
		if err := conformance.FaceAction(c.m, conformance.Options{Production: true}); err != nil {
			t.Fatalf("%s: the record fails the contract: %v", c.name, err)
		}
		got, reason := Map(c.m)
		c.want.ID, c.want.Actor, c.want.At = actionID, team, c.m.GetOccurredAt().AsTime()
		if reason != c.reason || !reflect.DeepEqual(got, c.want) {
			t.Errorf("%s: got %+v %q, want %+v %q", c.name, got, reason, c.want, c.reason)
		}
	}
}

// TestActor: our admin and team act as themselves; an organisation's
// user acts for their entity.
func TestActor(t *testing.T) {
	m := staff(portalv1.FaceActionType_FACE_ACTION_TYPE_UNDO, func(m *portalv1.FaceAction) { m.ActorRole = portalv1.ActorRole_ACTOR_ROLE_STAFF_ADMIN })
	if a := Actor(m); a != (store.FaceActor{ID: "portal:u1", Role: store.FaceRoleAdmin}) {
		t.Fatalf("admin: %+v", a)
	}
	m.ActorRole, m.ActorEntityId = portalv1.ActorRole_ACTOR_ROLE_ORG_MEMBER, "org:7"
	if a := Actor(m); a != (store.FaceActor{ID: "portal:u1", Role: store.FaceRoleEntity, Entity: "org:7"}) {
		t.Fatalf("organisation member: %+v", a)
	}
}

type fakeStore struct {
	acted   []store.FaceAction
	refused map[string]string // action ID: reason kept
	classes map[string]string // action ID: class answered
	decided map[string]bool   // answered before
	outside bool              // an organisation's action names a face outside its media
	result  func(store.FaceAction) (store.FaceActionResult, error)
}

func newFakeStore(result func(store.FaceAction) (store.FaceActionResult, error)) *fakeStore {
	return &fakeStore{refused: map[string]string{}, classes: map[string]string{}, decided: map[string]bool{}, result: result}
}

func (f *fakeStore) FaceAct(_ context.Context, a store.FaceAction) (store.FaceActionResult, error) {
	f.acted = append(f.acted, a)
	res, err := f.result(a)
	if err == nil && !res.Replayed && a.Answer {
		f.decided[a.ID] = true
	}
	return res, err
}

func (f *fakeStore) FaceOutsideEntity(_ context.Context, a store.FaceAction) (bool, error) {
	return f.outside && a.Actor.Role == store.FaceRoleEntity, nil
}

func (f *fakeStore) ResendFaceOutcome(_ context.Context, id string) (bool, error) {
	return f.decided[id], nil
}

func (f *fakeStore) RefuseFaceAction(_ context.Context, r store.FaceRefusal) error {
	if r.Role != "org_member" && r.Role != "staff_team" || r.Action == "" || r.OccurredAt.IsZero() || r.Class == "" {
		return fmt.Errorf("refusal kept without who, what or class: %+v", r)
	}
	f.refused[r.ActionID], f.classes[r.ActionID], f.decided[r.ActionID] = r.Reason, r.Class, true
	return nil
}

func (f *fakeStore) RefuseFaceRecord(_ context.Context, id string) error {
	f.classes[id], f.decided[id] = store.RefusedInvalid, true
	return nil
}

// TestApplyFaceActions: applied (answered), replayed, refused by the
// engine with its class (kept and answered, and answered again without
// trying when read again); an invalid ID is kept as refused without trying,
// invalid, or out of scope for an organisation naming a face outside its
// media; any other error stops the batch to be tried again, nothing kept
// (as faces not set up do: TestFacesNotSetUp).
func TestApplyFaceActions(t *testing.T) {
	ids := []string{"00000000-0000-4000-8000-000000000001", "00000000-0000-4000-8000-000000000002",
		"00000000-0000-4000-8000-000000000003", "00000000-0000-4000-8000-000000000004", "00000000-0000-4000-8000-000000000005",
		"00000000-0000-4000-8000-000000000006", "00000000-0000-4000-8000-000000000007"}
	org := func(m *portalv1.FaceAction) {
		m.ActorRole, m.ActorEntityId = portalv1.ActorRole_ACTOR_ROLE_ORG_MEMBER, "org:7"
	}
	link := func(i int, group string) *portalv1.FaceAction {
		return staff(portalv1.FaceActionType_FACE_ACTION_TYPE_LINK, func(m *portalv1.FaceAction) {
			m.ActionId, m.GroupIds, m.PersonId = ids[i], []string{group}, "person:9"
			if i == 2 {
				org(m)
			}
		})
	}
	f := newFakeStore(func(a store.FaceAction) (store.FaceActionResult, error) {
		switch a.Group {
		case 1:
			return store.FaceActionResult{Changed: 3}, nil
		case 2:
			return store.FaceActionResult{Replayed: true}, nil
		case 3:
			return store.FaceActionResult{}, fmt.Errorf("%w: not yours", store.ErrFaceOutOfScope)
		case 5:
			return store.FaceActionResult{}, fmt.Errorf("%w: linked already", store.ErrFaceAction)
		}
		return store.FaceActionResult{}, errors.New("database down")
	})
	ap := &Applier{Store: f}
	accept := staff(portalv1.FaceActionType_FACE_ACTION_TYPE_ACCEPT, func(m *portalv1.FaceAction) {
		m.ActionId, m.ProposalId = ids[3], "proposal:21"
	})
	orgAccept := staff(portalv1.FaceActionType_FACE_ACTION_TYPE_ACCEPT, func(m *portalv1.FaceAction) {
		m.ActionId, m.ProposalId = ids[6], "proposal:22"
		org(m)
	})
	f.outside = true
	if err := ap.ApplyFaceActions(context.Background(), []*portalv1.FaceAction{link(0, "fg:1"), link(1, "fg:2"), link(2, "fg:3"),
		accept, link(5, "fg:5"), orgAccept}); err != nil {
		t.Fatal(err)
	}
	if len(f.acted) != 4 || len(f.refused) != 4 || f.refused[ids[2]] != Refused || f.refused[ids[3]] != InvalidID {
		t.Fatalf("acted %d, refused %v", len(f.acted), f.refused)
	}
	for _, a := range f.acted {
		if !a.Answer {
			t.Fatalf("action %s not to be answered", a.ID)
		}
	}
	want := map[string]string{ids[2]: store.RefusedOutOfScope, ids[3]: store.RefusedInvalid, ids[5]: store.RefusedConflict,
		ids[6]: store.RefusedOutOfScope}
	if !reflect.DeepEqual(f.classes, want) || !f.decided[ids[0]] || f.decided[ids[1]] {
		t.Fatalf("classes %v, decided %v", f.classes, f.decided)
	}
	// Read again: the decided ones aren't tried (their outcome is sent again).
	if err := ap.ApplyFaceActions(context.Background(), []*portalv1.FaceAction{link(0, "fg:1"), link(2, "fg:3"), accept}); err != nil ||
		len(f.acted) != 4 {
		t.Fatalf("again: acted %d, %v", len(f.acted), err)
	}
	if err := ap.ApplyFaceActions(context.Background(), []*portalv1.FaceAction{link(4, "fg:4")}); err == nil || len(f.refused) != 4 ||
		f.decided[ids[4]] {
		t.Fatalf("an error: %v, refused %v", err, f.refused)
	}
	if err := ap.RefuseRecord(context.Background(), "00000000-0000-4000-8000-000000000008"); err != nil ||
		f.classes["00000000-0000-4000-8000-000000000008"] != store.RefusedInvalid {
		t.Fatalf("a record failing the contract: %v", err)
	}
}

// Several faces in one move (contracts v1.19.0; v1.18.0's own check still
// wants one).
func TestMapMoveSeveral(t *testing.T) {
	got, reason := Map(&portalv1.FaceAction{Action: portalv1.FaceActionType_FACE_ACTION_TYPE_MOVE, FaceIds: []string{"face:8", "face:9"}, FromGroupId: "fg:3"})
	if reason != "" || got.Face != 8 || !slices.Equal(got.Faces, []int64{8, 9}) || got.FromGroup != 3 || !got.NewGroup {
		t.Fatalf("%+v %q", got, reason)
	}
}
