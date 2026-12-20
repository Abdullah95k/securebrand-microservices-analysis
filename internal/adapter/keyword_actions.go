package adapter

import (
	"errors"
	"regexp"

	"github.com/abdullah95k/securebrand-contracts/conformance"
	portalv1 "github.com/abdullah95k/securebrand-contracts/gen/go/securebrand/portal/v1"
	"google.golang.org/protobuf/proto"
)

var actionUUID = regexp.MustCompile(`^[0-9a-f]{8}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{12}$`)

// ErrKeywordAction: a portal.keyword_actions.v1 record that doesn't decode
// or fails the contract's checks. It is counted and passed over, never
// applied.
var ErrKeywordAction = errors.New("keyword action fails the contract")

// DecodeKeywordAction decodes a portal.keyword_actions.v1 record (contracts
// v1.10.0) and checks it against the contract (production mode). A
// tombstone (no value) gives nil. On ErrKeywordAction it also gives the
// action ID when it is a well-formed one ("" otherwise), for the log: the
// contract's own message is not kept, since it may name a keyword ID, which
// holds a group and a term.
func DecodeKeywordAction(value []byte) (*portalv1.KeywordAction, string, error) {
	if value == nil {
		return nil, "", nil
	}
	var m portalv1.KeywordAction
	if err := proto.Unmarshal(value, &m); err != nil {
		return nil, "", ErrKeywordAction
	}
	id := m.GetActionId()
	if !actionUUID.MatchString(id) {
		id = ""
	}
	if err := conformance.KeywordAction(&m, conformance.Options{Production: true}); err != nil {
		return nil, id, ErrKeywordAction
	}
	return &m, id, nil
}
