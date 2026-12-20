package store

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"reflect"
	"strconv"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"

	"github.com/abdullah95k/securebrand-microservices-analysis/internal/core"
)

// Faces, part F3b (REQ-028, design note sections 5 and 14): the actions a
// person takes. Each is kept in analysis.face_actions with who took it,
// and with the decisions it changed, before and after: a face's group,
// person and match; a group's state and person; a proposal's state; a
// person withdrawn or not. Undo puts the before back, if nothing changed
// them since; undoing an undo does the action again. Counts, centres,
// covers and reference faces follow from the decisions, so they are
// worked out again rather than kept. Nothing is deleted, except by "erase
// a person", which can't be undone.

// Face action kinds.
const (
	FaceActPersonAdd   = "person_add"   // a known person: Name, Entity
	FaceActLink        = "link"         // Group to Person
	FaceActDefine      = "define"       // Group as a new person: Name, Entity
	FaceActMerge       = "merge"        // Group into Into
	FaceActMove        = "move"         // Face to Into, or to a new group (NewGroup)
	FaceActNotFace     = "not_face"     // Face: a false detection
	FaceActUnlink      = "unlink"       // Group from its person
	FaceActAccept      = "accept"       // Proposal
	FaceActReject      = "reject"       // Proposal
	FaceActSeed        = "seed"         // Account's pictures' faces as possible matches of Person (or a new one: Name)
	FaceActErasePerson = "erase_person" // Person: faces, crops, links and record (can't be undone)
	FaceActUndo        = "undo"         // Undo: an action's id
)

// Who acts: our admin and team act on everything; an entity's user only on
// faces in its entity's media (owner D-097), whatever the client checked.
const (
	FaceRoleAdmin  = "admin"
	FaceRoleTeam   = "team"
	FaceRoleEntity = "entity"
)

// faceReferences is how many of a known person's faces, the best by
// quality, are its reference faces, per embedder (design note section 4).
const faceReferences = 50

// ErrFaceAction is a refused action: its target is missing, or in a state
// the action doesn't apply to, or not the actor's to change.
var ErrFaceAction = errors.New("face action refused")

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

func refuse(format string, args ...any) error {
	return fmt.Errorf("%w: %s", ErrFaceAction, fmt.Sprintf(format, args...))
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
}

// FaceActionResult says what an action did.
type FaceActionResult struct {
	Person   int64            // a person made or used
	Group    int64            // a group made or kept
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
}

type groupState struct {
	State      string `json:"st"`
	Person     *int64 `json:"p,omitempty"`
	MergedInto *int64 `json:"into,omitempty"`
}

type proposalState struct {
	State     string  `json:"st"`
	DecidedBy *string `json:"by,omitempty"`
}

type personState struct {
	Withdrawn bool    `json:"w"`
	Account   *string `json:"a,omitempty"`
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
// empty, so it has none.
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
// these groups, these persons, and the proposals about any of them.
type faceScope struct {
	faces, groups, persons []int64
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
	rows, err := tx.Query(ctx, `SELECT face_id, group_id, person_id, match, match_score, searchable FROM analysis.faces
		WHERE face_id = ANY($1) OR group_id = ANY($2)`, sc.faces, sc.groups)
	if err != nil {
		return snap, err
	}
	var faceIDs []int64
	for rows.Next() {
		var id int64
		var f faceState
		if err := rows.Scan(&id, &f.Group, &f.Person, &f.Match, &f.Score, &f.Searchable); err != nil {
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
	rows, err = tx.Query(ctx, `SELECT group_id, state, person_id, merged_into FROM analysis.face_groups WHERE group_id = ANY($1)`, sc.groups)
	if err != nil {
		return snap, err
	}
	for rows.Next() {
		var id int64
		var g groupState
		if err := rows.Scan(&id, &g.State, &g.Person, &g.MergedInto); err != nil {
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
		WHERE group_id = ANY($1) OR other_group_id = ANY($1) OR face_id = ANY($2) OR person_id = ANY($3)`, sc.groups, faceIDs, sc.persons)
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
	rows, err = tx.Query(ctx, `SELECT person_id, withdrawn_at IS NOT NULL, account_id FROM analysis.persons WHERE person_id = ANY($1)`, sc.persons)
	if err != nil {
		return snap, err
	}
	for rows.Next() {
		var id int64
		var p personState
		if err := rows.Scan(&id, &p.Withdrawn, &p.Account); err != nil {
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
		Faces:  diffRows(before.Faces, after.Faces, func(faceState) *faceState { return nil }),
		Groups: diffRows(before.Groups, after.Groups, func(groupState) *groupState { return nil }),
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
				sc.group(ptrID(f.Group))
				sc.person(ptrID(f.Person))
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
	return sc
}

// FaceAct takes one action, in one transaction, and keeps it. An action
// whose ID was taken before changes nothing (Replayed).
func (s *Store) FaceAct(ctx context.Context, a FaceAction) (FaceActionResult, error) {
	var res FaceActionResult
	if err := checkFaceAction(&a); err != nil {
		return res, err
	}
	err := pgx.BeginFunc(ctx, s.DB, func(tx pgx.Tx) error {
		res = FaceActionResult{}
		if err := facesReady(ctx, tx); err != nil {
			return err
		}
		// The matcher and the proposals job wait (they try the same
		// locks and skip a round).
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
				return refuse("action %s was taken before as %s", a.ID, kind)
			}
			res.Replayed = true
			return nil
		case !errors.Is(err, pgx.ErrNoRows):
			return err
		}
		targets := map[string]any{}
		var changes *faceChanges
		if a.Kind == FaceActErasePerson {
			if err := s.faceErasePerson(ctx, tx, &a, &res); err != nil {
				return err
			}
			targets["person"] = a.Person
		} else {
			var sc *faceScope
			if a.Kind == FaceActUndo {
				prev, err := loadUndoable(ctx, tx, &a)
				if err != nil {
					return err
				}
				sc = prev.scope()
				if err := s.checkEntityScope(ctx, tx, &a, sc); err != nil {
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
				targets["undo"] = a.Undo
			} else {
				sc = &faceScope{}
				if err := planFaceAction(ctx, tx, &a, sc); err != nil {
					return err
				}
				if err := s.checkEntityScope(ctx, tx, &a, sc); err != nil {
					return err
				}
				before, err := snapshotFaces(ctx, tx, sc)
				if err != nil {
					return err
				}
				if err := doFaceAction(ctx, tx, &a, sc, &res); err != nil {
					return err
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
				for k, v := range map[string]string{"name": a.Name, "entity": a.Entity, "account": a.Account} {
					if v != "" {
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
		if undoes != nil {
			if _, err := tx.Exec(ctx, `UPDATE analysis.face_actions SET undone_by = $2 WHERE action_id = $1`, a.Undo, a.ID); err != nil {
				return err
			}
		}
		return nil
	})
	var pg *pgconn.PgError
	if errors.As(err, &pg) && pg.Code == "23505" && strings.HasPrefix(pg.ConstraintName, "face_proposals_open") {
		return res, refuse("a proposal it would reopen is open again already; decide that one first")
	}
	return res, err
}

func checkFaceAction(a *FaceAction) error {
	if a.ID == "" {
		return refuse("an action needs its id")
	}
	if a.Actor.ID == "" {
		return refuse("an action needs who takes it")
	}
	switch a.Actor.Role {
	case FaceRoleAdmin, FaceRoleTeam:
	case FaceRoleEntity:
		if a.Actor.Entity == "" {
			return refuse("an entity's user needs their entity")
		}
		switch a.Kind {
		case FaceActSeed, FaceActErasePerson:
			return refuse("%s is for our team only", a.Kind)
		}
	default:
		return refuse("role %q: want admin, team or entity", a.Actor.Role)
	}
	need := func(ok bool, what string) error {
		if !ok {
			return refuse("%s needs %s", a.Kind, what)
		}
		return nil
	}
	switch a.Kind {
	case FaceActPersonAdd:
		return need(strings.TrimSpace(a.Name) != "", "a name")
	case FaceActLink:
		return need(a.Group != 0 && a.Person != 0, "a group and a person")
	case FaceActDefine:
		return need(a.Group != 0 && strings.TrimSpace(a.Name) != "", "a group and a name")
	case FaceActMerge:
		if err := need(a.Group != 0 && a.Into != 0, "a group and the group it goes into"); err != nil {
			return err
		}
		if a.Group == a.Into {
			return refuse("a group can't be merged into itself")
		}
	case FaceActMove:
		return need(a.Face != 0 && (a.Into != 0) != a.NewGroup, "a face, and a group or a new one")
	case FaceActNotFace:
		return need(a.Face != 0, "a face")
	case FaceActUnlink:
		return need(a.Group != 0, "a group")
	case FaceActAccept, FaceActReject:
		return need(a.Proposal != 0, "a proposal")
	case FaceActSeed:
		if err := need(a.Account != "" && (a.Person != 0) != (strings.TrimSpace(a.Name) != ""), "an account, and a person or a new person's name"); err != nil {
			return err
		}
		if core.IsReplacementID(a.Account) {
			return refuse("%q is an erased account's replacement", a.Account)
		}
	case FaceActErasePerson:
		return need(a.Person != 0, "a person")
	case FaceActUndo:
		return need(a.Undo != "", "the action it undoes")
	default:
		return refuse("unknown action %q", a.Kind)
	}
	return nil
}

// faceGroupRow is a group's state, read for an action.
type faceGroupRow struct {
	state    string
	person   *int64
	embedder string
	faces    int
}

func readFaceGroup(ctx context.Context, tx pgx.Tx, id int64) (faceGroupRow, error) {
	var g faceGroupRow
	err := tx.QueryRow(ctx, `SELECT state, person_id, embedder, faces FROM analysis.face_groups WHERE group_id = $1`, id).
		Scan(&g.state, &g.person, &g.embedder, &g.faces)
	if errors.Is(err, pgx.ErrNoRows) {
		return g, refuse("no group %d", id)
	}
	if err == nil && g.state != "open" && g.state != "linked" {
		return g, refuse("group %d is %s", id, g.state)
	}
	return g, err
}

func checkPerson(ctx context.Context, tx pgx.Tx, id int64) error {
	var withdrawn bool
	err := tx.QueryRow(ctx, `SELECT withdrawn_at IS NOT NULL FROM analysis.persons WHERE person_id = $1`, id).Scan(&withdrawn)
	if errors.Is(err, pgx.ErrNoRows) {
		return refuse("no person %d", id)
	}
	if err == nil && withdrawn {
		return refuse("person %d was withdrawn", id)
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
		return p, refuse("no proposal %d", id)
	}
	if err != nil {
		return p, err
	}
	p.group, p.other, p.face, p.person = ptrID(g), ptrID(o), ptrID(f), ptrID(pe)
	if p.state != "open" {
		return p, refuse("proposal %d is %s", id, p.state)
	}
	return p, nil
}

// planFaceAction checks an action's targets and sets the rows it may
// change.
func planFaceAction(ctx context.Context, tx pgx.Tx, a *FaceAction, sc *faceScope) error {
	switch a.Kind {
	case FaceActPersonAdd:
	case FaceActLink, FaceActDefine:
		g, err := readFaceGroup(ctx, tx, a.Group)
		if err != nil {
			return err
		}
		if a.Kind == FaceActLink {
			if err := checkPerson(ctx, tx, a.Person); err != nil {
				return err
			}
		}
		if g.person != nil {
			return refuse("group %d is linked to person %d already: unlink it first", a.Group, *g.person)
		}
		sc.group(a.Group)
		sc.person(a.Person)
	case FaceActMerge:
		g, err := readFaceGroup(ctx, tx, a.Group)
		if err != nil {
			return err
		}
		h, err := readFaceGroup(ctx, tx, a.Into)
		if err != nil {
			return err
		}
		if g.embedder != h.embedder {
			return refuse("groups %d and %d come from different models", a.Group, a.Into)
		}
		if g.person != nil && h.person != nil && *g.person != *h.person {
			return refuse("groups %d and %d are linked to different people: unlink one first", a.Group, a.Into)
		}
		sc.group(a.Group, a.Into)
		sc.person(ptrID(g.person), ptrID(h.person))
	case FaceActMove, FaceActNotFace:
		var group, person *int64
		var match *string
		var embedder string
		err := tx.QueryRow(ctx, `SELECT group_id, person_id, match, embedder FROM analysis.faces WHERE face_id = $1`, a.Face).
			Scan(&group, &person, &match, &embedder)
		if errors.Is(err, pgx.ErrNoRows) {
			return refuse("no face %d", a.Face)
		}
		if err != nil {
			return err
		}
		if match != nil && *match == FaceNotFace {
			return refuse("face %d is marked not a face", a.Face)
		}
		if a.Kind == FaceActMove && a.Into != 0 {
			if ptrID(group) == a.Into {
				return refuse("face %d is in group %d already", a.Face, a.Into)
			}
			h, err := readFaceGroup(ctx, tx, a.Into)
			if err != nil {
				return err
			}
			if h.embedder != embedder {
				return refuse("face %d and group %d come from different models", a.Face, a.Into)
			}
			sc.person(ptrID(h.person))
		}
		sc.face(a.Face)
		sc.group(ptrID(group), a.Into)
		sc.person(ptrID(person))
	case FaceActUnlink:
		g, err := readFaceGroup(ctx, tx, a.Group)
		if err != nil {
			return err
		}
		if g.person == nil {
			return refuse("group %d isn't linked", a.Group)
		}
		sc.group(a.Group)
		sc.person(*g.person)
	case FaceActAccept, FaceActReject:
		p, err := readFaceProposal(ctx, tx, a.Proposal)
		if err != nil {
			return err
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
		if p.face != 0 {
			var group *int64
			if err := tx.QueryRow(ctx, `SELECT group_id FROM analysis.faces WHERE face_id = $1`, p.face).Scan(&group); err != nil {
				return err
			}
			sc.group(ptrID(group))
		}
	case FaceActSeed:
		var monitored bool
		if err := tx.QueryRow(ctx, `SELECT EXISTS (SELECT 1 FROM analysis.client_sources WHERE source_id = $1)`, a.Account).Scan(&monitored); err != nil {
			return err
		}
		if !monitored {
			return refuse("%s isn't an account monitored for a client", a.Account)
		}
		if a.Person != 0 {
			if err := checkPerson(ctx, tx, a.Person); err != nil {
				return err
			}
			sc.person(a.Person)
		}
		rows, err := tx.Query(ctx, `SELECT DISTINCT f.face_id FROM analysis.faces f JOIN analysis.face_media m ON m.sha256 = f.sha256
			WHERE m.owner_content_id = $1 AND f.match IS DISTINCT FROM 'not_face'`, a.Account)
		if err != nil {
			return err
		}
		ids, err := pgx.CollectRows(rows, pgx.RowTo[int64])
		if err != nil {
			return err
		}
		sc.face(ids...)
	}
	return nil
}

// addPerson makes a known person.
func addPerson(ctx context.Context, tx pgx.Tx, a *FaceAction, account string) (int64, error) {
	var id int64
	err := tx.QueryRow(ctx, `INSERT INTO analysis.persons (name, entity_id, account_id, created_by) VALUES ($1, nullif($2, ''), nullif($3, ''), $4)
		RETURNING person_id`, strings.TrimSpace(a.Name), a.Entity, account, a.Actor.ID).Scan(&id)
	return id, err
}

// linkGroup links a group and its faces to a person. Possible matches of
// the group or its faces with that person are accepted; with anyone else,
// stale.
func linkGroup(ctx context.Context, tx pgx.Tx, group, person int64, by string) error {
	for _, q := range []string{
		`UPDATE analysis.face_groups SET state = 'linked', person_id = $2, changed_at = now() WHERE group_id = $1`,
		`UPDATE analysis.faces SET person_id = $2, match = 'linked' WHERE group_id = $1`,
	} {
		if _, err := tx.Exec(ctx, q, group, person); err != nil {
			return err
		}
	}
	_, err := tx.Exec(ctx, `UPDATE analysis.face_proposals SET state = CASE WHEN person_id = $2 THEN 'accepted' ELSE 'stale' END,
			decided_at = now(), decided_by = $3
		WHERE state = 'open' AND kind IN ('possible_match', 'seed')
		  AND (group_id = $1 OR face_id IN (SELECT face_id FROM analysis.faces WHERE group_id = $1))`, group, person, by)
	return err
}

// mergeGroups moves a group's faces into another; it stays, pointing to
// it. The kept group takes the person either was linked to.
func mergeGroups(ctx context.Context, tx pgx.Tx, from, into int64, by string) error {
	var fromPerson, intoPerson *int64
	if err := tx.QueryRow(ctx, `SELECT (SELECT person_id FROM analysis.face_groups WHERE group_id = $1),
			(SELECT person_id FROM analysis.face_groups WHERE group_id = $2)`, from, into).Scan(&fromPerson, &intoPerson); err != nil {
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
	person := intoPerson
	if person == nil {
		person = fromPerson
	}
	if person != nil {
		return linkGroup(ctx, tx, into, *person, by)
	}
	return nil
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
		return linkGroup(ctx, tx, a.Group, a.Person, by)
	case FaceActDefine:
		id, err := addPerson(ctx, tx, a, "")
		if err != nil {
			return err
		}
		a.Person, res.Person, res.Group = id, id, a.Group
		sc.person(id)
		return linkGroup(ctx, tx, a.Group, id, by)
	case FaceActMerge:
		res.Group = a.Into
		return mergeGroups(ctx, tx, a.Group, a.Into, by)
	case FaceActMove:
		into := a.Into
		if a.NewGroup {
			if err := tx.QueryRow(ctx, `INSERT INTO analysis.face_groups (embedder) SELECT embedder FROM analysis.faces WHERE face_id = $1
				RETURNING group_id`, a.Face).Scan(&into); err != nil {
				return err
			}
			sc.group(into)
		}
		res.Group = into
		// It takes the person of the group it joins, if linked: a person
		// put it there.
		if _, err := tx.Exec(ctx, `UPDATE analysis.faces f SET group_id = $2, person_id = g.person_id,
				match = CASE WHEN g.person_id IS NOT NULL THEN 'linked' ELSE 'unknown' END, searchable = true
			FROM analysis.face_groups g WHERE f.face_id = $1 AND g.group_id = $2`, a.Face, into); err != nil {
			return err
		}
		_, err := tx.Exec(ctx, `UPDATE analysis.face_proposals SET state = 'stale', decided_at = now(), decided_by = $2
			WHERE state = 'open' AND face_id = $1`, a.Face, by)
		return err
	case FaceActNotFace:
		if _, err := tx.Exec(ctx, `UPDATE analysis.faces SET group_id = NULL, person_id = NULL, match = 'not_face', searchable = false
			WHERE face_id = $1`, a.Face); err != nil {
			return err
		}
		_, err := tx.Exec(ctx, `UPDATE analysis.face_proposals SET state = 'stale', decided_at = now(), decided_by = $2
			WHERE state = 'open' AND face_id = $1`, a.Face, by)
		return err
	case FaceActUnlink:
		var person int64
		if err := tx.QueryRow(ctx, `SELECT person_id FROM analysis.face_groups WHERE group_id = $1`, a.Group).Scan(&person); err != nil {
			return err
		}
		if _, err := tx.Exec(ctx, `UPDATE analysis.face_groups SET state = 'open', person_id = NULL, changed_at = now() WHERE group_id = $1`,
			a.Group); err != nil {
			return err
		}
		res.Group, res.Person = a.Group, person
		_, err := tx.Exec(ctx, `UPDATE analysis.faces SET person_id = NULL, match = 'unknown'
			WHERE group_id = $1 AND person_id = $2 AND match = 'linked'`, a.Group, person)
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
				return refuse("groups %d and %d are linked to different people: unlink one first", from, into)
			}
			res.Group = into
			return mergeGroups(ctx, tx, from, into, by)
		case p.face != 0:
			// One face is this person.
			_, err := tx.Exec(ctx, `UPDATE analysis.faces SET person_id = $2, match = 'linked' WHERE face_id = $1`, p.face, p.person)
			return err
		default:
			g, err := readFaceGroup(ctx, tx, p.group)
			if err != nil {
				return err
			}
			if g.person != nil && *g.person != p.person {
				return refuse("group %d is linked to person %d already: unlink it first", p.group, *g.person)
			}
			res.Group = p.group
			return linkGroup(ctx, tx, p.group, p.person, by)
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
		// The account's pictures' faces wait for a person to confirm
		// them (score 0: they come from the account, not a likeness).
		if _, err := tx.Exec(ctx, `INSERT INTO analysis.face_proposals (kind, face_id, person_id, score)
			SELECT 'seed', f, $2, 0 FROM unnest($1::bigint[]) AS f ON CONFLICT DO NOTHING`, sc.faces, a.Person); err != nil {
			return err
		}
		_, err := tx.Exec(ctx, `UPDATE analysis.faces SET match = 'possible' WHERE face_id = ANY($1) AND match = 'unknown'`, sc.faces)
		return err
	}
	return nil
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
	if err := refreshReferences(ctx, tx, persons); err != nil {
		return nil, err
	}
	ch := diffFaces(before, after)
	return &ch, nil
}

// refreshReferences sets the reference faces of these persons: their best
// faceReferences linked faces by quality, per embedder. A face that is no
// longer linked is no longer one.
func refreshReferences(ctx context.Context, tx pgx.Tx, persons []int64) error {
	if _, err := tx.Exec(ctx, `UPDATE analysis.faces SET reference = false
		WHERE reference AND (person_id IS NULL OR person_id = ANY($1) OR match IS DISTINCT FROM 'linked')`, persons); err != nil {
		return fmt.Errorf("reference faces: %w", err)
	}
	if len(persons) == 0 {
		return nil
	}
	_, err := tx.Exec(ctx, `UPDATE analysis.faces SET reference = true WHERE face_id IN (
		SELECT face_id FROM (SELECT face_id, row_number() OVER (PARTITION BY person_id, embedder ORDER BY quality DESC, face_id) AS n
			FROM analysis.faces WHERE person_id = ANY($1) AND match = 'linked') x WHERE n <= $2)`, persons, faceReferences)
	if err != nil {
		return fmt.Errorf("reference faces: %w", err)
	}
	return nil
}

// checkEntityScope refuses an entity's user an action touching a face
// outside its entity's media: a file is in its media when a monitored
// account of the entity is the source of an item carrying it.
func (s *Store) checkEntityScope(ctx context.Context, tx pgx.Tx, a *FaceAction, sc *faceScope) error {
	if a.Actor.Role != FaceRoleEntity {
		return nil
	}
	var outside int
	if err := tx.QueryRow(ctx, `SELECT count(*) FROM analysis.faces f WHERE (f.face_id = ANY($1) OR f.group_id = ANY($2))
		AND NOT EXISTS (SELECT 1 FROM analysis.face_media m JOIN analysis.client_sources cs ON cs.source_id = m.source_id
			WHERE m.sha256 = f.sha256 AND cs.client_id = $3)`, sc.faces, sc.groups, a.Actor.Entity).Scan(&outside); err != nil {
		return err
	}
	if outside > 0 {
		return refuse("%d of the faces it touches aren't in your entity's media", outside)
	}
	return nil
}

// loadUndoable reads the changes of the action an undo undoes.
func loadUndoable(ctx context.Context, tx pgx.Tx, a *FaceAction) (*faceChanges, error) {
	var actor, role string
	var entity, undoneBy *string
	var cj []byte
	err := tx.QueryRow(ctx, `SELECT actor_id, actor_role, actor_entity, undone_by, changes FROM analysis.face_actions WHERE action_id = $1`,
		a.Undo).Scan(&actor, &role, &entity, &undoneBy, &cj)
	if errors.Is(err, pgx.ErrNoRows) {
		return nil, refuse("no action %s", a.Undo)
	}
	if err != nil {
		return nil, err
	}
	if undoneBy != nil {
		return nil, refuse("action %s was undone by %s already", a.Undo, *undoneBy)
	}
	if cj == nil {
		return nil, refuse("action %s can't be undone", a.Undo)
	}
	if a.Actor.Role == FaceRoleEntity && (actor != a.Actor.ID || entity == nil || *entity != a.Actor.Entity) {
		return nil, refuse("an entity's user undoes only their own actions")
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
			return refuse("face %d is gone (erased)", id)
		}
		if !reflect.DeepEqual(cur, *ba[1]) {
			return refuse("face %d changed since: undo the later action first", id)
		}
	}
	for id, ba := range ch.Groups {
		if cur, ok := now.Groups[id]; !ok || !reflect.DeepEqual(cur, *ba[1]) {
			return refuse("group %d changed since: undo the later action first", id)
		}
	}
	for id, ba := range ch.Proposals {
		if cur, ok := now.Proposals[id]; ok && !reflect.DeepEqual(cur, *ba[1]) {
			return refuse("proposal %d changed since: undo the later action first", id)
		}
	}
	for id, ba := range ch.Persons {
		if cur, ok := now.Persons[id]; !ok || !reflect.DeepEqual(cur, *ba[1]) {
			return refuse("person %d changed since: undo the later action first", id)
		}
	}
	for id, ba := range ch.Faces {
		f := ba[0]
		if _, err := tx.Exec(ctx, `UPDATE analysis.faces SET group_id = $2, person_id = $3, match = $4, match_score = $5, searchable = $6
			WHERE face_id = $1`, id, f.Group, f.Person, f.Match, f.Score, f.Searchable); err != nil {
			return err
		}
	}
	for id, ba := range ch.Groups {
		g := ba[0]
		if _, err := tx.Exec(ctx, `UPDATE analysis.face_groups SET state = $2, person_id = $3, merged_into = $4, changed_at = now()
			WHERE group_id = $1`, id, g.State, g.Person, g.MergedInto); err != nil {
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
				return refuse("person %d has faces linked since: unlink them first", id)
			}
		}
		if _, err := tx.Exec(ctx, `UPDATE analysis.persons SET withdrawn_at = CASE WHEN $2 THEN now() END, account_id = $3, updated_at = now()
			WHERE person_id = $1`, id, p.Withdrawn, p.Account); err != nil {
			return err
		}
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
		return refuse("no person %d", a.Person)
	}
	stats, err := erasePerson(ctx, tx, a.Person)
	if err != nil {
		return err
	}
	res.Erased, res.Person = stats, a.Person
	return nil
}

// scrubFaceActions clears what the kept actions say about an erased
// person: a name, and the notes of actions naming them.
func scrubFaceActions(ctx context.Context, tx pgx.Tx, person int64) error {
	_, err := tx.Exec(ctx, `UPDATE analysis.face_actions SET targets = targets - 'name' - 'entity', note = ''
		WHERE targets->>'person' = $1`, strconv.FormatInt(person, 10))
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
	Score              float32
	At                 time.Time
}

// OpenFaceProposals lists the open proposals, the most alike first.
func (s *Store) OpenFaceProposals(ctx context.Context, kind string, limit int) ([]FaceProposalInfo, error) {
	rows, err := s.DB.Query(ctx, `SELECT p.proposal_id, p.kind, coalesce(p.group_id, 0), coalesce(p.other_group_id, 0), coalesce(p.face_id, 0),
			coalesce(p.person_id, 0), coalesce(pe.name, ''), p.score, p.created_at
		FROM analysis.face_proposals p LEFT JOIN analysis.persons pe ON pe.person_id = p.person_id
		WHERE p.state = 'open' AND ($1 = '' OR p.kind = $1) ORDER BY p.score DESC, p.proposal_id LIMIT $2`, kind, limit)
	if err != nil {
		return nil, err
	}
	return pgx.CollectRows(rows, func(r pgx.CollectableRow) (FaceProposalInfo, error) {
		var x FaceProposalInfo
		err := r.Scan(&x.ID, &x.Kind, &x.Group, &x.Other, &x.Face, &x.Person, &x.PersonName, &x.Score, &x.At)
		return x, err
	})
}

// FaceShown is a group or a person as shown to a person: counts and crop
// keys, never a vector.
type FaceShown struct {
	Group      int64
	State      string
	Person     int64
	PersonName string
	MergedInto int64
	Faces      int
	Linked     int
	References int
	Crops      []FaceCrop
}

// FaceCrop is one face shown: its id, its crop, its match and quality.
type FaceCrop struct {
	Face    int64
	CropKey string
	Match   string
	Quality float32
	Group   int64
}

// ShowFaces shows a group, or a person (when group is 0), with up to
// limit of its faces, the best first.
func (s *Store) ShowFaces(ctx context.Context, group, person int64, limit int) (FaceShown, error) {
	var x FaceShown
	if err := facesReady(ctx, s.DB); err != nil {
		return x, err
	}
	if group != 0 {
		var p, into *int64
		err := s.DB.QueryRow(ctx, `SELECT g.group_id, g.state, g.person_id, coalesce(pe.name, ''), g.merged_into, g.faces
			FROM analysis.face_groups g LEFT JOIN analysis.persons pe ON pe.person_id = g.person_id WHERE g.group_id = $1`, group).
			Scan(&x.Group, &x.State, &p, &x.PersonName, &into, &x.Faces)
		if errors.Is(err, pgx.ErrNoRows) {
			return x, refuse("no group %d", group)
		}
		if err != nil {
			return x, err
		}
		x.Person, x.MergedInto = ptrID(p), ptrID(into)
	} else {
		var withdrawn bool
		err := s.DB.QueryRow(ctx, `SELECT person_id, name, withdrawn_at IS NOT NULL FROM analysis.persons WHERE person_id = $1`, person).
			Scan(&x.Person, &x.PersonName, &withdrawn)
		if errors.Is(err, pgx.ErrNoRows) {
			return x, refuse("no person %d", person)
		}
		if err != nil {
			return x, err
		}
		x.State = "active"
		if withdrawn {
			x.State = "withdrawn"
		}
	}
	if err := s.DB.QueryRow(ctx, `SELECT count(*), count(*) FILTER (WHERE match = 'linked'), count(*) FILTER (WHERE reference)
		FROM analysis.faces WHERE CASE WHEN $1::bigint <> 0 THEN group_id = $1 ELSE person_id = $2 END`, group, person).
		Scan(&x.Faces, &x.Linked, &x.References); err != nil {
		return x, err
	}
	rows, err := s.DB.Query(ctx, `SELECT face_id, crop_key, coalesce(match, ''), quality, coalesce(group_id, 0) FROM analysis.faces
		WHERE CASE WHEN $1::bigint <> 0 THEN group_id = $1 ELSE person_id = $2 END ORDER BY quality DESC, face_id LIMIT $3`, group, person, limit)
	if err != nil {
		return x, err
	}
	x.Crops, err = pgx.CollectRows(rows, func(r pgx.CollectableRow) (FaceCrop, error) {
		var c FaceCrop
		err := r.Scan(&c.Face, &c.CropKey, &c.Match, &c.Quality, &c.Group)
		return c, err
	})
	return x, err
}
