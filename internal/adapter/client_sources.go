package adapter

import (
	"errors"

	"github.com/abdullah95k/securebrand-contracts/conformance"
	portalv1 "github.com/abdullah95k/securebrand-contracts/gen/go/securebrand/portal/v1"
	"google.golang.org/protobuf/proto"
)

// ErrClientSources: a portal.client_sources.v1 record that doesn't decode,
// fails the contract's checks, has no value (the topic has no tombstones)
// or a key other than its client_id. It is passed over, never applied: the
// organisation's last good set stays.
var ErrClientSources = errors.New("client sources record fails the contract")

// DecodeClientSources decodes a portal.client_sources.v1 record (contracts
// v1.13.0) and checks it against the contract (production mode). On
// ErrClientSources it still gives the organisation's ID and the record's
// event_id when they can be read and the ID is a well-formed one that is
// the record's key ("" when not), so the record can be named in the
// acknowledgement; the contract's own message is not kept, since it may
// name an account.
func DecodeClientSources(key, value []byte) (*portalv1.ClientSources, string, string, error) {
	if value == nil {
		return nil, "", "", ErrClientSources
	}
	var m portalv1.ClientSources
	if err := proto.Unmarshal(value, &m); err != nil {
		return nil, "", "", ErrClientSources
	}
	client, event := m.GetClientId(), m.GetEventId()
	if !actionUUID.MatchString(client) || string(key) != client {
		return nil, "", "", ErrClientSources
	}
	if err := conformance.ClientSources(&m, conformance.Options{Production: true}); err != nil {
		return nil, client, event, ErrClientSources
	}
	return &m, client, event, nil
}
