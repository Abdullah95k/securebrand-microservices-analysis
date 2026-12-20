package adapter

import (
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/abdullah95k/securebrand-contracts/conformance"
	portalv1 "github.com/abdullah95k/securebrand-contracts/gen/go/securebrand/portal/v1"
	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/types/known/timestamppb"
)

// TestDecodeFaceAction: a portal.face_actions.v1 record that passes the
// contract decodes; a tombstone gives nil; one that fails it, or doesn't
// decode, is ErrFaceActionRecord, with the action ID only when it is a
// well-formed one, and the error names no person.
func TestDecodeFaceAction(t *testing.T) {
	const id = "4c1a9d2e-7b3f-4e5a-8c6d-0e1f2a3b4c5d"
	record := func(edit func(*portalv1.FaceAction)) []byte {
		m := &portalv1.FaceAction{EventId: "e1", ActionId: id, Action: portalv1.FaceActionType_FACE_ACTION_TYPE_DEFINE,
			OccurredAt: timestamppb.New(time.Unix(1700000000, 0)), ActorUserId: "u1", ActorRole: portalv1.ActorRole_ACTOR_ROLE_ORG_ADMIN,
			ActorEntityId: "org:7", Surface: "portal", ClientBuild: "b1", GroupIds: []string{"fg:12"},
			PersonRef: "9a8b7c6d-5e4f-4a3b-8c2d-1e0f9a8b7c6d", DisplayName: "Person Twelve"}
		if edit != nil {
			edit(m)
		}
		b, err := proto.Marshal(m)
		if err != nil {
			t.Fatal(err)
		}
		return b
	}
	m, got, err := DecodeFaceAction(record(nil))
	if err != nil || m.GetDisplayName() != "Person Twelve" || got != id {
		t.Fatalf("valid: %v %q %v", m, got, err)
	}
	if m, _, err := DecodeFaceAction(nil); m != nil || err != nil {
		t.Fatalf("tombstone: %v %v", m, err)
	}
	// Seeding is for our team only.
	m, got, err = DecodeFaceAction(record(func(m *portalv1.FaceAction) { m.SeedAccountId = "fb:account:1" }))
	if m != nil || !errors.Is(err, ErrFaceActionRecord) || got != id || strings.Contains(err.Error(), "Twelve") {
		t.Fatalf("an organisation seeding: %v %q %v", m, got, err)
	}
	m, _, err = DecodeFaceAction(record(func(m *portalv1.FaceAction) { m.ActorEntityId = conformance.StaffEntity }))
	if m != nil || !errors.Is(err, ErrFaceActionRecord) {
		t.Fatalf("an organisation's user as our team's entity: %v %v", m, err)
	}
	if _, got, err = DecodeFaceAction(record(func(m *portalv1.FaceAction) { m.ActionId = "A1" })); !errors.Is(err, ErrFaceActionRecord) ||
		got != "" {
		t.Fatalf("bad action ID: %q %v", got, err)
	}
	if _, _, err = DecodeFaceAction([]byte{0xff, 0xff}); !errors.Is(err, ErrFaceActionRecord) {
		t.Fatalf("garbage: %v", err)
	}
}
