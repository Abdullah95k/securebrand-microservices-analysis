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

// InvalidErasure is the error of a lifecycle.erasure.v1 record that can't be
// applied. It carries what an answer to the request needs, as far as the
// record says it, and never the subject's ID.
type InvalidErasure struct {
	RequestID, EventID, OrderRef string
	Subject                      string // core.ErasureAccount or core.ErasurePerson; "" when it says neither
	Platform                     string // an account's
	Reason                       string
}

func (e *InvalidErasure) Error() string {
	return strings.TrimSpace("lifecycle erasure "+e.RequestID) + ": " + e.Reason
}

// Answerable reports whether the request can be answered: the contract's
// answer names the request, the kind of subject and an account's platform.
func (e *InvalidErasure) Answerable() bool {
	return e.RequestID != "" && (e.Subject == core.ErasurePerson || e.Subject == core.ErasureAccount && knownPlatform(e.Platform))
}

// knownPlatform reports whether code is in the contract's registry.
func knownPlatform(code string) bool {
	_, ok := platformNames()[code]
	return ok
}

// DecodeLifecycleErasure decodes a lifecycle.erasure.v1 record (contracts
// v1.8.0, the owner's D-098). A tombstone (no value) gives nil. A record
// that fails the contract's checks (conformance.Erasure) is an error, an
// *InvalidErasure when it could be read: it is never applied, since what an
// erasure deletes doesn't come back. Errors never carry the subject's ID.
func DecodeLifecycleErasure(value []byte) (*core.PersonalErasure, error) {
	if value == nil {
		return nil, nil
	}
	var m lifecyclev1.Erasure
	if err := proto.Unmarshal(value, &m); err != nil {
		return nil, fmt.Errorf("lifecycle erasure: %w", err)
	}
	e := &core.PersonalErasure{EventID: m.GetEventId(), RequestID: m.GetRequestId(), Platform: m.GetPlatform(),
		SubjectID: m.GetSubjectId(), ReplacementID: m.GetReplacementId(), OrderRef: m.GetOwnerOrderRef()}
	if t := m.GetRequestedAt(); t != nil {
		e.RequestedAt = t.AsTime()
	}
	bad := &InvalidErasure{RequestID: e.RequestID, EventID: e.EventID, OrderRef: e.OrderRef, Platform: e.Platform}
	refuse := func(reason string) (*core.PersonalErasure, error) {
		bad.Reason = reason
		return nil, bad
	}
	switch m.GetSubjectType() {
	case lifecyclev1.SubjectType_SUBJECT_TYPE_ACCOUNT:
		e.Subject, bad.Subject = core.ErasureAccount, core.ErasureAccount
		if code := core.PlatformCode(e.SubjectID); knownPlatform(code) {
			bad.Platform = code
		}
	case lifecyclev1.SubjectType_SUBJECT_TYPE_PERSON:
		e.Subject, bad.Subject, bad.Platform = core.ErasurePerson, core.ErasurePerson, ""
	}
	switch {
	case e.RequestID == "":
		return refuse("no request_id")
	case core.NamesSubject(e.RequestID):
		// It can't be answered, or even logged, without naming the subject.
		bad.RequestID, bad.EventID = "", ""
		return refuse("its request_id names a subject")
	case e.Subject == "":
		return refuse(fmt.Sprintf("subject type %s", m.GetSubjectType()))
	case m.GetScope() != lifecyclev1.ErasureScope_ERASURE_SCOPE_PERSONAL_DATA:
		return refuse(fmt.Sprintf("scope %s, want personal data", m.GetScope()))
	case e.EventID == "":
		return refuse("no event_id")
	case !strings.HasPrefix(e.OrderRef, orderRef) || len(e.OrderRef) == len(orderRef):
		return refuse("no owner_order_ref (D-098/<request reference>)")
	case m.GetRequestedAt() == nil:
		return refuse("no requested_at")
	case e.Subject == core.ErasureAccount && !accountErasure(e):
		return refuse("an account needs <platform>:account:<id>, its platform and its replacement")
	case e.Subject == core.ErasurePerson && !personID.MatchString(e.SubjectID):
		return refuse("a person is person:<n>")
	case e.Subject == core.ErasurePerson && (e.Platform != "" || e.ReplacementID != ""):
		return refuse("a person has no platform and no replacement")
	}
	return e, nil
}

// orderRef starts the owner's order on every erasure (D-098).
const orderRef = "D-098/"

// accountErasure reports whether an account's erasure names an account of a
// known platform, that platform, and a replacement of its own form.
func accountErasure(e *core.PersonalErasure) bool {
	prefix := e.Platform + ":account:"
	rep := prefix + "erased:"
	return knownPlatform(e.Platform) && strings.HasPrefix(e.SubjectID, prefix) && len(e.SubjectID) > len(prefix) &&
		!core.IsReplacementID(e.SubjectID) && strings.HasPrefix(e.ReplacementID, rep) && len(e.ReplacementID) > len(rep)
}
