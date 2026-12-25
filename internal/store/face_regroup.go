package store

import (
	"context"
	"fmt"

	"github.com/jackc/pgx/v5"
)

// FaceRegroupStats counts one step of a regrouping, or of putting one back.
type FaceRegroupStats struct {
	// Groups taken apart (or put together again), and their faces that
	// wait for the matcher (or are back in their old group).
	Groups, Faces int
	// Kept: faces not put back, because a person's hand was on them or on
	// one of the two groups since.
	Kept int
	// Suggestions no longer open: about a group taken apart, or under the
	// line for a merge.
	Suggestions int
	// Left: faces in the groups still to do.
	Left int
	// Busy: nothing done, as faces wait for the matcher, or another pod or
	// an action is at the groups. Done: nothing is left to do.
	Busy, Done bool
}

// faceHandGroups is every unknown group a person has had a hand in: one an
// action changed, moved a face into or out of, or merged, and one of a
// suggestion somebody accepted or rejected. Marking a face as no face says
// nothing about its group.
const faceHandGroups = `SELECT h.id::bigint FROM (
		SELECT k AS id FROM analysis.face_actions a, jsonb_object_keys(a.changes->'groups') k WHERE a.kind <> '` + FaceActNotFace + `'
		UNION SELECT v->>'into' FROM analysis.face_actions a, jsonb_each(a.changes->'groups') e, jsonb_array_elements(e.value) v
			WHERE a.kind <> '` + FaceActNotFace + `'
		UNION SELECT v->>'g' FROM analysis.face_actions a, jsonb_each(a.changes->'faces') e, jsonb_array_elements(e.value) v
			WHERE a.kind <> '` + FaceActNotFace + `'
		UNION SELECT merged_into::text FROM analysis.face_groups WHERE merged_into IS NOT NULL
		UNION SELECT v.g::text FROM analysis.face_proposals p, LATERAL (VALUES (p.group_id), (p.other_group_id)) v(g)
			WHERE p.state IN ('accepted', 'rejected')) h
	WHERE h.id IS NOT NULL`

// lockFaceGroups takes the matcher's and the proposals job's locks for the
// transaction, in the order our team's actions do. got is false when
// another pod's matcher or an action holds the first.
func lockFaceGroups(ctx context.Context, tx pgx.Tx) (got bool, err error) {
	if err := tx.QueryRow(ctx, `SELECT pg_try_advisory_xact_lock(hashtext('analysis.face_match'))`).Scan(&got); err != nil || !got {
		return false, err
	}
	return true, lockProposals(ctx, tx)
}

// firstGroups takes groups from the front until they hold limit faces (one
// group at least), and says how many faces the others hold.
func firstGroups(rows pgx.Rows, limit int) (ids []int64, left int, err error) {
	taken := 0
	var id int64
	var n int
	_, err = pgx.ForEachRow(rows, []any{&id, &n}, func() error {
		if len(ids) > 0 && taken+n > limit {
			left += n
			taken = limit // the rest wait, small ones too: whole groups in order
			return nil
		}
		ids, taken = append(ids, id), taken+n
		return nil
	})
	return ids, left, err
}

// RegroupFaces takes the next unknown groups made under earlier rules
// apart, largest first, so that the matcher groups their faces again under
// today's: about limit faces a step, whole groups, once a round each. Each
// group keeps its number and its best face (the picture people know it by);
// the others wait for the matcher like new ones. No face, vector or crop
// goes: analysis.face_regroups keeps where each face was, for PutFacesBack.
//
// A person's hand wins: a group somebody named, linked, merged, moved a
// face of, or decided a suggestion about stays whole, as does one with a
// linked face. Groups of one face stay too; others may join them.
//
// Suggestions about the groups taken apart go stale, and once all groups
// are done those for a merge under today's line. It does nothing while
// faces wait for the matcher, so new ones don't wait long.
func (s *Store) RegroupFaces(ctx context.Context, p FaceMatchParams, round, limit int) (FaceRegroupStats, error) {
	var st FaceRegroupStats
	err := pgx.BeginFunc(ctx, s.DB, func(tx pgx.Tx) error {
		if got, err := lockFaceGroups(ctx, tx); err != nil || !got {
			st.Busy = !got
			return err
		}
		if err := tx.QueryRow(ctx, `SELECT EXISTS (SELECT 1 FROM analysis.faces WHERE match IS NULL)`).Scan(&st.Busy); err != nil || st.Busy {
			return err
		}
		rows, err := tx.Query(ctx, `SELECT g.group_id, g.faces FROM analysis.face_groups g
			WHERE g.state = 'open' AND g.faces > 1 AND g.regrouped < $1 AND g.group_id NOT IN (`+faceHandGroups+`)
			  AND NOT EXISTS (SELECT 1 FROM analysis.faces f WHERE f.group_id = g.group_id AND (f.person_id IS NOT NULL OR f.reference))
			ORDER BY g.faces DESC, g.group_id`, round)
		if err != nil {
			return err
		}
		groups, left, err := firstGroups(rows, limit)
		if err != nil {
			return err
		}
		if st.Groups, st.Left = len(groups), left; len(groups) == 0 {
			tag, err := tx.Exec(ctx, `UPDATE analysis.face_proposals SET state = 'stale' WHERE proposal_id IN (
				SELECT proposal_id FROM analysis.face_proposals WHERE state = 'open' AND kind = 'merge' AND score < $1 LIMIT 5000)`, p.Merge)
			st.Suggestions = int(tag.RowsAffected())
			st.Done = st.Suggestions == 0
			return err
		}
		tag, err := tx.Exec(ctx, `INSERT INTO analysis.face_regroups (round, face_id, group_id, match, match_score, group_score, searchable)
			SELECT $2, f.face_id, f.group_id, f.match, f.match_score, f.group_score, f.searchable
			FROM (SELECT f.*, row_number() OVER (PARTITION BY f.group_id
					ORDER BY f.face_id = g.cover_face_id DESC NULLS LAST, f.quality DESC, f.face_id) AS place
				FROM analysis.faces f JOIN analysis.face_groups g USING (group_id)
				WHERE f.group_id = ANY($1)) f
			WHERE f.place > 1
			ON CONFLICT (round, face_id) DO UPDATE SET released_at = now()`, groups, round)
		if err != nil {
			return fmt.Errorf("keep the groups: %w", err)
		}
		st.Faces = int(tag.RowsAffected())
		if _, err := tx.Exec(ctx, `UPDATE analysis.faces f SET group_id = NULL, match = NULL, match_score = NULL, group_score = NULL, searchable = true
			FROM (SELECT face_id, row_number() OVER (PARTITION BY f.group_id
					ORDER BY f.face_id = g.cover_face_id DESC NULLS LAST, f.quality DESC, f.face_id) AS place
				FROM analysis.faces f JOIN analysis.face_groups g USING (group_id)
				WHERE f.group_id = ANY($1)) x
			WHERE f.face_id = x.face_id AND x.place > 1`, groups); err != nil {
			return fmt.Errorf("release the faces: %w", err)
		}
		if err := refreshRegrouped(ctx, tx, groups); err != nil {
			return err
		}
		if _, err := tx.Exec(ctx, `UPDATE analysis.face_groups SET regrouped = $2 WHERE group_id = ANY($1)`, groups, round); err != nil {
			return err
		}
		tag, err = tx.Exec(ctx, `UPDATE analysis.face_proposals SET state = 'stale' WHERE state = 'open'
			AND (group_id = ANY($1) OR other_group_id = ANY($1))`, groups)
		st.Suggestions = int(tag.RowsAffected())
		return err
	})
	return st, err
}

// PutFacesBack undoes a round of RegroupFaces: every face it took out goes
// back to the group it was in, about limit faces a step, whole groups. A
// face stays where it is when a person's hand was on it, on its group or on
// its old one since. The groups made meanwhile stay, empty or with the
// faces that came later. The round is not started again: a higher one is.
func (s *Store) PutFacesBack(ctx context.Context, round, limit int) (FaceRegroupStats, error) {
	var st FaceRegroupStats
	err := pgx.BeginFunc(ctx, s.DB, func(tx pgx.Tx) error {
		if got, err := lockFaceGroups(ctx, tx); err != nil || !got {
			st.Busy = !got
			return err
		}
		rows, err := tx.Query(ctx, `SELECT group_id, count(*)::int FROM analysis.face_regroups
			WHERE round = $1 AND back_at IS NULL GROUP BY 1 ORDER BY 1`, round)
		if err != nil {
			return err
		}
		groups, left, err := firstGroups(rows, limit)
		if err != nil {
			return err
		}
		if st.Groups, st.Left = len(groups), left; len(groups) == 0 {
			st.Done = true
			return nil
		}
		// Where they are now: those groups change as well.
		rows, err = tx.Query(ctx, `WITH hand(id) AS MATERIALIZED (`+faceHandGroups+`)
			UPDATE analysis.face_regroups r SET back_at = now(), kept = x.kept
			FROM (SELECT r.face_id, f.group_id AS now_in, f.person_id IS NOT NULL OR f.reference OR coalesce(f.match = '`+FaceNotFace+`', false)
					OR g.state <> 'open' OR r.group_id IN (SELECT id FROM hand) OR coalesce(f.group_id IN (SELECT id FROM hand), false) AS kept
				FROM analysis.face_regroups r JOIN analysis.faces f USING (face_id) JOIN analysis.face_groups g ON g.group_id = r.group_id
				WHERE r.round = $1 AND r.back_at IS NULL AND r.group_id = ANY($2)) x
			WHERE r.round = $1 AND r.face_id = x.face_id RETURNING r.face_id, x.now_in, x.kept`, round, groups)
		if err != nil {
			return err
		}
		var back []int64
		changed := addIDs(nil, groups...)
		var face int64
		var in *int64
		var kept bool
		if _, err := pgx.ForEachRow(rows, []any{&face, &in, &kept}, func() error {
			if kept {
				st.Kept++
				return nil
			}
			back = append(back, face)
			if in != nil {
				changed = append(changed, *in)
			}
			return nil
		}); err != nil {
			return err
		}
		if st.Faces = len(back); st.Faces == 0 {
			return nil
		}
		if _, err := tx.Exec(ctx, `UPDATE analysis.faces f SET group_id = r.group_id, match = r.match, match_score = r.match_score,
				group_score = r.group_score, searchable = r.searchable
			FROM analysis.face_regroups r WHERE r.round = $1 AND r.face_id = f.face_id AND f.face_id = ANY($2)`, round, back); err != nil {
			return fmt.Errorf("put the faces back: %w", err)
		}
		return refreshRegrouped(ctx, tx, addIDs(nil, changed...))
	})
	return st, err
}

// refreshRegrouped works the groups out again from the faces they hold now,
// the time they were first and last seen too.
func refreshRegrouped(ctx context.Context, tx pgx.Tx, groups []int64) error {
	if err := refreshFaceGroups(ctx, tx, groups); err != nil {
		return err
	}
	_, err := tx.Exec(ctx, `UPDATE analysis.face_groups g SET first_seen_at = x.first, last_seen_at = x.last
		FROM (SELECT group_id, min(created_at) AS first, max(created_at) AS last FROM analysis.faces WHERE group_id = ANY($1) GROUP BY 1) x
		WHERE g.group_id = x.group_id`, groups)
	return err
}
