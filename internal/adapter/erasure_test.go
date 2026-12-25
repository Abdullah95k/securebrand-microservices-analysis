package adapter

import (
	"errors"
	"fmt"
	"reflect"
	"slices"
	"strings"
	"testing"
	"time"

	contracts "github.com/abdullah95k/securebrand-contracts"
	"github.com/abdullah95k/securebrand-contracts/conformance"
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
// else is refused, as the contract's own check refuses it, and the error never
// names the subject. It says what an answer needs when the record does.
func TestDecodeLifecycleErasure(t *testing.T) {
	e, err := DecodeLifecycleErasure(lifecycleRecord(t, nil))
	if err != nil {
		t.Fatal(err)
	}
	want := core.PersonalErasure{EventID: "e1", RequestID: "r1", Subject: core.ErasureAccount, Platform: "tt", SubjectID: "tt:account:123",
		ReplacementID: "tt:account:erased:abc", OrderRef: "D-098/1", RequestedAt: time.Unix(1700000000, 0).UTC()}
	if !reflect.DeepEqual(*e, want) {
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
	noAnswer := map[string]bool{"no request id": true, "no subject type": true, "request names an account": true, "request names a person": true,
		"unknown platform": true}
	for name, edit := range map[string]func(*lifecyclev1.Erasure){
		"no request id":            func(m *lifecyclev1.Erasure) { m.RequestId = "" },
		"no event id":              func(m *lifecyclev1.Erasure) { m.EventId = "" },
		"no order":                 func(m *lifecyclev1.Erasure) { m.OwnerOrderRef = "" },
		"bare order":               func(m *lifecyclev1.Erasure) { m.OwnerOrderRef = "D-098/" },
		"no time":                  func(m *lifecyclev1.Erasure) { m.RequestedAt = nil },
		"empty platform":           func(m *lifecyclev1.Erasure) { m.Platform = "" },
		"another platform's":       func(m *lifecyclev1.Erasure) { m.Platform = "ig" },
		"request names an account": func(m *lifecyclev1.Erasure) { m.RequestId = "er:" + m.GetSubjectId() },
		"request names a person": func(m *lifecyclev1.Erasure) {
			m.SubjectType, m.SubjectId, m.Platform, m.ReplacementId = lifecyclev1.SubjectType_SUBJECT_TYPE_PERSON, "person:42", "", ""
			m.RequestId = "person:42"
		},
		"unknown platform": func(m *lifecyclev1.Erasure) {
			m.Platform, m.SubjectId, m.ReplacementId = "zz", "zz:account:1", "zz:account:erased:a"
		},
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
		if conformance.Erasure(&m, conformance.Options{}) == nil && !core.NamesSubject(m.GetRequestId()) {
			t.Errorf("%s: refused, but it passes the contract's check", name)
		}
		var bad *InvalidErasure
		if !errors.As(err, &bad) || bad.Answerable() == noAnswer[name] {
			t.Errorf("%s: %#v answerable %v", name, err, bad.Answerable())
			continue
		}
		if bad.Answerable() && (bad.RequestID != "r1" || bad.Subject == core.ErasureAccount && bad.Platform != "tt" && name != "another platform's") {
			t.Errorf("%s: %+v", name, *bad)
		}
	}
	if _, err := DecodeLifecycleErasure([]byte{0xff, 0xff}); err == nil {
		t.Error("garbage accepted")
	}
}

// TestErasureOtherIDs: a Facebook account's request may bring the hash of
// the person's handle and other IDs of the same form (contracts v1.18.0);
// anything else in their place, or on another subject, is refused, exactly
// where the contract's own check refuses it.
func TestErasureOtherIDs(t *testing.T) {
	hash := contracts.FacebookHandleSHA256("Some.One")
	fb := func(hash string, ids ...string) func(*lifecyclev1.Erasure) {
		return func(m *lifecyclev1.Erasure) {
			m.Platform, m.SubjectId, m.ReplacementId = "fb", "fb:account:pfbidA", "fb:account:erased:abc"
			m.SubjectHandleSha256, m.SubjectAliases = hash, ids
		}
	}
	many := make([]string, core.MaxErasureIDs+1)
	for i := range many {
		many[i] = fmt.Sprintf("fb:account:%d", i+1)
	}
	for name, c := range map[string]struct {
		edit func(*lifecyclev1.Erasure)
		want bool
	}{
		"neither":               {fb(""), true},
		"both":                  {fb(hash, "fb:account:pfbidB", "fb:account:12"), true},
		"as many as can be":     {fb("", many[1:]...), true},
		"too many":              {fb("", many...), false},
		"a handle":              {fb("some.one"), false},
		"capitals":              {fb(strings.ToUpper(hash)), false},
		"the hash of no handle": {fb("524c81e76b873b24c7c253e55cd2e6316c7f54660bb5f15389c763b884888180"), false},
		"another platform's ID": {fb("", "tt:account:1"), false},
		"a post":                {fb("", "fb:post:1"), false},
		"a replacement":         {fb("", "fb:account:erased:x"), false},
		"an empty ID":           {fb("", "fb:account:"), false},
		"the subject":           {fb("", "fb:account:pfbidA"), false},
		"one twice":             {fb("", "fb:account:1", "fb:account:1"), false},
		"on TikTok, a hash":     {func(m *lifecyclev1.Erasure) { m.SubjectHandleSha256 = hash }, false},
		"on TikTok, an ID":      {func(m *lifecyclev1.Erasure) { m.SubjectAliases = []string{"tt:account:1"} }, false},
		"a person": {func(m *lifecyclev1.Erasure) {
			m.SubjectType, m.SubjectId, m.Platform, m.ReplacementId = lifecyclev1.SubjectType_SUBJECT_TYPE_PERSON, "person:42", "", ""
			m.SubjectHandleSha256 = hash
		}, false},
	} {
		value := lifecycleRecord(t, c.edit)
		var m lifecyclev1.Erasure
		if err := proto.Unmarshal(value, &m); err != nil {
			t.Fatal(err)
		}
		e, err := DecodeLifecycleErasure(value)
		if (err == nil) != c.want || (conformance.Erasure(&m, conformance.Options{}) == nil) != c.want {
			t.Errorf("%s: %v (the contract: %v), want accepted %v", name, err, conformance.Erasure(&m, conformance.Options{}), c.want)
			continue
		}
		if c.want && (e.SubjectHandleHash != m.GetSubjectHandleSha256() || !slices.Equal(e.SubjectAliases, m.GetSubjectAliases())) {
			t.Errorf("%s: %+v", name, *e)
		}
	}
}
