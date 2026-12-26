package store

import (
	"context"
	"fmt"

	"github.com/jackc/pgx/v5"
)

// Face models side by side (the owner's D-133): a sample of the stored
// faces, each one's vectors by every model of the comparison's server
// (deploy/faces/compare.py), and the measurement (face_compare_measure.go).
// The tables are the test's own: nothing live reads them, and a face that
// is deleted (an erasure) takes its vectors here along.

// ensureFaceCompare makes the test's tables. They are made by the command
// alone, so a database where it never ran has none.
func (s *Store) ensureFaceCompare(ctx context.Context) error {
	return pgx.BeginFunc(ctx, s.DB, func(tx pgx.Tx) error {
		if _, err := tx.Exec(ctx, `SELECT pg_advisory_xact_lock(hashtext('analysis.face_compare'))`); err != nil {
			return err
		}
		for _, q := range []string{
			`CREATE TABLE IF NOT EXISTS analysis.face_compare_faces (
				sample     text NOT NULL,
				face_id    bigint NOT NULL REFERENCES analysis.faces ON DELETE CASCADE,
				person     integer,            -- a number for who it is, given by eye; no name anywhere
				account    boolean NOT NULL,   -- the only face of an account's profile picture, one an account
				half       smallint NOT NULL,  -- 0: sets the lines; 1: measures them
				unreadable boolean NOT NULL DEFAULT false, -- its crop is gone, or no crop
				PRIMARY KEY (sample, face_id)
			)`,
			`CREATE INDEX IF NOT EXISTS face_compare_faces_face ON analysis.face_compare_faces (face_id)`,
			`CREATE TABLE IF NOT EXISTS analysis.face_compare_vectors (
				sample  text NOT NULL,
				face_id bigint NOT NULL,
				model   text NOT NULL,
				vector  real[] NOT NULL,
				ms      real NOT NULL,         -- the model's own time
				PRIMARY KEY (sample, model, face_id),
				FOREIGN KEY (sample, face_id) REFERENCES analysis.face_compare_faces ON DELETE CASCADE
			)`,
			`CREATE INDEX IF NOT EXISTS face_compare_vectors_face ON analysis.face_compare_vectors (sample, face_id)`,
		} {
			if _, err := tx.Exec(ctx, q); err != nil {
				return err
			}
		}
		return nil
	})
}

// FaceSample counts a sample's faces.
type FaceSample struct {
	// New: chosen now, not by an earlier start.
	New      bool
	Faces    int
	Accounts int // of accounts' profile pictures, one each
	People   int // people given by eye, and their faces
	OfPeople int
	// NotFound: face numbers of the people's list that aren't stored (or
	// are another model's, or marked as no face).
	NotFound int
}

// SampleFaces chooses the comparison's faces, once for each sample name, so
// that a stopped run goes on with the same ones: two in five from pictures
// with several faces, whole pictures, the others the only face of an
// account's profile picture, one an account; all at random. The people's
// faces come on top, and are taken again at each start: they can be given
// later than the rest.
func (s *Store) SampleFaces(ctx context.Context, sample, embedder string, faces int, people [][]int64) (FaceSample, error) {
	var st FaceSample
	if err := facesReady(ctx, s.DB); err != nil {
		return st, err
	}
	if err := s.ensureFaceCompare(ctx); err != nil {
		return st, err
	}
	err := pgx.BeginFunc(ctx, s.DB, func(tx pgx.Tx) error {
		if _, err := tx.Exec(ctx, `SELECT pg_advisory_xact_lock(hashtext('analysis.face_compare'))`); err != nil {
			return err
		}
		if err := tx.QueryRow(ctx, `SELECT NOT EXISTS (SELECT 1 FROM analysis.face_compare_faces WHERE sample = $1 AND person IS NULL)`,
			sample).Scan(&st.New); err != nil {
			return err
		}
		if st.New {
			// Whole pictures at random until their faces reach the number.
			if _, err := tx.Exec(ctx, `INSERT INTO analysis.face_compare_faces (sample, face_id, account, half)
				SELECT $1, face_id, false, half FROM (
					SELECT face_id, half, sum(1) OVER (ORDER BY o, sha256, frame_ms NULLS FIRST, face_id) AS n FROM (
						SELECT face_id, sha256, frame_ms, md5($1 || sha256) AS o, get_byte(decode(md5('half' || $1 || sha256), 'hex'), 0) % 2 AS half,
							count(*) OVER (PARTITION BY sha256, frame_ms) AS others
						FROM analysis.faces WHERE embedder = $2 AND match IS DISTINCT FROM 'not_face') x
					WHERE others > 1) y
				WHERE n <= $3 ON CONFLICT DO NOTHING`, sample, embedder, faces*2/5); err != nil {
				return err
			}
			if _, err := tx.Exec(ctx, `INSERT INTO analysis.face_compare_faces (sample, face_id, account, half)
				SELECT $1, face_id, true, get_byte(decode(md5('half' || $1 || sha256), 'hex'), 0) % 2 FROM (
					SELECT DISTINCT face_id, sha256 FROM (
						SELECT DISTINCT ON (j.owner_content_id) f.face_id, f.sha256
						FROM analysis.face_files x
							JOIN analysis.faces f ON f.sha256 = x.sha256
							JOIN analysis.face_media m ON m.sha256 = x.sha256
							JOIN analysis.media_jobs j ON j.media_id = m.media_id
						WHERE x.kept = 1 AND f.embedder = $2 AND f.match IS DISTINCT FROM 'not_face'
							AND j.role = 'profile_picture' AND j.owner_content_id IS NOT NULL
						ORDER BY j.owner_content_id, md5($1 || f.sha256)) a) b
				ORDER BY md5($1 || sha256) LIMIT $3 ON CONFLICT DO NOTHING`, sample, embedder, faces-faces*2/5); err != nil {
				return err
			}
		}
		if len(people) > 0 {
			// The list as given now, not mixed with an earlier one.
			if _, err := tx.Exec(ctx, `UPDATE analysis.face_compare_faces SET person = NULL WHERE sample = $1 AND person IS NOT NULL`, sample); err != nil {
				return err
			}
			for i, ids := range people {
				tag, err := tx.Exec(ctx, `INSERT INTO analysis.face_compare_faces (sample, face_id, person, account, half)
					SELECT $1, face_id, $2, false, get_byte(decode(md5('half' || $1 || sha256), 'hex'), 0) % 2
					FROM analysis.faces WHERE face_id = ANY($3) AND embedder = $4 AND match IS DISTINCT FROM 'not_face'
					ON CONFLICT (sample, face_id) DO UPDATE SET person = excluded.person`, sample, i+1, ids, embedder)
				if err != nil {
					return err
				}
				st.NotFound += len(ids) - int(tag.RowsAffected())
			}
		}
		return tx.QueryRow(ctx, `SELECT count(*), count(*) FILTER (WHERE account), count(DISTINCT person), count(person)
			FROM analysis.face_compare_faces WHERE sample = $1`, sample).Scan(&st.Faces, &st.Accounts, &st.People, &st.OfPeople)
	})
	return st, err
}

// CompareCrop is a face still without some model's vector.
type CompareCrop struct {
	Face    int64
	CropKey string
	Missing []string
}

// CompareTodo is up to limit faces of the sample, after the face given,
// that lack one of the models' vectors.
func (s *Store) CompareTodo(ctx context.Context, sample string, models []string, after int64, limit int) ([]CompareCrop, error) {
	rows, err := s.DB.Query(ctx, `SELECT c.face_id, f.crop_key, m.missing
		FROM analysis.face_compare_faces c JOIN analysis.faces f USING (face_id), LATERAL (
			SELECT array_agg(n ORDER BY o) AS missing FROM unnest($2::text[]) WITH ORDINALITY u(n, o)
			WHERE NOT EXISTS (SELECT 1 FROM analysis.face_compare_vectors v WHERE v.sample = c.sample AND v.model = u.n AND v.face_id = c.face_id)) m
		WHERE c.sample = $1 AND NOT c.unreadable AND c.face_id > $3 AND m.missing IS NOT NULL ORDER BY c.face_id LIMIT $4`, sample, models, after, limit)
	if err != nil {
		return nil, err
	}
	return pgx.CollectRows(rows, func(r pgx.CollectableRow) (CompareCrop, error) {
		var c CompareCrop
		err := r.Scan(&c.Face, &c.CropKey, &c.Missing)
		return c, err
	})
}

// StoreCompareVectors keeps a face's vectors, by model, with each model's
// milliseconds. A face deleted meanwhile keeps none.
func (s *Store) StoreCompareVectors(ctx context.Context, sample string, face int64, vectors map[string][]float32, ms map[string]float64) error {
	b := &pgx.Batch{}
	for model, v := range vectors {
		b.Queue(`INSERT INTO analysis.face_compare_vectors (sample, face_id, model, vector, ms)
			SELECT sample, face_id, $3, $4, $5 FROM analysis.face_compare_faces WHERE sample = $1 AND face_id = $2 FOR KEY SHARE
			ON CONFLICT DO NOTHING`, sample, face, model, v, ms[model])
	}
	return s.DB.SendBatch(ctx, b).Close()
}

// CompareUnreadable marks a face whose crop is gone or can't be read.
func (s *Store) CompareUnreadable(ctx context.Context, sample string, face int64) error {
	_, err := s.DB.Exec(ctx, `UPDATE analysis.face_compare_faces SET unreadable = true WHERE sample = $1 AND face_id = $2`, sample, face)
	return err
}

// CompareFaces measures the models on the sample's faces that have every
// model's vector. The first model is today's: the others' lines for the
// groups follow its own, p (FaceMatchParams). It only reads.
func (s *Store) CompareFaces(ctx context.Context, sample string, models []string, p FaceMatchParams) (FaceComparison, error) {
	out := FaceComparison{Sample: sample}
	if len(models) == 0 {
		return out, fmt.Errorf("compare: no models")
	}
	// All is read first: the measuring takes minutes, and an open snapshot
	// would keep the database from cleaning up meanwhile.
	var faces []compareFace
	vec, ms := make([][][]float32, len(models)), make([][]float32, len(models))
	err := pgx.BeginTxFunc(ctx, s.DB, pgx.TxOptions{AccessMode: pgx.ReadOnly, IsoLevel: pgx.RepeatableRead}, func(tx pgx.Tx) error {
		var err error
		if err = tx.QueryRow(ctx, `SELECT count(*), count(*) FILTER (WHERE unreadable) FROM analysis.face_compare_faces WHERE sample = $1`, sample).
			Scan(&out.Chosen, &out.Unreadable); err != nil {
			return err
		}
		if p, err = faceLines(ctx, tx, p); err != nil {
			return err
		}
		rows, err := tx.Query(ctx, `SELECT c.face_id, coalesce(c.person, 0), c.account, c.half, least(f.box[3], f.box[4]),
				f.sha256 || coalesce('/' || f.frame_ms, ''), f.vector::real[]
			FROM analysis.face_compare_faces c JOIN analysis.faces f USING (face_id)
			WHERE c.sample = $1 AND (SELECT count(*) FROM analysis.face_compare_vectors v
				WHERE v.sample = c.sample AND v.face_id = c.face_id AND v.model = ANY($2)) = $3 ORDER BY c.face_id`, sample, models, len(models))
		if err != nil {
			return err
		}
		faces, err = pgx.CollectRows(rows, func(r pgx.CollectableRow) (compareFace, error) {
			var f compareFace
			err := r.Scan(&f.id, &f.person, &f.account, &f.half, &f.side, &f.picture, &f.live)
			return f, err
		})
		if err != nil {
			return err
		}
		for i, model := range models {
			if vec[i], ms[i], err = compareVectors(ctx, tx, sample, model, faces); err != nil {
				return err
			}
		}
		return nil
	})
	if err != nil {
		return out, err
	}
	m := newFaceMeasure(faces, p)
	for i, model := range models {
		if err := m.add(model, vec[i], ms[i]); err != nil {
			return out, err
		}
	}
	m.finish(&out)
	return out, nil
}

// compareVectors are a model's vectors of the faces, in their order, and
// its times.
func compareVectors(ctx context.Context, tx pgx.Tx, sample, model string, faces []compareFace) ([][]float32, []float32, error) {
	at := make(map[int64]int, len(faces))
	for i, f := range faces {
		at[f.id] = i
	}
	vec, ms := make([][]float32, len(faces)), make([]float32, len(faces))
	rows, err := tx.Query(ctx, `SELECT face_id, vector, ms FROM analysis.face_compare_vectors WHERE sample = $1 AND model = $2`, sample, model)
	if err != nil {
		return nil, nil, err
	}
	var id int64
	var v []float32
	var t float32
	_, err = pgx.ForEachRow(rows, []any{&id, &v, &t}, func() error {
		if i, ok := at[id]; ok {
			vec[i], ms[i] = v, t
		}
		v = nil // the next row gets its own
		return nil
	})
	return vec, ms, err
}
