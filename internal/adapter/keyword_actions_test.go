package adapter

import (
	"errors"
	"strings"
	"testing"
	"time"

	contracts "github.com/abdullah95k/securebrand-contracts"
	"github.com/abdullah95k/securebrand-contracts/conformance"
	portalv1 "github.com/abdullah95k/securebrand-contracts/gen/go/securebrand/portal/v1"
	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/types/known/timestamppb"
)

// TestDecodeKeywordAction: a portal.keyword_actions.v1 record that passes
// the contract decodes; a tombstone gives nil; one that fails it, or
// doesn't decode, is ErrKeywordAction, with the action ID only when it is
// a well-formed one, and the error names no keyword ID.
func TestDecodeKeywordAction(t *testing.T) {
	const id = "0b6f5f2e-6f1a-4d8e-9c1e-1b2c3d4e5f60"
	key := contracts.KeywordID("zain-iraq", "ar", "#زين_كاش")
	record := func(edit func(*portalv1.KeywordAction)) []byte {
		m := &portalv1.KeywordAction{EventId: "e1", ActionId: id, Action: portalv1.KeywordActionType_KEYWORD_ACTION_TYPE_PIN,
			OccurredAt: timestamppb.New(time.Unix(1700000000, 0)), ActorUserId: "u1", ActorRole: portalv1.ActorRole_ACTOR_ROLE_STAFF_TEAM,
			ActorEntityId: conformance.StaffEntity, Surface: "staff_console", ClientBuild: "b1", KeywordId: key}
		if edit != nil {
			edit(m)
		}
		b, err := proto.Marshal(m)
		if err != nil {
			t.Fatal(err)
		}
		return b
	}
	m, got, err := DecodeKeywordAction(record(nil))
	if err != nil || m.GetKeywordId() != key || got != id {
		t.Fatalf("valid: %v %q %v", m, got, err)
	}
	if m, _, err := DecodeKeywordAction(nil); m != nil || err != nil {
		t.Fatalf("tombstone: %v %v", m, err)
	}
	// A pin by words fails the contract (a pin needs the keyword ID only).
	m, got, err = DecodeKeywordAction(record(func(m *portalv1.KeywordAction) { m.Spelling, m.Group = "#زين_كاش", "zain-iraq" }))
	if m != nil || !errors.Is(err, ErrKeywordAction) || got != id || strings.Contains(err.Error(), "zain") {
		t.Fatalf("pin by words: %v %q %v", m, got, err)
	}
	if _, got, err = DecodeKeywordAction(record(func(m *portalv1.KeywordAction) { m.ActionId = "A1" })); !errors.Is(err, ErrKeywordAction) ||
		got != "" {
		t.Fatalf("bad action ID: %q %v", got, err)
	}
	if _, _, err = DecodeKeywordAction([]byte{0xff, 0xff}); !errors.Is(err, ErrKeywordAction) {
		t.Fatalf("garbage: %v", err)
	}
}
