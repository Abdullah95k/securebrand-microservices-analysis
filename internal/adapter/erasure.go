package adapter

import (
	"fmt"
	"regexp"
	"strings"

	lifecyclev1 "github.com/abdullah95k/securebrand-contracts/gen/go/securebrand/lifecycle/v1"
	"google.golang.org/protobuf/proto"

	"github.com/abdullah95k/securebrand-microservices-analysis/internal/core"
)

var personID = regexp.MustCompile(`^person:[1-9][0-9]*$`)

// DecodeLifecycleErasure decodes a lifecycle.erasure.v1 record (contracts
// v1.8.0, the owner's D-098). A tombstone (no value) gives nil. A record
// that isn't a personal-data erasure of an account with its replacement,
// or of a person ("person:<n>"), is an error: it is counted, never
// applied. Errors never carry the subject's ID.
func DecodeLifecycleErasure(value []byte) (*core.PersonalErasure, error) {
	if value == nil {
		return nil, nil
	}
	var m lifecyclev1.Erasure
	if err := proto.Unmarshal(value, &m); err != nil {
		return nil, fmt.Errorf("lifecycle erasure: %w", err)
	}
	if m.GetRequestId() == "" {
		return nil, fmt.Errorf("lifecycle erasure without request_id")
	}
	if m.GetScope() != lifecyclev1.ErasureScope_ERASURE_SCOPE_PERSONAL_DATA {
		return nil, fmt.Errorf("lifecycle erasure %s: scope %s, want personal data", m.GetRequestId(), m.GetScope())
	}
	e := &core.PersonalErasure{EventID: m.GetEventId(), RequestID: m.GetRequestId(), Platform: m.GetPlatform(),
		SubjectID: m.GetSubjectId(), ReplacementID: m.GetReplacementId(), OrderRef: m.GetOwnerOrderRef()}
	if t := m.GetRequestedAt(); t != nil {
		e.RequestedAt = t.AsTime()
	}
	switch m.GetSubjectType() {
	case lifecyclev1.SubjectType_SUBJECT_TYPE_ACCOUNT:
		e.Subject = core.ErasureAccount
		code := core.PlatformCode(e.SubjectID)
		if code == "" || !strings.HasPrefix(e.SubjectID, code+":account:") || len(e.SubjectID) == len(code+":account:") ||
			core.IsReplacementID(e.SubjectID) || !strings.HasPrefix(e.ReplacementID, code+":account:erased:") ||
			len(e.ReplacementID) == len(code+":account:erased:") {
			return nil, fmt.Errorf("lifecycle erasure %s: an account needs <platform>:account:<id> and its replacement", e.RequestID)
		}
	case lifecyclev1.SubjectType_SUBJECT_TYPE_PERSON:
		e.Subject = core.ErasurePerson
		if !personID.MatchString(e.SubjectID) {
			return nil, fmt.Errorf("lifecycle erasure %s: a person is person:<n>", e.RequestID)
		}
	default:
		return nil, fmt.Errorf("lifecycle erasure %s: subject type %s", e.RequestID, m.GetSubjectType())
	}
	return e, nil
}
