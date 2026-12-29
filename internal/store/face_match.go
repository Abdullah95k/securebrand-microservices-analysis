package store

import (
	"context"
	"errors"
	"fmt"
	"math"
	"slices"
	"sort"
	"time"

	"github.com/jackc/pgx/v5"
)

// Faces, part F3 (REQ-028, design note section 4): each stored face finds
// its known person and its unknown group ("Unknown person #N"). One
// matcher runs at a time (an advisory lock), so two faces of a new person
// can't each start a group in the same moment. Nothing is merged or
// linked by a proposal alone: a person decides (F3b).

// Face match outcomes (analysis.faces.match).
const (
	FaceLinked   = "linked"   // to a known person, directly
	FacePossible = "possible" // like a known person: a proposal waits
	FaceUnknown  = "unknown"  // in an unknown group only
	FaceNotFace  = "not_face" // a false detection a person marked
)

// FaceMatchParams are analysis.faces.match's thresholds.
type FaceMatchParams struct {
	Link, Possible, Merge  float32
	AutoLink               bool
	Neighbours, SingleDays int
	// Join: two near faces of a group this alike; JoinOne: the one face of
	// a group of one, where nothing else speaks for the person; JoinMean:
	// the face's average likeness to all the group's faces.
	Join, JoinOne, JoinMean float32
	// JoinRise: how much Join and JoinOne rise for each tenfold of stored
	// faces above faceLineBase. The more faces there are, the more
	// strangers are above any fixed line.
	JoinRise float32
	// Round is the regrouping asked for (RegroupFaces): a group made, or
	// given its second face, under today's rules is not taken apart by it.
	Round int
}

// faceLineBase is the number of stored faces Join and JoinOne are set for.
const faceLineBase = 100_000

// at is the parameters for this many stored faces: the join lines risen.
func (p FaceMatchParams) at(faces float64) FaceMatchParams {
	if faces > faceLineBase {
		up := p.JoinRise * float32(math.Log10(faces/faceLineBase))
		p.Join, p.JoinOne = min(p.Join+up, 1), min(p.JoinOne+up, 1)
	}
	return p
}

// FaceMatchStats counts one round. Outcomes counts faces by their group
// (joined, new) and person (linked, possible, none).
type FaceMatchStats struct {
	Faces, Joined, New, Linked, Possible, MergeProposals int
	// SamePicture: faces kept out of a group they qualified for because it
	// holds another face of their own picture. Two faces of one picture are
	// almost always two people, so these are the wrong joins that show: the
	// more there are, the more there are among the others too.
	SamePicture int
	Outcomes    map[[2]string]int
}

// faceNeighbour is one of a face's nearest faces in a group.
type faceNeighbour struct {
	Group int64
	Sim   float32
}

// faceGroupInfo is a candidate group: its size, and the face's average
// likeness to its faces.
type faceGroupInfo struct {
	Faces int
	Mean  float32
	// Copies: its faces are copies of one picture (faceCopies alike on
	// average), so together they say no more than one.
	Copies bool
	// SamePicture: it holds another face of this face's own picture.
	SamePicture bool
	// Unlike: our team linked it to a person whose standing faces this face
	// isn't like enough.
	Unlike bool
}

// faceCopies is the likeness from which two faces are the same photo again
// (another size or compression; the face model gives 0.95 to 0.99), not two
// photos of one person.
const faceCopies = "0.9"

// copiesOf says, in SQL, whether the faces of group g are copies of one
// picture: how alike they are on average follows from the length of their
// sum.
func copiesOf(g string) string {
	return "(" + g + ".faces > 1 AND coalesce((vector_norm(" + g + ".vsum) ^ 2 - " + g + ".faces) / nullif(" + g + ".faces * (" + g + ".faces - 1.0), 0) >= " + faceCopies + ", false))"
}

// chooseFaceGroup picks the unknown group a face joins, or 0 for a new
// one. A group qualifies with at least two of the face's nearest faces at
// the line (Join) and an average likeness to all its faces of JoinMean; a
// group of one face, or of copies of one picture, with its face at JoinOne.
// The highest average wins; the other groups that qualify come back as
// well: each is a merge proposal with the chosen one.
//
// The average, not the group's centre: a centre is brought back to full
// length, so the more people a group mixes, the closer everybody is to it
// (strangers 0.2 alike are 0.45 alike to the centre of a large mixed
// group), and it takes in more and more (the owner, 26 Dec: groups mixed
// far too often).
//
// A group linked to a person takes no face unlike that person's standing
// faces (unlikePerson), whatever the group's own average says: some of
// what it holds may be strangers' (the owner, 30 Dec).
//
// A group that holds another face of the same picture never qualifies;
// samePicture says that one would have.
func chooseFaceGroup(nb []faceNeighbour, groups map[int64]faceGroupInfo, p FaceMatchParams) (group int64, others []int64, samePicture bool) {
	near, one := map[int64]int{}, map[int64]bool{}
	for _, n := range nb {
		if n.Sim >= p.Join {
			near[n.Group]++
		}
		if n.Sim >= p.JoinOne {
			one[n.Group] = true
		}
	}
	var ok []int64
	for g, c := range near {
		info, live := groups[g]
		switch {
		case !live, info.Unlike, info.Mean < p.JoinMean:
			continue
		case info.Faces == 1 || info.Copies:
			if !one[g] {
				continue
			}
		case c < 2:
			continue
		}
		if info.SamePicture {
			samePicture = true
			continue
		}
		ok = append(ok, g)
	}
	if len(ok) == 0 {
		return 0, nil, samePicture
	}
	sort.Slice(ok, func(a, b int) bool {
		if groups[ok[a]].Mean != groups[ok[b]].Mean {
			return groups[ok[a]].Mean > groups[ok[b]].Mean
		}
		return ok[a] < ok[b]
	})
	return ok[0], ok[1:], samePicture
}

// UnmatchedFaces counts the stored faces still waiting for their group.
func (s *Store) UnmatchedFaces(ctx context.Context) (int, error) {
	var n int
	err := s.DB.QueryRow(ctx, `SELECT count(*) FROM analysis.faces WHERE match IS NULL`).Scan(&n)
	return n, err
}

// MatchFaces matches up to limit stored faces, oldest first, in one
// transaction. Another matcher holding the lock makes it return at once
// with nothing done.
func (s *Store) MatchFaces(ctx context.Context, p FaceMatchParams, limit int) (FaceMatchStats, error) {
	var st FaceMatchStats
	err := pgx.BeginFunc(ctx, s.DB, func(tx pgx.Tx) error {
		st = FaceMatchStats{Outcomes: map[[2]string]int{}}
		var got bool
		if err := tx.QueryRow(ctx, `SELECT pg_try_advisory_xact_lock(hashtext('analysis.face_match'))`).Scan(&got); err != nil || !got {
			return err
		}
		p, err := faceLines(ctx, tx, p)
		if err != nil {
			return err
		}
		rows, err := tx.Query(ctx, `SELECT face_id, embedder, vector::text, quality, sha256, frame_ms, created_at FROM analysis.faces
			WHERE match IS NULL ORDER BY face_id LIMIT $1`, limit)
		if err != nil {
			return err
		}
		faces, err := pgx.CollectRows(rows, func(r pgx.CollectableRow) (waitingFace, error) {
			var f waitingFace
			err := r.Scan(&f.id, &f.embedder, &f.vector, &f.quality, &f.sha256, &f.frameMS, &f.created)
			return f, err
		})
		if err != nil {
			return err
		}
		// Faces a regrouping just released leave dead entries around them
		// in the search index: the search goes on past those.
		if _, err := tx.Exec(ctx, `SELECT set_config(name, 'strict_order', true) FROM pg_settings
			WHERE name = 'hnsw.iterative_scan' AND setting = 'off'`); err != nil {
			return err
		}
		for _, f := range faces {
			if err := matchFace(ctx, tx, p, f, &st); err != nil {
				return fmt.Errorf("face %d: %w", f.id, err)
			}
			st.Faces++
		}
		return nil
	})
	return st, err
}

// faceLines is the parameters for the faces stored now, as the database
// estimates their number (counting them each round would read them all).
func faceLines(ctx context.Context, q pgx.Tx, p FaceMatchParams) (FaceMatchParams, error) {
	var n float64
	if err := q.QueryRow(ctx, `SELECT reltuples FROM pg_class WHERE oid = 'analysis.faces'::regclass`).Scan(&n); err != nil {
		return p, err
	}
	return p.at(n), nil
}

// waitingFace is a stored face the matcher looks at.
type waitingFace struct {
	id       int64
	embedder string
	vector   string
	quality  float32
	sha256   string
	frameMS  *int64
	created  time.Time
}

// matchFace gives one face its person (or a possible match) and its group.
func matchFace(ctx context.Context, tx pgx.Tx, p FaceMatchParams, f waitingFace, st *FaceMatchStats) error {
	id, embedder, vec, quality := f.id, f.embedder, f.vector, f.quality
	// A known person: the nearest reference face of any person.
	match := FaceUnknown
	var personID *int64
	var personScore *float32
	var pid int64
	var ps float32
	err := tx.QueryRow(ctx, `SELECT person_id, 1 - (vector <=> $1::halfvec) FROM analysis.faces
		WHERE reference AND person_id IS NOT NULL AND embedder = $2 AND face_id <> $3
		ORDER BY vector <=> $1::halfvec LIMIT 1`, vec, embedder, id).Scan(&pid, &ps)
	switch {
	case errors.Is(err, pgx.ErrNoRows):
	case err != nil:
		return err
	case ps >= p.Link && p.AutoLink:
		match, personID, personScore = FaceLinked, &pid, &ps
		st.Linked++
	case ps >= p.Possible:
		match, personScore = FacePossible, &ps
		st.Possible++
		if _, err := proposeFace(ctx, tx, possibleFace, id, pid, ps); err != nil {
			return err
		}
	}
	// Its unknown group: its nearest faces, then the candidates' centres.
	rows, err := tx.Query(ctx, `SELECT group_id, 1 - (vector <=> $1::halfvec) FROM analysis.faces
		WHERE searchable AND group_id IS NOT NULL AND embedder = $2 AND face_id <> $3
		ORDER BY vector <=> $1::halfvec LIMIT $4`, vec, embedder, id, p.Neighbours)
	if err != nil {
		return err
	}
	nb, err := pgx.CollectRows(rows, func(r pgx.CollectableRow) (faceNeighbour, error) {
		var n faceNeighbour
		err := r.Scan(&n.Group, &n.Sim)
		return n, err
	})
	if err != nil {
		return err
	}
	// The groups of the other faces in its picture: never its own.
	rows, err = tx.Query(ctx, `SELECT DISTINCT group_id FROM analysis.faces
		WHERE sha256 = $1 AND frame_ms IS NOT DISTINCT FROM $2::bigint AND group_id IS NOT NULL AND face_id <> $3`, f.sha256, f.frameMS, id)
	if err != nil {
		return err
	}
	picture, err := pgx.CollectRows(rows, pgx.RowTo[int64])
	if err != nil {
		return err
	}
	var ids []int64
	seen := map[int64]bool{}
	for _, n := range nb {
		if n.Sim >= p.Join && !seen[n.Group] {
			seen[n.Group] = true
			ids = append(ids, n.Group)
		}
	}
	groups := map[int64]faceGroupInfo{}
	if len(ids) > 0 {
		// Its average likeness to the group's faces is its product with
		// their sum, by their number.
		rows, err := tx.Query(ctx, `SELECT g.group_id, g.faces, -(g.vsum <#> $1::vector) / g.faces, `+copiesOf("g")+`
			FROM analysis.face_groups g
			WHERE g.group_id = ANY($2) AND g.state IN ('open', 'linked') AND g.centre IS NOT NULL AND g.faces > 0`, vec, ids)
		if err != nil {
			return err
		}
		for rows.Next() {
			var g int64
			var info faceGroupInfo
			if err := rows.Scan(&g, &info.Faces, &info.Mean, &info.Copies); err != nil {
				rows.Close()
				return err
			}
			info.SamePicture = slices.Contains(picture, g)
			groups[g] = info
		}
		rows.Close()
		if err := rows.Err(); err != nil {
			return err
		}
		unlike, err := unlikePerson(ctx, tx, p, f, ids)
		if err != nil {
			return err
		}
		for _, g := range unlike {
			if info, ok := groups[g]; ok {
				info.Unlike = true
				groups[g] = info
			}
		}
	}
	group, others, samePicture := chooseFaceGroup(nb, groups, p)
	if group == 0 {
		// A one-face group out of the search index (unseen for
		// single_days) is still found by its centre, its one face.
		var g int64
		var sim float32
		err := tx.QueryRow(ctx, `SELECT group_id, 1 - (centre <=> $1::halfvec) FROM analysis.face_groups
			WHERE state IN ('open', 'linked') AND centre IS NOT NULL AND embedder = $2 AND faces = 1
			ORDER BY centre <=> $1::halfvec LIMIT 1`, vec, embedder).Scan(&g, &sim)
		switch {
		case errors.Is(err, pgx.ErrNoRows):
		case err != nil:
			return err
		case sim < max(p.JoinOne, p.JoinMean):
		case slices.Contains(picture, g):
			samePicture = true
		default:
			unlike, err := unlikePerson(ctx, tx, p, f, []int64{g})
			if err != nil {
				return err
			}
			if len(unlike) == 0 {
				group, groups[g] = g, faceGroupInfo{Faces: 1, Mean: sim}
			}
		}
	}
	if samePicture {
		st.SamePicture++
	}
	if group != 0 && match != FaceLinked {
		// A group our team linked to someone (F3b): the face is that
		// person's possible match, or linked with auto_link, as for a
		// reference face. Calibration first: auto_link stays off. A link
		// an entity's user made, not yet confirmed, counts in that
		// entity's view only: it matches nothing new.
		var gp *int64
		if err := tx.QueryRow(ctx, `SELECT person_id FROM analysis.face_groups WHERE group_id = $1 AND link_entity IS NULL`, group).
			Scan(&gp); err != nil && !errors.Is(err, pgx.ErrNoRows) {
			return err
		}
		if gp != nil {
			score := groups[group].Mean
			switch {
			case p.AutoLink:
				match, personID, personScore = FaceLinked, gp, &score
				st.Linked++
			default:
				if match != FacePossible {
					match, personScore = FacePossible, &score
					st.Possible++
				}
				if _, err := proposeFace(ctx, tx, possibleFace, id, *gp, score); err != nil {
					return err
				}
			}
		}
	}
	person := "none"
	if match == FaceLinked || match == FacePossible {
		person = match
	}
	var groupScore float32 = 1
	if group == 0 {
		st.Outcomes[[2]string{"new", person}]++
		if err := tx.QueryRow(ctx, `INSERT INTO analysis.face_groups (embedder, faces, vsum, centre, cover_face_id, cover_quality,
				first_seen_at, last_seen_at, regrouped)
			VALUES ($1, 1, $2::vector, $2::halfvec, $3, $4, $5, $5, $6) RETURNING group_id`, embedder, vec, id, quality, f.created, p.Round).Scan(&group); err != nil {
			return err
		}
		st.New++
	} else {
		groupScore = groups[group].Mean
		st.Outcomes[[2]string{"joined", person}]++
		var n int
		if err := tx.QueryRow(ctx, `UPDATE analysis.face_groups SET faces = faces + 1, vsum = vsum + $2::vector,
				centre = l2_normalize(vsum + $2::vector)::halfvec, changed_at = now(),
				first_seen_at = least(first_seen_at, $5), last_seen_at = greatest(last_seen_at, $5),
				regrouped = CASE WHEN faces = 1 THEN greatest(regrouped, $6) ELSE regrouped END,
				cover_face_id = CASE WHEN $4 > cover_quality THEN $3 ELSE cover_face_id END,
				cover_quality = greatest(cover_quality, $4)
			WHERE group_id = $1 RETURNING faces`, group, vec, id, quality, f.created, p.Round).Scan(&n); err != nil {
			return err
		}
		if n == 2 {
			// No longer a one-face group: its first face is searched
			// again, however old.
			if _, err := tx.Exec(ctx, `UPDATE analysis.faces SET searchable = true WHERE group_id = $1 AND NOT searchable`, group); err != nil {
				return err
			}
		}
		st.Joined++
		for _, o := range others {
			a, b := min(group, o), max(group, o)
			n, err := proposeFace(ctx, tx, `INSERT INTO analysis.face_proposals (kind, group_id, other_group_id, score)
				SELECT 'merge', x.a, x.b, $3 FROM (SELECT $1::bigint AS a, $2::bigint AS b) x
				WHERE `+notRejectedMerge+` AND `+notOnePicture+` ON CONFLICT DO NOTHING`, a, b, groups[o].Mean)
			if err != nil {
				return err
			}
			st.MergeProposals += n
		}
	}
	_, err = tx.Exec(ctx, `UPDATE analysis.faces SET group_id = $2, person_id = $3, match = $4, match_score = $5, group_score = $6
		WHERE face_id = $1`, id, group, personID, match, personScore, groupScore)
	return err
}

// unlikePerson says which of these groups our team linked to a person the
// face isn't like enough: JoinMean on average to their standing faces, and
// Possible to the nearest. The group's own average isn't enough there, as
// strangers in it pull it (the master, 30 Dec). A group linked to nobody, or
// to somebody with no standing face of this face model, isn't one of them.
func unlikePerson(ctx context.Context, tx pgx.Tx, p FaceMatchParams, f waitingFace, groups []int64) ([]int64, error) {
	rows, err := tx.Query(ctx, `SELECT g.group_id FROM analysis.face_groups g CROSS JOIN LATERAL (
			SELECT avg(1 - (r.vector <=> $1::halfvec)) AS mean, max(1 - (r.vector <=> $1::halfvec)) AS nearest FROM analysis.faces r
			WHERE r.reference AND r.person_id = g.person_id AND r.embedder = $2 AND r.face_id <> $3) x
		WHERE g.group_id = ANY($4) AND g.person_id IS NOT NULL AND g.link_entity IS NULL AND (x.mean < $5::real OR x.nearest < $6::real)`,
		f.vector, f.embedder, f.id, groups, p.JoinMean, p.Possible)
	if err != nil {
		return nil, err
	}
	return pgx.CollectRows(rows, pgx.RowTo[int64])
}

// proposeFace adds a proposal and says whether it is new: an open one for
// the same faces, groups and person isn't added again.
func proposeFace(ctx context.Context, tx pgx.Tx, q string, args ...any) (int, error) {
	tag, err := tx.Exec(ctx, q, args...)
	return int(tag.RowsAffected()), err
}

// FaceProposalStats counts one round of the proposals job.
type FaceProposalStats struct {
	Groups, Merge, Possible, Unsearchable int
}

// proposeBatch is how many groups the proposals job looks at in one
// transaction. Our team's actions wait for its lock, and a pod starting
// waits for its tables, so each is short (well under a second).
const proposeBatch = 100

// personMatches is how many of the groups nearest to a new reference face
// are looked at for its person (the search index gives about 40 at most).
const personMatches = 40

// lockProposals keeps the actions and other rounds of the proposals job out
// until tx ends. It waits for them.
func lockProposals(ctx context.Context, tx pgx.Tx) error {
	_, err := tx.Exec(ctx, `SELECT pg_advisory_xact_lock(hashtext('analysis.face_proposals'))`)
	return err
}

// keepTakenOut and takenOutRows keep what an action took out (moving,
// unlinking, giving a face to a person): each face with the group it left, and
// the person it is no longer linked to. takenOutBefore are the actions from
// before the table, when only the first two took a face out. Where the face is now is read when it is asked for, so an
// undone action counts for nothing.
const (
	keepTakenOut = `INSERT INTO analysis.face_taken_out (face_id, group_id, person_id)
		SELECT x.face_id, x.g, x.p FROM (
			SELECT e.key::bigint AS face_id,
				CASE WHEN e.value->0->>'g' IS DISTINCT FROM e.value->1->>'g' THEN (e.value->0->>'g')::bigint END AS g,
				CASE WHEN e.value->0->>'p' IS DISTINCT FROM e.value->1->>'p' THEN (e.value->0->>'p')::bigint END AS p
			FROM analysis.face_actions a, jsonb_each(a.changes->'faces') e WHERE `
	takenOutBefore = `a.kind IN ('` + FaceActMove + `', '` + FaceActUnlink + `') AND NOT EXISTS (SELECT 1 FROM analysis.face_taken_out)) x `
	takenOutRows   = `WHERE (x.g IS NOT NULL OR x.p IS NOT NULL) AND EXISTS (SELECT 1 FROM analysis.faces f WHERE f.face_id = x.face_id)
		ON CONFLICT DO NOTHING`
)

// notRejectedMatch and notRejectedMerge leave out what our team rejected
// before, and what a person took apart: a group with a face moved out of the
// other, or no longer linked to that person. A match with a person merged
// into this one counts as this one's, and a group merged into another as
// that one.
const (
	// possibleFace proposes a face ($1) as a person's ($2), alike $3.
	possibleFace = `INSERT INTO analysis.face_proposals (kind, face_id, person_id, score)
		SELECT 'possible_match', x.face_id, x.person_id, $3 FROM (SELECT $1::bigint AS face_id, $2::bigint AS person_id) x
		WHERE NOT EXISTS (SELECT 1 FROM analysis.face_proposals d WHERE d.state = 'rejected' AND d.kind = 'possible_match'
			AND d.face_id = x.face_id AND (d.person_id = x.person_id
				OR d.person_id IN (SELECT m.person_id FROM analysis.persons m WHERE m.merged_into = x.person_id)))
		ON CONFLICT DO NOTHING`
	notRejectedMatch = `NOT EXISTS (SELECT 1 FROM analysis.face_proposals d WHERE d.state = 'rejected' AND d.kind = 'possible_match'
		AND d.group_id = x.group_id AND (d.person_id = x.person_id
			OR d.person_id IN (SELECT m.person_id FROM analysis.persons m WHERE m.merged_into = x.person_id)))
		AND NOT EXISTS (SELECT 1 FROM analysis.faces f JOIN analysis.face_taken_out t USING (face_id) LEFT JOIN analysis.persons m ON m.person_id = t.person_id
			WHERE f.group_id = x.group_id AND f.person_id IS DISTINCT FROM x.person_id AND x.person_id IN (t.person_id, m.merged_into))`
	notRejectedMerge = `NOT EXISTS (SELECT 1 FROM analysis.face_proposals d WHERE d.state = 'rejected' AND d.kind = 'merge'
		AND d.group_id = x.a AND d.other_group_id = x.b)
		AND NOT EXISTS (SELECT 1 FROM analysis.faces f JOIN analysis.face_taken_out t USING (face_id) JOIN analysis.face_groups o ON o.group_id = t.group_id
			WHERE f.group_id IN (x.a, x.b) AND coalesce(o.merged_into, o.group_id) IN (x.a, x.b) AND coalesce(o.merged_into, o.group_id) <> f.group_id)`
	// notOnePicture leaves out two groups with a face each in one picture:
	// they are two people.
	notOnePicture = `NOT EXISTS (SELECT 1 FROM analysis.faces p JOIN analysis.faces q ON q.sha256 = p.sha256
		AND q.frame_ms IS NOT DISTINCT FROM p.frame_ms WHERE p.group_id = x.a AND q.group_id = x.b)`
)

// ProposeFaces looks at the unknown groups changed since its last look:
// a merge proposal for two groups whose centres are p.Merge alike and whose
// faces are p.JoinMean alike on average (two groups of one face, or of
// copies of one picture: p.JoinOne), unless one picture shows both or a
// person took them apart, and a possible match for a group (not linked) like
// a known person; open ones that no longer hold go stale. Then
// one-face groups unseen for p.SingleDays leave the search index. It keeps
// its work after every proposeBatch groups; two pods at it share the work.
func (s *Store) ProposeFaces(ctx context.Context, p FaceMatchParams) (FaceProposalStats, error) {
	var st FaceProposalStats
	rows, err := s.DB.Query(ctx, `SELECT group_id FROM analysis.face_groups
		WHERE state IN ('open', 'linked') AND centre IS NOT NULL AND changed_at > coalesce(proposed_at, '-infinity')
		ORDER BY group_id`)
	if err != nil {
		return st, err
	}
	ids, err := pgx.CollectRows(rows, pgx.RowTo[int64])
	if err != nil {
		return st, err
	}
	for len(ids) > 0 {
		n := min(len(ids), proposeBatch)
		b, err := s.proposeGroups(ctx, p, ids[:n])
		if err != nil {
			return st, err
		}
		st.Groups, st.Merge, st.Possible = st.Groups+b.Groups, st.Merge+b.Merge, st.Possible+b.Possible
		ids = ids[n:]
	}
	err = pgx.BeginFunc(ctx, s.DB, func(tx pgx.Tx) error {
		if err := lockProposals(ctx, tx); err != nil {
			return err
		}
		tag, err := tx.Exec(ctx, `UPDATE analysis.faces f SET searchable = false FROM analysis.face_groups g
			WHERE f.group_id = g.group_id AND f.searchable AND g.faces = 1
			  AND g.last_seen_at < now() - make_interval(days => $1)`, p.SingleDays)
		st.Unsearchable = int(tag.RowsAffected())
		return err
	})
	return st, err
}

// proposeGroups makes the proposals of these groups, in one transaction;
// those another round looked at meanwhile are left out.
func (s *Store) proposeGroups(ctx context.Context, p FaceMatchParams, ids []int64) (FaceProposalStats, error) {
	var st FaceProposalStats
	err := pgx.BeginFunc(ctx, s.DB, func(tx pgx.Tx) error {
		if err := lockProposals(ctx, tx); err != nil {
			return err
		}
		p, err := faceLines(ctx, tx, p)
		if err != nil {
			return err
		}
		rows, err := tx.Query(ctx, `SELECT group_id, changed_at FROM analysis.face_groups
			WHERE group_id = ANY($1) AND state IN ('open', 'linked') AND centre IS NOT NULL AND changed_at > coalesce(proposed_at, '-infinity')`, ids)
		if err != nil {
			return err
		}
		var groups []int64
		var changed []time.Time
		var g int64
		var at time.Time
		if _, err := pgx.ForEachRow(rows, []any{&g, &at}, func() error {
			groups, changed = append(groups, g), append(changed, at)
			return nil
		}); err != nil || len(groups) == 0 {
			return err
		}
		// Open suggestions about them that a person's hand, or a picture
		// showing both, has settled since.
		for _, q := range []string{
			`SELECT proposal_id, group_id AS a, other_group_id AS b FROM analysis.face_proposals WHERE state = 'open' AND kind = 'merge'
				AND (group_id = ANY($1) OR other_group_id = ANY($1))) x WHERE NOT (` + notRejectedMerge + ` AND ` + notOnePicture + `)`,
			`SELECT proposal_id, group_id, person_id FROM analysis.face_proposals WHERE state = 'open' AND kind = 'possible_match'
				AND group_id = ANY($1)) x WHERE NOT (` + notRejectedMatch + `)`,
		} {
			if _, err := tx.Exec(ctx, `UPDATE analysis.face_proposals SET state = 'stale' WHERE proposal_id IN (SELECT x.proposal_id FROM (`+q+`)`, groups); err != nil {
				return fmt.Errorf("suggestions settled: %w", err)
			}
		}
		tag, err := tx.Exec(ctx, `INSERT INTO analysis.face_proposals (kind, group_id, other_group_id, score)
			SELECT 'merge', x.a, x.b, max(x.score) FROM (
				SELECT least(g.group_id, n.group_id) AS a, greatest(g.group_id, n.group_id) AS b, n.score
				FROM analysis.face_groups g CROSS JOIN LATERAL (
					SELECT o.group_id, o.faces, o.vsum, 1 - (o.centre <=> g.centre) AS score FROM analysis.face_groups o
					WHERE o.state IN ('open', 'linked') AND o.centre IS NOT NULL AND o.embedder = g.embedder AND o.group_id <> g.group_id
					ORDER BY o.centre <=> g.centre LIMIT 5) n
				WHERE g.group_id = ANY($1) AND g.faces > 0 AND n.faces > 0
				  AND n.score >= CASE WHEN (g.faces = 1 OR `+copiesOf("g")+`) AND (n.faces = 1 OR `+copiesOf("n")+`) THEN greatest($2::real, $3::real) ELSE $2::real END
				  AND -(n.vsum <#> g.vsum) / (g.faces::float8 * n.faces) >= $4::real) x
			WHERE `+notRejectedMerge+` AND `+notOnePicture+` GROUP BY x.a, x.b ORDER BY x.a, x.b ON CONFLICT DO NOTHING`,
			groups, p.Merge, p.JoinOne, p.JoinMean)
		if err != nil {
			return fmt.Errorf("merge proposals: %w", err)
		}
		st.Merge = int(tag.RowsAffected())
		tag, err = tx.Exec(ctx, `INSERT INTO analysis.face_proposals (kind, group_id, person_id, score)
			SELECT 'possible_match', x.group_id, x.person_id, x.score FROM (
				SELECT g.group_id, r.person_id, r.score FROM analysis.face_groups g CROSS JOIN LATERAL (
					SELECT f.person_id, 1 - (f.vector <=> g.centre) AS score FROM analysis.faces f
					WHERE f.reference AND f.person_id IS NOT NULL AND f.embedder = g.embedder
					ORDER BY f.vector <=> g.centre LIMIT 1) r
				WHERE g.group_id = ANY($1) AND g.person_id IS NULL AND r.score >= $2) x
			WHERE `+notRejectedMatch+` ORDER BY x.group_id ON CONFLICT DO NOTHING`, groups, p.Possible)
		if err != nil {
			return fmt.Errorf("possible matches: %w", err)
		}
		st.Possible = int(tag.RowsAffected())
		// A group the matcher is adding a face to is left for the next
		// look: waiting for it could make each wait for the other.
		if _, err := tx.Exec(ctx, `UPDATE analysis.face_groups g SET proposed_at = x.changed_at
			FROM (SELECT l.group_id, c.changed_at FROM analysis.face_groups l JOIN unnest($1::bigint[], $2::timestamptz[]) AS c(group_id, changed_at)
				ON c.group_id = l.group_id FOR NO KEY UPDATE OF l SKIP LOCKED) x
			WHERE g.group_id = x.group_id`, groups, changed); err != nil {
			return fmt.Errorf("groups looked at: %w", err)
		}
		st.Groups = len(groups)
		return nil
	})
	if err != nil {
		return FaceProposalStats{}, err
	}
	return st, nil
}

// ProposePersons looks for the known people among the unknown groups held
// already: each reference face not compared yet for the person it stands
// for (somebody just named, or confirmed in one more group) brings a
// possible match for every group like it, of the personMatches nearest. It
// returns how many proposals are new. New groups are compared by the
// matcher and ProposeFaces.
func (s *Store) ProposePersons(ctx context.Context, p FaceMatchParams) (int, error) {
	const waiting = ` FROM analysis.faces f WHERE f.reference AND f.person_id IS NOT NULL
		AND NOT EXISTS (SELECT 1 FROM analysis.face_compared c WHERE c.face_id = f.face_id AND c.person_id = f.person_id)`
	// A face that no longer stands for that person is compared again if it
	// ever does.
	if _, err := s.DB.Exec(ctx, `DELETE FROM analysis.face_compared c WHERE NOT EXISTS (
		SELECT 1 FROM analysis.faces f WHERE f.face_id = c.face_id AND f.person_id = c.person_id AND f.reference)`); err != nil {
		return 0, err
	}
	total := 0
	for {
		var some bool
		if err := s.DB.QueryRow(ctx, `SELECT EXISTS (SELECT 1`+waiting+`)`).Scan(&some); err != nil || !some {
			return total, err
		}
		n := 0
		err := pgx.BeginFunc(ctx, s.DB, func(tx pgx.Tx) error {
			if err := lockProposals(ctx, tx); err != nil {
				return err
			}
			rows, err := tx.Query(ctx, `SELECT f.face_id`+waiting+` ORDER BY f.face_id LIMIT 50`)
			if err != nil {
				return err
			}
			faces, err := pgx.CollectRows(rows, pgx.RowTo[int64])
			if err != nil || len(faces) == 0 {
				return err
			}
			tag, err := tx.Exec(ctx, `INSERT INTO analysis.face_proposals (kind, group_id, person_id, score)
				SELECT 'possible_match', x.group_id, x.person_id, max(x.score) FROM (
					SELECT n.group_id, f.person_id, n.score FROM analysis.faces f CROSS JOIN LATERAL (
						SELECT o.group_id, o.person_id AS known, 1 - (o.centre <=> f.vector) AS score FROM analysis.face_groups o
						WHERE o.state IN ('open', 'linked') AND o.centre IS NOT NULL AND o.embedder = f.embedder
						ORDER BY o.centre <=> f.vector LIMIT $3) n
					WHERE f.face_id = ANY($1) AND n.known IS NULL AND n.score >= $2) x
				WHERE `+notRejectedMatch+` GROUP BY x.group_id, x.person_id ORDER BY x.group_id, x.person_id ON CONFLICT DO NOTHING`,
				faces, p.Possible, personMatches)
			if err != nil {
				return fmt.Errorf("possible matches of a person: %w", err)
			}
			n = int(tag.RowsAffected())
			_, err = tx.Exec(ctx, `INSERT INTO analysis.face_compared (face_id, person_id)
				SELECT face_id, person_id FROM analysis.faces WHERE face_id = ANY($1)
				ON CONFLICT (face_id) DO UPDATE SET person_id = EXCLUDED.person_id, compared_at = now()`, faces)
			return err
		})
		if err != nil {
			return total, err
		}
		total += n
	}
}

// refreshFaceGroups recounts groups after some of their faces are gone
// (an erasure): their size, sum, centre and cover come from the faces
// left, and a group with none keeps its number but no centre. Proposals
// about a group left empty go stale.
func refreshFaceGroups(ctx context.Context, tx pgx.Tx, groups []int64) error {
	if len(groups) == 0 {
		return nil
	}
	if _, err := tx.Exec(ctx, `UPDATE analysis.face_groups g SET faces = s.n, vsum = s.vsum,
			centre = CASE WHEN s.n > 0 THEN l2_normalize(s.vsum)::halfvec END,
			cover_face_id = s.cover, cover_quality = coalesce(s.best, 0), changed_at = now()
		FROM (SELECT x.group_id, count(f.face_id)::int AS n, sum(f.vector::vector) AS vsum,
				(array_agg(f.face_id ORDER BY f.quality DESC) FILTER (WHERE f.face_id IS NOT NULL))[1] AS cover,
				max(f.quality) AS best
			FROM unnest($1::bigint[]) AS x(group_id) LEFT JOIN analysis.faces f ON f.group_id = x.group_id
			GROUP BY x.group_id) s
		WHERE g.group_id = s.group_id`, groups); err != nil {
		return fmt.Errorf("refresh face groups: %w", err)
	}
	_, err := tx.Exec(ctx, `UPDATE analysis.face_proposals SET state = 'stale' WHERE state = 'open'
		AND (group_id = ANY($1) OR other_group_id = ANY($1))
		AND (group_id IN (SELECT group_id FROM analysis.face_groups WHERE faces = 0)
		  OR other_group_id IN (SELECT group_id FROM analysis.face_groups WHERE faces = 0))`, groups)
	return err
}
