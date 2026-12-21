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

// TestDecodeClientSources: a portal.client_sources.v1 record that passes
// the contract decodes; one that fails it is ErrClientSources, with the
// organisation and event IDs to name it when they can be read and the ID
// is well formed and the record's key; a record with no value, a key other
// than its client_id or bytes that don't decode names nothing. The error
// never names an account.
func TestDecodeClientSources(t *testing.T) {
	const client = "00000000-0000-4000-8000-0000000000aa"
	record := func(edit func(*portalv1.ClientSources)) []byte {
		m := &portalv1.ClientSources{EventId: "e1", ClientId: client, SentAt: timestamppb.New(time.Unix(1700000000, 0)),
			Accounts: []*portalv1.SourceAccount{
				{AccountId: "fb:account:100000000000001", Role: portalv1.SourceRole_SOURCE_ROLE_WATCHED},
				{AccountId: "tt:account:222", Role: portalv1.SourceRole_SOURCE_ROLE_OWN},
			}}
		if edit != nil {
			edit(m)
		}
		b, err := proto.Marshal(m)
		if err != nil {
			t.Fatal(err)
		}
		return b
	}
	m, c, e, err := DecodeClientSources([]byte(client), record(nil))
	if err != nil || c != client || e != "e1" || len(m.GetAccounts()) != 2 {
		t.Fatalf("valid: %v %q %q %v", m, c, e, err)
	}
	// Empty and open: valid (no checked public page).
	if _, _, _, err := DecodeClientSources([]byte(client), record(func(m *portalv1.ClientSources) { m.Accounts = nil })); err != nil {
		t.Fatalf("empty: %v", err)
	}
	// Failing the contract: named.
	for name, edit := range map[string]func(*portalv1.ClientSources){
		"out of order":   func(m *portalv1.ClientSources) { m.Accounts[0], m.Accounts[1] = m.Accounts[1], m.Accounts[0] },
		"a page ID":      func(m *portalv1.ClientSources) { m.Accounts[1].AccountId = "fb:page:222" },
		"a replacement":  func(m *portalv1.ClientSources) { m.Accounts[1].AccountId = "tt:account:erased:ab12" },
		"closed, listed": func(m *portalv1.ClientSources) { m.Closed = true },
	} {
		m, c, e, err := DecodeClientSources([]byte(client), record(edit))
		if m != nil || !errors.Is(err, ErrClientSources) || c != client || e != "e1" ||
			strings.Contains(err.Error(), "account:") {
			t.Errorf("%s: %v %q %q %v", name, m, c, e, err)
		}
	}
	// Nothing to name.
	for name, rec := range map[string]struct{ key, value []byte }{
		"no value":         {[]byte(client), nil},
		"not a record":     {[]byte(client), []byte{0xff, 0xff}},
		"another key":      {[]byte("00000000-0000-4000-8000-0000000000bb"), record(nil)},
		"a name as client": {[]byte("Demo"), record(func(m *portalv1.ClientSources) { m.ClientId = "Demo" })},
	} {
		m, c, e, err := DecodeClientSources(rec.key, rec.value)
		if m != nil || !errors.Is(err, ErrClientSources) || c != "" || e != "" {
			t.Errorf("%s: %v %q %q %v", name, m, c, e, err)
		}
	}
}
