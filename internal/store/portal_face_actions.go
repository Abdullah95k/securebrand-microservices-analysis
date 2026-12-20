package store

import (
	"context"
	"errors"
	"time"
)

// The portal's face actions (portal.face_actions.v1, REQ-028 F5) go
// through FaceAct as the CLI's do, kept in analysis.face_actions under the
// portal's action ID. The ones refused are kept here, with a reason
// category only (the engine's message may name a person or an account),
// so that reading the topic again refuses them again without trying.

// FaceRefusal is a portal face action that was refused.
type FaceRefusal struct {
	ActionID   string
	Action     string // link, define, merge_groups, ...
	OccurredAt time.Time
	UserID     string // the portal's opaque user ID
	Role       string // staff_admin, staff_team, org_admin, org_member
	Entity     string
	Reason     string // refused, invalid_id (not_built: part 1 only)
}

// notBuilt is the reason F5 part 1 gave the action shapes part 2 builds:
// such an action is tried again now rather than passed over.
const notBuilt = "not_built"

// RefuseFaceAction keeps a refused portal face action; keeping it again
// changes nothing, except that a refusal as not built (part 1) takes the
// new reason.
func (s *Store) RefuseFaceAction(ctx context.Context, r FaceRefusal) error {
	_, err := s.DB.Exec(ctx, `INSERT INTO analysis.face_action_refusals
			(action_id, action, occurred_at, actor_user_id, actor_role, actor_entity_id, reason)
		VALUES ($1, $2, $3, $4, $5, $6, $7) ON CONFLICT (action_id) DO UPDATE
		SET reason = EXCLUDED.reason, refused_at = now() WHERE face_action_refusals.reason = $8`,
		r.ActionID, r.Action, r.OccurredAt, r.UserID, r.Role, r.Entity, r.Reason, notBuilt)
	return err
}

// FaceActionRefused reports whether a portal face action was refused
// before. One refused as not built (part 1) wasn't: it is tried again,
// and its row stays.
func (s *Store) FaceActionRefused(ctx context.Context, actionID string) (bool, error) {
	var ok bool
	err := s.DB.QueryRow(ctx, `SELECT EXISTS (SELECT 1 FROM analysis.face_action_refusals
		WHERE action_id = $1 AND reason <> $2)`, actionID, notBuilt).Scan(&ok)
	return ok, err
}

// FacesNotSetUp reports whether FaceAct refused because the face tables
// aren't made here yet (the media role makes them when it starts with
// faces on): not the action's fault, so it is tried again, not refused.
func FacesNotSetUp(err error) bool {
	return errors.Is(err, errFacesNotSetUp)
}
