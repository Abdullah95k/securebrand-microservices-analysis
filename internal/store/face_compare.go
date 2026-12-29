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
	return s.change(ctx, "face comparison", func(tx pgx.Tx) error {
		if _, err := tx.Exec(ctx, `SELECT pg_advisory_xact_lock(hashtext('analysis.face_compare'))`); err != nil {
			return err
		}
		for _, q := range []string{
			`CREATE TABLE IF NOT EXISTS analysis.face_compare_faces (
				sample     text NOT NULL,
				face_id    bigint NOT NULL REFERENCES analysis.faces ON DELETE CASCADE,
				person     integer,            -- a number for who it is, given by eye; no name anywhere
				page       integer,            -- a number for the page whose picture it is the only face of
				named      integer,            -- a number for the person our team named; no name here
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
	Pages    int // pages whose own pictures are compared, and their faces
	OfPages  int
	Named    int // people our team named, and their faces
	OfNamed  int
	// NotFound: face numbers of the people's list that aren't stored (or
	// are another model's, or marked as no face).
	NotFound int
}

const (
	// comparePageFaces: a page's profile picture and at most this many
	// pictures of its posts, one a day.
	comparePageFaces = 4
	// compareNamedFrom: a person our team named counts from this many
	// pictures up, with at most compareNamedFaces of them.
	compareNamedFrom, compareNamedFaces = 8, 30
)

// SampleFaces chooses the comparison's faces, once for each sample name, so
// that a stopped run goes on with the same ones: two in five from pictures
// with several faces, whole pictures, the others the only face of an
// account's profile picture, one an account; all at random. On top come the
// pictures of up to pages pages that show one face, on their profile
// picture too; the people's faces, given by eye; and those of the people our
// team named. The people are taken again at each start: they can come later
// than the rest.
func (s *Store) SampleFaces(ctx context.Context, sample, embedder string, faces, pages int, people [][]int64) (FaceSample, error) {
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
		if err := tx.QueryRow(ctx, `SELECT NOT EXISTS (SELECT 1 FROM analysis.face_compare_faces WHERE sample = $1)`, sample).Scan(&st.New); err != nil {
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
		var paged bool
		if err := tx.QueryRow(ctx, `SELECT EXISTS (SELECT 1 FROM analysis.face_compare_faces WHERE sample = $1 AND page IS NOT NULL)`, sample).Scan(&paged); err != nil {
			return err
		}
		if pages > 0 && !paged {
			if _, err := tx.Exec(ctx, `WITH own AS MATERIALIZED (
					SELECT DISTINCT ON (j.owner_content_id) j.owner_content_id AS page, f.face_id, f.sha256
					FROM analysis.media_jobs j JOIN analysis.face_media m ON m.media_id = j.media_id
						JOIN analysis.face_files x ON x.sha256 = m.sha256 JOIN analysis.faces f ON f.sha256 = x.sha256
					WHERE j.role = 'profile_picture' AND j.owner_content_id IS NOT NULL AND x.found = 1 AND x.kept = 1
						AND f.embedder = $2 AND f.frame_ms IS NULL AND f.match IS DISTINCT FROM 'not_face'
						AND j.owner_content_id IN (SELECT source_id FROM analysis.face_media WHERE owner_kind = 'post')
					ORDER BY j.owner_content_id, md5($1 || f.sha256)),
				posts AS (
					-- A picture once, on one of its days; one picture a day.
					SELECT DISTINCT ON (page, day) page, day, face_id, sha256 FROM (
						SELECT DISTINCT ON (o.page, f.sha256) o.page, f.face_id, f.sha256, (c.created_at AT TIME ZONE 'Asia/Baghdad')::date AS day
						FROM own o JOIN analysis.face_media m ON m.source_id = o.page AND m.owner_kind = 'post'
							JOIN analysis.face_files x ON x.sha256 = m.sha256 JOIN analysis.faces f ON f.sha256 = x.sha256
							JOIN analysis.content_index c ON c.content_id = m.owner_content_id
						WHERE x.found = 1 AND x.kept = 1 AND f.embedder = $2 AND f.frame_ms IS NULL AND f.match IS DISTINCT FROM 'not_face'
							AND f.sha256 <> o.sha256
						ORDER BY o.page, f.sha256, c.created_at) a
					ORDER BY page, day, md5($1 || sha256)),
				picked AS (
					SELECT page, face_id, sha256 FROM (
						SELECT *, row_number() OVER (PARTITION BY page ORDER BY md5($1 || sha256)) AS n, count(*) OVER (PARTITION BY page) AS days FROM posts) b
					WHERE n <= $4 AND days >= 2),
				chosen AS (
					SELECT page, row_number() OVER (ORDER BY md5($1 || page)) AS no FROM (SELECT DISTINCT page FROM picked) c)
				INSERT INTO analysis.face_compare_faces (sample, face_id, page, account, half)
				SELECT DISTINCT ON (face_id) $1, face_id, no, false, get_byte(decode(md5('half' || $1 || sha256), 'hex'), 0) % 2
				FROM chosen JOIN (SELECT * FROM picked UNION ALL SELECT * FROM own) d USING (page)
				WHERE no <= $3 ORDER BY face_id, no
				ON CONFLICT (sample, face_id) DO UPDATE SET page = excluded.page`, sample, embedder, pages, comparePageFaces); err != nil {
				return fmt.Errorf("pages' pictures: %w", err)
			}
		}
		// Numbers in the order of the draw, so that none says who it is.
		if _, err := tx.Exec(ctx, `UPDATE analysis.face_compare_faces SET named = NULL WHERE sample = $1 AND named IS NOT NULL`, sample); err != nil {
			return err
		}
		if _, err := tx.Exec(ctx, `INSERT INTO analysis.face_compare_faces (sample, face_id, named, account, half)
			SELECT $1, face_id, dense_rank() OVER (ORDER BY md5($1 || person_id), person_id), false, get_byte(decode(md5('half' || $1 || sha256), 'hex'), 0) % 2
			FROM (SELECT face_id, person_id, sha256, count(*) OVER (PARTITION BY person_id) AS pictures,
					row_number() OVER (PARTITION BY person_id ORDER BY md5($1 || sha256)) AS n
				FROM (SELECT DISTINCT ON (person_id, sha256) face_id, person_id, sha256 FROM analysis.faces
					WHERE person_id IS NOT NULL AND match = 'linked' AND link_entity IS NULL AND embedder = $2
					ORDER BY person_id, sha256, face_id) a) b
			WHERE pictures >= $3 AND n <= $4
			ON CONFLICT (sample, face_id) DO UPDATE SET named = excluded.named`, sample, embedder, compareNamedFrom, compareNamedFaces); err != nil {
			return fmt.Errorf("the named people's pictures: %w", err)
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
		return tx.QueryRow(ctx, `SELECT count(*), count(*) FILTER (WHERE account), count(DISTINCT person), count(person),
				count(DISTINCT page), count(page), count(DISTINCT named), count(named)
			FROM analysis.face_compare_faces WHERE sample = $1`, sample).
			Scan(&st.Faces, &st.Accounts, &st.People, &st.OfPeople, &st.Pages, &st.OfPages, &st.Named, &st.OfNamed)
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
		rows, err := tx.Query(ctx, `SELECT c.face_id, coalesce(c.person, 0), coalesce(c.page, 0), coalesce(c.named, 0), c.account, c.half, least(f.box[3], f.box[4]),
				f.sha256 || coalesce('/' || f.frame_ms, ''), f.vector::real[]
			FROM analysis.face_compare_faces c JOIN analysis.faces f USING (face_id)
			WHERE c.sample = $1 AND (SELECT count(*) FROM analysis.face_compare_vectors v
				WHERE v.sample = c.sample AND v.face_id = c.face_id AND v.model = ANY($2)) = $3 ORDER BY c.face_id`, sample, models, len(models))
		if err != nil {
			return err
		}
		faces, err = pgx.CollectRows(rows, func(r pgx.CollectableRow) (compareFace, error) {
			var f compareFace
			err := r.Scan(&f.id, &f.who[SameByEye], &f.who[SameByPage], &f.who[SameByName], &f.account, &f.half, &f.side, &f.picture, &f.live)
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
