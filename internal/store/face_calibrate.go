package store

import (
	"context"
	"errors"
	"math"
	"sort"

	"github.com/jackc/pgx/v5"
)

// Faces, F3b part 2 (REQ-028, design note section 4, D-097): the
// calibration. The thresholds (possible, link, join, merge) are first
// guesses; the calibration measures them on our own faces, labelled by
// our team's decisions rather than in a separate tool (an entity's user's
// link, until our team confirms it, is no label: the master, 20 Dec):
//   - the same person: two faces linked to one known person (defined,
//     linked, confirmed; the seed set of public figures first);
//   - different people: two faces linked to different known people, and
//     a face or group our team rejected as a known person's possible match
//     (the face, or the group's cover face, against that person's nearest
//     linked face): the hard cases.
//
// It reads; it changes nothing, settings included.

// calibrationFacesPerPerson caps the faces taken from one person, so a
// person with many faces doesn't make up most pairs.
const calibrationFacesPerPerson = 40

// FaceCalibrationMin is how many pairs of each kind a recommendation needs
// (about 500 in all, the master's condition before any link counts).
const FaceCalibrationMin = 250

// FaceThresholdRate is the error rates at one threshold.
type FaceThresholdRate struct {
	Threshold float32
	// FalseMatch: different people at or above it (they would be
	// matched); FalseNonMatch: the same person below it (missed).
	FalseMatch, FalseNonMatch float64
}

// FaceCalibration is the calibration's report.
type FaceCalibration struct {
	Embedder               string
	Persons                int
	Same, Different, Hard  int // pairs: the same person; different people; of them, rejected matches
	Rates                  []FaceThresholdRate
	Enough                 bool    // FaceCalibrationMin pairs of each kind
	Possible, Link         float32 // recommended, when Enough (0 if none fits)
	SameMedian, DiffMedian float32
}

// CalibrateFaces measures the error rates of the thresholds from 0.20 to
// 0.80 on up to maxPairs pairs of each kind, for one embedder (empty: the
// one with the most faces; vectors of two embedders are never compared).
// It recommends `possible` as the highest threshold that still finds 95%
// of the same person's pairs, and `link` as the lowest that matches at
// most 0.1% of different people's pairs.
func (s *Store) CalibrateFaces(ctx context.Context, embedder string, maxPairs int) (FaceCalibration, error) {
	c := FaceCalibration{Embedder: embedder}
	if err := facesReady(ctx, s.DB); err != nil {
		return c, err
	}
	if maxPairs < 1 {
		return c, refuse(RefusedInvalid, "calibrate: --pairs must be at least 1")
	}
	var same, diff []float32
	err := pgx.BeginTxFunc(ctx, s.DB, pgx.TxOptions{AccessMode: pgx.ReadOnly}, func(tx pgx.Tx) error {
		if c.Embedder == "" {
			err := tx.QueryRow(ctx, `SELECT embedder FROM analysis.faces GROUP BY embedder ORDER BY count(*) DESC, embedder LIMIT 1`).
				Scan(&c.Embedder)
			if errors.Is(err, pgx.ErrNoRows) {
				return nil // no faces: nothing to measure
			}
			if err != nil {
				return err
			}
		}
		embedder := c.Embedder
		if err := tx.QueryRow(ctx, `SELECT count(DISTINCT person_id) FROM analysis.faces
			WHERE match = 'linked' AND link_entity IS NULL AND embedder = $1`, embedder).
			Scan(&c.Persons); err != nil {
			return err
		}
		const linked = `WITH f AS (
			SELECT face_id, person_id, vector FROM (
				SELECT face_id, person_id, vector, row_number() OVER (PARTITION BY person_id ORDER BY quality DESC, face_id) AS n
				FROM analysis.faces WHERE match = 'linked' AND link_entity IS NULL AND person_id IS NOT NULL AND embedder = $1) x
			WHERE n <= $2)`
		var err error
		if same, err = similarities(ctx, tx, linked+` SELECT 1 - (a.vector <=> b.vector) FROM f a JOIN f b
				ON a.person_id = b.person_id AND a.face_id < b.face_id ORDER BY random() LIMIT $3`,
			embedder, calibrationFacesPerPerson, maxPairs); err != nil {
			return err
		}
		// Different people: the pairs of a random sample of faces, large
		// enough for maxPairs (every pair of every person's faces would be
		// too many with many people).
		sample := 2*int(math.Ceil(math.Sqrt(2*float64(maxPairs)))) + 2
		if diff, err = similarities(ctx, tx, linked+`, x AS (SELECT * FROM f ORDER BY random() LIMIT $4)
			SELECT 1 - (a.vector <=> b.vector) FROM x a JOIN x b
				ON a.person_id <> b.person_id AND a.face_id < b.face_id ORDER BY random() LIMIT $3`,
			embedder, calibrationFacesPerPerson, maxPairs, sample); err != nil {
			return err
		}
		// A possible match (or seed face) our team rejected: the face, or
		// the cover face of the group (a naming brings whole groups, held
		// already), against the person's nearest confirmed face; not if it
		// was linked to that person after all.
		hard, err := similarities(ctx, tx, `SELECT (SELECT max(1 - (r.vector <=> f.vector)) FROM analysis.faces r
				WHERE r.person_id = p.person_id AND r.match = 'linked' AND r.link_entity IS NULL AND r.embedder = f.embedder)
			FROM analysis.face_proposals p LEFT JOIN analysis.face_groups g ON g.group_id = p.group_id AND p.face_id IS NULL
				JOIN analysis.faces f ON f.face_id = coalesce(p.face_id, g.cover_face_id)
			WHERE p.state = 'rejected' AND p.kind IN ('possible_match', 'seed') AND f.embedder = $1
				AND f.person_id IS DISTINCT FROM p.person_id
				AND EXISTS (SELECT 1 FROM analysis.face_actions x WHERE x.kind = 'reject' AND x.actor_role <> 'entity'
					AND x.undone_by IS NULL AND x.targets->>'proposal' = p.proposal_id::text)
			ORDER BY p.decided_at DESC NULLS LAST, p.proposal_id DESC LIMIT $2`, embedder, maxPairs)
		if err != nil {
			return err
		}
		c.Hard = len(hard)
		diff = append(diff, hard...)
		return nil
	})
	if err != nil {
		return c, err
	}
	c.Same, c.Different = len(same), len(diff)
	c.Rates = faceRates(same, diff)
	c.SameMedian, c.DiffMedian = median(same), median(diff)
	c.Enough = c.Same >= FaceCalibrationMin && c.Different >= FaceCalibrationMin
	if c.Enough {
		c.Possible, c.Link = recommendThresholds(c.Rates)
	}
	return c, nil
}

func similarities(ctx context.Context, tx pgx.Tx, q string, args ...any) ([]float32, error) {
	rows, err := tx.Query(ctx, q, args...)
	if err != nil {
		return nil, err
	}
	out, err := pgx.CollectRows(rows, func(r pgx.CollectableRow) (float32, error) {
		var v *float32
		err := r.Scan(&v)
		if v == nil {
			return float32(math.NaN()), err
		}
		return *v, err
	})
	if err != nil {
		return nil, err
	}
	kept := out[:0]
	for _, v := range out {
		if !math.IsNaN(float64(v)) {
			kept = append(kept, v)
		}
	}
	return kept, nil
}

// faceRates is the error rates at each threshold from 0.20 to 0.80, in
// steps of 0.025.
func faceRates(same, diff []float32) []FaceThresholdRate {
	var out []FaceThresholdRate
	for i := 0; i <= 24; i++ {
		t := float32(0.2 + 0.025*float64(i))
		r := FaceThresholdRate{Threshold: t}
		if len(diff) > 0 {
			n := 0
			for _, v := range diff {
				if v >= t {
					n++
				}
			}
			r.FalseMatch = float64(n) / float64(len(diff))
		}
		if len(same) > 0 {
			n := 0
			for _, v := range same {
				if v < t {
					n++
				}
			}
			r.FalseNonMatch = float64(n) / float64(len(same))
		}
		out = append(out, r)
	}
	return out
}

// recommendThresholds: possible, the highest threshold missing at most 5%
// of the same person's pairs; link, the lowest matching at most 0.1% of
// different people's pairs. 0 where none does.
func recommendThresholds(rates []FaceThresholdRate) (possible, link float32) {
	for _, r := range rates {
		if r.FalseNonMatch <= 0.05 {
			possible = r.Threshold
		}
	}
	for _, r := range rates {
		if r.FalseMatch <= 0.001 {
			link = r.Threshold
			break
		}
	}
	return possible, link
}

func median(xs []float32) float32 {
	if len(xs) == 0 {
		return 0
	}
	s := append([]float32(nil), xs...)
	sort.Slice(s, func(a, b int) bool { return s[a] < s[b] })
	return s[len(s)/2]
}
