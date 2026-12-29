package store

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"

	"github.com/abdullah95k/securebrand-microservices-analysis/internal/core"
)

// A face file's status: its faces were looked for (and kept, if any), or
// the face server couldn't read it (trying again won't help).
const (
	FacesChecked    = "checked"
	FacesUnreadable = "unreadable"
)

// FaceDims is the length of the face vectors (SFace's 128 numbers).
const FaceDims = 128

// FaceFile is what the face server found in one file (REQ-028).
type FaceFile struct {
	SHA256             string
	Status             string
	Detector, Embedder string
	// Width and Height as read (its EXIF orientation applied): the boxes'
	// frame (a video's frames, as taken). Frames: the pictures looked at
	// (1 for an image).
	Width, Height, Frames int
	// Found at the detector's min_score; Kept, or counted as too small,
	// turned too far, over max_faces or blurred, or (a video) as a
	// duplicate of a person whose better face is kept.
	Found, Kept, Small, Turned, OverLimit, Blurred, Duplicate int
}

// StoredFace is one kept face, its crop already in the faces bucket.
type StoredFace struct {
	// FrameMS: a video frame's time; nil for an image.
	FrameMS *int64
	// Frame: its frame's 0-based index among the frames checked (0 for an
	// image), as Face.frame on analysis.media_faces.v1.
	Frame int
	// Index: its place in its picture, the largest first.
	Index     int
	Box       [4]float32
	Landmarks [5][2]float32
	Score     float32
	Yaw, Roll float32
	Sharpness float32
	Quality   float32
	Embedder  string
	Vector    []float32
	CropKey   string
}

// EnsureFaces makes analysis.faces: the kept faces with their vectors
// (pgvector's halfvec, 128 values), and what belongs to them. It is kept out
// of the migrations so a database without pgvector still migrates
// (ErrNoVector until a superuser adds it). It runs at every start, so it
// looks first and changes only what is missing: even an ALTER TABLE that
// finds its columns there waits for everybody who reads the table (ddl.go).
func (s *Store) EnsureFaces(ctx context.Context) error {
	if err := s.ensureVector(ctx); err != nil {
		return err
	}
	if missing, err := facesMissing(ctx, s.DB); err != nil || len(missing) == 0 {
		return err
	}
	return s.change(ctx, "analysis.faces", func(tx pgx.Tx) error {
		if _, err := tx.Exec(ctx, `SELECT pg_advisory_xact_lock(hashtext('analysis.faces'))`); err != nil {
			return err
		}
		// Another process may have made it meanwhile.
		missing, err := facesMissing(ctx, tx)
		if err != nil {
			return err
		}
		for _, p := range missing {
			if _, err := tx.Exec(ctx, p.sql); err != nil {
				return err
			}
		}
		return nil
	})
}

// facesPart is a part of the faces' tables: the statement that makes it, and
// whether it is there as this version wants it.
type facesPart struct {
	there func(*facesNow) bool
	sql   string
}

// facesNow is what there is of the faces' tables.
type facesNow struct {
	relations map[string]bool   // tables and indexes
	columns   map[string]bool   // "table.column"
	functions map[string]string // a function's text by its name
	triggers  map[string]string // "table.trigger": its triggerKind
}

func relation(name, sql string) facesPart {
	return facesPart{func(n *facesNow) bool { return n.relations[name] }, sql}
}

func columns(table string, names []string, sql string) facesPart {
	return facesPart{func(n *facesNow) bool {
		return !slices.ContainsFunc(names, func(c string) bool { return !n.columns[table+"."+c] })
	}, sql}
}

// triggerKind is what tells a statement trigger from another version of it:
// pg_trigger's number for its event, its tables of changed rows, and the
// function it runs.
func triggerKind(event int16, before, after, fn string) string {
	return fmt.Sprintf("%d old=%s new=%s %s", event, before, after, fn)
}

// facesMissing lists the parts that aren't there, in the order to make them.
func facesMissing(ctx context.Context, q interface {
	Query(ctx context.Context, sql string, args ...any) (pgx.Rows, error)
}) ([]facesPart, error) {
	now := facesNow{map[string]bool{}, map[string]bool{}, map[string]string{}, map[string]string{}}
	var table, name, text string
	rows, err := q.Query(ctx, `SELECT c.relname, coalesce(a.attname, '') FROM pg_class c
		LEFT JOIN pg_attribute a ON a.attrelid = c.oid AND a.attnum > 0 AND NOT a.attisdropped
		WHERE c.relnamespace = 'analysis'::regnamespace AND c.relname LIKE 'face%'`)
	if err == nil {
		_, err = pgx.ForEachRow(rows, []any{&table, &name}, func() error {
			now.relations[table], now.columns[table+"."+name] = true, true
			return nil
		})
	}
	if err != nil {
		return nil, err
	}
	rows, err = q.Query(ctx, `SELECT proname, prosrc FROM pg_proc WHERE pronamespace = 'analysis'::regnamespace AND proname LIKE 'face%'`)
	if err == nil {
		_, err = pgx.ForEachRow(rows, []any{&name, &text}, func() error {
			now.functions[name] = text
			return nil
		})
	}
	if err != nil {
		return nil, err
	}
	var event int16
	var before, after, fn string
	rows, err = q.Query(ctx, `SELECT c.relname, t.tgname, t.tgtype, coalesce(t.tgoldtable, ''), coalesce(t.tgnewtable, ''), p.proname
		FROM pg_trigger t JOIN pg_class c ON c.oid = t.tgrelid JOIN pg_proc p ON p.oid = t.tgfoid
		WHERE c.relnamespace = 'analysis'::regnamespace AND NOT t.tgisinternal AND t.tgname LIKE 'face%'`)
	if err == nil {
		_, err = pgx.ForEachRow(rows, []any{&table, &name, &event, &before, &after, &fn}, func() error {
			now.triggers[table+"."+name] = triggerKind(event, before, after, fn)
			return nil
		})
	}
	if err != nil {
		return nil, err
	}
	return slices.DeleteFunc(append(facesTables(), facePublishTriggers()...), func(p facesPart) bool { return p.there(&now) }), nil
}

// facesTables are the tables with their columns and indexes.
func facesTables() []facesPart {
	return []facesPart{
		relation("faces", fmt.Sprintf(`CREATE TABLE IF NOT EXISTS analysis.faces (
			face_id    bigint GENERATED ALWAYS AS IDENTITY PRIMARY KEY,
			sha256     text NOT NULL REFERENCES analysis.face_files ON DELETE CASCADE,
			frame_ms   bigint,             -- a video frame's time; NULL for an image
			idx        smallint NOT NULL,  -- its place in its picture, the largest first
			box        real[] NOT NULL,    -- left, top, width, height in the file's pixels
			landmarks  real[] NOT NULL,    -- eyes, nose tip, mouth corners: x, y each
			score      real NOT NULL,      -- the detector's confidence
			yaw        real NOT NULL,
			roll       real NOT NULL,
			sharpness  real NOT NULL,
			quality    real NOT NULL,
			embedder   text NOT NULL,      -- vectors are only compared within one embedder
			vector     halfvec(%d) NOT NULL,
			crop_key   text NOT NULL,      -- in analysis.faces.bucket
			created_at timestamptz NOT NULL DEFAULT now(),
			UNIQUE NULLS NOT DISTINCT (sha256, frame_ms, idx)
		)`, FaceDims)),
		// F3: the unknown groups ("Unknown person #N", N its group_id,
		// never reused), and each face's group and person.
		relation("face_groups", fmt.Sprintf(`CREATE TABLE IF NOT EXISTS analysis.face_groups (
				group_id      bigint GENERATED ALWAYS AS IDENTITY PRIMARY KEY,
				state         text NOT NULL DEFAULT 'open', -- open | linked | merged | not_faces
				person_id     bigint REFERENCES analysis.persons,
				merged_into   bigint REFERENCES analysis.face_groups,
				embedder      text NOT NULL,
				faces         integer NOT NULL DEFAULT 0,
				vsum          vector(%[1]d),     -- the sum of its faces' vectors
				centre        halfvec(%[1]d),    -- vsum normalised; NULL with no faces
				cover_face_id bigint,            -- its best face
				cover_quality real NOT NULL DEFAULT 0,
				first_seen_at timestamptz NOT NULL DEFAULT now(),
				last_seen_at  timestamptz NOT NULL DEFAULT now(),
				changed_at    timestamptz NOT NULL DEFAULT now(),
				proposed_at   timestamptz        -- the proposals job's last look
			)`, FaceDims)),
		columns("faces", []string{"group_id", "person_id", "match", "match_score", "group_score", "searchable", "reference"}, `ALTER TABLE analysis.faces
				ADD COLUMN IF NOT EXISTS group_id bigint REFERENCES analysis.face_groups,
				ADD COLUMN IF NOT EXISTS person_id bigint REFERENCES analysis.persons,
				ADD COLUMN IF NOT EXISTS match text,          -- NULL: not matched yet; linked | possible | unknown | not_face
				ADD COLUMN IF NOT EXISTS match_score real,    -- the similarity to its person (linked, possible)
				ADD COLUMN IF NOT EXISTS group_score real,    -- the similarity to its group's centre when it joined
				ADD COLUMN IF NOT EXISTS searchable boolean NOT NULL DEFAULT true,
				ADD COLUMN IF NOT EXISTS reference boolean NOT NULL DEFAULT false`),
		// F3b part 3 (the master, 20 Dec): a link an entity's user made
		// counts in that entity's own view only, until our team
		// confirms it; NULL: made or confirmed by our team.
		// Our team rejected that link: it stays in the entity's view,
		// marked "not confirmed by SecureBrand" (the master, 20 Dec).
		columns("faces", []string{"link_entity", "link_rejected"}, `ALTER TABLE analysis.faces ADD COLUMN IF NOT EXISTS link_entity text,
				ADD COLUMN IF NOT EXISTS link_rejected boolean NOT NULL DEFAULT false`),
		columns("face_groups", []string{"link_entity", "link_rejected"}, `ALTER TABLE analysis.face_groups ADD COLUMN IF NOT EXISTS link_entity text,
				ADD COLUMN IF NOT EXISTS link_rejected boolean NOT NULL DEFAULT false`),
		relation("faces_unmatched", `CREATE INDEX IF NOT EXISTS faces_unmatched ON analysis.faces (face_id) WHERE match IS NULL`),
		relation("faces_group", `CREATE INDEX IF NOT EXISTS faces_group ON analysis.faces (group_id)`),
		relation("faces_reference", `CREATE INDEX IF NOT EXISTS faces_reference ON analysis.faces (embedder) WHERE reference`),
		relation("faces_search", `CREATE INDEX IF NOT EXISTS faces_search ON analysis.faces USING hnsw (vector halfvec_cosine_ops) WHERE searchable AND group_id IS NOT NULL`),
		relation("face_groups_centre", `CREATE INDEX IF NOT EXISTS face_groups_centre ON analysis.face_groups USING hnsw (centre halfvec_cosine_ops) WHERE state IN ('open', 'linked')`),
		relation("face_groups_changed", `CREATE INDEX IF NOT EXISTS face_groups_changed ON analysis.face_groups (changed_at)`),
		// F4: a person's faces (their reference faces and links).
		relation("faces_person", `CREATE INDEX IF NOT EXISTS faces_person ON analysis.faces (person_id) WHERE person_id IS NOT NULL`),
		// F4 part 2: a video face's frame, as the 0-based index among
		// the frames checked (Face.frame); 0 for an image.
		columns("faces", []string{"frame"}, `ALTER TABLE analysis.faces ADD COLUMN IF NOT EXISTS frame integer NOT NULL DEFAULT 0`),
		// Grouping the stored faces again (26 Dec, RegroupFaces): the
		// last round a group was made in or taken apart by, and where
		// each face was before, to put a round back.
		columns("face_groups", []string{"regrouped"}, `ALTER TABLE analysis.face_groups ADD COLUMN IF NOT EXISTS regrouped integer NOT NULL DEFAULT 0`),
		relation("face_regroups", `CREATE TABLE IF NOT EXISTS analysis.face_regroups (
				round       integer NOT NULL,
				face_id     bigint NOT NULL REFERENCES analysis.faces ON DELETE CASCADE,
				group_id    bigint NOT NULL REFERENCES analysis.face_groups,
				match       text,
				match_score real,
				group_score real,
				searchable  boolean NOT NULL,
				released_at timestamptz NOT NULL DEFAULT now(),
				back_at     timestamptz,                    -- put back, or looked at and kept
				kept        boolean NOT NULL DEFAULT false, -- not put back: a person's hand was on it since
				PRIMARY KEY (round, face_id)
			)`),
		relation("face_regroups_face", `CREATE INDEX IF NOT EXISTS face_regroups_face ON analysis.face_regroups (face_id)`),
		relation("face_regroups_left", `CREATE INDEX IF NOT EXISTS face_regroups_left ON analysis.face_regroups (round, group_id) WHERE back_at IS NULL`),
		// The clean-up of the groups linked to a named person (30 Dec,
		// CleanFaces): whether a face is in the middle of its group (NULL:
		// not looked at), the last round a group was cleaned by, and where
		// each face was before, to put a round back.
		columns("faces", []string{"middle"}, `ALTER TABLE analysis.faces ADD COLUMN IF NOT EXISTS middle boolean`),
		columns("face_groups", []string{"cleaned"}, `ALTER TABLE analysis.face_groups ADD COLUMN IF NOT EXISTS cleaned integer NOT NULL DEFAULT 0`),
		relation("face_cleanups", `CREATE TABLE IF NOT EXISTS analysis.face_cleanups (
				round         integer NOT NULL,
				face_id       bigint NOT NULL REFERENCES analysis.faces ON DELETE CASCADE,
				person_id     bigint NOT NULL REFERENCES analysis.persons ON DELETE CASCADE, -- whose groups were cleaned
				group_id      bigint REFERENCES analysis.face_groups, -- the group it left; NULL: one elsewhere, no longer their possible match
				face_person   bigint,
				match         text,
				match_score   real,
				group_score   real,
				searchable    boolean NOT NULL,
				link_entity   text,
				link_rejected boolean NOT NULL,
				released_at   timestamptz NOT NULL DEFAULT now(),
				back_at       timestamptz,                    -- put back, or looked at and kept
				kept          boolean NOT NULL DEFAULT false, -- not put back: a person's hand was on it since
				PRIMARY KEY (round, face_id)
			)`),
		relation("face_cleanups_face", `CREATE INDEX IF NOT EXISTS face_cleanups_face ON analysis.face_cleanups (face_id)`),
		relation("face_cleanups_person", `CREATE INDEX IF NOT EXISTS face_cleanups_person ON analysis.face_cleanups (person_id)`),
		relation("face_cleanup_rounds", `CREATE TABLE IF NOT EXISTS analysis.face_cleanup_rounds (
				round   integer PRIMARY KEY,
				done_at timestamptz NOT NULL DEFAULT now(),
				back_at timestamptz
			)`),
		// What a person took out, to never suggest it again: a face out
		// of a group, or from a person. Filled by the actions; the
		// ones from before the table are read once.
		relation("face_taken_out", `CREATE TABLE IF NOT EXISTS analysis.face_taken_out (
				face_id   bigint NOT NULL REFERENCES analysis.faces ON DELETE CASCADE,
				group_id  bigint,
				person_id bigint,
				taken_at  timestamptz NOT NULL DEFAULT now(),
				UNIQUE NULLS NOT DISTINCT (face_id, group_id, person_id)
			);
			`+keepTakenOut+takenOutBefore+takenOutRows),
	}
}

// facePublishTriggers queue, in analysis.face_publish_queue, the key of
// every person, group and proposal a statement changes, for the publish job
// (F4): whatever changes them (the matcher, an action, the proposals job,
// an erasure) is covered. A person is queued too when what its record
// counts changes: a group's link, a face's reference or link. A file's new
// media item queues its faces' groups and open proposals (they may have
// just become visible to readers). A media item is queued when it is
// linked to its file or unlinked, when one of its faces changes (matched,
// moved, marked, linked), and when its job comes, changes or goes.
func facePublishTriggers() []facesPart {
	fns := map[string]string{
		"persons": `IF TG_OP = 'DELETE' THEN
				INSERT INTO analysis.face_publish_queue (topic, key) SELECT DISTINCT 'person', person_id::text FROM old_rows;
			ELSE
				INSERT INTO analysis.face_publish_queue (topic, key) SELECT DISTINCT 'person', person_id::text FROM new_rows;
			END IF;`,
		"face_proposals": `IF TG_OP = 'DELETE' THEN
				INSERT INTO analysis.face_publish_queue (topic, key) SELECT DISTINCT 'proposal', proposal_id::text FROM old_rows;
			ELSE
				INSERT INTO analysis.face_publish_queue (topic, key) SELECT DISTINCT 'proposal', proposal_id::text FROM new_rows;
			END IF;`,
		"face_groups": `IF TG_OP = 'INSERT' THEN
				INSERT INTO analysis.face_publish_queue (topic, key)
					SELECT 'group', group_id::text FROM new_rows
					UNION SELECT 'person', person_id::text FROM new_rows WHERE person_id IS NOT NULL;
			ELSIF TG_OP = 'DELETE' THEN
				INSERT INTO analysis.face_publish_queue (topic, key)
					SELECT 'group', group_id::text FROM old_rows
					UNION SELECT 'person', person_id::text FROM old_rows WHERE person_id IS NOT NULL;
			ELSE
				INSERT INTO analysis.face_publish_queue (topic, key)
					SELECT 'group', n.group_id::text FROM new_rows n JOIN old_rows o USING (group_id)
					WHERE (n.state, n.person_id, n.merged_into, n.faces, n.cover_face_id, n.first_seen_at, n.last_seen_at, n.link_entity, n.link_rejected)
						IS DISTINCT FROM (o.state, o.person_id, o.merged_into, o.faces, o.cover_face_id, o.first_seen_at, o.last_seen_at, o.link_entity, o.link_rejected)
					UNION
					SELECT 'person', v.p::text FROM new_rows n JOIN old_rows o USING (group_id), LATERAL (VALUES (n.person_id), (o.person_id)) v(p)
					WHERE v.p IS NOT NULL AND (n.state, n.person_id, n.link_entity, n.link_rejected) IS DISTINCT FROM (o.state, o.person_id, o.link_entity, o.link_rejected);
			END IF;`,
		// A file's new media item: when it is announced through the
		// contract, its faces become visible to readers, so their groups'
		// counts and the open proposals waiting for them go again.
		"face_media": `IF TG_OP = 'DELETE' THEN
				INSERT INTO analysis.face_publish_queue (topic, key) SELECT DISTINCT 'media', media_id FROM old_rows;
				RETURN NULL;
			END IF;
			INSERT INTO analysis.face_publish_queue (topic, key)
				SELECT 'media', media_id FROM new_rows
				UNION SELECT 'group', f.group_id::text FROM analysis.faces f
				WHERE f.sha256 IN (SELECT sha256 FROM new_rows) AND f.group_id IS NOT NULL
				UNION SELECT 'proposal', p.proposal_id::text FROM analysis.face_proposals p JOIN analysis.faces f ON f.face_id = p.face_id
				WHERE p.state = 'open' AND f.sha256 IN (SELECT sha256 FROM new_rows)
				UNION SELECT 'proposal', p.proposal_id::text FROM analysis.face_proposals p JOIN analysis.faces f ON f.group_id = p.group_id
				WHERE p.state = 'open' AND f.sha256 IN (SELECT sha256 FROM new_rows)
				UNION SELECT 'proposal', p.proposal_id::text FROM analysis.face_proposals p JOIN analysis.faces f ON f.group_id = p.other_group_id
				WHERE p.state = 'open' AND f.sha256 IN (SELECT sha256 FROM new_rows);`,
		"faces": `IF TG_OP = 'DELETE' THEN
				INSERT INTO analysis.face_publish_queue (topic, key)
					SELECT 'person', person_id::text FROM old_rows WHERE person_id IS NOT NULL
					UNION SELECT 'group', group_id::text FROM old_rows WHERE group_id IS NOT NULL
					UNION SELECT 'media', m.media_id FROM old_rows o JOIN analysis.face_media m ON m.sha256 = o.sha256;
			ELSIF TG_OP = 'UPDATE' THEN
				INSERT INTO analysis.face_publish_queue (topic, key)
					SELECT 'person', v.p::text FROM new_rows n JOIN old_rows o USING (face_id), LATERAL (VALUES (n.person_id), (o.person_id)) v(p)
					WHERE v.p IS NOT NULL AND (n.reference, n.person_id, n.link_entity) IS DISTINCT FROM (o.reference, o.person_id, o.link_entity)
					UNION
					SELECT 'group', v.g::text FROM new_rows n JOIN old_rows o USING (face_id), LATERAL (VALUES (n.group_id), (o.group_id)) v(g)
					WHERE v.g IS NOT NULL AND n.group_id IS DISTINCT FROM o.group_id
					UNION
					SELECT 'media', m.media_id FROM new_rows n JOIN old_rows o USING (face_id) JOIN analysis.face_media m ON m.sha256 = n.sha256
					WHERE (n.group_id, n.person_id, n.match, n.match_score, n.link_entity, n.link_rejected, n.frame)
						IS DISTINCT FROM (o.group_id, o.person_id, o.match, o.match_score, o.link_entity, o.link_rejected, o.frame);
			END IF;`,
		// A media item's job: new for a file already checked, its own
		// details changed (an erasure's replacement account or owner), or
		// gone (an erased account's pictures).
		"media_jobs": `IF TG_OP = 'DELETE' THEN
				INSERT INTO analysis.face_publish_queue (topic, key)
					SELECT DISTINCT 'media', o.media_id FROM old_rows o WHERE EXISTS (SELECT 1 FROM analysis.face_media m WHERE m.media_id = o.media_id);
			ELSIF TG_OP = 'INSERT' THEN
				INSERT INTO analysis.face_publish_queue (topic, key)
					SELECT DISTINCT 'media', n.media_id FROM new_rows n WHERE EXISTS (SELECT 1 FROM analysis.face_media m WHERE m.media_id = n.media_id);
			ELSE
				INSERT INTO analysis.face_publish_queue (topic, key)
					SELECT DISTINCT 'media', n.media_id FROM new_rows n JOIN old_rows o USING (media_id)
					WHERE (n.source_id, n.owner_content_id, n.kind, n.role, n.ack_format) IS DISTINCT FROM (o.source_id, o.owner_content_id, o.kind, o.role, o.ack_format)
					  AND EXISTS (SELECT 1 FROM analysis.face_media m WHERE m.media_id = n.media_id);
			END IF;`,
	}
	var qs []facesPart
	for _, table := range []string{"persons", "face_proposals", "face_groups", "faces", "face_media", "media_jobs"} {
		fn := "face_publish_" + table
		text := `
			BEGIN
			` + fns[table] + `
			RETURN NULL;
			END `
		qs = append(qs, facesPart{func(n *facesNow) bool { return n.functions[fn] == text },
			`CREATE OR REPLACE FUNCTION analysis.` + fn + `() RETURNS trigger LANGUAGE plpgsql AS $$` + text + `$$`})
		events := []string{"INSERT", "UPDATE", "DELETE"}
		switch table {
		case "faces":
			// A new face has no person or group yet.
			events = events[1:]
		case "face_media":
			events = []string{"INSERT", "DELETE"}
		}
		for _, ev := range events {
			event, before, after := int16(16), "old_rows", "new_rows"
			switch ev {
			case "INSERT":
				event, before = 4, ""
			case "DELETE":
				event, after = 8, ""
			}
			var ref string
			if before != "" {
				ref = " OLD TABLE AS " + before
			}
			if after != "" {
				ref += " NEW TABLE AS " + after
			}
			name := "face_publish_" + strings.ToLower(ev)
			qs = append(qs, facesPart{func(n *facesNow) bool { return n.triggers[table+"."+name] == triggerKind(event, before, after, fn) },
				fmt.Sprintf(`CREATE OR REPLACE TRIGGER %s AFTER %s ON analysis.%s
				REFERENCING%s FOR EACH STATEMENT EXECUTE FUNCTION analysis.%s()`, name, ev, table, ref, fn)})
		}
	}
	return qs
}

// FacesChecked reports whether a file's faces were looked for already
// (whatever was found, or if the server couldn't read it).
func (s *Store) FacesChecked(ctx context.Context, sha256 string) (bool, error) {
	var ok bool
	err := s.DB.QueryRow(ctx, `SELECT EXISTS (SELECT 1 FROM analysis.face_files WHERE sha256 = $1)`, sha256).Scan(&ok)
	return ok, err
}

// FacesLinked reports whether a media item is linked to a file whose faces
// were looked for.
func (s *Store) FacesLinked(ctx context.Context, mediaID string) (bool, error) {
	var ok bool
	err := s.DB.QueryRow(ctx, `SELECT EXISTS (SELECT 1 FROM analysis.face_media WHERE media_id = $1)`, mediaID).Scan(&ok)
	return ok, err
}

// LinkFaceMedia links a media item to a file whose faces were looked for,
// unless it is the picture of an account erased meanwhile.
func (s *Store) LinkFaceMedia(ctx context.Context, sha256 string, j core.MediaJob) error {
	return pgx.BeginFunc(ctx, s.DB, func(tx pgx.Tx) error {
		if own, err := s.suppressClaimed(ctx, tx, &j); err != nil || own {
			return err
		}
		_, err := tx.Exec(ctx, linkFaceMediaSQL, sha256, j.MediaID, j.Platform, j.SourceID, j.OwnerContentID, j.Kind, mediaOwnerKind(j))
		return err
	})
}

const linkFaceMediaSQL = `INSERT INTO analysis.face_media (sha256, media_id, platform, source_id, owner_content_id, kind, owner_kind)
	VALUES ($1, $2, $3, nullif($4, ''), nullif($5, ''), $6, nullif($7, '')) ON CONFLICT (sha256, media_id) DO NOTHING`

// mediaOwnerKind is the entity kind of the item a media belongs to: as
// announced (MediaReady.owner_kind), else the owner ID's (platform:kind:id).
func mediaOwnerKind(j core.MediaJob) string {
	if j.OwnerKind != "" {
		return j.OwnerKind
	}
	return ownerKind(j.OwnerContentID)
}

// StoreFaces keeps a file's faces and links the media item to it, in one
// transaction. A file stored meanwhile by another worker (the same file
// under another media ID) keeps its faces: this one is only linked, and
// stored is false. The picture of an account erased meanwhile keeps none:
// its crops, in the bucket already, wait to be deleted.
func (s *Store) StoreFaces(ctx context.Context, f FaceFile, faces []StoredFace, j core.MediaJob) (stored bool, err error) {
	err = pgx.BeginFunc(ctx, s.DB, func(tx pgx.Tx) error {
		own, err := s.suppressClaimed(ctx, tx, &j)
		if err != nil {
			return err
		}
		if own {
			return dropCrops(ctx, tx, f.SHA256, faces)
		}
		tag, err := tx.Exec(ctx, `INSERT INTO analysis.face_files (sha256, status, detector, embedder, width, height, frames,
			found, kept, small, turned, over_limit, blurred, duplicate)
			VALUES ($1, $2, $3, $4, $5, $6, $7, $8, $9, $10, $11, $12, $13, $14) ON CONFLICT (sha256) DO NOTHING`,
			f.SHA256, f.Status, f.Detector, f.Embedder, f.Width, f.Height, f.Frames,
			f.Found, f.Kept, f.Small, f.Turned, f.OverLimit, f.Blurred, f.Duplicate)
		if err != nil {
			return err
		}
		stored = tag.RowsAffected() == 1
		if stored && len(faces) > 0 {
			b := &pgx.Batch{}
			for _, x := range faces {
				if len(x.Vector) != FaceDims {
					return fmt.Errorf("store: a face vector of %d values, want %d", len(x.Vector), FaceDims)
				}
				marks := make([]float32, 0, 10)
				for _, p := range x.Landmarks {
					marks = append(marks, p[0], p[1])
				}
				b.Queue(`INSERT INTO analysis.faces (sha256, frame_ms, idx, box, landmarks, score, yaw, roll, sharpness, quality,
					embedder, vector, crop_key, frame) VALUES ($1, $2, $3, $4, $5, $6, $7, $8, $9, $10, $11, $12::halfvec, $13, $14)`,
					f.SHA256, x.FrameMS, x.Index, x.Box[:], marks, x.Score, x.Yaw, x.Roll, x.Sharpness, x.Quality,
					x.Embedder, VectorLiteral(x.Vector), x.CropKey, x.Frame)
			}
			if err := tx.SendBatch(ctx, b).Close(); err != nil {
				return err
			}
		}
		_, err = tx.Exec(ctx, linkFaceMediaSQL, f.SHA256, j.MediaID, j.Platform, j.SourceID, j.OwnerContentID, j.Kind, mediaOwnerKind(j))
		return err
	})
	return stored, err
}

// dropCrops queues the crops of faces that aren't kept for deletion, unless
// another media item with the same file keeps them.
func dropCrops(ctx context.Context, tx pgx.Tx, sha256 string, faces []StoredFace) error {
	keys := make([]string, len(faces))
	for i, x := range faces {
		keys[i] = x.CropKey
	}
	_, err := tx.Exec(ctx, `INSERT INTO analysis.face_crop_deletes (crop_key) SELECT unnest($2::text[])
		WHERE NOT EXISTS (SELECT 1 FROM analysis.face_files WHERE sha256 = $1) ON CONFLICT (crop_key) DO NOTHING`, sha256, keys)
	return err
}

// FaceCropDeletes returns up to limit crop keys waiting to be deleted from
// the faces bucket, those tried least first.
func (s *Store) FaceCropDeletes(ctx context.Context, limit int) ([]string, error) {
	rows, err := s.DB.Query(ctx, `SELECT crop_key FROM analysis.face_crop_deletes ORDER BY tries, queued_at LIMIT $1`, limit)
	if err != nil {
		return nil, err
	}
	return pgx.CollectRows(rows, pgx.RowTo[string])
}

// FaceCropsDeleted forgets crop keys deleted from the bucket.
func (s *Store) FaceCropsDeleted(ctx context.Context, keys []string) error {
	_, err := s.DB.Exec(ctx, `DELETE FROM analysis.face_crop_deletes WHERE crop_key = ANY($1)`, keys)
	return err
}

// FaceCropDeleteFailed counts a failed delete: the key is tried again later.
func (s *Store) FaceCropDeleteFailed(ctx context.Context, key string) error {
	_, err := s.DB.Exec(ctx, `UPDATE analysis.face_crop_deletes SET tries = tries + 1 WHERE crop_key = $1`, key)
	return err
}

// eraseFaces unlinks the media an erasure covers (where, on
// analysis.face_media: source_id or owner_content_id) from their files. A
// file no other media carries any more goes with its faces; its crops wait
// in analysis.face_crop_deletes for the media role to delete them.
func eraseFaces(ctx context.Context, tx pgx.Tx, where string, arg any) (map[string]int64, error) {
	stats := map[string]int64{}
	rows, err := tx.Query(ctx, `DELETE FROM analysis.face_media WHERE `+where+` RETURNING sha256`, arg)
	if err != nil {
		return nil, fmt.Errorf("erase face links: %w", err)
	}
	shas, err := pgx.CollectRows(rows, pgx.RowTo[string])
	if err != nil {
		return nil, fmt.Errorf("erase face links: %w", err)
	}
	stats["face_links"] = int64(len(shas))
	if len(shas) == 0 {
		return stats, nil
	}
	// Files still carried by a media item that isn't erased stay.
	rows, err = tx.Query(ctx, `SELECT DISTINCT f.sha256 FROM unnest($1::text[]) AS f(sha256)
		WHERE NOT EXISTS (SELECT 1 FROM analysis.face_media m WHERE m.sha256 = f.sha256)`, shas)
	if err != nil {
		return nil, err
	}
	gone, err := pgx.CollectRows(rows, pgx.RowTo[string])
	if err != nil || len(gone) == 0 {
		return stats, err
	}
	var hasFaces bool
	if err := tx.QueryRow(ctx, `SELECT to_regclass('analysis.faces') IS NOT NULL`).Scan(&hasFaces); err != nil {
		return nil, err
	}
	var groups []int64
	if hasFaces {
		tag, err := tx.Exec(ctx, `INSERT INTO analysis.face_crop_deletes (crop_key)
			SELECT crop_key FROM analysis.faces WHERE sha256 = ANY($1) ON CONFLICT (crop_key) DO NOTHING`, gone)
		if err != nil {
			return nil, fmt.Errorf("erase face crops: %w", err)
		}
		stats["faces"] = tag.RowsAffected()
		// F3: their groups are recounted once they're gone, and
		// proposals about these faces go with them.
		var hasGroups bool
		if err := tx.QueryRow(ctx, `SELECT to_regclass('analysis.face_groups') IS NOT NULL`).Scan(&hasGroups); err != nil {
			return nil, err
		}
		if hasGroups {
			rows, err := tx.Query(ctx, `SELECT DISTINCT group_id FROM analysis.faces WHERE sha256 = ANY($1) AND group_id IS NOT NULL`, gone)
			if err != nil {
				return nil, err
			}
			if groups, err = pgx.CollectRows(rows, pgx.RowTo[int64]); err != nil {
				return nil, err
			}
			if _, err := tx.Exec(ctx, `DELETE FROM analysis.face_proposals
				WHERE face_id IN (SELECT face_id FROM analysis.faces WHERE sha256 = ANY($1))`, gone); err != nil {
				return nil, fmt.Errorf("erase face proposals: %w", err)
			}
		}
	}
	// Their faces go with them (ON DELETE CASCADE).
	tag, err := tx.Exec(ctx, `DELETE FROM analysis.face_files WHERE sha256 = ANY($1)`, gone)
	if err != nil {
		return nil, fmt.Errorf("erase face files: %w", err)
	}
	stats["face_files"] = tag.RowsAffected()
	if err := refreshFaceGroups(ctx, tx, groups); err != nil {
		return nil, err
	}
	stats["face_groups"] = int64(len(groups))
	return stats, nil
}

// FaceAvatarSlot counts one commenter's profile picture sent for its faces
// on now's day (the store's day), and reports whether it was within limit;
// over it, nothing is counted.
func (s *Store) FaceAvatarSlot(ctx context.Context, now time.Time, limit int) (bool, error) {
	if limit <= 0 {
		return false, nil
	}
	var n int
	err := s.DB.QueryRow(ctx, `INSERT INTO analysis.face_avatar_days AS d (day, checked) VALUES ($1::date, 1)
		ON CONFLICT (day) DO UPDATE SET checked = d.checked + 1 WHERE d.checked < $2
		RETURNING checked`, s.DayStart(now).Format(time.DateOnly), limit).Scan(&n)
	if errors.Is(err, pgx.ErrNoRows) {
		return false, nil
	}
	return err == nil, err
}

// FaceAvatarUnslot gives back a slot FaceAvatarSlot took, for a picture
// whose faces couldn't be looked for after all (it comes back later).
func (s *Store) FaceAvatarUnslot(ctx context.Context, now time.Time) error {
	_, err := s.DB.Exec(ctx, `UPDATE analysis.face_avatar_days SET checked = checked - 1 WHERE day = $1::date AND checked > 0`,
		s.DayStart(now).Format(time.DateOnly))
	return err
}
