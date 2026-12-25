package store

import (
	"context"
	"errors"
	"fmt"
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
	Link, Possible, Join, Merge float32
	AutoLink                    bool
	Neighbours, SingleDays      int
}

// FaceMatchStats counts one round. Outcomes counts faces by their group
// (joined, new) and person (linked, possible, none).
type FaceMatchStats struct {
	Faces, Joined, New, Linked, Possible, MergeProposals int
	Outcomes                                             map[[2]string]int
}

// faceNeighbour is one of a face's nearest faces in a group.
type faceNeighbour struct {
	Group int64
	Sim   float32
}

// faceGroupInfo is a candidate group: its size, and the face's similarity
// to its centre.
type faceGroupInfo struct {
	Faces  int
	Centre float32
}

// chooseFaceGroup picks the unknown group a face joins, or 0 for a new
// one: a group with at least two of the face's nearest faces at join or
// above (one, for a group of one face), and its centre at join too, the
// closest centre first. The other groups that qualify come back as well:
// each is a merge proposal with the chosen one.
func chooseFaceGroup(nb []faceNeighbour, groups map[int64]faceGroupInfo, join float32) (int64, []int64) {
	near := map[int64]int{}
	for _, n := range nb {
		if n.Sim >= join {
			near[n.Group]++
		}
	}
	var ok []int64
	for g, c := range near {
		info, live := groups[g]
		if !live || info.Centre < join {
			continue
		}
		if c >= 2 || (c >= 1 && info.Faces == 1) {
			ok = append(ok, g)
		}
	}
	if len(ok) == 0 {
		return 0, nil
	}
	sort.Slice(ok, func(a, b int) bool {
		if groups[ok[a]].Centre != groups[ok[b]].Centre {
			return groups[ok[a]].Centre > groups[ok[b]].Centre
		}
		return ok[a] < ok[b]
	})
	return ok[0], ok[1:]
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
		rows, err := tx.Query(ctx, `SELECT face_id, embedder, vector::text, quality FROM analysis.faces
			WHERE match IS NULL ORDER BY face_id LIMIT $1`, limit)
		if err != nil {
			return err
		}
		type face struct {
			id       int64
			embedder string
			vector   string
			quality  float32
		}
		faces, err := pgx.CollectRows(rows, func(r pgx.CollectableRow) (face, error) {
			var f face
			err := r.Scan(&f.id, &f.embedder, &f.vector, &f.quality)
			return f, err
		})
		if err != nil {
			return err
		}
		for _, f := range faces {
			if err := matchFace(ctx, tx, p, f.id, f.embedder, f.vector, f.quality, &st); err != nil {
				return fmt.Errorf("face %d: %w", f.id, err)
			}
			st.Faces++
		}
		return nil
	})
	return st, err
}

// matchFace gives one face its person (or a possible match) and its group.
func matchFace(ctx context.Context, tx pgx.Tx, p FaceMatchParams, id int64, embedder, vec string, quality float32, st *FaceMatchStats) error {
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
		if _, err := proposeFace(ctx, tx, `INSERT INTO analysis.face_proposals (kind, face_id, person_id, score)
			VALUES ('possible_match', $1, $2, $3) ON CONFLICT DO NOTHING`, id, pid, ps); err != nil {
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
		rows, err := tx.Query(ctx, `SELECT group_id, faces, 1 - (centre <=> $1::halfvec) FROM analysis.face_groups
			WHERE group_id = ANY($2) AND state IN ('open', 'linked') AND centre IS NOT NULL`, vec, ids)
		if err != nil {
			return err
		}
		for rows.Next() {
			var g int64
			var info faceGroupInfo
			if err := rows.Scan(&g, &info.Faces, &info.Centre); err != nil {
				rows.Close()
				return err
			}
			groups[g] = info
		}
		rows.Close()
		if err := rows.Err(); err != nil {
			return err
		}
	}
	group, others := chooseFaceGroup(nb, groups, p.Join)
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
		case sim >= p.Join:
			group, groups[g] = g, faceGroupInfo{Faces: 1, Centre: sim}
		}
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
			score := groups[group].Centre
			switch {
			case p.AutoLink:
				match, personID, personScore = FaceLinked, gp, &score
				st.Linked++
			default:
				if match != FacePossible {
					match, personScore = FacePossible, &score
					st.Possible++
				}
				if _, err := proposeFace(ctx, tx, `INSERT INTO analysis.face_proposals (kind, face_id, person_id, score)
					VALUES ('possible_match', $1, $2, $3) ON CONFLICT DO NOTHING`, id, *gp, score); err != nil {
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
		if err := tx.QueryRow(ctx, `INSERT INTO analysis.face_groups (embedder, faces, vsum, centre, cover_face_id, cover_quality)
			VALUES ($1, 1, $2::vector, $2::halfvec, $3, $4) RETURNING group_id`, embedder, vec, id, quality).Scan(&group); err != nil {
			return err
		}
		st.New++
	} else {
		groupScore = groups[group].Centre
		st.Outcomes[[2]string{"joined", person}]++
		var n int
		if err := tx.QueryRow(ctx, `UPDATE analysis.face_groups SET faces = faces + 1, vsum = vsum + $2::vector,
				centre = l2_normalize(vsum + $2::vector)::halfvec, last_seen_at = now(), changed_at = now(),
				cover_face_id = CASE WHEN $4 > cover_quality THEN $3 ELSE cover_face_id END,
				cover_quality = greatest(cover_quality, $4)
			WHERE group_id = $1 RETURNING faces`, group, vec, id, quality).Scan(&n); err != nil {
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
				WHERE `+notRejectedMerge+` ON CONFLICT DO NOTHING`, a, b, groups[o].Centre)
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

// notRejectedMatch and notRejectedMerge leave out what our team rejected
// before. A match with a person merged into this one counts as this one's.
const (
	notRejectedMatch = `NOT EXISTS (SELECT 1 FROM analysis.face_proposals d WHERE d.state = 'rejected' AND d.kind = 'possible_match'
		AND d.group_id = x.group_id AND (d.person_id = x.person_id
			OR d.person_id IN (SELECT m.person_id FROM analysis.persons m WHERE m.merged_into = x.person_id)))`
	notRejectedMerge = `NOT EXISTS (SELECT 1 FROM analysis.face_proposals d WHERE d.state = 'rejected' AND d.kind = 'merge'
		AND d.group_id = x.a AND d.other_group_id = x.b)`
)

// ProposeFaces looks at the unknown groups changed since its last look:
// a merge proposal for two groups whose centres are p.Merge alike, and a
// possible match for a group (not linked) like a known person. Then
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
		tag, err := tx.Exec(ctx, `INSERT INTO analysis.face_proposals (kind, group_id, other_group_id, score)
			SELECT 'merge', x.a, x.b, max(x.score) FROM (
				SELECT least(g.group_id, n.group_id) AS a, greatest(g.group_id, n.group_id) AS b, n.score
				FROM analysis.face_groups g CROSS JOIN LATERAL (
					SELECT o.group_id, 1 - (o.centre <=> g.centre) AS score FROM analysis.face_groups o
					WHERE o.state IN ('open', 'linked') AND o.centre IS NOT NULL AND o.embedder = g.embedder AND o.group_id <> g.group_id
					ORDER BY o.centre <=> g.centre LIMIT 5) n
				WHERE g.group_id = ANY($1) AND n.score >= $2) x
			WHERE `+notRejectedMerge+` GROUP BY x.a, x.b ORDER BY x.a, x.b ON CONFLICT DO NOTHING`, groups, p.Merge)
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
