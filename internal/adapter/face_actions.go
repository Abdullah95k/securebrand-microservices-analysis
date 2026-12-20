package adapter

import (
	"errors"

	"github.com/abdullah95k/securebrand-contracts/conformance"
	portalv1 "github.com/abdullah95k/securebrand-contracts/gen/go/securebrand/portal/v1"
	"google.golang.org/protobuf/proto"
)

// ErrFaceActionRecord: a portal.face_actions.v1 record that doesn't decode
// or fails the contract's checks. It is counted and passed over, never
// applied.
var ErrFaceActionRecord = errors.New("face action fails the contract")

// DecodeFaceAction decodes a portal.face_actions.v1 record (contracts
// v1.9.0) and checks it against the contract (production mode). A
// tombstone (no value) gives nil. On ErrFaceActionRecord it also gives
// the action ID when it is a well-formed one ("" otherwise), for the log;
// the contract's own message is not kept.
func DecodeFaceAction(value []byte) (*portalv1.FaceAction, string, error) {
	if value == nil {
		return nil, "", nil
	}
	var m portalv1.FaceAction
	if err := proto.Unmarshal(value, &m); err != nil {
		return nil, "", ErrFaceActionRecord
	}
	id := m.GetActionId()
	if !actionUUID.MatchString(id) {
		id = ""
	}
	if err := conformance.FaceAction(&m, conformance.Options{Production: true}); err != nil {
		return nil, id, ErrFaceActionRecord
	}
	return &m, id, nil
}
