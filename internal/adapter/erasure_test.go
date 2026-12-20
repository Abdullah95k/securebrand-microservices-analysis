package adapter

import (
	"strings"
	"testing"
	"time"

	lifecyclev1 "github.com/abdullah95k/securebrand-contracts/gen/go/securebrand/lifecycle/v1"
	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/types/known/timestamppb"

	"github.com/abdullah95k/securebrand-microservices-analysis/internal/core"
)

func lifecycleRecord(t *testing.T, edit func(*lifecyclev1.Erasure)) []byte {
	t.Helper()
	m := &lifecyclev1.Erasure{EventId: "e1", RequestId: "r1", SubjectType: lifecyclev1.SubjectType_SUBJECT_TYPE_ACCOUNT,
		SubjectId: "tt:account:123", Platform: "tt", Scope: lifecyclev1.ErasureScope_ERASURE_SCOPE_PERSONAL_DATA,
		ReplacementId: "tt:account:erased:abc", OwnerOrderRef: "D-098/1", RequestedAt: timestamppb.New(time.Unix(1700000000, 0))}
	if edit != nil {
		edit(m)
	}
	b, err := proto.Marshal(m)
	if err != nil {
		t.Fatal(err)
	}
	return b
}

// TestDecodeLifecycleErasure: an account's personal-data erasure with its
// replacement, and a person's, are decoded; a tombstone gives nil; anything
// else is refused, and the error never names the subject.
func TestDecodeLifecycleErasure(t *testing.T) {
	e, err := DecodeLifecycleErasure(lifecycleRecord(t, nil))
	if err != nil {
		t.Fatal(err)
	}
	want := core.PersonalErasure{EventID: "e1", RequestID: "r1", Subject: core.ErasureAccount, Platform: "tt", SubjectID: "tt:account:123",
		ReplacementID: "tt:account:erased:abc", OrderRef: "D-098/1", RequestedAt: time.Unix(1700000000, 0).UTC()}
	if *e != want {
		t.Fatalf("got %+v\nwant %+v", *e, want)
	}
	e, err = DecodeLifecycleErasure(lifecycleRecord(t, func(m *lifecyclev1.Erasure) {
		m.SubjectType, m.SubjectId, m.Platform, m.ReplacementId = lifecyclev1.SubjectType_SUBJECT_TYPE_PERSON, "person:42", "", ""
	}))
	if err != nil || e.Subject != core.ErasurePerson || e.SubjectID != "person:42" {
		t.Fatalf("person: %+v %v", e, err)
	}
	if e, err := DecodeLifecycleErasure(nil); e != nil || err != nil {
		t.Fatalf("tombstone: %+v %v", e, err)
	}
	for name, edit := range map[string]func(*lifecyclev1.Erasure){
		"no request id":       func(m *lifecyclev1.Erasure) { m.RequestId = "" },
		"no scope":            func(m *lifecyclev1.Erasure) { m.Scope = lifecyclev1.ErasureScope_ERASURE_SCOPE_UNSPECIFIED },
		"no subject type":     func(m *lifecyclev1.Erasure) { m.SubjectType = lifecyclev1.SubjectType_SUBJECT_TYPE_UNSPECIFIED },
		"no replacement":      func(m *lifecyclev1.Erasure) { m.ReplacementId = "" },
		"bare replacement":    func(m *lifecyclev1.Erasure) { m.ReplacementId = "tt:account:erased:" },
		"other platform":      func(m *lifecyclev1.Erasure) { m.ReplacementId = "fb:account:erased:abc" },
		"not an account":      func(m *lifecyclev1.Erasure) { m.SubjectId = "tt:post:123" },
		"bare account":        func(m *lifecyclev1.Erasure) { m.SubjectId = "tt:account:" },
		"no platform":         func(m *lifecyclev1.Erasure) { m.SubjectId = "123" },
		"already replaced":    func(m *lifecyclev1.Erasure) { m.SubjectId = "tt:account:erased:old" },
		"person with account": func(m *lifecyclev1.Erasure) { m.SubjectType = lifecyclev1.SubjectType_SUBJECT_TYPE_PERSON },
		"person zero": func(m *lifecyclev1.Erasure) {
			m.SubjectType, m.SubjectId = lifecyclev1.SubjectType_SUBJECT_TYPE_PERSON, "person:0"
		},
		"person name": func(m *lifecyclev1.Erasure) {
			m.SubjectType, m.SubjectId = lifecyclev1.SubjectType_SUBJECT_TYPE_PERSON, "person:x"
		},
	} {
		value := lifecycleRecord(t, edit)
		var m lifecyclev1.Erasure
		_ = proto.Unmarshal(value, &m)
		e, err := DecodeLifecycleErasure(value)
		if err == nil {
			t.Errorf("%s: accepted %+v", name, e)
			continue
		}
		if id := m.GetSubjectId(); id != "" && strings.Contains(err.Error(), id) {
			t.Errorf("%s: the error names the subject: %v", name, err)
		}
	}
	if _, err := DecodeLifecycleErasure([]byte{0xff, 0xff}); err == nil {
		t.Error("garbage accepted")
	}
}
