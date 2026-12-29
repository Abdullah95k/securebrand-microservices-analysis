package store

import (
	"context"
	"fmt"
	"math"
	"slices"
	"strconv"
	"strings"

	"github.com/jackc/pgx/v5"
)

// The clean-up of the groups linked to a named person (the owner, 30 Dec:
// a person named before the rules of 26 Dec had many strangers' faces under
// them). RegroupFaces leaves a group with a person's hand on it whole, so
// what a mixed group held when it was named stayed linked. Here each such
// group keeps its own middle, if the face our team named it by is there,
// and the faces that meet today's lines against that middle; the others
// leave the group and the person, and wait for the matcher like new ones.
//
// Nothing is deleted. analysis.face_cleanups keeps where each face was, and
// PutCleanedBack undoes a round.

const (
	// faceMiddleProbes is how many of a group's faces each of them is
	// compared with to find its middle: all of them in all but the largest
	// groups, then evenly spread ones.
	faceMiddleProbes = 2000
	// faceMiddleMin is the fewest faces a middle has: with fewer there is
	// nothing to judge the others by.
	faceMiddleMin = 3
	// FaceAlikeSteps is how many steps of 0.05, from 0 to 1, a clean-up's
	// report counts the leaving faces' likeness in.
	FaceAlikeSteps = 20
)

// FaceCleanPerson counts what a clean-up does, or would do, for one named
// person. It names nobody: No is their place among the named people in the
// order of their numbers, of Of.
type FaceCleanPerson struct {
	No, Of int
	// Groups our team linked to them, and the faces in those.
	Groups, Faces int
	// The groups by where the face stands that our team saw when naming
	// them: in the middle, near it (it meets the lines against it), or
	// outside. Those outside are left alone, like those with no middle.
	CoverIn, CoverNear, CoverOut, NoMiddle int
	// FacesAlone: faces in the groups left alone.
	FacesAlone int
	// Of the other groups: Middle and Near stay, as do those of the rest
	// our team decided about one by one (Decided); Leave don't, SamePicture
	// of them because their picture has another face in the group.
	Middle, Near, Decided, Leave, SamePicture int
	// Alike counts the leaving faces by their average likeness to the
	// middle, in steps of 0.05; Below those under 0.
	Alike [FaceAlikeSteps]int
	Below int
	// Standing faces from now on, and how many of today's leave the group
	// or the middle.
	Standing, StandingGone int
	// Suggestions open about them now, and those that close: about a face
	// that leaves, or like none of the standing faces from now on.
	Suggestions, Closing int
}

// Stay is how many faces stay in the groups cleaned.
func (c FaceCleanPerson) Stay() int { return c.Middle + c.Near + c.Decided }

// AlikeText is the leaving faces' likeness to the middle as "0.10:3 0.15:20"
// (the lower end of each step).
func (c FaceCleanPerson) AlikeText() string {
	var out []string
	if c.Below > 0 {
		out = append(out, fmt.Sprintf("<0:%d", c.Below))
	}
	for i, n := range c.Alike {
		if n > 0 {
			out = append(out, fmt.Sprintf("%.2f:%d", float64(i)*0.05, n))
		}
	}
	return strings.Join(out, " ")
}

// FaceCleanStats is one step of a clean-up, or of putting one back.
type FaceCleanStats struct {
	// Person: the one this step did.
	Person *FaceCleanPerson
	// Unsuggested: faces elsewhere that no longer look like the person.
	Unsuggested int
	// Back and Kept: faces put back, and those not, because a person's hand
	// was on them or their groups since. Reopened: suggestions open again.
	Back, Kept, Reopened int
	// Busy: nothing done, as faces wait for the matcher, or another pod or
	// an action is at the groups. Done: nothing is left to do.
	Busy, Done bool
}

// cleanFace is one face of a group being judged.
type cleanFace struct {
	id       int64
	vector   []float32 // of length 1
	quality  float32
	picture  string // its file and frame
	linked   bool   // to the person, by our team: it can be a standing face
	standing bool
	decided  bool // our team decided about this one face
}

// cleanGroup is a group linked to the person, and what becomes of it.
type cleanGroup struct {
	id       int64
	embedder string
	cover    int64 // its best face now
	faces    []cleanFace
	seen     []int64 // the faces our team saw when linking it, the first first

	cleaned bool // false: left alone
	middle  []int64
	aside   []int64 // stay, but aren't in the middle
	leave   []int64
}

func dot(a, b []float32) (s float32) {
	b = b[:len(a)]
	for i, x := range a {
		s += x * b[i]
	}
	return s
}

// faceMiddle finds the middle of a group: around the face with the most
// others at the line, all those at the line to it and mean alike to one
// another on average. It gives their places in fs, and the sum of their
// vectors.
func faceMiddle(fs []cleanFace, line, mean float32) (in []bool, sum []float32, n int) {
	in = make([]bool, len(fs))
	step := max(1, (len(fs)+faceMiddleProbes-1)/faceMiddleProbes)
	best, bestNear, bestAll := -1, -1, float32(0)
	for i := range fs {
		near, all := 0, float32(0)
		for j := 0; j < len(fs); j += step {
			if j == i {
				continue
			}
			s := dot(fs[i].vector, fs[j].vector)
			all += s
			if s >= line {
				near++
			}
		}
		if near > bestNear || near == bestNear && all > bestAll {
			best, bestNear, bestAll = i, near, all
		}
	}
	if best < 0 {
		return in, nil, 0
	}
	var ball []int
	centre := fs[best].vector
	around := make([]float32, len(centre))
	for i := range fs {
		if i == best || dot(fs[i].vector, centre) >= line {
			ball = append(ball, i)
			for k, x := range fs[i].vector {
				around[k] += x
			}
		}
	}
	sum = make([]float32, len(around))
	for _, i := range ball {
		if len(ball) > 1 && (dot(around, fs[i].vector)-1)/float32(len(ball)-1) < mean {
			continue
		}
		in[i] = true
		n++
		for k, x := range fs[i].vector {
			sum[k] += x
		}
	}
	return in, sum, n
}

// judge decides about every face of the group under the lines p, and counts
// it in c.
func (g *cleanGroup) judge(p FaceMatchParams, c *FaceCleanPerson) {
	c.Groups++
	c.Faces += len(g.faces)
	in, sum, n := faceMiddle(g.faces, p.Join, p.JoinMean)
	// Each face's average likeness to the middle's others, and whether it
	// meets the lines against it: as for the matcher, two of them near and
	// the average.
	alike, meets := make([]float32, len(g.faces)), make([]bool, len(g.faces))
	place := map[int64]int{}
	for i, f := range g.faces {
		place[f.id] = i
		if n == 0 {
			continue
		}
		alike[i] = dot(sum, f.vector) / float32(n)
		if in[i] {
			alike[i] = (dot(sum, f.vector) - 1) / float32(max(n-1, 1))
			meets[i] = true
			continue
		}
		if alike[i] < p.JoinMean {
			continue
		}
		near := 0
		for j, o := range g.faces {
			if in[j] && dot(f.vector, o.vector) >= p.Join {
				if near++; near == 2 {
					meets[i] = true
					break
				}
			}
		}
	}
	// The face our team named it by: the first they saw that is still here,
	// else the picture the group shows now.
	cover := g.cover
	if i := slices.IndexFunc(g.seen, func(id int64) bool { _, here := place[id]; return here }); i >= 0 {
		cover = g.seen[i]
	}
	at, there := place[cover]
	switch {
	case n < faceMiddleMin:
		c.NoMiddle++
	case !there || !meets[at]:
		c.CoverOut++
	case in[at]:
		c.CoverIn++
		g.cleaned = true
	default:
		c.CoverNear++
		g.cleaned = true
	}
	seen := map[int64]bool{cover: true}
	for _, id := range g.seen {
		seen[id] = true
	}
	if !g.cleaned {
		// Nothing leaves it. Only what our team saw of it, and the faces at
		// the line to that, stand for the person from now on.
		c.FacesAlone += len(g.faces)
		for _, f := range g.faces {
			known := seen[f.id] || f.decided || slices.ContainsFunc(g.faces, func(o cleanFace) bool {
				return seen[o.id] && dot(f.vector, o.vector) >= p.Join
			})
			if known {
				g.middle = append(g.middle, f.id)
			} else {
				g.aside = append(g.aside, f.id)
			}
		}
		return
	}
	// Two faces of one picture are two people: the one our team decided
	// about stays, else the one more like the middle.
	first := map[string]int{}
	stays := func(i int) bool { return seen[g.faces[i].id] || g.faces[i].decided }
	for i, f := range g.faces {
		if !meets[i] && !stays(i) {
			continue
		}
		o, two := first[f.picture]
		if !two || !stays(o) && (stays(i) || alike[i] > alike[o]) {
			first[f.picture] = i
		}
	}
	for i, f := range g.faces {
		keep := meets[i]
		if keep && !stays(i) && first[f.picture] != i {
			keep = false
			c.SamePicture++
		}
		switch {
		case keep && in[i]:
			c.Middle++
			g.middle = append(g.middle, f.id)
		case keep:
			c.Near++
			g.aside = append(g.aside, f.id)
		case stays(i):
			c.Decided++
			g.aside = append(g.aside, f.id)
		default:
			c.Leave++
			g.leave = append(g.leave, f.id)
			if s := int(math.Floor(float64(alike[i]) / 0.05)); s < 0 {
				c.Below++
			} else {
				c.Alike[min(s, FaceAlikeSteps-1)]++
			}
		}
	}
}

// standFace is a face that can stand for the person.
type standFace struct {
	id       int64
	embedder string
	quality  float32
	aside    bool // looked at by a clean-up, and not in the middle
}

// standingFaces picks a person's standing faces as refreshReferences does:
// per face model the faceReferences best, those aside only where there is no
// other.
func standingFaces(fs []standFace) []int64 {
	slices.SortFunc(fs, func(a, b standFace) int {
		switch {
		case a.embedder != b.embedder:
			return strings.Compare(a.embedder, b.embedder)
		case a.aside != b.aside:
			if b.aside {
				return -1
			}
			return 1
		case a.quality != b.quality:
			if a.quality > b.quality {
				return -1
			}
			return 1
		}
		return int(min(max(a.id-b.id, -1), 1))
	})
	var out []int64
	n, some := 0, false
	for i, f := range fs {
		if i == 0 || f.embedder != fs[i-1].embedder {
			n, some = 0, !f.aside
		}
		if n++; n <= faceReferences && (!f.aside || !some) {
			out = append(out, f.id)
		}
	}
	return out
}

// doneActions are the actions that hold: not undone, or done again.
const doneActions = `done AS MATERIALIZED (SELECT a.action_id, a.kind, a.actor_role, a.targets, a.changes, a.created_at FROM analysis.face_actions a
	WHERE a.kind <> '` + FaceActUndo + `' AND a.changes IS NOT NULL AND (a.undone_by IS NULL
		OR EXISTS (SELECT 1 FROM analysis.face_actions u WHERE u.action_id = a.undone_by AND u.undone_by IS NOT NULL)))`

// decidedFaces are the faces of the groups $1 that our team decided about
// one by one: linked, defined or accepted by themselves, or moved in.
const decidedFaces = `WITH ` + doneActions + `
	SELECT DISTINCT f.face_id FROM done a CROSS JOIN LATERAL jsonb_each(a.changes->'faces') e JOIN analysis.faces f ON f.face_id = e.key::bigint
	WHERE f.group_id = ANY($1) AND a.actor_role <> '` + FaceRoleEntity + `' AND (
		a.kind = '` + FaceActMove + `' AND (NOT a.targets ? 'new_group' OR f.group_id = (e.value->1->>'g')::bigint)
		OR a.kind IN ('` + FaceActLink + `', '` + FaceActDefine + `') AND NOT a.targets ? 'group'
		OR a.kind = '` + FaceActAccept + `' AND EXISTS (SELECT 1 FROM analysis.face_proposals p
			WHERE p.proposal_id = (a.targets->>'proposal')::bigint AND p.face_id IS NOT NULL))`

// seenCovers are, for each of the groups $1, the best faces it (or a group
// merged into it) had when our team linked it to the person $2: the picture
// they saw. The first link comes first.
const seenCovers = `WITH RECURSIVE ` + doneActions + `,
	fam(root, group_id) AS (SELECT g, g FROM unnest($1::bigint[]) g
		UNION SELECT fam.root, m.group_id FROM fam JOIN analysis.face_groups m ON m.merged_into = fam.group_id WHERE m.state = 'merged')
	SELECT x.root, x.face FROM (
		SELECT fam.root, a.created_at, a.action_id, (SELECT f.face_id FROM jsonb_each(a.changes->'faces') e JOIN analysis.faces f ON f.face_id = e.key::bigint
				WHERE (e.value->1->>'g')::bigint = fam.group_id ORDER BY f.quality DESC, f.face_id LIMIT 1) AS face
		FROM done a CROSS JOIN LATERAL jsonb_each(a.changes->'groups') k JOIN fam ON fam.group_id = k.key::bigint
		WHERE a.actor_role <> '` + FaceRoleEntity + `' AND k.value->1->>'p' = $2::text AND k.value->0->>'p' IS DISTINCT FROM $2::text) x
	WHERE x.face IS NOT NULL ORDER BY x.root, x.created_at, x.action_id`

// closingSuggestions are the open suggestions that a clean-up of the person
// $1 closes: about a face that leaves ($2); that something is them, when it
// is in none of their groups ($3) and like none of their standing faces ($4)
// at the line $5; and a merge of a group that faces left ($6).
const closingSuggestions = `SELECT p.proposal_id FROM analysis.face_proposals p
		LEFT JOIN analysis.faces f ON f.face_id = p.face_id LEFT JOIN analysis.face_groups g ON g.group_id = p.group_id
	WHERE p.state = 'open' AND (
		p.kind = 'possible_match' AND p.face_id = ANY($2::bigint[])
		OR p.kind = 'possible_match' AND p.person_id = $1 AND NOT coalesce(f.group_id = ANY($3::bigint[]), false)
			AND NOT EXISTS (SELECT 1 FROM analysis.faces r WHERE r.face_id = ANY($4::bigint[]) AND r.embedder = coalesce(f.embedder, g.embedder)
				AND 1 - (r.vector <=> coalesce(f.vector, g.centre)) >= $5::real)
		OR p.kind = 'merge' AND (p.group_id = ANY($6::bigint[]) OR p.other_group_id = ANY($6::bigint[])))`

// cleanPlan is what a clean-up does for one person.
type cleanPlan struct {
	person             int64
	counts             FaceCleanPerson
	groups             []cleanGroup
	standing           []int64
	all, left          []int64 // the person's groups; those faces leave
	middle, aside, out []int64
	possible           float32
}

func (pl *cleanPlan) closing() []any {
	return []any{pl.person, pl.out, pl.all, pl.standing, pl.possible, pl.left}
}

// namedPeople are the people with groups our team linked, in the order of
// their numbers; todo says who has one that this round hasn't done.
func namedPeople(ctx context.Context, tx pgx.Tx, round int) (ids []int64, todo []bool, err error) {
	rows, err := tx.Query(ctx, `SELECT person_id, bool_or(cleaned < $1) FROM analysis.face_groups
		WHERE state = 'linked' AND person_id IS NOT NULL AND link_entity IS NULL AND faces > 0 GROUP BY 1 ORDER BY 1`, round)
	if err != nil {
		return nil, nil, err
	}
	var id int64
	var t bool
	_, err = pgx.ForEachRow(rows, []any{&id, &t}, func() error {
		ids, todo = append(ids, id), append(todo, t)
		return nil
	})
	return ids, todo, err
}

// planClean works out a clean-up of the person's groups that this round
// hasn't done, and changes nothing.
func planClean(ctx context.Context, tx pgx.Tx, p FaceMatchParams, person int64, round int) (*cleanPlan, error) {
	pl := &cleanPlan{person: person, possible: p.Possible}
	rows, err := tx.Query(ctx, `SELECT group_id, embedder, coalesce(cover_face_id, 0), cleaned < $2 FROM analysis.face_groups
		WHERE person_id = $1 AND state = 'linked' AND link_entity IS NULL AND faces > 0 ORDER BY group_id`, person, round)
	if err != nil {
		return nil, err
	}
	at := map[int64]int{}
	var ids []int64
	var g cleanGroup
	var todo bool
	if _, err := pgx.ForEachRow(rows, []any{&g.id, &g.embedder, &g.cover, &todo}, func() error {
		pl.all = append(pl.all, g.id)
		if todo {
			at[g.id], ids = len(pl.groups), append(ids, g.id)
			pl.groups = append(pl.groups, cleanGroup{id: g.id, embedder: g.embedder, cover: g.cover})
		}
		return nil
	}); err != nil {
		return nil, err
	}
	// A face our team gave to somebody else stays theirs: not looked at.
	rows, err = tx.Query(ctx, `SELECT f.group_id, f.face_id, f.vector::real[], f.quality, f.sha256 || coalesce('/' || f.frame_ms, ''),
			f.person_id IS NOT NULL AND f.match = 'linked' AND f.link_entity IS NULL, f.reference
		FROM analysis.faces f WHERE f.group_id = ANY($1) AND (f.person_id IS NULL OR f.person_id = $2) ORDER BY f.face_id`, ids, person)
	if err != nil {
		return nil, err
	}
	var group int64
	var f cleanFace
	if _, err := pgx.ForEachRow(rows, []any{&group, &f.id, &f.vector, &f.quality, &f.picture, &f.linked, &f.standing}, func() error {
		v := slices.Clone(f.vector)
		if n := float32(math.Sqrt(float64(dot(v, v)))); n > 0 {
			for i := range v {
				v[i] /= n
			}
		}
		c := f
		c.vector = v
		pl.groups[at[group]].faces = append(pl.groups[at[group]].faces, c)
		return nil
	}); err != nil {
		return nil, fmt.Errorf("read the faces: %w", err)
	}
	rows, err = tx.Query(ctx, decidedFaces, ids)
	if err != nil {
		return nil, err
	}
	hand, err := pgx.CollectRows(rows, pgx.RowTo[int64])
	if err != nil {
		return nil, fmt.Errorf("faces decided about: %w", err)
	}
	decided := map[int64]bool{}
	for _, id := range hand {
		decided[id] = true
	}
	rows, err = tx.Query(ctx, seenCovers, ids, strconv.FormatInt(person, 10))
	if err != nil {
		return nil, err
	}
	var face int64
	if _, err := pgx.ForEachRow(rows, []any{&group, &face}, func() error {
		pl.groups[at[group]].seen = append(pl.groups[at[group]].seen, face)
		return nil
	}); err != nil {
		return nil, fmt.Errorf("the faces the groups were named by: %w", err)
	}

	// The standing faces: from the middles, and the person's faces outside
	// these groups as they are.
	rows, err = tx.Query(ctx, `SELECT face_id, embedder, quality, middle IS FALSE, reference FROM analysis.faces
		WHERE person_id = $1 AND match = 'linked' AND link_entity IS NULL AND (group_id IS NULL OR NOT group_id = ANY($2))`, person, ids)
	if err != nil {
		return nil, err
	}
	var stand []standFace
	was := 0
	var st standFace
	var ref bool
	var before []int64
	if _, err := pgx.ForEachRow(rows, []any{&st.id, &st.embedder, &st.quality, &st.aside, &ref}, func() error {
		stand = append(stand, st)
		if ref {
			was++
			before = append(before, st.id)
		}
		return nil
	}); err != nil {
		return nil, err
	}
	for i := range pl.groups {
		g := &pl.groups[i]
		for k := range g.faces {
			g.faces[k].decided = decided[g.faces[k].id]
		}
		g.judge(p, &pl.counts)
		pl.middle, pl.aside, pl.out = append(pl.middle, g.middle...), append(pl.aside, g.aside...), append(pl.out, g.leave...)
		if len(g.leave) > 0 {
			pl.left = append(pl.left, g.id)
		}
		aside, out := map[int64]bool{}, map[int64]bool{}
		for _, id := range g.aside {
			aside[id] = true
		}
		for _, id := range g.leave {
			out[id] = true
		}
		for _, f := range g.faces {
			if f.standing {
				was++
				before = append(before, f.id)
			}
			if f.linked && !out[f.id] {
				stand = append(stand, standFace{f.id, g.embedder, f.quality, aside[f.id]})
			}
		}
	}
	pl.standing = standingFaces(stand)
	now := map[int64]bool{}
	for _, id := range pl.standing {
		now[id] = true
	}
	pl.counts.Standing = len(pl.standing)
	for _, id := range before {
		if !now[id] {
			pl.counts.StandingGone++
		}
	}
	err = tx.QueryRow(ctx, `SELECT (SELECT count(*) FROM analysis.face_proposals WHERE state = 'open' AND kind = 'possible_match' AND person_id = $1),
		(SELECT count(*) FROM (`+closingSuggestions+`) x)`, pl.closing()...).Scan(&pl.counts.Suggestions, &pl.counts.Closing)
	if err != nil {
		return nil, fmt.Errorf("suggestions: %w", err)
	}
	return pl, nil
}

// CheckCleanFaces counts what a clean-up would do, for every named person in
// the order of their numbers. It changes nothing.
func (s *Store) CheckCleanFaces(ctx context.Context, p FaceMatchParams) ([]FaceCleanPerson, error) {
	var out []FaceCleanPerson
	err := pgx.BeginTxFunc(ctx, s.DB, pgx.TxOptions{IsoLevel: pgx.RepeatableRead, AccessMode: pgx.ReadOnly}, func(tx pgx.Tx) error {
		p, err := faceLines(ctx, tx, p)
		if err != nil {
			return err
		}
		people, _, err := namedPeople(ctx, tx, math.MaxInt32)
		if err != nil {
			return err
		}
		for i, id := range people {
			pl, err := planClean(ctx, tx, p, id, math.MaxInt32)
			if err != nil {
				return fmt.Errorf("person %d of %d: %w", i+1, len(people), err)
			}
			pl.counts.No, pl.counts.Of = i+1, len(people)
			out = append(out, pl.counts)
		}
		return nil
	})
	return out, err
}

// cleanedBy marks the suggestions a round closed (decided_by).
func cleanedBy(round int) string { return "clean-up " + strconv.Itoa(round) }

// CleanFaces cleans the groups of the next named person, in one transaction:
// the faces leave, the standing faces are chosen again from the middles, and
// the suggestions that came from faces that left close, before the matcher
// or the suggestions' job looks again. Once nobody is left the round is
// done; a group linked later waits for a higher number. It does nothing
// while faces wait for the matcher.
func (s *Store) CleanFaces(ctx context.Context, p FaceMatchParams, round int) (FaceCleanStats, error) {
	var st FaceCleanStats
	err := pgx.BeginFunc(ctx, s.DB, func(tx pgx.Tx) error {
		st = FaceCleanStats{}
		if got, err := lockFaceGroups(ctx, tx); err != nil || !got {
			st.Busy = !got
			return err
		}
		if err := tx.QueryRow(ctx, `SELECT EXISTS (SELECT 1 FROM analysis.face_cleanup_rounds WHERE round = $1), -- done, or put back
			EXISTS (SELECT 1 FROM analysis.faces WHERE match IS NULL)`, round).Scan(&st.Done, &st.Busy); err != nil || st.Done || st.Busy {
			return err
		}
		p, err := faceLines(ctx, tx, p)
		if err != nil {
			return err
		}
		people, todo, err := namedPeople(ctx, tx, round)
		if err != nil {
			return err
		}
		next := slices.Index(todo, true)
		if next < 0 {
			st.Done = true
			_, err := tx.Exec(ctx, `INSERT INTO analysis.face_cleanup_rounds (round) VALUES ($1)`, round)
			return err
		}
		pl, err := planClean(ctx, tx, p, people[next], round)
		if err != nil {
			return err
		}
		pl.counts.No, pl.counts.Of = next+1, len(people)
		if st.Unsuggested, err = applyClean(ctx, tx, pl, round); err != nil {
			return err
		}
		st.Person = &pl.counts
		return nil
	})
	return st, err
}

// applyClean does what the plan says, and gives the number of faces
// elsewhere that are nobody's possible match any more.
func applyClean(ctx context.Context, tx pgx.Tx, pl *cleanPlan, round int) (unsuggested int, err error) {
	const keep = `INSERT INTO analysis.face_cleanups (round, face_id, person_id, group_id, face_person, match, match_score, group_score, searchable, link_entity, link_rejected)
		SELECT $1, f.face_id, $2, %s, f.person_id, f.match, f.match_score, f.group_score, f.searchable, f.link_entity, f.link_rejected
		FROM analysis.faces f WHERE f.face_id = ANY($3) ON CONFLICT (round, face_id) DO NOTHING`
	// The suggestions first: they are read against the faces as they are.
	rows, err := tx.Query(ctx, `UPDATE analysis.face_proposals SET state = 'stale', decided_at = now(), decided_by = $7
		WHERE proposal_id IN (`+closingSuggestions+`) RETURNING coalesce(face_id, 0)`, append(pl.closing(), cleanedBy(round))...)
	if err != nil {
		return 0, err
	}
	closed, err := pgx.CollectRows(rows, pgx.RowTo[int64])
	if err != nil {
		return 0, fmt.Errorf("close the suggestions: %w", err)
	}
	if _, err := tx.Exec(ctx, fmt.Sprintf(keep, "f.group_id"), round, pl.person, pl.out); err != nil {
		return 0, fmt.Errorf("keep the faces that leave: %w", err)
	}
	if _, err := tx.Exec(ctx, `UPDATE analysis.faces SET group_id = NULL, person_id = NULL, match = NULL, match_score = NULL, group_score = NULL,
		searchable = true, link_entity = NULL, link_rejected = false, middle = NULL WHERE face_id = ANY($1)`, pl.out); err != nil {
		return 0, fmt.Errorf("release the faces: %w", err)
	}
	for _, q := range []struct {
		middle bool
		faces  []int64
	}{{true, pl.middle}, {false, pl.aside}} {
		if _, err := tx.Exec(ctx, `UPDATE analysis.faces SET middle = $2 WHERE face_id = ANY($1) AND middle IS DISTINCT FROM $2`, q.faces, q.middle); err != nil {
			return 0, err
		}
	}
	if err := refreshRegrouped(ctx, tx, pl.left); err != nil {
		return 0, err
	}
	var ids []int64
	for _, g := range pl.groups {
		ids = append(ids, g.id)
	}
	if _, err := tx.Exec(ctx, `UPDATE analysis.face_groups SET cleaned = $2 WHERE group_id = ANY($1)`, ids, round); err != nil {
		return 0, err
	}
	if err := refreshReferences(ctx, tx, []int64{pl.person}); err != nil {
		return 0, err
	}
	// Faces elsewhere whose suggestion closed are like nobody we know now,
	// unless another suggestion waits or their group is somebody's.
	rows, err = tx.Query(ctx, `SELECT f.face_id FROM analysis.faces f LEFT JOIN analysis.face_groups g ON g.group_id = f.group_id
		WHERE f.face_id = ANY($1) AND f.match = 'possible' AND g.person_id IS NULL
		  AND NOT EXISTS (SELECT 1 FROM analysis.face_proposals p WHERE p.face_id = f.face_id AND p.state = 'open')`, closed)
	if err != nil {
		return 0, err
	}
	nobody, err := pgx.CollectRows(rows, pgx.RowTo[int64])
	if err != nil {
		return 0, err
	}
	if _, err := tx.Exec(ctx, fmt.Sprintf(keep, "NULL"), round, pl.person, nobody); err != nil {
		return 0, fmt.Errorf("keep the faces no longer like them: %w", err)
	}
	_, err = tx.Exec(ctx, `UPDATE analysis.faces SET match = 'unknown', match_score = NULL WHERE face_id = ANY($1)`, nobody)
	return len(nobody), err
}

// PutCleanedBack undoes a round of CleanFaces, a person a step: every face
// goes back to the group and the person it was with, the standing faces are
// chosen as before any clean-up, and at the end the suggestions the round
// closed open again where their question is still open. A face stays where
// it is when a person's hand was on it or its new group since, or its old
// group is no longer that person's. The round is not started again: a higher
// one is.
func (s *Store) PutCleanedBack(ctx context.Context, round int) (FaceCleanStats, error) {
	var st FaceCleanStats
	err := pgx.BeginFunc(ctx, s.DB, func(tx pgx.Tx) error {
		st = FaceCleanStats{}
		if got, err := lockFaceGroups(ctx, tx); err != nil || !got {
			st.Busy = !got
			return err
		}
		var person *int64
		if err := tx.QueryRow(ctx, `SELECT EXISTS (SELECT 1 FROM analysis.face_cleanup_rounds WHERE round = $1 AND back_at IS NOT NULL),
			(SELECT min(person_id) FROM analysis.face_cleanups WHERE round = $1 AND back_at IS NULL)`, round).Scan(&st.Done, &person); err != nil || st.Done {
			return err
		}
		if person == nil {
			// Its last step, once: the people no face left, and the suggestions.
			if _, err := tx.Exec(ctx, `INSERT INTO analysis.face_cleanup_rounds (round, back_at) VALUES ($1, now())
				ON CONFLICT (round) DO UPDATE SET back_at = now()`, round); err != nil {
				return err
			}
			rows, err := tx.Query(ctx, `SELECT DISTINCT person_id FROM analysis.face_groups WHERE cleaned = $1 AND person_id IS NOT NULL`, round)
			if err != nil {
				return err
			}
			people, err := pgx.CollectRows(rows, pgx.RowTo[int64])
			if err != nil {
				return err
			}
			if err := forgetMiddles(ctx, tx, people); err != nil {
				return err
			}
			tag, err := tx.Exec(ctx, `UPDATE analysis.face_proposals SET state = 'open', decided_at = NULL, decided_by = NULL WHERE proposal_id IN (
				SELECT DISTINCT ON (p.kind, p.group_id, p.other_group_id, p.face_id, p.person_id) p.proposal_id
				FROM analysis.face_proposals p LEFT JOIN analysis.faces f ON f.face_id = p.face_id
				WHERE p.state = 'stale' AND p.decided_by = $1
				  AND NOT EXISTS (SELECT 1 FROM analysis.face_proposals o WHERE o.state = 'open' AND o.kind = p.kind
					AND (o.group_id, o.other_group_id, o.face_id, o.person_id) IS NOT DISTINCT FROM (p.group_id, p.other_group_id, p.face_id, p.person_id))
				  AND NOT EXISTS (SELECT 1 FROM analysis.persons w WHERE w.person_id = p.person_id AND w.withdrawn_at IS NOT NULL)
				  AND NOT EXISTS (SELECT 1 FROM analysis.face_groups g WHERE g.group_id IN (p.group_id, p.other_group_id)
					AND (g.state NOT IN ('open', 'linked') OR g.faces = 0 OR p.kind = 'possible_match' AND g.person_id IS NOT NULL))
				  AND (p.face_id IS NULL OR f.match IN ('unknown', 'possible'))
				ORDER BY p.kind, p.group_id, p.other_group_id, p.face_id, p.person_id, p.proposal_id DESC)`, cleanedBy(round))
			st.Reopened, st.Done = int(tag.RowsAffected()), true
			return err
		}
		rows, err := tx.Query(ctx, `WITH since AS (SELECT min(released_at) AS t FROM analysis.face_cleanups WHERE round = $1 AND person_id = $2 AND back_at IS NULL),
			hand_faces(id) AS MATERIALIZED (
				SELECT k::bigint FROM analysis.face_actions a, since, jsonb_object_keys(a.changes->'faces') k WHERE a.created_at >= since.t
				UNION SELECT p.face_id FROM analysis.face_proposals p, since WHERE p.face_id IS NOT NULL AND p.state IN ('accepted', 'rejected') AND p.decided_at >= since.t),
			hand_groups(id) AS MATERIALIZED (
				SELECT k::bigint FROM analysis.face_actions a, since, jsonb_object_keys(a.changes->'groups') k WHERE a.created_at >= since.t
				UNION SELECT v.g FROM analysis.face_proposals p, since, LATERAL (VALUES (p.group_id), (p.other_group_id)) v(g)
					WHERE v.g IS NOT NULL AND p.state IN ('accepted', 'rejected') AND p.decided_at >= since.t)
			UPDATE analysis.face_cleanups r SET back_at = now(), kept = x.kept
			FROM (SELECT r.face_id, f.group_id AS now_in,
					f.person_id IS NOT NULL OR coalesce(f.match = '`+FaceNotFace+`', false) OR f.face_id IN (SELECT id FROM hand_faces)
					OR coalesce(f.group_id IN (SELECT id FROM hand_groups), false)
					OR CASE WHEN r.group_id IS NULL THEN f.match IS DISTINCT FROM 'unknown'
						ELSE g.state <> 'linked' OR g.person_id <> r.person_id OR g.link_entity IS NOT NULL END AS kept
				FROM analysis.face_cleanups r JOIN analysis.faces f USING (face_id) LEFT JOIN analysis.face_groups g ON g.group_id = r.group_id
				WHERE r.round = $1 AND r.person_id = $2 AND r.back_at IS NULL) x
			WHERE r.round = $1 AND r.face_id = x.face_id RETURNING r.face_id, r.group_id, x.now_in, x.kept`, round, *person)
		if err != nil {
			return err
		}
		var back, groups []int64
		var face int64
		var was, in *int64
		var kept bool
		if _, err := pgx.ForEachRow(rows, []any{&face, &was, &in, &kept}, func() error {
			switch {
			case kept:
				st.Kept++
			case was == nil:
				back = append(back, face)
			default:
				back, groups = append(back, face), append(groups, *was, ptrID(in))
			}
			return nil
		}); err != nil {
			return fmt.Errorf("who goes back: %w", err)
		}
		st.Back = len(back)
		if _, err := tx.Exec(ctx, `UPDATE analysis.faces f SET group_id = coalesce(r.group_id, f.group_id), person_id = r.face_person, match = r.match,
				match_score = r.match_score, group_score = r.group_score, searchable = r.searchable, link_entity = r.link_entity, link_rejected = r.link_rejected
			FROM analysis.face_cleanups r WHERE r.round = $1 AND r.face_id = f.face_id AND f.face_id = ANY($2)`, round, back); err != nil {
			return fmt.Errorf("put the faces back: %w", err)
		}
		// What the matcher made of them meanwhile.
		if _, err := tx.Exec(ctx, `UPDATE analysis.face_proposals SET state = 'stale' WHERE state = 'open' AND kind = 'possible_match'
			AND face_id = ANY($1)`, back); err != nil {
			return err
		}
		if err := refreshRegrouped(ctx, tx, addIDs(nil, groups...)); err != nil {
			return err
		}
		return forgetMiddles(ctx, tx, []int64{*person})
	})
	return st, err
}

// forgetMiddles chooses these people's standing faces as before any clean-up.
func forgetMiddles(ctx context.Context, tx pgx.Tx, people []int64) error {
	if _, err := tx.Exec(ctx, `UPDATE analysis.faces SET middle = NULL WHERE middle IS NOT NULL AND (person_id = ANY($1)
		OR group_id IN (SELECT group_id FROM analysis.face_groups WHERE person_id = ANY($1)))`, people); err != nil {
		return err
	}
	return refreshReferences(ctx, tx, people)
}
