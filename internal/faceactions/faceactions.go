// Package faceactions applies the portal's face actions
// (portal.face_actions.v1, contracts v1.9.0; REQ-028 F5) with the same
// rules as the CLI's (store.FaceAct): what each actor may touch, the
// entity's media checked again, a link by an entity's user put to our team
// to confirm, every applied action kept under the portal's action ID with
// what it changed, for undo. The changes go out on analysis.persons.v1,
// analysis.face_groups.v1, analysis.face_proposals.v1 and
// analysis.media_faces.v1 through the face publish job, as the CLI's do.
//
// Every action type of the contract is mapped: a group or one face linked
// or unlinked (one face apart from its group); a group or faces defined as
// a new person, the portal's person_ref kept with it, seeded from an
// account in the same action by our team; groups merged; people merged
// (our team); a face moved from a group or a person to a group, a new
// group or a person; faces marked not faces; a proposal accepted or
// rejected; an action undone (an organisation's user: any action of its
// organisation's users).
package faceactions

import (
	"context"
	"log/slog"
	"strconv"
	"strings"

	portalv1 "github.com/abdullah95k/securebrand-contracts/gen/go/securebrand/portal/v1"

	"github.com/abdullah95k/securebrand-microservices-analysis/internal/ametrics"
	"github.com/abdullah95k/securebrand-microservices-analysis/internal/store"
)

// Outcomes, the face_actions_total metric's outcome label. Refusal
// reasons are kept with the refused action; every action is answered on
// analysis.face_action_outcomes.v1 (contracts v1.13.0), its first outcome
// again when it was decided before.
const (
	Applied  = "applied"
	Replayed = "replayed" // decided before: nothing changed, its first outcome sent again
	Refused  = "refused"  // against the rules (the engine's refusal)
	// InvalidID: an ID the contract doesn't check, such as a proposal ID
	// that isn't prop:<n>, or a number too large.
	InvalidID = "invalid_id"
)

// Store is what the applier needs (store.Store).
type Store interface {
	FaceAct(ctx context.Context, a store.FaceAction) (store.FaceActionResult, error)
	FaceOutsideEntity(ctx context.Context, a store.FaceAction) (bool, error)
	ResendFaceOutcome(ctx context.Context, actionID string) (bool, error)
	RefuseFaceAction(ctx context.Context, r store.FaceRefusal) error
	RefuseFaceRecord(ctx context.Context, actionID string) error
}

// Applier applies the portal's face actions, in order. Logs carry the
// action ID, the action and the outcome only: never a person's name, a
// person, an account or the engine's message.
type Applier struct {
	Store Store
}

// ApplyFaceActions applies a batch in order. An error other than a
// refusal stops the batch, to be tried again: what was applied before it
// is replayed, changing nothing.
func (ap *Applier) ApplyFaceActions(ctx context.Context, actions []*portalv1.FaceAction) error {
	for _, m := range actions {
		outcome, changed, err := ap.apply(ctx, m)
		if err != nil {
			return err
		}
		name := ActionName(m.GetAction())
		ametrics.FaceActions.WithLabelValues(name, outcome).Inc()
		switch outcome {
		case Applied, Replayed:
			slog.Info("face actions: action", "action_id", m.GetActionId(), "action", name, "outcome", outcome, "changed", changed)
		default:
			slog.Warn("face actions: action refused", "action_id", m.GetActionId(), "action", name, "outcome", outcome)
		}
	}
	return nil
}

// RefuseRecord answers an action whose record fails the contract but
// names a well-formed action ID: refused as invalid (its first outcome,
// if it was answered before).
func (ap *Applier) RefuseRecord(ctx context.Context, actionID string) error {
	return ap.Store.RefuseFaceRecord(ctx, actionID)
}

func (ap *Applier) apply(ctx context.Context, m *portalv1.FaceAction) (string, int, error) {
	done, err := ap.Store.ResendFaceOutcome(ctx, m.GetActionId())
	if err != nil || done {
		return Replayed, 0, err
	}
	a, reason := Map(m)
	class := store.RefusedInvalid
	if reason == "" {
		a.Answer = true
		res, err := ap.Store.FaceAct(ctx, a)
		switch {
		case err == nil && res.Replayed:
			return Replayed, 0, nil
		case err == nil:
			return Applied, res.Changed, nil
		case store.FaceRefusalClass(err) != "":
			reason, class = Refused, store.FaceRefusalClass(err)
		default:
			return "", 0, err
		}
	} else {
		// An organisation is answered out of scope first, whatever else
		// is wrong (contracts v1.13.0): the well-formed IDs are checked.
		outside, err := ap.Store.FaceOutsideEntity(ctx, a)
		if err != nil {
			return "", 0, err
		}
		if outside {
			class = store.RefusedOutOfScope
		}
	}
	err = ap.Store.RefuseFaceAction(ctx, store.FaceRefusal{ActionID: m.GetActionId(), Action: ActionName(m.GetAction()),
		OccurredAt: m.GetOccurredAt().AsTime(), UserID: m.GetActorUserId(), Role: roleName(m.GetActorRole()),
		Entity: m.GetActorEntityId(), Reason: reason, Class: class})
	if err == nil {
		ametrics.FaceRefusals.WithLabelValues(class).Inc()
	}
	return reason, 0, err
}

// ActionName is an action type's name in lower case, as kept and counted:
// link, define, merge_groups, merge_persons, move, not_a_face, unlink,
// accept, reject, undo.
func ActionName(t portalv1.FaceActionType) string {
	return strings.ToLower(strings.TrimPrefix(t.String(), "FACE_ACTION_TYPE_"))
}

func roleName(r portalv1.ActorRole) string {
	return strings.ToLower(strings.TrimPrefix(r.String(), "ACTOR_ROLE_"))
}

// Actor is who takes an action, for the engine: our admin and team act on
// everything; an organisation's user ("portal:<user>", their entity) on
// faces in their entity's media only, and their links wait for our team.
func Actor(m *portalv1.FaceAction) store.FaceActor {
	a := store.FaceActor{ID: "portal:" + m.GetActorUserId()}
	switch m.GetActorRole() {
	case portalv1.ActorRole_ACTOR_ROLE_STAFF_ADMIN:
		a.Role = store.FaceRoleAdmin
	case portalv1.ActorRole_ACTOR_ROLE_STAFF_TEAM:
		a.Role = store.FaceRoleTeam
	default:
		a.Role, a.Entity = store.FaceRoleEntity, m.GetActorEntityId()
	}
	return a
}

// id reads "<prefix><n>": 0 when empty, -1 when not well formed.
func id(prefix, s string) int64 {
	if s == "" {
		return 0
	}
	n, err := strconv.ParseInt(strings.TrimPrefix(s, prefix), 10, 64)
	if !strings.HasPrefix(s, prefix) || err != nil || n <= 0 {
		return -1
	}
	return n
}

// Map turns a record that passed the contract into the engine's action,
// or gives why it can't be taken (InvalidID).
func Map(m *portalv1.FaceAction) (store.FaceAction, string) {
	a := store.FaceAction{ID: m.GetActionId(), At: m.GetOccurredAt().AsTime(), Actor: Actor(m), Note: strings.TrimSpace(m.GetReason())}
	bad := false
	ids := func(prefix string, ss []string) []int64 {
		var out []int64
		for _, s := range ss {
			n := id(prefix, s)
			bad = bad || n < 0
			out = append(out, n)
		}
		return out
	}
	one := func(prefix, s string) int64 {
		n := id(prefix, s)
		bad = bad || n < 0
		return n
	}
	faces, groups := ids("face:", m.GetFaceIds()), ids("fg:", m.GetGroupIds())
	person := one("person:", m.GetPersonId())
	first := func(ids []int64) int64 {
		if len(ids) == 0 {
			return 0
		}
		return ids[0]
	}
	switch m.GetAction() {
	case portalv1.FaceActionType_FACE_ACTION_TYPE_LINK, portalv1.FaceActionType_FACE_ACTION_TYPE_UNLINK:
		a.Kind = store.FaceActLink
		if m.GetAction() == portalv1.FaceActionType_FACE_ACTION_TYPE_UNLINK {
			a.Kind = store.FaceActUnlink
		}
		a.Group, a.Face, a.Person = first(groups), first(faces), person
	case portalv1.FaceActionType_FACE_ACTION_TYPE_DEFINE:
		a.Kind, a.Name, a.PersonRef = store.FaceActDefine, strings.TrimSpace(m.GetDisplayName()), m.GetPersonRef()
		a.Group, a.Faces, a.Account = first(groups), faces, m.GetSeedAccountId()
	case portalv1.FaceActionType_FACE_ACTION_TYPE_MERGE_GROUPS:
		a.Kind, a.Groups, a.Into = store.FaceActMerge, groups, one("fg:", m.GetTargetGroupId())
	case portalv1.FaceActionType_FACE_ACTION_TYPE_MERGE_PERSONS:
		a.Kind, a.Person, a.IntoPerson = store.FaceActMergePersons, person, one("person:", m.GetTargetPersonId())
	case portalv1.FaceActionType_FACE_ACTION_TYPE_MOVE:
		a.Kind, a.Face = store.FaceActMove, first(faces)
		if len(faces) > 1 {
			a.Faces = faces
		}
		a.FromGroup, a.FromPerson = one("fg:", m.GetFromGroupId()), one("person:", m.GetFromPersonId())
		a.Into, a.IntoPerson = one("fg:", m.GetTargetGroupId()), one("person:", m.GetTargetPersonId())
		a.NewGroup = a.Into == 0 && a.IntoPerson == 0
	case portalv1.FaceActionType_FACE_ACTION_TYPE_NOT_A_FACE:
		a.Kind, a.Faces = store.FaceActNotFace, faces
	case portalv1.FaceActionType_FACE_ACTION_TYPE_ACCEPT, portalv1.FaceActionType_FACE_ACTION_TYPE_REJECT:
		a.Kind = store.FaceActAccept
		if m.GetAction() == portalv1.FaceActionType_FACE_ACTION_TYPE_REJECT {
			a.Kind = store.FaceActReject
		}
		a.Proposal = one("prop:", m.GetProposalId())
	case portalv1.FaceActionType_FACE_ACTION_TYPE_UNDO:
		a.Kind, a.Undo = store.FaceActUndo, m.GetUndoneActionId()
	}
	if bad {
		return a, InvalidID
	}
	return a, ""
}
