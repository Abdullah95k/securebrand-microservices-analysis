package adapter

import (
	"errors"

	"github.com/abdullah95k/securebrand-contracts/conformance"
	portalv1 "github.com/abdullah95k/securebrand-contracts/gen/go/securebrand/portal/v1"
	"github.com/google/uuid"
	"google.golang.org/protobuf/proto"
)

// ErrTrackedBrand: a portal.tracked_brands.v1 record that doesn't decode,
// fails the contract's checks or has another key than its brand_ref. The
// contract's own message is not kept.
var ErrTrackedBrand = errors.New("tracked brand record fails the contract")

// BrandRef returns a record's key when it is a brand's reference (a
// lower-case UUID), else "".
func BrandRef(key []byte) string {
	if id, err := uuid.ParseBytes(key); err == nil && id.String() == string(key) {
		return id.String()
	}
	return ""
}

// DecodeTrackedBrand decodes a portal.tracked_brands.v1 record that has a
// value (contracts v1.17.0) and checks it against the contract (production
// mode). For one that fails, ref and event still name it when they can be
// told: a key that is a reference, and is the record's own.
func DecodeTrackedBrand(key, value []byte) (m *portalv1.TrackedBrand, ref, event string, err error) {
	m = &portalv1.TrackedBrand{}
	if err := proto.Unmarshal(value, m); err != nil {
		return nil, BrandRef(key), "", ErrTrackedBrand
	}
	ref = BrandRef(key)
	if ref != m.GetBrandRef() {
		return nil, "", m.GetEventId(), ErrTrackedBrand
	}
	if err := conformance.TrackedBrand(m, conformance.Options{Production: true}); err != nil || ref == "" {
		return nil, ref, m.GetEventId(), ErrTrackedBrand
	}
	return m, ref, m.GetEventId(), nil
}
