package adapter

import (
	"errors"

	"github.com/abdullah95k/securebrand-contracts/conformance"
	portalv1 "github.com/abdullah95k/securebrand-contracts/gen/go/securebrand/portal/v1"
	"google.golang.org/protobuf/proto"

	"github.com/abdullah95k/securebrand-microservices-analysis/internal/topics"
)

// ErrTrackedNames: a portal.tracked_names.v1 record that doesn't decode,
// fails the contract's checks, has no value (a tombstone never means "no
// names") or another key. It is passed over: the last good set stays. The
// contract's own message is not kept, though it names no name either.
var ErrTrackedNames = errors.New("tracked names record fails the contract")

// DecodeTrackedNames decodes a portal.tracked_names.v1 record (contracts
// v1.16.0) and checks it against the contract (production mode).
func DecodeTrackedNames(key, value []byte) (*portalv1.TrackedNames, error) {
	if value == nil || string(key) != topics.TrackedNamesKey {
		return nil, ErrTrackedNames
	}
	var m portalv1.TrackedNames
	if err := proto.Unmarshal(value, &m); err != nil {
		return nil, ErrTrackedNames
	}
	if err := conformance.TrackedNames(&m, conformance.Options{Production: true}); err != nil {
		return nil, ErrTrackedNames
	}
	return &m, nil
}
