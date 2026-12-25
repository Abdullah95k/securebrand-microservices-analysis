package store

import (
	"bytes"
	"context"
	"crypto/sha256"
	"fmt"
	"regexp"
	"strconv"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"
	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/types/known/timestamppb"

	analysisv1 "github.com/abdullah95k/securebrand-contracts/gen/go/securebrand/analysis/v1"

	"github.com/abdullah95k/securebrand-microservices-analysis/internal/topics"
)

// The face topics' names in analysis.face_publish_queue, in the order the
// publish job sends them: a person before the groups, proposals and media
// that name it.
const (
	facePubPerson   = "person"
	facePubGroup    = "group"
	facePubProposal = "proposal"
	facePubMedia    = "media"
)

var facePubOrder = []string{facePubPerson, facePubGroup, facePubProposal, facePubMedia}

// facePubTopics are the topics (contracts v1.9.0) and their keys' form.
var facePubTopics = map[string]struct {
	topic, prefix string
	msg           proto.Message
}{
	facePubPerson:   {topics.AnalysisPersons, "person:", &analysisv1.Person{}},
	facePubGroup:    {topics.AnalysisFaceGroups, "fg:", &analysisv1.FaceGroup{}},
	facePubProposal: {topics.AnalysisFaceProposals, "prop:", &analysisv1.FaceProposal{}},
	facePubMedia:    {topics.AnalysisMediaFaces, "", &analysisv1.MediaFaces{}},
}

// FacePublishStats is what one round of the publish job did.
type FacePublishStats struct {
	Read       int            // queued changes read (a key may be queued many times)
	Keys       int            // distinct keys among them
	Records    map[string]int // records written, by topic name (person, group, proposal, media)
	Tombstones int            // keys whose row is gone (an erased person, its proposals; an erased account's pictures)
	Repeated   int            // tombstones sent a second time (tombstoneAgain)
	Unchanged  int            // keys whose record is as last sent
	// Held back: proposals naming a face not yet in a published media
	// item; media items with a face not yet matched.
	Waiting int
}

// tombstoneAgain is when a tombstone goes out a second time. Kafka's
// compaction leaves the newest file of a partition alone, and a new file
// starts only with a record written segment.ms (an hour on these topics)
// after the file's first: until then the record before the tombstone stays
// readable. The second tombstone is that later record, whatever else the
// topic carries.
const tombstoneAgain = 90 * time.Minute

// PublishFaces reads up to limit queued keys (oldest first) and writes
// each one's record as it now stands to the outbox, at its next version,
// unless it is the same as the last one sent; a key whose row is gone
// gets a tombstone, if it was ever sent, and the same tombstone again
// after tombstoneAgain (kept in the table, so a restart doesn't lose it),
// unless the key has a record again by then. One pod at a time (an advisory
// lock): another round meanwhile finds nothing to do.
func (s *Store) PublishFaces(ctx context.Context, limit int) (FacePublishStats, error) {
	st := FacePublishStats{Records: map[string]int{}}
	err := pgx.BeginFunc(ctx, s.DB, func(tx pgx.Tx) error {
		var ok bool
		if err := tx.QueryRow(ctx, `SELECT pg_try_advisory_xact_lock(hashtext('analysis.face_publish'))`).Scan(&ok); err != nil || !ok {
			return err
		}
		waits, err := erasureWaits(ctx, tx, waitFace)
		if err != nil {
			return err
		}
		rows, err := tx.Query(ctx, `DELETE FROM analysis.face_publish_queue WHERE id IN (
				SELECT id FROM analysis.face_publish_queue ORDER BY id LIMIT $1)
			RETURNING topic, key`, limit)
		if err != nil {
			return err
		}
		keys := map[string][]string{}
		seen := map[string]bool{}
		for rows.Next() {
			var topic, key string
			if err := rows.Scan(&topic, &key); err != nil {
				rows.Close()
				return err
			}
			st.Read++
			if seen[topic+" "+key] {
				continue
			}
			seen[topic+" "+key] = true
			keys[topic] = append(keys[topic], key)
		}
		rows.Close()
		if err := rows.Err(); err != nil {
			return err
		}
		now := time.Now().UTC()
		var settled []int64 // the erasures' waits for records that need no more
		for _, topic := range facePubOrder {
			ks := keys[topic]
			if len(ks) == 0 {
				continue
			}
			st.Keys += len(ks)
			recs, held, err := faceRecords(ctx, tx, topic, ks, s.FBResults)
			if err != nil {
				return fmt.Errorf("%s records: %w", topic, err)
			}
			back, err := sendFaceRecords(ctx, tx, topic, ks, recs, held, now, &st)
			if err != nil {
				return err
			}
			for _, k := range ks {
				if !back[k] { // what is out there is up to date
					settled = append(settled, waits[topic+":"+k]...)
				}
			}
		}
		if st.Repeated, err = repeatTombstones(ctx, tx, now, limit); err != nil {
			return err
		}
		return settleWaits(ctx, tx, settled)
	})
	return st, err
}

// repeatTombstones sends up to limit tombstones that are due a second
// time, the longest due first.
func repeatTombstones(ctx context.Context, tx pgx.Tx, now time.Time, limit int) (int, error) {
	rows, err := tx.Query(ctx, `UPDATE analysis.face_published SET again_at = NULL WHERE (topic, key) IN (
			SELECT topic, key FROM analysis.face_published WHERE again_at <= $1 ORDER BY again_at LIMIT $2)
		RETURNING topic, key`, now, limit)
	if err != nil {
		return 0, err
	}
	due, err := pgx.CollectRows(rows, pgx.RowToStructByPos[struct{ Topic, Key string }])
	if err != nil {
		return 0, err
	}
	out := make([]outboxRow, len(due))
	for i, d := range due {
		out[i] = faceTombstone(d.Topic, d.Key)
	}
	return len(due), outboxRows(ctx, tx, out)
}

// faceTombstone is a key's tombstone.
func faceTombstone(topic, key string) outboxRow {
	t := facePubTopics[topic]
	return outboxRow{topic: t.topic, key: t.prefix + key, typ: string(proto.MessageName(t.msg))}
}

// facePubKey is the key a queued key's record goes out under: a file of
// fbs's own is queued under its bare UUID.
func facePubKey(topic, key string) string {
	if topic == facePubMedia {
		return publishedID(key)
	}
	return key
}

// faceRecords builds the records of one topic's keys, and says which are
// held back.
func faceRecords(ctx context.Context, tx pgx.Tx, topic string, keys []string, fbs bool) (map[string]proto.Message, map[string]bool, error) {
	if topic == facePubMedia {
		return mediaRecords(ctx, tx, keys, fbs)
	}
	var ids []int64
	for _, k := range keys {
		if id, err := strconv.ParseInt(k, 10, 64); err == nil {
			ids = append(ids, id)
		}
	}
	var recs map[int64]proto.Message
	var held map[int64]bool
	var err error
	switch topic {
	case facePubPerson:
		recs, err = personRecords(ctx, tx, ids)
	case facePubGroup:
		recs, err = groupRecords(ctx, tx, ids)
	case facePubProposal:
		recs, held, err = proposalRecords(ctx, tx, ids)
	}
	out, hold := map[string]proto.Message{}, map[string]bool{}
	for id, m := range recs {
		out[strconv.FormatInt(id, 10)] = m
	}
	for id, h := range held {
		hold[strconv.FormatInt(id, 10)] = h
	}
	return out, hold, err
}

// FacePublishBacklog is how many keys wait in the publish queue.
func (s *Store) FacePublishBacklog(ctx context.Context) (int64, error) {
	var n int64
	err := s.DB.QueryRow(ctx, `SELECT count(*) FROM analysis.face_publish_queue`).Scan(&n)
	return n, err
}

// facePublishedRow is what a key last went out as (analysis.face_published).
type facePublishedRow struct {
	version int
	hash    []byte     // nil: a tombstone, or never sent
	again   *time.Time // when its tombstone goes a second time
	sent    bool
	changed bool // in this round
}

// sendFaceRecords writes one topic's records (nil: the key's row is gone)
// to the outbox, in the order of ids, each if it changed since it was last
// sent, and says which it held back. A held record (a proposal readers can't
// judge yet) that was never sent stays back: a new media item of its faces'
// files queues it again. A media item with a face not yet matched stays as
// last sent (if at all): the matcher's update queues it again.
//
// The database is asked once for all the keys, not for each: a round has up
// to a thousand, and asking for each took a busy server longer than new
// pictures take to come (25 Dec).
func sendFaceRecords(ctx context.Context, tx pgx.Tx, topic string, ids []string, recs map[string]proto.Message, held map[string]bool,
	now time.Time, st *FacePublishStats) (map[string]bool, error) {
	t := facePubTopics[topic]
	last, err := facePublishedRows(ctx, tx, topic, ids)
	if err != nil {
		return nil, err
	}
	var out []outboxRow
	back := map[string]bool{}
	for _, id := range ids {
		key, msg := facePubKey(topic, id), recs[id]
		l := last[key]
		if l == nil {
			l = &facePublishedRow{}
			last[key] = l
		}
		if held[id] && (!l.sent || topic == facePubMedia) {
			st.Waiting++
			back[id] = true
			continue
		}
		if msg == nil {
			if l.hash == nil {
				continue
			}
			again := now.Add(tombstoneAgain)
			out = append(out, faceTombstone(topic, key))
			l.version, l.hash, l.again, l.changed = l.version+1, nil, &again, true
			st.Tombstones++
			continue
		}
		b, err := proto.MarshalOptions{Deterministic: true}.Marshal(msg)
		if err != nil {
			return nil, err
		}
		sum := sha256.Sum256(b)
		if bytes.Equal(l.hash, sum[:]) {
			st.Unchanged++
			continue
		}
		l.version, l.hash, l.again, l.sent, l.changed = nextVersion(l.version, now), sum[:], nil, true, true
		stampFaceRecord(msg, t.prefix+key, l.version, now)
		if b, err = proto.Marshal(msg); err != nil {
			return nil, err
		}
		out = append(out, outboxRow{topic: t.topic, key: t.prefix + key, typ: string(proto.MessageName(msg)), payload: b})
		st.Records[topic]++
	}
	if err := outboxRows(ctx, tx, out); err != nil {
		return nil, err
	}
	return back, keepFacePublished(ctx, tx, topic, last, now)
}

// facePublishedRows reads what the keys of ids last went out as, by key.
func facePublishedRows(ctx context.Context, tx pgx.Tx, topic string, ids []string) (map[string]*facePublishedRow, error) {
	keys := make([]string, len(ids))
	for i, id := range ids {
		keys[i] = facePubKey(topic, id)
	}
	rows, err := tx.Query(ctx, `SELECT key, version, hash FROM analysis.face_published WHERE topic = $1 AND key = ANY($2)
		ORDER BY key FOR UPDATE`, topic, keys)
	if err != nil {
		return nil, err
	}
	out := map[string]*facePublishedRow{}
	var key string
	var version int
	var hash []byte
	_, err = pgx.ForEachRow(rows, []any{&key, &version, &hash}, func() error {
		out[key] = &facePublishedRow{version: version, hash: bytes.Clone(hash), sent: true}
		return nil
	})
	return out, err
}

// keepFacePublished keeps what the keys changed in this round went out as.
func keepFacePublished(ctx context.Context, tx pgx.Tx, topic string, rows map[string]*facePublishedRow, now time.Time) error {
	var keys []string
	var versions []int
	var hashes [][]byte
	var again []*time.Time
	for key, r := range rows {
		if r.changed {
			keys, versions, hashes, again = append(keys, key), append(versions, r.version), append(hashes, r.hash), append(again, r.again)
		}
	}
	if len(keys) == 0 {
		return nil
	}
	_, err := tx.Exec(ctx, `INSERT INTO analysis.face_published (topic, key, version, hash, published_at, again_at)
		SELECT $1, x.key, x.version, x.hash, $5, x.again FROM unnest($2::text[], $3::int[], $4::bytea[], $6::timestamptz[]) x(key, version, hash, again)
		ON CONFLICT (topic, key) DO UPDATE SET version = EXCLUDED.version, hash = EXCLUDED.hash, published_at = EXCLUDED.published_at,
			again_at = EXCLUDED.again_at`, topic, keys, versions, hashes, now, again)
	return err
}

// stampFaceRecord sets what the hash leaves out: the event ID ("<key>:<
// version>"), the version, and the provenance (when it went out).
func stampFaceRecord(msg proto.Message, key string, version int, now time.Time) {
	ev := fmt.Sprintf("%s:%d", key, version)
	v := uint32(version) // #nosec G115 -- a count of changes
	prov := &analysisv1.Provenance{Producer: Producer, ProducerVersion: ProducerVersion, AnalyzedAt: timestamppb.New(now),
		Purpose: "current", AnalysisVersion: v}
	switch m := msg.(type) {
	case *analysisv1.Person:
		m.EventId, m.Version, m.Provenance = ev, v, prov
	case *analysisv1.FaceGroup:
		m.EventId, m.Version, m.Provenance = ev, v, prov
	case *analysisv1.FaceProposal:
		m.EventId, m.Version, m.Provenance = ev, v, prov
	case *analysisv1.MediaFaces:
		m.EventId, m.Version, m.Provenance = ev, v, prov
	}
}

func ts(t *time.Time) *timestamppb.Timestamp {
	if t == nil {
		return nil
	}
	return timestamppb.New(*t)
}

func idStr(prefix string, id *int64) string {
	if id == nil || *id == 0 {
		return ""
	}
	return prefix + strconv.FormatInt(*id, 10)
}

// withdrawnName stands in the record of a person whose naming was undone, in
// place of the name: the contract's check wants one that isn't empty.
const withdrawnName = "withdrawn"

// personRecords builds the persons' records. defined_by_entity_id is the
// entity whose user defined the person, while none of its links is
// confirmed by our team.
func personRecords(ctx context.Context, tx pgx.Tx, ids []int64) (map[int64]proto.Message, error) {
	rows, err := tx.Query(ctx, `SELECT p.person_id, p.name, coalesce(p.entity_id, ''), p.created_at, p.withdrawn_at,
			coalesce(p.person_ref::text, ''), p.merged_into,
			CASE WHEN EXISTS (SELECT 1 FROM analysis.faces f WHERE f.person_id = p.person_id AND f.link_entity IS NULL)
				OR EXISTS (SELECT 1 FROM analysis.face_groups g WHERE g.person_id = p.person_id AND g.state = 'linked' AND g.link_entity IS NULL)
				THEN '' ELSE coalesce(p.defined_entity, '') END,
			(SELECT count(*) FROM analysis.faces f WHERE f.person_id = p.person_id AND f.reference),
			(SELECT count(*) FROM analysis.face_groups g WHERE g.person_id = p.person_id AND g.state = 'linked')
		FROM analysis.persons p WHERE p.person_id = ANY($1)`, ids)
	if err != nil {
		return nil, err
	}
	out := map[int64]proto.Message{}
	for rows.Next() {
		var id, refs, groups int64
		var name, entity, defined string
		var created time.Time
		var withdrawn *time.Time
		var ref string
		var merged *int64
		if err := rows.Scan(&id, &name, &entity, &created, &withdrawn, &ref, &merged, &defined, &refs, &groups); err != nil {
			rows.Close()
			return nil, err
		}
		into := "" // a merged person is withdrawn; undone, both clear
		if withdrawn != nil {
			into = idStr("person:", merged)
			if merged == nil {
				// A naming that was taken back: the name leaves the topic
				// (the master, 25 Dec). It stays here, for the undo to be
				// undone; the record carries it again then.
				name = withdrawnName
			}
		}
		out[id] = &analysisv1.Person{PersonId: idStr("person:", &id), Name: name, EntityId: entity,
			ReferenceFaces: uint32(refs), Groups: uint32(groups), // #nosec G115 -- counts
			CreatedAt: timestamppb.New(created), WithdrawnAt: ts(withdrawn), DefinedByEntityId: defined,
			// Contracts v1.11.0: the portal's reference for the person, and
			// the person a merged one went into (with withdrawn_at).
			PersonRef: ref, MergedInto: into}
	}
	rows.Close()
	return out, rows.Err()
}

var faceGroupStates = map[string]analysisv1.FaceGroupState{
	"open":      analysisv1.FaceGroupState_FACE_GROUP_STATE_OPEN,
	"linked":    analysisv1.FaceGroupState_FACE_GROUP_STATE_LINKED,
	"merged":    analysisv1.FaceGroupState_FACE_GROUP_STATE_MERGED,
	"not_faces": analysisv1.FaceGroupState_FACE_GROUP_STATE_NOT_FACES,
}

// linkReview is the contract's state of a link: none without a person;
// confirmed when our team made or confirmed it; else pending, or rejected
// by our team.
func linkReview(person *int64, entity *string, rejected bool) (string, analysisv1.LinkReview) {
	switch {
	case person == nil:
		return "", analysisv1.LinkReview_LINK_REVIEW_UNSPECIFIED
	case entity == nil:
		return "", analysisv1.LinkReview_LINK_REVIEW_CONFIRMED
	case rejected:
		return *entity, analysisv1.LinkReview_LINK_REVIEW_REJECTED
	}
	return *entity, analysisv1.LinkReview_LINK_REVIEW_PENDING
}

// facePublished: a media item (its job j, its link m to its file) is on
// analysis.media_faces.v1: announced through the contract, or a file of
// fbs's own that went out (analysis.media.facebook_results).
const facePublished = `(j.ack_format = 'contract' OR m.fb_result = 'sent')`

// faceInPublishedMedia: the face is in a published media item, so a reader
// finds it on analysis.media_faces.v1.
const faceInPublishedMedia = `EXISTS (SELECT 1 FROM analysis.face_media m JOIN analysis.media_jobs j ON j.media_id = m.media_id
	WHERE m.sha256 = f.sha256 AND ` + facePublished + `)`

// groupRecords builds the groups' records. Their media and cover count
// only the media published on analysis.media_faces.v1 (facePublished): the cover is the group's best face among them.
func groupRecords(ctx context.Context, tx pgx.Tx, ids []int64) (map[int64]proto.Message, error) {
	rows, err := tx.Query(ctx, `SELECT g.group_id, g.state, g.person_id, g.merged_into, g.faces, g.first_seen_at, g.last_seen_at,
			g.link_entity, g.link_rejected,
			(SELECT count(DISTINCT j.media_id) FROM analysis.faces f JOIN analysis.face_media m ON m.sha256 = f.sha256
				JOIN analysis.media_jobs j ON j.media_id = m.media_id AND `+facePublished+` WHERE f.group_id = g.group_id),
			(SELECT f.face_id FROM analysis.faces f WHERE f.group_id = g.group_id AND `+faceInPublishedMedia+`
				ORDER BY f.face_id = g.cover_face_id DESC, f.quality DESC, f.face_id LIMIT 1)
		FROM analysis.face_groups g WHERE g.group_id = ANY($1)`, ids)
	if err != nil {
		return nil, err
	}
	out := map[int64]proto.Message{}
	for rows.Next() {
		var id, faces, media int64
		var state string
		var person, merged, cover *int64
		var first, last time.Time
		var entity *string
		var rejected bool
		if err := rows.Scan(&id, &state, &person, &merged, &faces, &first, &last, &entity, &rejected, &media, &cover); err != nil {
			rows.Close()
			return nil, err
		}
		le, review := linkReview(person, entity, rejected)
		out[id] = &analysisv1.FaceGroup{GroupId: idStr("fg:", &id), Number: uint64(id), State: faceGroupStates[state], // #nosec G115 -- an identity
			PersonId: idStr("person:", person), MergedInto: idStr("fg:", merged),
			Faces: uint32(faces), Media: uint32(media), // #nosec G115 -- counts
			CoverFaceId: idStr("face:", cover), FirstSeenAt: timestamppb.New(first), LastSeenAt: timestamppb.New(last),
			LinkEntityId: le, LinkReview: review}
	}
	rows.Close()
	return out, rows.Err()
}

var (
	faceProposalKinds = map[string]analysisv1.FaceProposalKind{
		"merge":          analysisv1.FaceProposalKind_FACE_PROPOSAL_KIND_MERGE,
		"possible_match": analysisv1.FaceProposalKind_FACE_PROPOSAL_KIND_POSSIBLE_MATCH,
		"seed":           analysisv1.FaceProposalKind_FACE_PROPOSAL_KIND_SEED,
		faceConfirmLink:  analysisv1.FaceProposalKind_FACE_PROPOSAL_KIND_CONFIRM_LINK,
	}
	faceProposalStates = map[string]analysisv1.FaceProposalState{
		"open":     analysisv1.FaceProposalState_FACE_PROPOSAL_STATE_OPEN,
		"accepted": analysisv1.FaceProposalState_FACE_PROPOSAL_STATE_ACCEPTED,
		"rejected": analysisv1.FaceProposalState_FACE_PROPOSAL_STATE_REJECTED,
		"stale":    analysisv1.FaceProposalState_FACE_PROPOSAL_STATE_STALE,
	}
	uuidRE = regexp.MustCompile(`^[0-9a-f]{8}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{12}$`)
)

// contractAccount is an account in the contract's form: fbs's pages
// ("fb:page:<id>") are the contract's "fb:account:<id>".
func contractAccount(id string) string {
	if rest, ok := strings.CutPrefix(id, "fb:page:"); ok {
		return "fb:account:" + rest
	}
	return id
}

// proposalRecords builds the proposals' records.
//   - merge: group_id goes into into_group_id when accepted (the smaller
//     group into the larger; of two the same size, the later into the
//     earlier, as accepting does);
//   - confirm_link: link_entity_id is the entity whose user made the link
//     (kept on the proposal; before F4, the link's own);
//   - seed: account_id is the account whose pictures it seeds from (kept on
//     the proposal; before F4, the face's media's account);
//   - decided_at only once accepted or rejected (a stale proposal has
//     none), and decided_by_action_id when the action that decided it came
//     from the portal (a UUID; the CLI's actions have none).
//
// held: the proposals readers can't judge yet (the master, 20 Dec): its
// face, or a face of its groups, isn't in a media item announced through
// the contract. They wait off the topic until they can be judged; one that
// is decided or goes stale first never needs sending.
func proposalRecords(ctx context.Context, tx pgx.Tx, ids []int64) (map[int64]proto.Message, map[int64]bool, error) {
	rows, err := tx.Query(ctx, `SELECT p.proposal_id, p.kind, p.state, p.group_id, p.other_group_id, p.face_id, p.person_id, p.score,
			p.created_at, p.decided_at,
			coalesce(g.faces, 0), coalesce(o.faces, 0),
			CASE WHEN p.kind = $2 THEN coalesce(p.link_entity, g.link_entity,
				(SELECT min(f.link_entity) FROM analysis.faces f WHERE f.face_id = p.face_id
					OR f.group_id = p.group_id AND f.person_id = p.person_id), '') ELSE '' END,
			CASE WHEN p.kind = 'seed' THEN coalesce(p.account_id,
				(SELECT min(m.source_id) FROM analysis.faces f JOIN analysis.face_media m ON m.sha256 = f.sha256 WHERE f.face_id = p.face_id), '')
				ELSE '' END,
			coalesce((SELECT a.action_id FROM analysis.face_actions a WHERE a.kind IN ('accept', 'reject') AND a.undone_by IS NULL
				AND a.targets->>'proposal' = p.proposal_id::text ORDER BY a.created_at DESC LIMIT 1), ''),
			CASE WHEN p.face_id IS NOT NULL THEN EXISTS (SELECT 1 FROM analysis.faces f WHERE f.face_id = p.face_id AND `+faceInPublishedMedia+`)
				ELSE EXISTS (SELECT 1 FROM analysis.faces f WHERE f.group_id IN (p.group_id, p.other_group_id))
					AND NOT EXISTS (SELECT 1 FROM analysis.faces f WHERE f.group_id IN (p.group_id, p.other_group_id)
						AND NOT `+faceInPublishedMedia+`) END
		FROM analysis.face_proposals p
			LEFT JOIN analysis.face_groups g ON g.group_id = p.group_id
			LEFT JOIN analysis.face_groups o ON o.group_id = p.other_group_id
		WHERE p.proposal_id = ANY($1)`, ids, faceConfirmLink)
	if err != nil {
		return nil, nil, err
	}
	out := map[int64]proto.Message{}
	held := map[int64]bool{}
	for rows.Next() {
		var id, gf, of int64
		var kind, state, entity, account, action string
		var visible bool
		var group, other, face, person *int64
		var score float32
		var created time.Time
		var decided *time.Time
		if err := rows.Scan(&id, &kind, &state, &group, &other, &face, &person, &score, &created, &decided,
			&gf, &of, &entity, &account, &action, &visible); err != nil {
			rows.Close()
			return nil, nil, err
		}
		held[id] = !visible
		m := &analysisv1.FaceProposal{ProposalId: idStr("prop:", &id), Kind: faceProposalKinds[kind], State: faceProposalStates[state],
			FaceId: idStr("face:", face), PersonId: idStr("person:", person), Score: min(max(score, 0), 1),
			LinkEntityId: entity, AccountId: contractAccount(account), CreatedAt: timestamppb.New(created)}
		if kind == "merge" {
			from, into := other, group
			if gf < of {
				from, into = group, other
			}
			m.GroupId, m.IntoGroupId = idStr("fg:", from), idStr("fg:", into)
		} else {
			m.GroupId = idStr("fg:", group)
		}
		if state == "accepted" || state == "rejected" {
			m.DecidedAt = ts(decided)
			if uuidRE.MatchString(action) {
				m.DecidedByActionId = action
			}
		}
		out[id] = m
	}
	rows.Close()
	return out, held, rows.Err()
}
