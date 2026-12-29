package store

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"reflect"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"

	"github.com/abdullah95k/securebrand-microservices-analysis/internal/core"
)

// Faces, part F3b (REQ-028, design note sections 5 and 14): the actions a
// person takes. Each is kept in analysis.face_actions with who took it,
// and with the decisions it changed, before and after: a face's group,
// person and match; a group's state and person (and, for a link an
// entity's user made, that entity's); a proposal's state; a person
// withdrawn or not. Undo puts the before back, if nothing changed
// them since; undoing an undo does the action again. Counts, centres,
// covers and reference faces follow from the decisions, so they are
// worked out again rather than kept. Nothing is deleted, except by "erase
// a person", which can't be undone.

// maxMovedFaces is the most faces one move takes (contracts v1.19.0).
const maxMovedFaces = 200

// Face action kinds.
const (
	FaceActPersonAdd    = "person_add"    // a known person: Name, Entity
	FaceActLink         = "link"          // Group, or one Face, to Person
	FaceActDefine       = "define"        // Group, or Face and Faces, as a new person: Name, Entity, PersonRef; seeded from Account
	FaceActMerge        = "merge"         // Group (and Groups) into Into
	FaceActMove         = "move"          // Face, or Faces, all or none (from FromGroup or FromPerson) to Into, to a new group (NewGroup) or to IntoPerson
	FaceActNotFace      = "not_face"      // Face (and Faces): false detections
	FaceActUnlink       = "unlink"        // Group from its person (Person, if given), or one Face from Person
	FaceActMergePersons = "merge_persons" // Person into IntoPerson: our team only
	FaceActAccept       = "accept"        // Proposal
	FaceActReject       = "reject"        // Proposal
	FaceActSeed         = "seed"          // Account's pictures' faces as possible matches of Person (or a new one: Name)
	FaceActErasePerson  = "erase_person"  // Person: faces, crops, links and record (can't be undone)
	FaceActUndo         = "undo"          // Undo: an action's id
)

// Who acts: our admin and team act on everything; an entity's user only on
// faces in its entity's media (owner D-097), whatever the client checked:
// see entityMediaSQL.
const (
	FaceRoleAdmin  = "admin"
	FaceRoleTeam   = "team"
	FaceRoleEntity = "entity"
)

// faceConfirmLink is the proposal our team decides for a link an
// entity's user made (the master, 20 Dec): until confirmed, it counts in
// that entity's own view only, and its faces are no reference faces.
const faceConfirmLink = "confirm_link"

// faceReferences is how many of a known person's faces, the best by
// quality, are its reference faces, per embedder (design note section 4).
const faceReferences = 50

// ErrFaceAction is a refused action: its target is missing, or in a state
// the action doesn't apply to, or not the actor's to change.
var ErrFaceAction = errors.New("face action refused")

// ErrFaceOutOfScope is an entity's user's action refused because it
// touches faces outside its entity's media (an ErrFaceAction too).
var ErrFaceOutOfScope = fmt.Errorf("%w: out of scope", ErrFaceAction)

// entityMediaSQL holds when the face f is in the media of the entity $3:
// one of the media carrying its file belongs to a post or a comment
// (replies are comments) of one of the entity's sources
// (MediaReady.account_id). A source's own profile picture or banner, a
// sound's cover or a playlist's picture stays with our team, whatever its
// role: a post video's cover is a cover too (the master, 21 Dec). A media
// whose owner kind isn't known counts as our team's.
const entityMediaSQL = `EXISTS (SELECT 1 FROM analysis.face_media m JOIN analysis.client_sources cs ON cs.source_id = m.source_id
	WHERE m.sha256 = f.sha256 AND cs.client_id = $3 AND m.owner_kind IN ('post', 'comment'))`

// errFacesNotSetUp: the face tables are made when the media role starts
// with faces on (analysis.faces.enabled), not by the migrations.
var errFacesNotSetUp = fmt.Errorf("%w: faces aren't set up here: the media role makes their tables when it starts with analysis.faces.enabled", ErrFaceAction)

// facesReady reports whether the face tables made at start exist.
func facesReady(ctx context.Context, q interface {
	QueryRow(ctx context.Context, sql string, args ...any) pgx.Row
}) error {
	var ok bool
	if err := q.QueryRow(ctx, `SELECT to_regclass('analysis.faces') IS NOT NULL AND to_regclass('analysis.face_groups') IS NOT NULL`).Scan(&ok); err != nil {
		return err
	}
	if !ok {
		return errFacesNotSetUp
	}
	return nil
}

// Refusal classes, as kept and answered on analysis.face_action_outcomes.v1
// (contracts v1.13.0, FaceActionRefusal). The engine's message may name a
// person or an account; the class never does.
const (
	RefusedOutOfScope = "out_of_scope"      // a face outside the actor's entity's media
	RefusedNotFound   = "not_found"         // a face, group, person, proposal or action it names doesn't exist (or no longer does)
	RefusedNotOpen    = "proposal_not_open" // the proposal was decided or went stale
	RefusedNotAllowed = "not_allowed"       // the actor may not take this action
	RefusedInvalid    = "invalid"           // the action is malformed
	RefusedConflict   = "conflict"          // the target's state doesn't allow it: reload and try again
)

// faceRefusal is a refused action (ErrFaceAction) with its class.
type faceRefusal struct {
	class, msg string
}

func (r *faceRefusal) Error() string        { return ErrFaceAction.Error() + ": " + r.msg }
func (r *faceRefusal) Is(target error) bool { return target == ErrFaceAction }

func refuse(class, format string, args ...any) error {
	return &faceRefusal{class: class, msg: fmt.Sprintf(format, args...)}
}

// FaceRefusalClass gives a refused action's class: "" when err isn't a
// refusal, or is faces not set up here (tried again, not refused).
func FaceRefusalClass(err error) string {
	var r *faceRefusal
	switch {
	case err == nil || errors.Is(err, errFacesNotSetUp):
		return ""
	case errors.Is(err, ErrFaceOutOfScope):
		return RefusedOutOfScope
	case errors.As(err, &r):
		return r.class
	case errors.Is(err, ErrFaceAction):
		return RefusedConflict
	}
	return ""
}

// FaceActor is who takes an action.
type FaceActor struct {
	ID, Role, Entity string
}

// FaceAction is one action. Only the fields its kind uses are read.
type FaceAction struct {
	ID       string // replaying the same ID changes nothing
	Kind     string
	Actor    FaceActor
	Group    int64
	Into     int64
	Face     int64
	Person   int64
	Proposal int64
	NewGroup bool
	Name     string
	Entity   string
	Account  string
	Undo     string
	Note     string
	// The portal's actions (portal.face_actions.v1, REQ-028 F5) take
	// several groups into one (merge), and mark (not_face) or move several
	// faces at once, all in one action; with Group or Face, one more.
	Groups []int64
	Faces  []int64
	// FromGroup, FromPerson: a move is refused unless the face is in this
	// group, or linked to this person (the portal's from_group_id,
	// from_person_id), if given.
	FromGroup  int64
	FromPerson int64
	// IntoPerson: the person a move links the face to (toPerson), or a
	// merge_persons merges Person into.
	IntoPerson int64
	// PersonRef: the portal's UUID for the person a define or person_add
	// makes (DEFINE's person_ref); one person each.
	PersonRef string
	// At: when a portal action was taken (its occurred_at); zero: now. A
	// face, group or proposal made after it is not the one it names
	// (checkMadeBefore).
	At time.Time
	// Answer: a portal action, answered on analysis.face_action_outcomes.v1
	// when applied (its first outcome, kept in analysis.face_action_outcomes).
	Answer bool

	seedFaces []int64    // a define seeded from Account: the account's faces
	toPerson  []toPerson // the faces it takes to the person's group (planToPerson)
}

// toPerson is faces of one face model that our team gives to a person by
// hand, and the group they go into: the person's (known), one of their own
// that they fill alone, or 0 for a new one.
type toPerson struct {
	faces []int64
	into  int64
	known bool
}

// FaceActionResult says what an action did.
type FaceActionResult struct {
	Person   int64            // a person made or used
	Group    int64            // a group made or kept
	Made     int64            // the group a move or an unlinked face made
	Changed  int              // decisions changed
	Erased   map[string]int64 // erase_person: rows gone
	Replayed bool             // the action was taken before: nothing changed
}

// The decisions an action changes, as kept for undo.
type faceState struct {
	Group      *int64   `json:"g,omitempty"`
	Person     *int64   `json:"p,omitempty"`
	Match      *string  `json:"m,omitempty"`
	Score      *float32 `json:"s,omitempty"`
	Searchable bool     `json:"x"`
	LinkEntity *string  `json:"le,omitempty"` // linked by this entity's user, not confirmed
	Rejected   bool     `json:"lr,omitempty"` // that link, rejected by our team
}

type groupState struct {
	State      string  `json:"st"`
	Person     *int64  `json:"p,omitempty"`
	MergedInto *int64  `json:"into,omitempty"`
	LinkEntity *string `json:"le,omitempty"`
	Rejected   bool    `json:"lr,omitempty"`
}

type proposalState struct {
	State     string  `json:"st"`
	DecidedBy *string `json:"by,omitempty"`
}

type personState struct {
	Withdrawn  bool    `json:"w"`
	Account    *string `json:"a,omitempty"`
	MergedInto *int64  `json:"mi,omitempty"` // merge_persons
}

// faceSnap is the decisions of the rows an action may change.
type faceSnap struct {
	Faces     map[int64]faceState
	Groups    map[int64]groupState
	Proposals map[int64]proposalState
	Persons   map[int64]personState
}

// faceChanges is what an action changed: each row's state before and
// after. A row the action made has its "before" set to what undoing it
// leaves: a person withdrawn, a proposal stale; a group it made stays,
// empty, so it has none, unless it is linked: then nobody's.
type faceChanges struct {
	Faces     map[int64][2]*faceState     `json:"faces,omitempty"`
	Groups    map[int64][2]*groupState    `json:"groups,omitempty"`
	Proposals map[int64][2]*proposalState `json:"proposals,omitempty"`
	Persons   map[int64][2]*personState   `json:"persons,omitempty"`
}

func (c *faceChanges) count() int {
	return len(c.Faces) + len(c.Groups) + len(c.Proposals) + len(c.Persons)
}

// faceScope is the rows an action may change: these faces, every face of
// these groups, these persons, and the proposals about any of them; and
// these proposals, which an action can decide without changing anything else
// (a rejection).
type faceScope struct {
	faces, groups, persons, proposals []int64
}

func addIDs(to []int64, ids ...int64) []int64 {
	for _, id := range ids {
		if id == 0 {
			continue
		}
		seen := false
		for _, x := range to {
			if x == id {
				seen = true
				break
			}
		}
		if !seen {
			to = append(to, id)
		}
	}
	return to
}

func (sc *faceScope) face(ids ...int64)   { sc.faces = addIDs(sc.faces, ids...) }
func (sc *faceScope) group(ids ...int64)  { sc.groups = addIDs(sc.groups, ids...) }
func (sc *faceScope) person(ids ...int64) { sc.persons = addIDs(sc.persons, ids...) }

func ptrID(p *int64) int64 {
	if p == nil {
		return 0
	}
	return *p
}

// snapshotFaces reads the decisions of the rows in scope.
func snapshotFaces(ctx context.Context, tx pgx.Tx, sc *faceScope) (faceSnap, error) {
	snap := faceSnap{Faces: map[int64]faceState{}, Groups: map[int64]groupState{}, Proposals: map[int64]proposalState{},
		Persons: map[int64]personState{}}
	rows, err := tx.Query(ctx, `SELECT face_id, group_id, person_id, match, match_score, searchable, link_entity, link_rejected
		FROM analysis.faces WHERE face_id = ANY($1) OR group_id = ANY($2)`, sc.faces, sc.groups)
	if err != nil {
		return snap, err
	}
	var faceIDs []int64
	for rows.Next() {
		var id int64
		var f faceState
		if err := rows.Scan(&id, &f.Group, &f.Person, &f.Match, &f.Score, &f.Searchable, &f.LinkEntity, &f.Rejected); err != nil {
			rows.Close()
			return snap, err
		}
		snap.Faces[id] = f
		faceIDs = append(faceIDs, id)
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return snap, err
	}
	rows, err = tx.Query(ctx, `SELECT group_id, state, person_id, merged_into, link_entity, link_rejected FROM analysis.face_groups
		WHERE group_id = ANY($1)`, sc.groups)
	if err != nil {
		return snap, err
	}
	for rows.Next() {
		var id int64
		var g groupState
		if err := rows.Scan(&id, &g.State, &g.Person, &g.MergedInto, &g.LinkEntity, &g.Rejected); err != nil {
			rows.Close()
			return snap, err
		}
		snap.Groups[id] = g
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return snap, err
	}
	rows, err = tx.Query(ctx, `SELECT proposal_id, state, decided_by FROM analysis.face_proposals
		WHERE group_id = ANY($1) OR other_group_id = ANY($1) OR face_id = ANY($2) OR person_id = ANY($3) OR proposal_id = ANY($4)`,
		sc.groups, faceIDs, sc.persons, sc.proposals)
	if err != nil {
		return snap, err
	}
	for rows.Next() {
		var id int64
		var p proposalState
		if err := rows.Scan(&id, &p.State, &p.DecidedBy); err != nil {
			rows.Close()
			return snap, err
		}
		snap.Proposals[id] = p
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return snap, err
	}
	rows, err = tx.Query(ctx, `SELECT person_id, withdrawn_at IS NOT NULL, account_id, merged_into FROM analysis.persons WHERE person_id = ANY($1)`,
		sc.persons)
	if err != nil {
		return snap, err
	}
	for rows.Next() {
		var id int64
		var p personState
		if err := rows.Scan(&id, &p.Withdrawn, &p.Account, &p.MergedInto); err != nil {
			rows.Close()
			return snap, err
		}
		snap.Persons[id] = p
	}
	rows.Close()
	return snap, rows.Err()
}

func diffRows[T any](before, after map[int64]T, made func(T) *T) map[int64][2]*T {
	out := map[int64][2]*T{}
	for id, a := range after {
		a := a
		b, ok := before[id]
		switch {
		case !ok:
			if m := made(a); m != nil {
				out[id] = [2]*T{m, &a}
			}
		case !reflect.DeepEqual(b, a):
			b := b
			out[id] = [2]*T{&b, &a}
		}
	}
	if len(out) == 0 {
		return nil
	}
	return out
}

// diffFaces keeps the rows whose decisions changed.
func diffFaces(before, after faceSnap) faceChanges {
	return faceChanges{
		Faces: diffRows(before.Faces, after.Faces, func(faceState) *faceState { return nil }),
		Groups: diffRows(before.Groups, after.Groups, func(g groupState) *groupState {
			if g.Person == nil {
				return nil
			}
			return &groupState{State: "open"}
		}),
		Proposals: diffRows(before.Proposals, after.Proposals, func(proposalState) *proposalState {
			return &proposalState{State: "stale"}
		}),
		Persons: diffRows(before.Persons, after.Persons, func(p personState) *personState {
			return &personState{Withdrawn: true, Account: p.Account}
		}),
	}
}

// scopeOf is the rows a change touches, with the groups and persons its
// faces and groups were in, before and after.
func (c *faceChanges) scope() *faceScope {
	sc := &faceScope{}
	for id, ba := range c.Faces {
		sc.face(id)
		for _, f := range ba {
			if f != nil {
				sc.person(ptrID(f.Person))
			}
		}
		// Its groups, if it changed group (their counts follow); a face
		// whose person alone changed leaves its group as it was.
		if ba[0] == nil || ba[1] == nil || ptrID(ba[0].Group) != ptrID(ba[1].Group) {
			for _, f := range ba {
				if f != nil {
					sc.group(ptrID(f.Group))
				}
			}
		}
	}
	for id, ba := range c.Groups {
		sc.group(id)
		for _, g := range ba {
			if g != nil {
				sc.group(ptrID(g.MergedInto))
				sc.person(ptrID(g.Person))
			}
		}
	}
	for id := range c.Persons {
		sc.person(id)
	}
	for id := range c.Proposals {
		sc.proposals = append(sc.proposals, id)
	}
	return sc
}

// FaceAct takes one action, in one transaction, and keeps it. An action
// whose ID was taken before changes nothing (Replayed). An entity's user's
// action refused for any reason is refused out of scope (ErrFaceOutOfScope)
// when it names a face outside the entity's media, so a refusal never tells
// an entity anything about such a face (contracts v1.13.0).
func (s *Store) FaceAct(ctx context.Context, a FaceAction) (FaceActionResult, error) {
	res, err := s.faceAct(ctx, &a)
	if c := FaceRefusalClass(err); c != "" && c != RefusedOutOfScope && a.Actor.Role == FaceRoleEntity {
		outside, perr := s.FaceOutsideEntity(ctx, a)
		if perr != nil {
			return res, perr
		}
		if outside {
			return res, fmt.Errorf("%w: it names faces outside your entity's posts or comments", ErrFaceOutOfScope)
		}
	}
	return res, err
}

// FaceOutsideEntity reports whether an entity's user's action names a face
// outside the entity's media (entityMediaSQL): the faces and groups it
// names, those of the proposal it decides, or those the action it undoes
// changed. Malformed IDs (below 1) and targets that don't exist name none.
func (s *Store) FaceOutsideEntity(ctx context.Context, a FaceAction) (bool, error) {
	if a.Actor.Role != FaceRoleEntity || a.Actor.Entity == "" {
		return false, nil
	}
	if err := facesReady(ctx, s.DB); errors.Is(err, errFacesNotSetUp) {
		return false, nil // no face tables: no face is outside
	} else if err != nil {
		return false, err
	}
	sc := &faceScope{}
	positive := func(ids ...int64) []int64 {
		var out []int64
		for _, id := range ids {
			if id > 0 {
				out = append(out, id)
			}
		}
		return out
	}
	sc.face(positive(append([]int64{a.Face}, a.Faces...)...)...)
	sc.group(positive(append([]int64{a.Group, a.Into, a.FromGroup}, a.Groups...)...)...)
	if a.Proposal > 0 {
		var g, o, f *int64
		err := s.DB.QueryRow(ctx, `SELECT group_id, other_group_id, face_id FROM analysis.face_proposals WHERE proposal_id = $1`,
			a.Proposal).Scan(&g, &o, &f)
		switch {
		case err == nil:
			sc.group(ptrID(g), ptrID(o))
			sc.face(ptrID(f))
		case !errors.Is(err, pgx.ErrNoRows):
			return false, err
		}
	}
	if a.Undo != "" {
		var cj []byte
		err := s.DB.QueryRow(ctx, `SELECT changes FROM analysis.face_actions WHERE action_id = $1`, a.Undo).Scan(&cj)
		switch {
		case err == nil && cj != nil:
			var ch faceChanges
			if err := json.Unmarshal(cj, &ch); err != nil {
				return false, fmt.Errorf("action %s: %w", a.Undo, err)
			}
			u := ch.scope()
			sc.face(u.faces...)
			sc.group(u.groups...)
		case err != nil && !errors.Is(err, pgx.ErrNoRows):
			return false, err
		}
	}
	if len(sc.faces) == 0 && len(sc.groups) == 0 {
		return false, nil
	}
	var outside int
	if err := s.DB.QueryRow(ctx, `SELECT count(*) FROM analysis.faces f WHERE (f.face_id = ANY($1) OR f.group_id = ANY($2))
		AND NOT `+entityMediaSQL, sc.faces, sc.groups, a.Actor.Entity).Scan(&outside); err != nil {
		return false, err
	}
	return outside > 0, nil
}

func (s *Store) faceAct(ctx context.Context, a *FaceAction) (FaceActionResult, error) {
	var res FaceActionResult
	if err := checkFaceAction(a); err != nil {
		return res, err
	}
	err := pgx.BeginFunc(ctx, s.DB, func(tx pgx.Tx) error {
		res = FaceActionResult{}
		if err := facesReady(ctx, tx); err != nil {
			return err
		}
		// The matcher skips a round (it tries the same lock); the
		// proposals job waits between two of its batches.
		for _, l := range []string{"analysis.face_match", "analysis.face_proposals"} {
			if _, err := tx.Exec(ctx, `SELECT pg_advisory_xact_lock(hashtext($1))`, l); err != nil {
				return err
			}
		}
		var kind string
		err := tx.QueryRow(ctx, `SELECT kind FROM analysis.face_actions WHERE action_id = $1`, a.ID).Scan(&kind)
		switch {
		case err == nil:
			if kind != a.Kind {
				return refuse(RefusedInvalid, "action %s was taken before as %s", a.ID, kind)
			}
			res.Replayed = true
			return nil
		case !errors.Is(err, pgx.ErrNoRows):
			return err
		}
		targets := map[string]any{}
		var changes *faceChanges
		if a.Kind == FaceActErasePerson {
			if err := s.faceErasePerson(ctx, tx, a, &res); err != nil {
				return err
			}
			targets["person"] = a.Person
		} else {
			var sc *faceScope
			if a.Kind == FaceActUndo {
				prev, err := loadUndoable(ctx, tx, a)
				if err != nil {
					return err
				}
				sc = prev.scope()
				if err := s.checkEntityScope(ctx, tx, a, sc); err != nil {
					return err
				}
				before, err := snapshotFaces(ctx, tx, sc)
				if err != nil {
					return err
				}
				if err := restoreFaces(ctx, tx, prev, before, a.Actor.ID); err != nil {
					return err
				}
				changes, err = s.finishFaceAction(ctx, tx, sc, before)
				if err != nil {
					return err
				}
				if err := checkReopened(ctx, tx, changes); err != nil {
					return err
				}
				targets["undo"] = a.Undo
			} else {
				sc = &faceScope{}
				if err := checkMadeBefore(ctx, tx, a); err != nil {
					return err
				}
				if err := planFaceAction(ctx, tx, a, sc); err != nil {
					return err
				}
				if err := s.checkEntityScope(ctx, tx, a, sc); err != nil {
					return err
				}
				before, err := snapshotFaces(ctx, tx, sc)
				if err != nil {
					return err
				}
				if err := doFaceAction(ctx, tx, a, sc, &res); err != nil {
					return err
				}
				if a.Actor.Role == FaceRoleEntity {
					if err := proposeConfirmations(ctx, tx, sc, a.Actor.Entity); err != nil {
						return err
					}
				}
				changes, err = s.finishFaceAction(ctx, tx, sc, before)
				if err != nil {
					return err
				}
				for k, v := range map[string]int64{"group": a.Group, "into": a.Into, "face": a.Face, "person": a.Person, "proposal": a.Proposal} {
					if v != 0 {
						targets[k] = v
					}
				}
				for k, v := range map[string]string{"name": a.Name, "entity": a.Entity, "account": a.Account, "person_ref": a.PersonRef} {
					if v != "" {
						targets[k] = v
					}
				}
				for k, v := range map[string][]int64{"groups": a.Groups, "faces": a.Faces} {
					if len(v) > 1 {
						targets[k] = v
					}
				}
				for k, v := range map[string]int64{"from_group": a.FromGroup, "from_person": a.FromPerson, "into_person": a.IntoPerson} {
					if v != 0 {
						targets[k] = v
					}
				}
				if a.NewGroup {
					targets["new_group"] = true
				}
			}
			res.Changed = changes.count()
		}
		tj, err := json.Marshal(targets)
		if err != nil {
			return err
		}
		var cj []byte
		if changes != nil {
			if cj, err = json.Marshal(changes); err != nil {
				return err
			}
		}
		var undoes *string
		if a.Kind == FaceActUndo {
			undoes = &a.Undo
		}
		if _, err := tx.Exec(ctx, `INSERT INTO analysis.face_actions (action_id, kind, actor_id, actor_role, actor_entity, targets, note, changes, undoes)
			VALUES ($1, $2, $3, $4, nullif($5, ''), $6, $7, $8, $9)`, a.ID, a.Kind, a.Actor.ID, a.Actor.Role, a.Actor.Entity, tj, a.Note, cj, undoes); err != nil {
			return err
		}
		if a.Kind == FaceActMove || a.Kind == FaceActUnlink || len(a.toPerson) > 0 {
			if _, err := tx.Exec(ctx, keepTakenOut+`a.action_id = $1) x `+takenOutRows, a.ID); err != nil {
				return fmt.Errorf("keep what was taken out: %w", err)
			}
		}
		if undoes != nil {
			if _, err := tx.Exec(ctx, `UPDATE analysis.face_actions SET undone_by = $2 WHERE action_id = $1`, a.Undo, a.ID); err != nil {
				return err
			}
		}
		if a.Answer {
			return faceOutcomeAt(ctx, tx, a.ID, FaceOutcomeApplied, "", res.Made, time.Time{})
		}
		return nil
	})
	var pg *pgconn.PgError
	if errors.As(err, &pg) && pg.Code == "23505" && strings.HasPrefix(pg.ConstraintName, "face_proposals_open") {
		return res, refuse(RefusedConflict, "a proposal it would reopen is open again already; decide that one first")
	}
	return res, err
}

func checkFaceAction(a *FaceAction) error {
	if a.ID == "" {
		return refuse(RefusedInvalid, "an action needs its id")
	}
	if a.Actor.ID == "" {
		return refuse(RefusedInvalid, "an action needs who takes it")
	}
	switch a.Actor.Role {
	case FaceRoleAdmin, FaceRoleTeam:
	case FaceRoleEntity:
		if a.Actor.Entity == "" {
			return refuse(RefusedInvalid, "an entity's user needs their entity")
		}
		switch {
		case a.Kind == FaceActSeed, a.Kind == FaceActErasePerson, a.Kind == FaceActMergePersons:
			return refuse(RefusedNotAllowed, "%s is for our team only", a.Kind)
		case a.Kind == FaceActDefine && a.Account != "":
			return refuse(RefusedNotAllowed, "seeding is for our team only")
		}
	default:
		return refuse(RefusedInvalid, "role %q: want admin, team or entity", a.Actor.Role)
	}
	need := func(ok bool, what string) error {
		if !ok {
			return refuse(RefusedInvalid, "%s needs %s", a.Kind, what)
		}
		return nil
	}
	switch a.Kind {
	case FaceActPersonAdd, FaceActDefine:
		if a.PersonRef != "" && !uuidRE.MatchString(a.PersonRef) {
			return refuse(RefusedInvalid, "person_ref %q: want a lower-case UUID", a.PersonRef)
		}
		if a.Kind == FaceActPersonAdd {
			return need(strings.TrimSpace(a.Name) != "", "a name")
		}
		a.Faces = addIDs(nil, append([]int64{a.Face}, a.Faces...)...)
		a.Face = 0
		if err := need((a.Group != 0) != (len(a.Faces) > 0) && strings.TrimSpace(a.Name) != "", "a group or faces, and a name"); err != nil {
			return err
		}
		if core.IsReplacementID(a.Account) {
			return refuse(RefusedInvalid, "%q is an erased account's replacement", a.Account)
		}
	case FaceActLink:
		return need((a.Group != 0) != (a.Face != 0) && a.Person != 0, "a group or a face, and a person")
	case FaceActMergePersons:
		if err := need(a.Person != 0 && a.IntoPerson != 0, "a person and the person they go into"); err != nil {
			return err
		}
		if a.Person == a.IntoPerson {
			return refuse(RefusedInvalid, "a person can't be merged into themselves")
		}
	case FaceActMerge:
		a.Groups = addIDs(nil, append([]int64{a.Group}, a.Groups...)...)
		if err := need(len(a.Groups) > 0 && a.Into != 0, "a group and the group it goes into"); err != nil {
			return err
		}
		a.Group = a.Groups[0]
		for _, g := range a.Groups {
			if g == a.Into {
				return refuse(RefusedInvalid, "a group can't be merged into itself")
			}
		}
	case FaceActMove:
		targets := 0
		for _, t := range []bool{a.Into != 0, a.NewGroup, a.IntoPerson != 0} {
			if t {
				targets++
			}
		}
		a.Faces = addIDs(nil, append([]int64{a.Face}, a.Faces...)...)
		if err := need(len(a.Faces) > 0 && targets == 1, "a face, and a group, a new one or a person"); err != nil {
			return err
		}
		if len(a.Faces) > maxMovedFaces {
			return refuse(RefusedInvalid, "%d faces in one move: %d at most", len(a.Faces), maxMovedFaces)
		}
		a.Face = a.Faces[0]
	case FaceActNotFace:
		a.Faces = addIDs(nil, append([]int64{a.Face}, a.Faces...)...)
		if err := need(len(a.Faces) > 0, "a face"); err != nil {
			return err
		}
		a.Face = a.Faces[0]
	case FaceActUnlink:
		return need(a.Group != 0 && a.Face == 0 || a.Face != 0 && a.Group == 0 && a.Person != 0, "a group, or a face and its person")
	case FaceActAccept, FaceActReject:
		return need(a.Proposal != 0, "a proposal")
	case FaceActSeed:
		if err := need(a.Account != "" && (a.Person != 0) != (strings.TrimSpace(a.Name) != ""), "an account, and a person or a new person's name"); err != nil {
			return err
		}
		if core.IsReplacementID(a.Account) {
			return refuse(RefusedInvalid, "%q is an erased account's replacement", a.Account)
		}
	case FaceActErasePerson:
		return need(a.Person != 0, "a person")
	case FaceActUndo:
		return need(a.Undo != "", "the action it undoes")
	default:
		return refuse(RefusedInvalid, "unknown action %q", a.Kind)
	}
	return nil
}

// faceGroupRow is a group's state, read for an action.
type faceGroupRow struct {
	state      string
	person     *int64
	embedder   string
	faces      int
	linkEntity *string
}

func readFaceGroup(ctx context.Context, tx pgx.Tx, id int64) (faceGroupRow, error) {
	var g faceGroupRow
	err := tx.QueryRow(ctx, `SELECT state, person_id, embedder, faces, link_entity FROM analysis.face_groups WHERE group_id = $1`, id).
		Scan(&g.state, &g.person, &g.embedder, &g.faces, &g.linkEntity)
	if errors.Is(err, pgx.ErrNoRows) {
		return g, refuse(RefusedNotFound, "no group %d", id)
	}
	if err == nil && g.state != "open" && g.state != "linked" {
		return g, refuse(RefusedConflict, "group %d is %s", id, g.state)
	}
	return g, err
}

func checkPerson(ctx context.Context, tx pgx.Tx, id int64) error {
	var withdrawn bool
	err := tx.QueryRow(ctx, `SELECT withdrawn_at IS NOT NULL FROM analysis.persons WHERE person_id = $1`, id).Scan(&withdrawn)
	if errors.Is(err, pgx.ErrNoRows) {
		return refuse(RefusedNotFound, "no person %d", id)
	}
	if err == nil && withdrawn {
		return refuse(RefusedNotFound, "person %d was withdrawn", id)
	}
	return err
}

type faceProposalRow struct {
	kind               string
	group, other, face int64
	person             int64
	state              string
}

func readFaceProposal(ctx context.Context, tx pgx.Tx, id int64) (faceProposalRow, error) {
	var p faceProposalRow
	var g, o, f, pe *int64
	err := tx.QueryRow(ctx, `SELECT kind, group_id, other_group_id, face_id, person_id, state FROM analysis.face_proposals WHERE proposal_id = $1`, id).
		Scan(&p.kind, &g, &o, &f, &pe, &p.state)
	if errors.Is(err, pgx.ErrNoRows) {
		return p, refuse(RefusedNotFound, "no proposal %d", id)
	}
	if err != nil {
		return p, err
	}
	p.group, p.other, p.face, p.person = ptrID(g), ptrID(o), ptrID(f), ptrID(pe)
	if p.state != "open" {
		return p, refuse(RefusedNotOpen, "proposal %d is %s", id, p.state)
	}
	return p, nil
}

// readFace reads a face's group, person and embedder for an action; a face
// marked not a face is refused.
func readFace(ctx context.Context, tx pgx.Tx, id int64) (group, person *int64, embedder string, err error) {
	var match *string
	err = tx.QueryRow(ctx, `SELECT group_id, person_id, match, embedder FROM analysis.faces WHERE face_id = $1`, id).
		Scan(&group, &person, &match, &embedder)
	if errors.Is(err, pgx.ErrNoRows) {
		return nil, nil, "", refuse(RefusedNotFound, "no face %d", id)
	}
	if err == nil && match != nil && *match == FaceNotFace {
		return nil, nil, "", refuse(RefusedConflict, "face %d is marked not a face", id)
	}
	return group, person, embedder, err
}

// madeBeforeSlack allows for the portal's clock running behind ours.
const madeBeforeSlack = 5 * time.Minute

// checkMadeBefore refuses an action that names a face, group or proposal
// made after the action was taken. Their numbers are counted, so after a
// restore from a backup a number given out since the backup is given again,
// to something else; the actions read again from portal.face_actions.v1
// must not reach it.
func checkMadeBefore(ctx context.Context, tx pgx.Tx, a *FaceAction) error {
	if a.At.IsZero() {
		return nil
	}
	var what string
	var id int64
	err := tx.QueryRow(ctx, `SELECT 'face', face_id FROM analysis.faces WHERE face_id = ANY($1) AND created_at > $4
		UNION ALL SELECT 'group', group_id FROM analysis.face_groups WHERE group_id = ANY($2) AND first_seen_at > $4
		UNION ALL SELECT 'proposal', proposal_id FROM analysis.face_proposals WHERE proposal_id = $3 AND created_at > $4
		LIMIT 1`, append([]int64{a.Face}, a.Faces...), append([]int64{a.Group, a.Into, a.FromGroup}, a.Groups...), a.Proposal,
		a.At.Add(madeBeforeSlack)).Scan(&what, &id)
	if errors.Is(err, pgx.ErrNoRows) {
		return nil
	}
	if err != nil {
		return err
	}
	return refuse(RefusedNotFound, "%s %d was made after the action was taken", what, id)
}

// planFaceAction checks an action's targets and sets the rows it may
// change.
func planFaceAction(ctx context.Context, tx pgx.Tx, a *FaceAction, sc *faceScope) error {
	switch a.Kind {
	case FaceActPersonAdd:
	case FaceActLink, FaceActDefine:
		if a.Kind == FaceActLink {
			if err := checkPerson(ctx, tx, a.Person); err != nil {
				return err
			}
		}
		if a.Group != 0 {
			g, err := readFaceGroup(ctx, tx, a.Group)
			if err != nil {
				return err
			}
			if g.person != nil {
				return refuse(RefusedConflict, "group %d is linked to person %d already: unlink it first", a.Group, *g.person)
			}
			sc.group(a.Group)
		}
		// One face, or faces defined as a person, are linked one by one.
		faces := a.Faces
		if a.Kind == FaceActLink {
			faces = []int64{a.Face}
		}
		for _, id := range faces {
			if id == 0 {
				continue
			}
			_, person, _, err := readFace(ctx, tx, id)
			if err != nil {
				return err
			}
			if person != nil {
				return refuse(RefusedConflict, "face %d is linked to person %d already: unlink it first", id, *person)
			}
			sc.face(id)
		}
		sc.person(a.Person)
		if a.Group == 0 {
			if err := planToPerson(ctx, tx, a, sc, faces, a.Person); err != nil {
				return err
			}
		}
		if a.Kind == FaceActDefine && a.Account != "" {
			ids, err := seedFaces(ctx, tx, a.Account)
			if err != nil {
				return err
			}
			a.seedFaces = ids
			sc.face(ids...)
		}
	case FaceActMergePersons:
		for _, id := range []int64{a.Person, a.IntoPerson} {
			if err := checkPerson(ctx, tx, id); err != nil {
				return err
			}
		}
		// Every group and face linked to the person, and the proposals
		// about them (in the snapshot through the person).
		rows, err := tx.Query(ctx, `SELECT group_id FROM analysis.face_groups WHERE person_id = $1`, a.Person)
		if err != nil {
			return err
		}
		groups, err := pgx.CollectRows(rows, pgx.RowTo[int64])
		if err != nil {
			return err
		}
		rows, err = tx.Query(ctx, `SELECT face_id FROM analysis.faces WHERE person_id = $1 AND (group_id IS NULL OR NOT group_id = ANY($2))`,
			a.Person, groups)
		if err != nil {
			return err
		}
		faces, err := pgx.CollectRows(rows, pgx.RowTo[int64])
		if err != nil {
			return err
		}
		sc.group(groups...)
		sc.face(faces...)
		sc.person(a.Person, a.IntoPerson)
	case FaceActMerge:
		h, err := readFaceGroup(ctx, tx, a.Into)
		if err != nil {
			return err
		}
		// Every group and the one they go into: one embedder, and linked
		// to one person at most.
		linked := map[int64]int64{}
		if h.person != nil {
			linked[*h.person] = a.Into
		}
		for _, id := range a.Groups {
			g, err := readFaceGroup(ctx, tx, id)
			if err != nil {
				return err
			}
			if g.embedder != h.embedder {
				return refuse(RefusedConflict, "groups %d and %d come from different models", id, a.Into)
			}
			if g.person != nil {
				if _, ok := linked[*g.person]; !ok {
					linked[*g.person] = id
				}
			}
			if len(linked) > 1 {
				other := a.Into
				for _, gid := range linked {
					if gid != id {
						other = gid
					}
				}
				return refuse(RefusedConflict, "groups %d and %d are linked to different people: unlink one first", id, other)
			}
			sc.group(id)
			sc.person(ptrID(g.person))
		}
		sc.group(a.Into)
		sc.person(ptrID(h.person))
	case FaceActNotFace:
		for _, id := range a.Faces {
			group, person, _, err := readFace(ctx, tx, id)
			if err != nil {
				return err
			}
			sc.face(id)
			sc.group(ptrID(group))
			sc.person(ptrID(person))
		}
	case FaceActMove:
		// Every face can go, or none does.
		if a.IntoPerson != 0 {
			if err := checkPerson(ctx, tx, a.IntoPerson); err != nil {
				return err
			}
			sc.person(a.IntoPerson)
		}
		var embedder string
		if a.Into != 0 {
			h, err := readFaceGroup(ctx, tx, a.Into)
			if err != nil {
				return err
			}
			embedder = h.embedder
			sc.group(a.Into)
			sc.person(ptrID(h.person))
		}
		for _, id := range a.Faces {
			group, person, model, err := readFace(ctx, tx, id)
			if err != nil {
				return err
			}
			if a.FromGroup != 0 && ptrID(group) != a.FromGroup {
				return refuse(RefusedConflict, "face %d isn't in group %d", id, a.FromGroup)
			}
			if a.FromPerson != 0 && ptrID(person) != a.FromPerson {
				return refuse(RefusedConflict, "face %d isn't linked to person %d", id, a.FromPerson)
			}
			sc.face(id)
			sc.person(ptrID(person))
			if a.IntoPerson != 0 {
				if ptrID(person) == a.IntoPerson {
					return refuse(RefusedConflict, "face %d is linked to person %d already", id, a.IntoPerson)
				}
				continue
			}
			if a.Into != 0 && ptrID(group) == a.Into {
				return refuse(RefusedConflict, "face %d is in group %d already", id, a.Into)
			}
			if embedder == "" {
				embedder = model
			}
			if model != embedder {
				return refuse(RefusedConflict, "face %d comes from another model than the faces it would join", id)
			}
			sc.group(ptrID(group))
		}
		if a.IntoPerson != 0 {
			return planToPerson(ctx, tx, a, sc, a.Faces, a.IntoPerson)
		}
	case FaceActUnlink:
		if a.Face != 0 {
			group, person, _, err := readFace(ctx, tx, a.Face)
			if err != nil {
				return err
			}
			if ptrID(person) != a.Person {
				return refuse(RefusedConflict, "face %d isn't linked to person %d", a.Face, a.Person)
			}
			var gp *int64
			if group != nil {
				if err := tx.QueryRow(ctx, `SELECT person_id FROM analysis.face_groups WHERE group_id = $1`, *group).Scan(&gp); err != nil {
					return err
				}
			}
			sc.face(a.Face)
			sc.person(a.Person, ptrID(gp))
			if ptrID(gp) == a.Person {
				// Out of its group, which would link it again.
				sc.group(*group)
			}
			break
		}
		g, err := readFaceGroup(ctx, tx, a.Group)
		if err != nil {
			return err
		}
		if g.person == nil {
			return refuse(RefusedConflict, "group %d isn't linked", a.Group)
		}
		if a.Person != 0 && *g.person != a.Person {
			return refuse(RefusedConflict, "group %d is linked to person %d, not %d", a.Group, *g.person, a.Person)
		}
		sc.group(a.Group)
		sc.person(*g.person)
	case FaceActAccept, FaceActReject:
		p, err := readFaceProposal(ctx, tx, a.Proposal)
		if err != nil {
			return err
		}
		if p.kind == faceConfirmLink {
			if a.Actor.Role == FaceRoleEntity {
				return refuse(RefusedNotAllowed, "only our team confirms an entity's link")
			}
			if a.Kind == FaceActAccept {
				if err := checkConfirmable(ctx, tx, p); err != nil {
					return err
				}
			}
		}
		sc.group(p.group, p.other)
		sc.face(p.face)
		sc.person(p.person)
		if a.Kind == FaceActAccept && p.person != 0 {
			if err := checkPerson(ctx, tx, p.person); err != nil {
				return err
			}
		}
		if a.Kind == FaceActAccept && p.kind == "merge" {
			for _, id := range []int64{p.group, p.other} {
				if _, err := readFaceGroup(ctx, tx, id); err != nil {
					return err
				}
			}
		}
		// A face's proposal changes that face only, not its group, when an
		// entity's user decides it: they do even when the group holds faces
		// of other entities' media.
		if a.Kind == FaceActAccept && p.face != 0 && p.person != 0 {
			return planToPerson(ctx, tx, a, sc, []int64{p.face}, p.person)
		}
	case FaceActSeed:
		if a.Person != 0 {
			if err := checkPerson(ctx, tx, a.Person); err != nil {
				return err
			}
			sc.person(a.Person)
		}
		ids, err := seedFaces(ctx, tx, a.Account)
		if err != nil {
			return err
		}
		a.seedFaces = ids
		sc.face(ids...)
	}
	return nil
}

// planToPerson finds the group for faces that our team gives to a person by
// hand (the master, 26 Dec; before, they stayed in their groups): out of a
// group that isn't linked to that person, they no longer count in its average
// and new faces like them no longer join it. They go into the person's group
// (the largest our team linked that has no other face of their pictures), or
// into one of their own groups that they fill alone, or into a new one; person
// 0 is one the action makes. A face in a group linked to the person stays.
//
// An entity's user's link moves nothing until our team confirms it: the
// groups are everybody's.
//
// Two faces of one picture are two people: refused, whoever asks.
func planToPerson(ctx context.Context, tx pgx.Tx, a *FaceAction, sc *faceScope, faces []int64, person int64) error {
	const onePicture = `q.sha256 = p.sha256 AND q.frame_ms IS NOT DISTINCT FROM p.frame_ms`
	var one, two int64
	err := tx.QueryRow(ctx, `SELECT p.face_id, q.face_id FROM analysis.faces p JOIN analysis.faces q ON `+onePicture+` AND q.face_id > p.face_id
		WHERE p.face_id = ANY($1) AND q.face_id = ANY($1) ORDER BY 1, 2 LIMIT 1`, faces).Scan(&one, &two)
	if err == nil {
		return refuse(RefusedConflict, "faces %d and %d are in one picture: they can't both be one person", one, two)
	}
	if !errors.Is(err, pgx.ErrNoRows) || a.Actor.Role == FaceRoleEntity {
		if errors.Is(err, pgx.ErrNoRows) {
			return nil
		}
		return err
	}
	rows, err := tx.Query(ctx, `SELECT f.embedder, array_agg(f.face_id ORDER BY f.face_id),
			coalesce(array_agg(DISTINCT f.group_id) FILTER (WHERE f.group_id IS NOT NULL), '{}')
		FROM analysis.faces f LEFT JOIN analysis.face_groups g ON g.group_id = f.group_id
		WHERE f.face_id = ANY($1) AND ($2::bigint = 0 OR g.person_id IS DISTINCT FROM $2) GROUP BY f.embedder ORDER BY f.embedder`, faces, person)
	if err != nil {
		return err
	}
	type leaving struct {
		embedder      string
		faces, groups []int64
	}
	all, err := pgx.CollectRows(rows, func(r pgx.CollectableRow) (l leaving, err error) {
		err = r.Scan(&l.embedder, &l.faces, &l.groups)
		return l, err
	})
	if err != nil {
		return err
	}
	for _, l := range all {
		t := toPerson{faces: l.faces}
		sc.group(l.groups...)
		if err := tx.QueryRow(ctx, `SELECT coalesce((SELECT g.group_id FROM analysis.face_groups g
			WHERE g.person_id = $1 AND g.state = 'linked' AND g.link_entity IS NULL AND g.embedder = $2 AND g.faces > 0
			  AND NOT EXISTS (SELECT 1 FROM analysis.faces p JOIN analysis.faces q ON `+onePicture+` AND q.face_id <> p.face_id
				WHERE p.face_id = ANY($3) AND q.group_id = g.group_id)
			ORDER BY g.faces DESC, g.group_id LIMIT 1), 0)`, person, l.embedder, l.faces).Scan(&t.into); err != nil {
			return err
		}
		if t.known = t.into != 0; !t.known {
			if err := tx.QueryRow(ctx, `SELECT coalesce((SELECT g.group_id FROM analysis.face_groups g WHERE g.group_id = ANY($1) AND g.state = 'open'
				  AND NOT EXISTS (SELECT 1 FROM analysis.faces f WHERE f.group_id = g.group_id AND NOT f.face_id = ANY($2))
				ORDER BY g.faces DESC, g.group_id LIMIT 1), 0)`, l.groups, l.faces).Scan(&t.into); err != nil {
				return err
			}
		}
		sc.group(t.into)
		a.toPerson = append(a.toPerson, t)
	}
	return nil
}

// takeToPerson puts the faces linked to the person into the groups
// planToPerson found, which are the person's from then on.
func takeToPerson(ctx context.Context, tx pgx.Tx, a *FaceAction, sc *faceScope, res *FaceActionResult, person int64) error {
	for _, t := range a.toPerson {
		if t.into == 0 {
			if err := tx.QueryRow(ctx, `INSERT INTO analysis.face_groups (embedder) SELECT embedder FROM analysis.faces WHERE face_id = $1
				RETURNING group_id`, t.faces[0]).Scan(&t.into); err != nil {
				return err
			}
			sc.group(t.into)
		}
		if _, err := tx.Exec(ctx, `UPDATE analysis.faces SET group_id = $2, searchable = true WHERE face_id = ANY($1)`, t.faces, t.into); err != nil {
			return err
		}
		if !t.known {
			if err := linkGroup(ctx, tx, t.into, person, a.Actor.ID, nil); err != nil {
				return err
			}
		}
		if res.Group == 0 {
			res.Group = t.into
		}
	}
	return nil
}

// seedFaces checks that an account is monitored for a client and gives
// its pictures' faces (not those marked not a face).
func seedFaces(ctx context.Context, tx pgx.Tx, account string) ([]int64, error) {
	var monitored bool
	if err := tx.QueryRow(ctx, `SELECT EXISTS (SELECT 1 FROM analysis.client_sources WHERE source_id = $1)`, account).Scan(&monitored); err != nil {
		return nil, err
	}
	if !monitored {
		return nil, refuse(RefusedNotFound, "%s isn't an account monitored for a client", account)
	}
	rows, err := tx.Query(ctx, `SELECT DISTINCT f.face_id FROM analysis.faces f JOIN analysis.face_media m ON m.sha256 = f.sha256
		WHERE m.owner_content_id = $1 AND f.match IS DISTINCT FROM 'not_face'`, account)
	if err != nil {
		return nil, err
	}
	return pgx.CollectRows(rows, pgx.RowTo[int64])
}

// personRefSpace makes the person_ref of a person defined without one (the
// command line's), from the action's ID.
var personRefSpace = uuid.MustParse("6f1c1f0e-5f0b-4f43-9d0a-3a8f3c0f7c55")

// addPerson makes a known person, noting the entity whose user made it
// (none when our team did) and the portal's reference for it, if any. The
// person's number comes from that reference (core.PersonNumber); without
// one, from a reference made from the action's ID, which isn't kept. A
// number that was ever used, or that an erasure named, is refused.
func addPerson(ctx context.Context, tx pgx.Tx, a *FaceAction, account string) (int64, error) {
	if a.PersonRef != "" {
		var used int64
		err := tx.QueryRow(ctx, `SELECT person_id FROM analysis.persons WHERE person_ref = $1`, a.PersonRef).Scan(&used)
		if err == nil {
			return 0, refuse(RefusedConflict, "person_ref %s is person %d already", a.PersonRef, used)
		}
		if !errors.Is(err, pgx.ErrNoRows) {
			return 0, err
		}
	}
	ref := a.PersonRef
	if ref == "" {
		ref = uuid.NewSHA1(personRefSpace, []byte(a.ID)).String()
	}
	id := core.PersonNumber(ref)
	tag, err := tx.Exec(ctx, `INSERT INTO analysis.person_numbers (person_id) VALUES ($1) ON CONFLICT DO NOTHING`, id)
	if err != nil {
		return 0, err
	}
	if tag.RowsAffected() == 0 {
		return 0, refuse(RefusedConflict, "number %d is another person's, or an erased person's", id)
	}
	_, err = tx.Exec(ctx, `INSERT INTO analysis.persons (person_id, name, entity_id, account_id, created_by, defined_entity, person_ref)
		VALUES ($1, $2, nullif($3, ''), nullif($4, ''), $5, $6, nullif($7, '')::uuid)`,
		id, strings.TrimSpace(a.Name), a.Entity, account, a.Actor.ID, actorLink(a.Actor), a.PersonRef)
	return id, err
}

// linkGroup links a group and its faces to a person. linkEntity is the
// entity whose user made the link, nil when our team did: a group or face
// our team linked to that person already stays so. Possible matches of
// the group or its faces with that person are accepted; with anyone else,
// stale. Our team's link also decides the links waiting for it to confirm.
func linkGroup(ctx context.Context, tx pgx.Tx, group, person int64, by string, linkEntity *string) error {
	for _, q := range []string{
		`UPDATE analysis.face_groups SET state = 'linked', person_id = $2,
			link_entity = CASE WHEN state = 'linked' AND person_id = $2 AND link_entity IS NULL THEN NULL ELSE $3 END,
			link_rejected = CASE WHEN state = 'linked' AND person_id = $2 AND link_entity IS NOT DISTINCT FROM $3 THEN link_rejected ELSE false END,
			changed_at = now()
		WHERE group_id = $1`,
		`UPDATE analysis.faces SET person_id = $2, match = 'linked',
			link_entity = CASE WHEN match = 'linked' AND person_id = $2 AND link_entity IS NULL THEN NULL ELSE $3 END,
			link_rejected = CASE WHEN match = 'linked' AND person_id = $2 AND link_entity IS NOT DISTINCT FROM $3 THEN link_rejected ELSE false END
		WHERE group_id = $1`,
	} {
		if _, err := tx.Exec(ctx, q, group, person, linkEntity); err != nil {
			return err
		}
	}
	kinds := []string{"possible_match", "seed"}
	if linkEntity == nil {
		kinds = append(kinds, faceConfirmLink)
	}
	_, err := tx.Exec(ctx, `UPDATE analysis.face_proposals SET state = CASE WHEN person_id = $2 THEN 'accepted' ELSE 'stale' END,
			decided_at = now(), decided_by = $3
		WHERE state = 'open' AND kind = ANY($4)
		  AND (group_id = $1 OR face_id IN (SELECT face_id FROM analysis.faces WHERE group_id = $1))`, group, person, by, kinds)
	return err
}

// actorLink is the link_entity of a link the actor makes: their entity,
// or nil for our team.
func actorLink(a FaceActor) *string {
	if a.Role == FaceRoleEntity {
		e := a.Entity
		return &e
	}
	return nil
}

// mergeGroups moves a group's faces into another; it stays, pointing to
// it. The kept group takes the person either was linked to. An entity's
// user's merge is their link, to confirm; our team's keeps the link as
// confirmed as it was.
func mergeGroups(ctx context.Context, tx pgx.Tx, from, into int64, actor FaceActor) error {
	by := actor.ID
	var fromPerson, intoPerson *int64
	var fromLink, intoLink *string
	if err := tx.QueryRow(ctx, `SELECT f.person_id, f.link_entity, i.person_id, i.link_entity
		FROM analysis.face_groups f, analysis.face_groups i WHERE f.group_id = $1 AND i.group_id = $2`, from, into).
		Scan(&fromPerson, &fromLink, &intoPerson, &intoLink); err != nil {
		return err
	}
	if _, err := tx.Exec(ctx, `UPDATE analysis.faces SET group_id = $2 WHERE group_id = $1`, from, into); err != nil {
		return err
	}
	if _, err := tx.Exec(ctx, `UPDATE analysis.face_groups SET state = 'merged', merged_into = $2, person_id = NULL, changed_at = now()
		WHERE group_id = $1`, from, into); err != nil {
		return err
	}
	if _, err := tx.Exec(ctx, `UPDATE analysis.face_proposals SET state = 'accepted', decided_at = now(), decided_by = $3
		WHERE state = 'open' AND kind = 'merge' AND group_id = least($1::bigint, $2::bigint) AND other_group_id = greatest($1::bigint, $2::bigint)`,
		from, into, by); err != nil {
		return err
	}
	person, link := intoPerson, intoLink
	if person == nil {
		person, link = fromPerson, fromLink
	}
	if actor.Role == FaceRoleEntity {
		link = actorLink(actor)
	}
	if person != nil {
		return linkGroup(ctx, tx, into, *person, by, link)
	}
	return nil
}

// checkConfirmable refuses to confirm a link that changed since it was
// proposed (undoing or unlinking it makes the proposal stale; this guards
// the rest).
func checkConfirmable(ctx context.Context, tx pgx.Tx, p faceProposalRow) error {
	var person *int64
	var link *string
	var err error
	if p.group != 0 {
		err = tx.QueryRow(ctx, `SELECT person_id, link_entity FROM analysis.face_groups WHERE group_id = $1`, p.group).Scan(&person, &link)
	} else {
		err = tx.QueryRow(ctx, `SELECT person_id, link_entity FROM analysis.faces WHERE face_id = $1 AND match = 'linked'`, p.face).Scan(&person, &link)
	}
	if errors.Is(err, pgx.ErrNoRows) || err == nil && ptrID(person) != p.person {
		return refuse(RefusedConflict, "that link changed since: it isn't to person %d any more", p.person)
	}
	if err != nil {
		return err
	}
	if link == nil && p.group != 0 {
		var waiting bool
		if err := tx.QueryRow(ctx, `SELECT EXISTS (SELECT 1 FROM analysis.faces WHERE group_id = $1 AND person_id = $2 AND link_entity IS NOT NULL)`,
			p.group, p.person).Scan(&waiting); err != nil {
			return err
		}
		if !waiting {
			return refuse(RefusedConflict, "that link is confirmed already")
		}
	}
	return nil
}

// proposeConfirmations puts the links an entity's user's action made to
// our team: one proposal per group whose link (or faces linked to its
// person) waits, and one per face linked apart from its group's person.
// A link our team rejected isn't put again.
func proposeConfirmations(ctx context.Context, tx pgx.Tx, sc *faceScope, entity string) error {
	if _, err := tx.Exec(ctx, `INSERT INTO analysis.face_proposals (kind, group_id, person_id, score, link_entity)
		SELECT $3, g.group_id, g.person_id, 0, $4 FROM analysis.face_groups g
		WHERE g.person_id IS NOT NULL AND (g.group_id = ANY($1) OR g.group_id IN (SELECT group_id FROM analysis.faces WHERE face_id = ANY($2)))
		  AND (g.link_entity = $4 AND NOT g.link_rejected OR EXISTS (SELECT 1 FROM analysis.faces f
			WHERE f.group_id = g.group_id AND f.person_id = g.person_id AND f.link_entity = $4 AND NOT f.link_rejected))
		ON CONFLICT DO NOTHING`, sc.groups, sc.faces, faceConfirmLink, entity); err != nil {
		return err
	}
	_, err := tx.Exec(ctx, `INSERT INTO analysis.face_proposals (kind, face_id, person_id, score, link_entity)
		SELECT $3, f.face_id, f.person_id, 0, $4 FROM analysis.faces f LEFT JOIN analysis.face_groups g ON g.group_id = f.group_id
		WHERE (f.face_id = ANY($1) OR f.group_id = ANY($2)) AND f.link_entity = $4 AND NOT f.link_rejected
		  AND f.person_id IS DISTINCT FROM g.person_id
		ON CONFLICT DO NOTHING`, sc.faces, sc.groups, faceConfirmLink, entity)
	return err
}

// doFaceAction takes a planned action.
func doFaceAction(ctx context.Context, tx pgx.Tx, a *FaceAction, sc *faceScope, res *FaceActionResult) error {
	by := a.Actor.ID
	switch a.Kind {
	case FaceActPersonAdd:
		id, err := addPerson(ctx, tx, a, "")
		if err != nil {
			return err
		}
		a.Person, res.Person = id, id
		sc.person(id)
	case FaceActLink:
		res.Person, res.Group = a.Person, a.Group
		if a.Face != 0 {
			if err := linkFace(ctx, tx, a.Face, a.Person, by, actorLink(a.Actor)); err != nil {
				return err
			}
			return takeToPerson(ctx, tx, a, sc, res, a.Person)
		}
		return linkGroup(ctx, tx, a.Group, a.Person, by, actorLink(a.Actor))
	case FaceActDefine:
		id, err := addPerson(ctx, tx, a, "")
		if err != nil {
			return err
		}
		a.Person, res.Person, res.Group = id, id, a.Group
		sc.person(id)
		if a.Group != 0 {
			if err := linkGroup(ctx, tx, a.Group, id, by, actorLink(a.Actor)); err != nil {
				return err
			}
		}
		for _, f := range a.Faces {
			if err := linkFace(ctx, tx, f, id, by, actorLink(a.Actor)); err != nil {
				return err
			}
		}
		if err := takeToPerson(ctx, tx, a, sc, res, id); err != nil {
			return err
		}
		if a.Account != "" {
			// Seeded from the public figure's own account, in the same
			// action (the master, 20 Dec).
			if _, err := tx.Exec(ctx, `UPDATE analysis.persons SET account_id = $2 WHERE person_id = $1`, id, a.Account); err != nil {
				return err
			}
			return proposeSeed(ctx, tx, a.seedFaces, id, a.Account)
		}
	case FaceActMergePersons:
		res.Person = a.IntoPerson
		return mergePersons(ctx, tx, a.Person, a.IntoPerson, by)
	case FaceActMerge:
		res.Group = a.Into
		for _, g := range a.Groups {
			if err := mergeGroups(ctx, tx, g, a.Into, a.Actor); err != nil {
				return err
			}
		}
	case FaceActMove:
		if a.IntoPerson != 0 {
			res.Person = a.IntoPerson
			for _, id := range a.Faces {
				if err := linkFace(ctx, tx, id, a.IntoPerson, by, actorLink(a.Actor)); err != nil {
					return err
				}
			}
			return takeToPerson(ctx, tx, a, sc, res, a.IntoPerson)
		}
		into := a.Into
		if a.NewGroup {
			if err := tx.QueryRow(ctx, `INSERT INTO analysis.face_groups (embedder) SELECT embedder FROM analysis.faces WHERE face_id = $1
				RETURNING group_id`, a.Face).Scan(&into); err != nil {
				return err
			}
			sc.group(into)
			res.Made = into
		}
		res.Group = into
		// They take the person of the group they join, if linked: a person
		// put them there. Confirmed only if our team moved them into a group
		// our team linked.
		if _, err := tx.Exec(ctx, `UPDATE analysis.faces f SET group_id = $2, person_id = g.person_id,
				match = CASE WHEN g.person_id IS NOT NULL THEN 'linked' ELSE 'unknown' END, searchable = true,
				link_entity = CASE WHEN g.person_id IS NOT NULL THEN coalesce($3, g.link_entity) END,
				link_rejected = g.person_id IS NOT NULL AND $3::text IS NULL AND g.link_rejected
			FROM analysis.face_groups g WHERE f.face_id = ANY($1) AND g.group_id = $2`, a.Faces, into, actorLink(a.Actor)); err != nil {
			return err
		}
		_, err := tx.Exec(ctx, `UPDATE analysis.face_proposals SET state = 'stale', decided_at = now(), decided_by = $2
			WHERE state = 'open' AND face_id = ANY($1)`, a.Faces, by)
		return err
	case FaceActNotFace:
		if _, err := tx.Exec(ctx, `UPDATE analysis.faces SET group_id = NULL, person_id = NULL, match = 'not_face', searchable = false,
			link_entity = NULL, link_rejected = false WHERE face_id = ANY($1)`, a.Faces); err != nil {
			return err
		}
		_, err := tx.Exec(ctx, `UPDATE analysis.face_proposals SET state = 'stale', decided_at = now(), decided_by = $2
			WHERE state = 'open' AND face_id = ANY($1)`, a.Faces, by)
		return err
	case FaceActUnlink:
		if a.Face != 0 {
			res.Person = a.Person
			return unlinkFace(ctx, tx, a.Face, a.Person, by, sc, res)
		}
		var person int64
		if err := tx.QueryRow(ctx, `SELECT person_id FROM analysis.face_groups WHERE group_id = $1`, a.Group).Scan(&person); err != nil {
			return err
		}
		if _, err := tx.Exec(ctx, `UPDATE analysis.face_groups SET state = 'open', person_id = NULL, link_entity = NULL, link_rejected = false,
			changed_at = now() WHERE group_id = $1`, a.Group); err != nil {
			return err
		}
		res.Group, res.Person = a.Group, person
		if _, err := tx.Exec(ctx, `UPDATE analysis.faces SET person_id = NULL, match = 'unknown', link_entity = NULL, link_rejected = false
			WHERE group_id = $1 AND person_id = $2 AND match = 'linked'`, a.Group, person); err != nil {
			return err
		}
		// Nothing left to confirm: the group's link, and its faces' now
		// unlinked.
		_, err := tx.Exec(ctx, `UPDATE analysis.face_proposals SET state = 'stale', decided_at = now(), decided_by = $2
			WHERE state = 'open' AND kind = $3
			  AND (group_id = $1 OR face_id IN (SELECT face_id FROM analysis.faces WHERE group_id = $1 AND person_id IS NULL))`,
			a.Group, by, faceConfirmLink)
		return err
	case FaceActAccept:
		p, err := readFaceProposal(ctx, tx, a.Proposal)
		if err != nil {
			return err
		}
		res.Person = p.person
		if _, err := tx.Exec(ctx, `UPDATE analysis.face_proposals SET state = 'accepted', decided_at = now(), decided_by = $2
			WHERE proposal_id = $1`, a.Proposal, by); err != nil {
			return err
		}
		switch {
		case p.kind == faceConfirmLink:
			// Our team confirms an entity's user's link: the group's (and
			// its faces linked to that person), or one face's.
			if p.group != 0 {
				res.Group = p.group
				if _, err := tx.Exec(ctx, `UPDATE analysis.face_groups SET link_entity = NULL, link_rejected = false, changed_at = now()
					WHERE group_id = $1`, p.group); err != nil {
					return err
				}
				_, err := tx.Exec(ctx, `UPDATE analysis.faces SET link_entity = NULL, link_rejected = false
					WHERE group_id = $1 AND person_id = $2 AND match = 'linked'`, p.group, p.person)
				return err
			}
			if _, err := tx.Exec(ctx, `UPDATE analysis.faces SET link_entity = NULL, link_rejected = false WHERE face_id = $1`, p.face); err != nil {
				return err
			}
			return takeToPerson(ctx, tx, a, sc, res, p.person)
		case p.kind == "merge":
			// The smaller group goes into the larger; of two the same
			// size, the later into the earlier.
			var gf, of int
			if err := tx.QueryRow(ctx, `SELECT (SELECT faces FROM analysis.face_groups WHERE group_id = $1),
					(SELECT faces FROM analysis.face_groups WHERE group_id = $2)`, p.group, p.other).Scan(&gf, &of); err != nil {
				return err
			}
			from, into := p.other, p.group
			if gf < of {
				from, into = p.group, p.other
			}
			var fp, ip *int64
			if err := tx.QueryRow(ctx, `SELECT (SELECT person_id FROM analysis.face_groups WHERE group_id = $1),
					(SELECT person_id FROM analysis.face_groups WHERE group_id = $2)`, from, into).Scan(&fp, &ip); err != nil {
				return err
			}
			if fp != nil && ip != nil && *fp != *ip {
				return refuse(RefusedConflict, "groups %d and %d are linked to different people: unlink one first", from, into)
			}
			res.Group = into
			return mergeGroups(ctx, tx, from, into, a.Actor)
		case p.face != 0:
			// One face is this person.
			if _, err := tx.Exec(ctx, `UPDATE analysis.faces SET person_id = $2, match = 'linked', link_entity = $3, link_rejected = false
				WHERE face_id = $1`, p.face, p.person, actorLink(a.Actor)); err != nil {
				return err
			}
			return takeToPerson(ctx, tx, a, sc, res, p.person)
		default:
			g, err := readFaceGroup(ctx, tx, p.group)
			if err != nil {
				return err
			}
			if g.person != nil && *g.person != p.person {
				return refuse(RefusedConflict, "group %d is linked to person %d already: unlink it first", p.group, *g.person)
			}
			res.Group = p.group
			return linkGroup(ctx, tx, p.group, p.person, by, actorLink(a.Actor))
		}
	case FaceActReject:
		p, err := readFaceProposal(ctx, tx, a.Proposal)
		if err != nil {
			return err
		}
		if _, err := tx.Exec(ctx, `UPDATE analysis.face_proposals SET state = 'rejected', decided_at = now(), decided_by = $2
			WHERE proposal_id = $1`, a.Proposal, by); err != nil {
			return err
		}
		if p.kind == faceConfirmLink {
			// Our team disagrees: the link stays in the entity's view,
			// marked "not confirmed by SecureBrand" (the master, 20 Dec).
			if p.group != 0 {
				if _, err := tx.Exec(ctx, `UPDATE analysis.face_groups SET link_rejected = true
					WHERE group_id = $1 AND person_id = $2 AND link_entity IS NOT NULL`, p.group, p.person); err != nil {
					return err
				}
				_, err := tx.Exec(ctx, `UPDATE analysis.faces SET link_rejected = true
					WHERE group_id = $1 AND person_id = $2 AND match = 'linked' AND link_entity IS NOT NULL`, p.group, p.person)
				return err
			}
			_, err := tx.Exec(ctx, `UPDATE analysis.faces SET link_rejected = true
				WHERE face_id = $1 AND person_id = $2 AND link_entity IS NOT NULL`, p.face, p.person)
			return err
		}
		if p.face != 0 {
			// Not this person; still possible if another proposal waits.
			_, err := tx.Exec(ctx, `UPDATE analysis.faces SET match = 'unknown' WHERE face_id = $1 AND match = 'possible'
				AND NOT EXISTS (SELECT 1 FROM analysis.face_proposals WHERE face_id = $1 AND state = 'open')`, p.face)
			return err
		}
	case FaceActSeed:
		if a.Person == 0 {
			id, err := addPerson(ctx, tx, a, a.Account)
			if err != nil {
				return err
			}
			a.Person = id
			sc.person(id)
		} else if _, err := tx.Exec(ctx, `UPDATE analysis.persons SET account_id = $2, updated_at = now() WHERE person_id = $1`,
			a.Person, a.Account); err != nil {
			return err
		}
		res.Person = a.Person
		return proposeSeed(ctx, tx, a.seedFaces, a.Person, a.Account)
	}
	return nil
}

// proposeSeed puts an account's pictures' faces to a person to confirm
// (score 0: they come from the account, not a likeness); faces linked to
// that person already are left out.
func proposeSeed(ctx context.Context, tx pgx.Tx, faces []int64, person int64, account string) error {
	if _, err := tx.Exec(ctx, `INSERT INTO analysis.face_proposals (kind, face_id, person_id, score, account_id)
		SELECT 'seed', f.face_id, $2, 0, nullif($3, '') FROM analysis.faces f
		WHERE f.face_id = ANY($1) AND f.person_id IS DISTINCT FROM $2 ON CONFLICT DO NOTHING`, faces, person, account); err != nil {
		return err
	}
	_, err := tx.Exec(ctx, `UPDATE analysis.faces SET match = 'possible' WHERE face_id = ANY($1) AND match = 'unknown'`, faces)
	return err
}

// linkFace links one face to a person, apart from its group (which it leaves
// by takeToPerson). linkEntity is the entity whose user made the link, nil when
// our team did. The face's possible matches (and seeds) with that person
// are accepted, with anyone else stale; a link waiting for our team to
// confirm is stale if it was to someone else, and accepted when our team
// links the face to the same person.
func linkFace(ctx context.Context, tx pgx.Tx, face, person int64, by string, linkEntity *string) error {
	if _, err := tx.Exec(ctx, `UPDATE analysis.faces SET person_id = $2, match = 'linked', link_entity = $3, link_rejected = false
		WHERE face_id = $1`, face, person, linkEntity); err != nil {
		return err
	}
	_, err := tx.Exec(ctx, `UPDATE analysis.face_proposals SET state = CASE WHEN person_id = $2 THEN 'accepted' ELSE 'stale' END,
			decided_at = now(), decided_by = $3
		WHERE state = 'open' AND face_id = $1
		  AND (kind IN ('possible_match', 'seed') OR kind = $5 AND (person_id IS DISTINCT FROM $2 OR $4::text IS NULL))`,
		face, person, by, linkEntity, faceConfirmLink)
	return err
}

// unlinkFace takes one face from its person (the master, 20 Dec): a face
// whose group is linked to that person leaves the group for a new unknown
// one (otherwise the group's next link would put it back); a face linked
// apart from its group goes back to its group's person, or to none. Links
// waiting for our team about it are stale.
func unlinkFace(ctx context.Context, tx pgx.Tx, face, person int64, by string, sc *faceScope, res *FaceActionResult) error {
	var group, gp *int64
	var gle *string
	var grej bool
	if err := tx.QueryRow(ctx, `SELECT f.group_id, g.person_id, g.link_entity, coalesce(g.link_rejected, false)
		FROM analysis.faces f LEFT JOIN analysis.face_groups g ON g.group_id = f.group_id WHERE f.face_id = $1`, face).
		Scan(&group, &gp, &gle, &grej); err != nil {
		return err
	}
	if ptrID(gp) == person {
		var into int64
		if err := tx.QueryRow(ctx, `INSERT INTO analysis.face_groups (embedder) SELECT embedder FROM analysis.faces WHERE face_id = $1
			RETURNING group_id`, face).Scan(&into); err != nil {
			return err
		}
		sc.group(into)
		res.Group, res.Made = into, into
		if _, err := tx.Exec(ctx, `UPDATE analysis.faces SET group_id = $2, person_id = NULL, match = 'unknown', searchable = true,
			link_entity = NULL, link_rejected = false WHERE face_id = $1`, face, into); err != nil {
			return err
		}
		_, err := tx.Exec(ctx, `UPDATE analysis.face_proposals SET state = 'stale', decided_at = now(), decided_by = $2
			WHERE state = 'open' AND face_id = $1`, face, by)
		return err
	}
	match := FaceUnknown
	if gp != nil {
		match = FaceLinked
	} else {
		gle, grej = nil, false
	}
	res.Group = ptrID(group)
	if _, err := tx.Exec(ctx, `UPDATE analysis.faces SET person_id = $2, match = $3, link_entity = $4, link_rejected = $5 WHERE face_id = $1`,
		face, gp, match, gle, grej); err != nil {
		return err
	}
	_, err := tx.Exec(ctx, `UPDATE analysis.face_proposals SET state = 'stale', decided_at = now(), decided_by = $2
		WHERE state = 'open' AND face_id = $1 AND kind = $3`, face, by, faceConfirmLink)
	return err
}

// mergePersons merges a person into another (MERGE_PERSONS, our team
// only; the master, 20 Dec): every group and face linked to the person is
// linked to the other, as confirmed as it was; each open proposal about
// the person is made again for the other (unless one is open already)
// and goes stale; the person is withdrawn, pointing to the other. Undo
// puts it all back.
func mergePersons(ctx context.Context, tx pgx.Tx, from, into int64, by string) error {
	for _, q := range []string{
		`UPDATE analysis.face_groups SET person_id = $2, changed_at = now() WHERE person_id = $1`,
		`UPDATE analysis.faces SET person_id = $2 WHERE person_id = $1`,
		`INSERT INTO analysis.face_proposals (kind, group_id, other_group_id, face_id, person_id, score, link_entity, account_id)
			SELECT kind, group_id, other_group_id, face_id, $2, score, link_entity, account_id FROM analysis.face_proposals
			WHERE state = 'open' AND person_id = $1 ON CONFLICT DO NOTHING`,
	} {
		if _, err := tx.Exec(ctx, q, from, into); err != nil {
			return err
		}
	}
	if _, err := tx.Exec(ctx, `UPDATE analysis.face_proposals SET state = 'stale', decided_at = now(), decided_by = $2
		WHERE state = 'open' AND person_id = $1`, from, by); err != nil {
		return err
	}
	_, err := tx.Exec(ctx, `UPDATE analysis.persons SET withdrawn_at = now(), merged_into = $2, updated_at = now() WHERE person_id = $1`,
		from, into)
	return err
}

// finishFaceAction works out again what follows from the decisions
// (groups' counts, centres and covers; persons' reference faces), and
// returns what changed.
func (s *Store) finishFaceAction(ctx context.Context, tx pgx.Tx, sc *faceScope, before faceSnap) (*faceChanges, error) {
	if err := refreshFaceGroups(ctx, tx, sc.groups); err != nil {
		return nil, err
	}
	after, err := snapshotFaces(ctx, tx, sc)
	if err != nil {
		return nil, err
	}
	persons := append([]int64(nil), sc.persons...)
	for _, snap := range []faceSnap{before, after} {
		for _, f := range snap.Faces {
			persons = addIDs(persons, ptrID(f.Person))
		}
		for _, g := range snap.Groups {
			persons = addIDs(persons, ptrID(g.Person))
		}
	}
	ch := diffFaces(before, after)
	// A face a person decided about: what a clean-up said of its place in its
	// old group no longer counts.
	if len(ch.Faces) > 0 {
		if _, err := tx.Exec(ctx, `UPDATE analysis.faces SET middle = NULL WHERE middle IS NOT NULL AND face_id = ANY($1)`,
			slices.Collect(maps.Keys(ch.Faces))); err != nil {
			return nil, err
		}
	}
	if err := refreshReferences(ctx, tx, persons); err != nil {
		return nil, err
	}
	return &ch, nil
}

// refreshReferences sets the reference faces of these persons: their best
// faceReferences faces linked or confirmed by our team, by quality, per
// embedder. A face that is no longer linked is no longer one; an entity's
// user's link, until confirmed, never makes one (the master, 20 Dec). Nor
// does a face that a clean-up found outside the middle of its group, as long
// as the person has another (standingFaces picks the same).
func refreshReferences(ctx context.Context, tx pgx.Tx, persons []int64) error {
	if _, err := tx.Exec(ctx, `UPDATE analysis.faces SET reference = false
		WHERE reference AND (person_id IS NULL OR person_id = ANY($1) OR match IS DISTINCT FROM 'linked' OR link_entity IS NOT NULL)`,
		persons); err != nil {
		return fmt.Errorf("reference faces: %w", err)
	}
	if len(persons) == 0 {
		return nil
	}
	_, err := tx.Exec(ctx, `UPDATE analysis.faces SET reference = true WHERE face_id IN (
		SELECT face_id FROM (SELECT face_id, middle, row_number() OVER (PARTITION BY person_id, embedder ORDER BY middle IS FALSE, quality DESC, face_id) AS n,
				bool_or(middle IS NOT FALSE) OVER (PARTITION BY person_id, embedder) AS better
			FROM analysis.faces WHERE person_id = ANY($1) AND match = 'linked' AND link_entity IS NULL) x
		WHERE n <= $2 AND (middle IS NOT FALSE OR NOT better))`, persons, faceReferences)
	if err != nil {
		return fmt.Errorf("reference faces: %w", err)
	}
	return nil
}

// checkEntityScope refuses an entity's user an action touching a face
// outside its entity's media (entityMediaSQL): ErrFaceOutOfScope.
func (s *Store) checkEntityScope(ctx context.Context, tx pgx.Tx, a *FaceAction, sc *faceScope) error {
	if a.Actor.Role != FaceRoleEntity {
		return nil
	}
	var outside int
	if err := tx.QueryRow(ctx, `SELECT count(*) FROM analysis.faces f WHERE (f.face_id = ANY($1) OR f.group_id = ANY($2))
		AND NOT `+entityMediaSQL, sc.faces, sc.groups, a.Actor.Entity).Scan(&outside); err != nil {
		return err
	}
	if outside > 0 {
		return fmt.Errorf("%w: %d of the faces it touches aren't in your entity's posts or comments", ErrFaceOutOfScope, outside)
	}
	return nil
}

// loadUndoable reads the changes of the action an undo undoes.
func loadUndoable(ctx context.Context, tx pgx.Tx, a *FaceAction) (*faceChanges, error) {
	var entity, undoneBy *string
	var cj []byte
	err := tx.QueryRow(ctx, `SELECT actor_entity, undone_by, changes FROM analysis.face_actions WHERE action_id = $1`,
		a.Undo).Scan(&entity, &undoneBy, &cj)
	if errors.Is(err, pgx.ErrNoRows) {
		return nil, refuse(RefusedNotFound, "no action %s", a.Undo)
	}
	if err != nil {
		return nil, err
	}
	if undoneBy != nil {
		return nil, refuse(RefusedConflict, "action %s was undone by %s already", a.Undo, *undoneBy)
	}
	if cj == nil {
		return nil, refuse(RefusedNotAllowed, "action %s can't be undone", a.Undo)
	}
	// An entity's user undoes any action of their entity's users
	// (portal.face_actions.v1; the master, 20 Dec); our team, anything.
	if a.Actor.Role == FaceRoleEntity && (entity == nil || *entity != a.Actor.Entity) {
		return nil, refuse(RefusedNotAllowed, "an entity's user undoes only their entity's actions")
	}
	var ch faceChanges
	if err := json.Unmarshal(cj, &ch); err != nil {
		return nil, fmt.Errorf("action %s: %w", a.Undo, err)
	}
	return &ch, nil
}

// restoreFaces puts back the decisions an action changed, if each row is
// still as the action left it.
func restoreFaces(ctx context.Context, tx pgx.Tx, ch *faceChanges, now faceSnap, by string) error {
	for id, ba := range ch.Faces {
		cur, ok := now.Faces[id]
		if !ok {
			return refuse(RefusedNotFound, "face %d is gone (erased)", id)
		}
		if !reflect.DeepEqual(cur, *ba[1]) {
			return refuse(RefusedConflict, "face %d changed since: undo the later action first", id)
		}
	}
	for id, ba := range ch.Groups {
		if cur, ok := now.Groups[id]; !ok || !reflect.DeepEqual(cur, *ba[1]) {
			return refuse(RefusedConflict, "group %d changed since: undo the later action first", id)
		}
	}
	for id, ba := range ch.Proposals {
		if cur, ok := now.Proposals[id]; ok && !reflect.DeepEqual(cur, *ba[1]) {
			return refuse(RefusedConflict, "proposal %d changed since: undo the later action first", id)
		}
	}
	for id, ba := range ch.Persons {
		if cur, ok := now.Persons[id]; !ok || !reflect.DeepEqual(cur, *ba[1]) {
			return refuse(RefusedConflict, "person %d changed since: undo the later action first", id)
		}
	}
	for id, ba := range ch.Faces {
		f := ba[0]
		if _, err := tx.Exec(ctx, `UPDATE analysis.faces SET group_id = $2, person_id = $3, match = $4, match_score = $5, searchable = $6,
			link_entity = $7, link_rejected = $8 WHERE face_id = $1`, id, f.Group, f.Person, f.Match, f.Score, f.Searchable, f.LinkEntity, f.Rejected); err != nil {
			return err
		}
	}
	for id, ba := range ch.Groups {
		g := ba[0]
		if _, err := tx.Exec(ctx, `UPDATE analysis.face_groups SET state = $2, person_id = $3, merged_into = $4, link_entity = $5,
			link_rejected = $6, changed_at = now() WHERE group_id = $1`, id, g.State, g.Person, g.MergedInto, g.LinkEntity, g.Rejected); err != nil {
			return err
		}
	}
	for id, ba := range ch.Proposals {
		if _, ok := now.Proposals[id]; !ok {
			continue // erased with its person
		}
		p := ba[0]
		if _, err := tx.Exec(ctx, `UPDATE analysis.face_proposals SET state = $2,
				decided_by = CASE WHEN $2 = 'open' THEN NULL ELSE $3 END, decided_at = CASE WHEN $2 = 'open' THEN NULL ELSE now() END
			WHERE proposal_id = $1`, id, p.State, by); err != nil {
			return err
		}
	}
	for id, ba := range ch.Persons {
		p := ba[0]
		if p.Withdrawn {
			var linked bool
			if err := tx.QueryRow(ctx, `SELECT EXISTS (SELECT 1 FROM analysis.faces WHERE person_id = $1)
				OR EXISTS (SELECT 1 FROM analysis.face_groups WHERE person_id = $1)`, id).Scan(&linked); err != nil {
				return err
			}
			if linked {
				return refuse(RefusedConflict, "person %d has faces linked since: unlink them first", id)
			}
			// The matches proposed for them since go too; named again,
			// they are looked for again.
			if _, err := tx.Exec(ctx, `UPDATE analysis.face_proposals SET state = 'stale', decided_at = now(), decided_by = $2
				WHERE state = 'open' AND person_id = $1`, id, by); err != nil {
				return err
			}
			if _, err := tx.Exec(ctx, `DELETE FROM analysis.face_compared WHERE person_id = $1`, id); err != nil {
				return err
			}
		}
		if _, err := tx.Exec(ctx, `UPDATE analysis.persons SET withdrawn_at = CASE WHEN $2 THEN now() END, account_id = $3, merged_into = $4,
			updated_at = now() WHERE person_id = $1`, id, p.Withdrawn, p.Account, p.MergedInto); err != nil {
			return err
		}
	}
	return nil
}

// checkReopened refuses an undo that opens a suggestion again whose question
// was settled another way since: its group was merged away or emptied, its
// group or face is linked to somebody, or its person was withdrawn.
func checkReopened(ctx context.Context, tx pgx.Tx, ch *faceChanges) error {
	var open []int64
	for id, ba := range ch.Proposals {
		if ba[1] != nil && ba[1].State == "open" {
			open = append(open, id)
		}
	}
	if len(open) == 0 {
		return nil
	}
	var settled *int64
	if err := tx.QueryRow(ctx, `SELECT min(p.proposal_id) FROM analysis.face_proposals p WHERE p.proposal_id = ANY($1) AND p.kind <> $2 AND (
			EXISTS (SELECT 1 FROM analysis.face_groups g WHERE g.group_id IN (p.group_id, p.other_group_id) AND (g.state = 'merged' OR g.faces = 0))
			OR p.person_id IS NOT NULL AND (
				EXISTS (SELECT 1 FROM analysis.persons o WHERE o.person_id = p.person_id AND o.withdrawn_at IS NOT NULL)
				OR EXISTS (SELECT 1 FROM analysis.face_groups g WHERE g.group_id = p.group_id AND g.person_id IS NOT NULL)
				OR EXISTS (SELECT 1 FROM analysis.faces f WHERE f.face_id = p.face_id AND f.match = 'linked')))`, open, faceConfirmLink).Scan(&settled); err != nil {
		return err
	}
	if settled != nil {
		return refuse(RefusedConflict, "what proposal %d is about changed since: undo the later action first", *settled)
	}
	return nil
}

// faceErasePerson erases a person (their faces, crops, links, proposals
// and record), as a lifecycle erasure of person:<n> does, and clears the
// names and notes that the actions about them keep.
func (s *Store) faceErasePerson(ctx context.Context, tx pgx.Tx, a *FaceAction, res *FaceActionResult) error {
	var exists bool
	if err := tx.QueryRow(ctx, `SELECT EXISTS (SELECT 1 FROM analysis.persons WHERE person_id = $1)`, a.Person).Scan(&exists); err != nil {
		return err
	}
	if !exists {
		return refuse(RefusedNotFound, "no person %d", a.Person)
	}
	stats, err := erasePerson(ctx, tx, a.Person)
	if err != nil {
		return err
	}
	res.Erased, res.Person = stats, a.Person
	return nil
}

// scrubFaceActions clears what the kept actions say about an erased
// person: in the actions on them, the name, the entity and the account they
// were seeded from (also in the state kept for undo); and the note of every
// action that concerned them, whichever person it was on, since a note is
// free text. What was done, when and by whom stays.
func scrubFaceActions(ctx context.Context, tx pgx.Tx, person int64) error {
	_, err := tx.Exec(ctx, `UPDATE analysis.face_actions SET note = '',
			targets = CASE WHEN targets->>'person' = $1 THEN targets - 'name' - 'entity' - 'account' ELSE targets END,
			changes = changes #- ARRAY['persons', $1, '0', 'a'] #- ARRAY['persons', $1, '1', 'a']
		WHERE $1 IN (targets->>'person', targets->>'into_person', targets->>'from_person')
			OR changes->'persons' ? $1
			OR EXISTS (SELECT 1 FROM jsonb_path_query(changes, '$.*.*[*].p') AS x(p) WHERE x.p #>> '{}' = $1)`,
		strconv.FormatInt(person, 10))
	return err
}

// scrubFaceActionAccount clears an erased account's ID from the kept
// actions that seeded a person from it, and from the state they keep for
// undo, as the person's own link to it is cleared.
func scrubFaceActionAccount(ctx context.Context, tx pgx.Tx, account string) error {
	_, err := tx.Exec(ctx, `UPDATE analysis.face_actions SET
			targets = CASE WHEN targets->>'account' = $1 THEN targets - 'account' ELSE targets END,
			changes = replace(changes::text, to_jsonb($1::text)::text, 'null')::jsonb
		WHERE targets->>'account' = $1
			OR EXISTS (SELECT 1 FROM jsonb_path_query(changes, '$.persons.*[*].a') AS x(a) WHERE x.a #>> '{}' = $1)`, account)
	return err
}

// FaceActionRow is a kept action, for the log.
type FaceActionRow struct {
	ID, Kind, Actor, Role, Entity, Note, UndoneBy string
	Targets                                       map[string]any
	Changed                                       int
	Undoable                                      bool
	At                                            time.Time
}

// FaceActions lists the latest actions, the newest first.
func (s *Store) FaceActions(ctx context.Context, limit int) ([]FaceActionRow, error) {
	rows, err := s.DB.Query(ctx, `SELECT action_id, kind, actor_id, actor_role, coalesce(actor_entity, ''), note, coalesce(undone_by, ''),
			targets, changes, created_at
		FROM analysis.face_actions ORDER BY created_at DESC, action_id LIMIT $1`, limit)
	if err != nil {
		return nil, err
	}
	return pgx.CollectRows(rows, func(r pgx.CollectableRow) (FaceActionRow, error) {
		var x FaceActionRow
		var tj, cj []byte
		if err := r.Scan(&x.ID, &x.Kind, &x.Actor, &x.Role, &x.Entity, &x.Note, &x.UndoneBy, &tj, &cj, &x.At); err != nil {
			return x, err
		}
		if err := json.Unmarshal(tj, &x.Targets); err != nil {
			return x, err
		}
		if cj != nil {
			var ch faceChanges
			if err := json.Unmarshal(cj, &ch); err != nil {
				return x, err
			}
			x.Changed, x.Undoable = ch.count(), x.UndoneBy == ""
		}
		return x, nil
	})
}

// FaceProposalInfo is an open proposal, for a person to decide.
type FaceProposalInfo struct {
	ID                 int64
	Kind               string
	Group, Other, Face int64
	Person             int64
	PersonName         string
	Entity             string // confirm_link: the entity whose user made the link
	Score              float32
	At                 time.Time
}

// OpenFaceProposals lists the open proposals for our team, the most alike
// first.
func (s *Store) OpenFaceProposals(ctx context.Context, kind string, limit int) ([]FaceProposalInfo, error) {
	rows, err := s.DB.Query(ctx, `SELECT p.proposal_id, p.kind, coalesce(p.group_id, 0), coalesce(p.other_group_id, 0), coalesce(p.face_id, 0),
			coalesce(p.person_id, 0), coalesce(pe.name, ''),
			CASE WHEN p.kind = $3 THEN coalesce(g.link_entity,
				(SELECT min(f.link_entity) FROM analysis.faces f WHERE f.face_id = p.face_id
					OR f.group_id = p.group_id AND f.person_id = p.person_id), '') ELSE '' END,
			p.score, p.created_at
		FROM analysis.face_proposals p LEFT JOIN analysis.persons pe ON pe.person_id = p.person_id
			LEFT JOIN analysis.face_groups g ON g.group_id = p.group_id
		WHERE p.state = 'open' AND ($1 = '' OR p.kind = $1) ORDER BY p.score DESC, p.proposal_id LIMIT $2`, kind, limit, faceConfirmLink)
	if err != nil {
		return nil, err
	}
	return pgx.CollectRows(rows, func(r pgx.CollectableRow) (FaceProposalInfo, error) {
		var x FaceProposalInfo
		err := r.Scan(&x.ID, &x.Kind, &x.Group, &x.Other, &x.Face, &x.Person, &x.PersonName, &x.Entity, &x.Score, &x.At)
		return x, err
	})
}

// FaceShown is a group or a person as shown to a person: counts and crop
// keys, never a vector.
type FaceShown struct {
	Group        int64
	State        string
	Person       int64
	PersonName   string
	LinkEntity   string // the group's link, made by this entity's user, not confirmed
	Rejected     bool   // that link, rejected by our team: "not confirmed by SecureBrand"
	MergedInto   int64
	Faces        int
	Linked       int
	Unconfirmed  int // of Linked, by an entity's user, not confirmed
	NotConfirmed int // of Unconfirmed, rejected by our team
	References   int
	Crops        []FaceCrop
}

// FaceCrop is one face shown: its id, its crop, its match and quality.
type FaceCrop struct {
	Face       int64
	CropKey    string
	Match      string
	Quality    float32
	Group      int64
	LinkEntity string // linked by this entity's user, not confirmed
	Rejected   bool   // that link, rejected by our team: "not confirmed by SecureBrand"
}

// ShowFaces shows a group, or a person (when group is 0), with up to
// limit of its faces, the best first, as the viewer may see them (the
// master, 20 Dec): our admin and team see everything; an entity's user
// sees only faces in its entity's media (entityMediaSQL), and a link
// another entity's user made, not yet confirmed, as no link.
func (s *Store) ShowFaces(ctx context.Context, viewer FaceActor, group, person int64, limit int) (FaceShown, error) {
	var x FaceShown
	if err := facesReady(ctx, s.DB); err != nil {
		return x, err
	}
	entity := ""
	if viewer.Role == FaceRoleEntity {
		if viewer.Entity == "" {
			return x, refuse(RefusedInvalid, "an entity's user needs their entity")
		}
		entity = viewer.Entity
	}
	if group != 0 {
		var p, into *int64
		var link *string
		var rejected bool
		err := s.DB.QueryRow(ctx, `SELECT g.group_id, g.state, g.person_id, coalesce(pe.name, ''), g.link_entity, g.link_rejected, g.merged_into, g.faces
			FROM analysis.face_groups g LEFT JOIN analysis.persons pe ON pe.person_id = g.person_id WHERE g.group_id = $1`, group).
			Scan(&x.Group, &x.State, &p, &x.PersonName, &link, &rejected, &into, &x.Faces)
		if errors.Is(err, pgx.ErrNoRows) {
			return x, refuse(RefusedNotFound, "no group %d", group)
		}
		if err != nil {
			return x, err
		}
		x.Person, x.MergedInto = ptrID(p), ptrID(into)
		if link != nil {
			if entity != "" && *link != entity {
				x.Person, x.PersonName, x.State = 0, "", "open" // another entity's link, not confirmed
			} else {
				x.LinkEntity, x.Rejected = *link, rejected
			}
		}
	} else {
		var withdrawn bool
		err := s.DB.QueryRow(ctx, `SELECT person_id, name, withdrawn_at IS NOT NULL FROM analysis.persons WHERE person_id = $1`, person).
			Scan(&x.Person, &x.PersonName, &withdrawn)
		if errors.Is(err, pgx.ErrNoRows) {
			return x, refuse(RefusedNotFound, "no person %d", person)
		}
		if err != nil {
			return x, err
		}
		x.State = "active"
		if withdrawn {
			x.State = "withdrawn"
		}
	}
	// counts: the link counts for this viewer; seen: in its media; of: the
	// group's or the person's faces.
	const counts = `(f.link_entity IS NULL OR $3 = '' OR f.link_entity = $3)`
	const of = `CASE WHEN $1::bigint <> 0 THEN f.group_id = $1 ELSE f.person_id = $2 AND f.match = 'linked' AND ` + counts + ` END
		AND ($3 = '' OR ` + entityMediaSQL + `)`
	if err := s.DB.QueryRow(ctx, `SELECT count(*), count(*) FILTER (WHERE f.match = 'linked' AND `+counts+`),
			count(*) FILTER (WHERE f.match = 'linked' AND f.link_entity IS NOT NULL AND `+counts+`),
			count(*) FILTER (WHERE f.match = 'linked' AND f.link_entity IS NOT NULL AND f.link_rejected AND `+counts+`), count(*) FILTER (WHERE f.reference)
		FROM analysis.faces f WHERE `+of, group, person, entity).
		Scan(&x.Faces, &x.Linked, &x.Unconfirmed, &x.NotConfirmed, &x.References); err != nil {
		return x, err
	}
	rows, err := s.DB.Query(ctx, `SELECT f.face_id, f.crop_key,
			CASE WHEN f.match = 'linked' AND NOT `+counts+` THEN 'unknown' ELSE coalesce(f.match, '') END,
			f.quality, coalesce(f.group_id, 0), CASE WHEN `+counts+` THEN coalesce(f.link_entity, '') ELSE '' END,
			f.link_rejected AND f.link_entity IS NOT NULL AND `+counts+`
		FROM analysis.faces f WHERE `+of+` ORDER BY f.quality DESC, f.face_id LIMIT $4`, group, person, entity, limit)
	if err != nil {
		return x, err
	}
	x.Crops, err = pgx.CollectRows(rows, func(r pgx.CollectableRow) (FaceCrop, error) {
		var c FaceCrop
		err := r.Scan(&c.Face, &c.CropKey, &c.Match, &c.Quality, &c.Group, &c.LinkEntity, &c.Rejected)
		return c, err
	})
	return x, err
}
