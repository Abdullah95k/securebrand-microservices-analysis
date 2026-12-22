package adapter

import (
	"errors"
	"strings"
	"testing"
	"time"

	portalv1 "github.com/abdullah95k/securebrand-contracts/gen/go/securebrand/portal/v1"
	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/types/known/timestamppb"
)

// TestDecodeTrackedNames: a record that passes the contract decodes, an
// empty list too; one that fails it, has no value, another key or bytes
// that don't decode is ErrTrackedNames, which says nothing of a name.
func TestDecodeTrackedNames(t *testing.T) {
	record := func(names ...string) []byte {
		m := &portalv1.TrackedNames{EventId: "e1", SentAt: timestamppb.New(time.Unix(1_800_000_000, 0))}
		for _, n := range names {
			m.Names = append(m.Names, &portalv1.TrackedName{Text: n})
		}
		b, err := proto.Marshal(m)
		if err != nil {
			t.Fatal(err)
		}
		return b
	}
	if m, err := DecodeTrackedNames([]byte("all"), record("korek", "زين")); err != nil || len(m.GetNames()) != 2 || m.GetEventId() != "e1" {
		t.Fatalf("%v %v", m, err)
	}
	if m, err := DecodeTrackedNames([]byte("all"), record()); err != nil || len(m.GetNames()) != 0 {
		t.Fatalf("an empty list: %v %v", m, err)
	}
	for name, r := range map[string]struct{ key, value []byte }{
		"no value":     {[]byte("all"), nil},
		"another key":  {[]byte("org-1"), record("korek")},
		"no key":       {nil, record("korek")},
		"not a record": {[]byte("all"), []byte("korek")},
		"not sorted":   {[]byte("all"), record("zain", "korek")},
		"twice":        {[]byte("all"), record("korek", "korek")},
		"one letter":   {[]byte("all"), record("k")},
		"nothing set":  {[]byte("all"), []byte{}},
	} {
		m, err := DecodeTrackedNames(r.key, r.value)
		if m != nil || !errors.Is(err, ErrTrackedNames) || strings.Contains(err.Error(), "korek") {
			t.Errorf("%s: %v %v", name, m, err)
		}
	}
}
