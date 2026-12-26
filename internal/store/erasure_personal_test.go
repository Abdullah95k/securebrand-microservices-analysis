package store

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"

	"github.com/abdullah95k/securebrand-contracts/conformance"
	analysisv1 "github.com/abdullah95k/securebrand-contracts/gen/go/securebrand/analysis/v1"

	"github.com/abdullah95k/securebrand-microservices-analysis/internal/config"
	"github.com/abdullah95k/securebrand-microservices-analysis/internal/core"
	"github.com/abdullah95k/securebrand-microservices-analysis/internal/testenv"
	"github.com/abdullah95k/securebrand-microservices-analysis/internal/topics"
)

const (
	erSubject = "tt:account:111"
	erRep     = "tt:account:erased:r1"
	erPage    = "tt:account:222"
	erOther   = "tt:account:333"
)

func erItem(id, kind, source, author string, at time.Time, accounts ...core.Account) *core.Item {
	it := &core.Item{ContentID: id, Platform: "tiktok", Kind: kind, SourceID: source, SourceName: "name of " + source,
		AuthorID: author, AuthorKey: []byte(author), AuthorIsSource: author == source, CreatedAt: at, ObservedAt: at,
		Text: "نص عن اسياسيل " + id, Status: core.StatusVisible, Version: 1, Accounts: accounts}
	if kind != core.KindPost {
		it.ThreadID, it.ParentID = "tt:post:1", "tt:post:1"
	}
	return it
}

// TestErasePersonalAccount: a lifecycle request waits in record mode;
// applied, the account's profile, flags, candidates and pictures (with
// their analysis and faces) go, and its posts, comments, media and their
// analysis stay under the replacement ID. Later records naming it are
// stored under the replacement, its pictures and profile not at all.
// Applying again changes nothing, and finds rows a restore brought back.
func TestErasePersonalAccount(t *testing.T) {
	s := facesStore(t)
	testenv.VersionsFromOne(t, s.DB)
	s.ErasureKey = []byte(strings.Repeat("k", 32))
	ctx := context.Background()
	at := time.Now().UTC().Add(-2 * time.Hour)
	subj := core.Account{ID: erSubject, Platform: "tiktok", Handle: "subject", DisplayName: "The Subject"}
	own := erItem("tt:post:1", core.KindPost, erSubject, erSubject, at, subj)
	byS := erItem("tt:comment:1", core.KindComment, erPage, erSubject, at, subj, core.Account{ID: erPage, Platform: "tiktok", DisplayName: "Page"})
	onS := erItem("tt:comment:2", core.KindComment, erSubject, erOther, at, core.Account{ID: erOther, Platform: "tiktok", Handle: "other"}, subj)
	items := []*core.Item{own, byS, onS}
	if _, err := s.Ingest(ctx, items, plan); err != nil {
		t.Fatal(err)
	}
	for _, it := range items {
		loaded := *it
		loaded.Accounts = nil
		if _, err := s.WriteResults(ctx, []ItemResult{{Item: loaded, Route: core.RouteComment, InputHash: loaded.InputHash(),
			Result: core.Result{Sentiment: "neutral", Entities: []core.Entity{{ID: "asiacell", Name: "Asiacell", Type: "brand", Sentiment: "neutral"}}},
			Prov:   core.Provenance{Provider: "p", Model: "m", AnalyzedAt: time.Now()}}}, RequestOutcome{}); err != nil {
			t.Fatal(err)
		}
	}
	// Its profile picture (with a face and a logo), and a photo in its post.
	pic := core.MediaJob{MediaID: "tt:media:pp", OwnerContentID: erSubject, Platform: "tiktok", SourceID: erSubject, Kind: "image",
		Role: "profile_picture", Bucket: "b", Key: "pp", AckFormat: core.AckContract}
	photo := core.MediaJob{MediaID: "tt:media:ph", OwnerContentID: own.ContentID, Platform: "tiktok", SourceID: erSubject, Kind: "image",
		Role: "content", Bucket: "b", Key: "ph", AckFormat: core.AckContract}
	if _, err := s.InsertMediaJobs(ctx, []*core.MediaJob{&pic, &photo}, ContractConsumer); err != nil {
		t.Fatal(err)
	}
	// A photo in its comment on a page, and one in someone else's comment on
	// its post: fbs's own, so nothing is published for them.
	mine := core.MediaJob{MediaID: "m-mine", OwnerContentID: byS.ContentID, Platform: "tiktok", SourceID: erPage, Kind: "comment_photo", AckFormat: "fb"}
	theirs := core.MediaJob{MediaID: "m-theirs", OwnerContentID: onS.ContentID, Platform: "tiktok", SourceID: erSubject, Kind: "comment_photo", AckFormat: "fb"}
	for _, j := range []core.MediaJob{pic, photo, mine, theirs} {
		if err := s.FinishMedia(ctx, MediaResult{Job: j, OwnerTime: at, Consumer: ContractConsumer,
			Result: core.MediaResult{Description: "صورة", Logos: []core.Logo{{ID: "asiacell", Name: "Asiacell", Confidence: 0.9}},
				QRCodes: []core.QRCode{{Kind: core.QRPhone, Phone: "+9647701234567"}}},
			Prov: core.Provenance{Provider: "p", Model: "m", Route: core.RouteImage, AnalyzedAt: time.Now()}}); err != nil {
			t.Fatal(err)
		}
	}
	shas := map[string]string{}
	for i, j := range []core.MediaJob{pic, photo} {
		sha := fmt.Sprintf("%064x", 1000+i)
		shas[j.MediaID] = sha
		f := FaceFile{SHA256: sha, Status: FacesChecked, Detector: "yunet-2023mar", Embedder: "sface-2021dec", Width: 100, Height: 100,
			Frames: 1, Found: 1, Kept: 1}
		face := StoredFace{Box: [4]float32{1, 2, 3, 4}, Score: 0.9, Quality: 0.6, Embedder: "sface-2021dec", Vector: personFace(5, i),
			CropKey: sha + "/0.jpg"}
		if _, err := s.StoreFaces(ctx, f, []StoredFace{face}, j); err != nil {
			t.Fatal(err)
		}
	}
	// Its author flags, a candidate, a profile, a person seeded from it, and
	// a held comment that mentions it.
	if _, err := s.DB.Exec(ctx, `INSERT INTO analysis.authors (platform, author_key, level) VALUES ('tiktok', $1, 'bot')`, []byte(erSubject)); err != nil {
		t.Fatal(err)
	}
	if _, err := s.UpsertCandidates(ctx, []core.Candidate{{Key: "tt|" + erSubject, TargetPlatform: "tt", AccountID: erSubject, Handle: "subject",
		EventID: "e1", Record: []byte("r")}}); err != nil {
		t.Fatal(err)
	}
	// Its flag and its score, waiting to be published.
	for topic, key := range map[string]string{topics.AnalysisAuthor: erSubject, topics.AnalysisCandidateScore: "tt|" + erSubject} {
		if _, err := s.DB.Exec(ctx, `INSERT INTO analysis.outbox (topic, key, type, payload) VALUES ($1, $2, 'x', '\x01')`, topic, key); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := s.UpsertAccountProfiles(ctx, []core.AccountProfile{{Account: subj, Bio: "my phone 0770", Version: 2}}); err != nil {
		t.Fatal(err)
	}
	if _, err := s.DB.Exec(ctx, `INSERT INTO analysis.persons (person_id, name, account_id) VALUES (7, 'Seeded', $1)`, erSubject); err != nil {
		t.Fatal(err)
	}
	held := erItem("tt:comment:9", core.KindComment, erPage, erOther, at, core.Account{ID: erOther}, subj)
	rec, _ := json.Marshal(held)
	if _, err := s.DB.Exec(ctx, `INSERT INTO analysis.comment_holds (content_id, created_at, platform, post_id, source_id, author_key, observed_at, item)
		VALUES ($1, $2, 'tiktok', 'tt:post:1', $3, $4, $2, $5)`, held.ContentID, at, erPage, []byte(erOther), rec); err != nil {
		t.Fatal(err)
	}

	// Their faces matched, both media items go out on
	// analysis.media_faces.v1 (F4).
	if _, err := s.MatchFaces(ctx, testMatch, 100); err != nil {
		t.Fatal(err)
	}
	ps := takeMediaPubs(t, s)
	if lastPub(ps, topics.AnalysisMediaFaces, "tt:media:pp") == nil || lastPub(ps, topics.AnalysisMediaFaces, "tt:media:ph") == nil {
		t.Fatalf("media faces before the erasure: %+v", ps)
	}

	// Where it is from (D-101): stated, decided and published.
	upsertRecords(t, s, core.LocationRecord{AccountID: erSubject, Version: 1, Observations: basra})
	decide(t, s)
	if st, _ := takeLocations(t, s, false); st.Records != 1 {
		t.Fatalf("location before the erasure: %+v", st)
	}

	// Who comments on whose posts (D-101 L5a): it and another account on
	// the page's posts.
	if err := pgx.BeginFunc(ctx, s.DB, func(tx pgx.Tx) error {
		if _, _, err := insertAudienceEdges(ctx, tx, []audienceEdge{{key: 1, day: "2026-12-20", owner: erPage, commenter: erSubject, lang: 1},
			{key: 2, day: "2026-12-20", owner: erPage, commenter: erOther, lang: -1}}); err != nil {
			return err
		}
		// Its comments' labels rolled into a month (D-101 L2b), and the
		// other account's.
		_, err := tx.Exec(ctx, `INSERT INTO analysis.audience_languages_monthly (commenter, month, lang, comments)
			SELECT num, '2026-10-01', 1, 3 FROM analysis.account_numbers WHERE account_id IN ($1, $2)`, erSubject, erOther)
		return err
	}); err != nil {
		t.Fatal(err)
	}

	// Record mode keeps the request and changes nothing.
	e := core.PersonalErasure{EventID: "ev1", RequestID: "req1", Subject: core.ErasureAccount, Platform: "tt", SubjectID: erSubject,
		ReplacementID: erRep, OrderRef: "D-098/1"}
	s.ErasureMode = config.ErasureRecord
	if st, err := s.ErasePersonal(ctx, e, ContractConsumer); err != nil || st["recorded"] != 1 {
		t.Fatalf("record: %v %v", st, err)
	}
	if n, _ := s.PendingErasures(ctx); n != 1 {
		t.Fatalf("%d pending, want 1", n)
	}
	if n := count(t, s, `SELECT count(*) FROM analysis.accounts WHERE account_id = $1`, erSubject); n != 1 {
		t.Fatal("record mode changed data")
	}

	// Apply mode applies what waits.
	s.ErasureMode = config.ErasureApply
	if n, err := s.ApplyPendingErasures(ctx, 10, ContractConsumer); err != nil || n != 1 {
		t.Fatalf("apply pending: %d %v", n, err)
	}
	if n, _ := s.PendingErasures(ctx); n != 0 {
		t.Fatalf("%d pending after apply", n)
	}
	// What describes it is gone.
	for q, want := range map[string]int{
		`SELECT count(*) FROM analysis.accounts WHERE account_id = $1`:                                              0,
		`SELECT count(*) FROM analysis.authors WHERE author_key = convert_to($1, 'UTF8')`:                           0,
		`SELECT count(*) FROM analysis.candidates WHERE account_id = $1`:                                            0,
		`SELECT count(*) FROM analysis.persons WHERE account_id = $1`:                                               0,
		`SELECT count(*) FROM analysis.content_items WHERE source_id = $1 OR author_id = $1`:                        0,
		`SELECT count(*) FROM analysis.content_items WHERE author_key = convert_to($1, 'UTF8')`:                     0,
		`SELECT count(*) FROM analysis.analyses WHERE source_id = $1 OR author_key = convert_to($1, 'UTF8')`:        0,
		`SELECT count(*) FROM analysis.entity_mentions WHERE source_id = $1 OR author_key = convert_to($1, 'UTF8')`: 0,
		`SELECT count(*) FROM analysis.media_jobs WHERE source_id = $1 OR owner_content_id = $1`:                    0,
		`SELECT count(*) FROM analysis.media_analyses WHERE source_id = $1 OR owner_content_id = $1`:                0,
		`SELECT count(*) FROM analysis.face_media WHERE source_id = $1 OR owner_content_id = $1`:                    0,
		`SELECT count(*) FROM analysis.comment_holds WHERE item::text LIKE '%' || $1 || '%'`:                        0,
		`SELECT count(*) FROM analysis.location_inputs WHERE account_id = $1`:                                       0,
		`SELECT count(*) FROM analysis.account_locations WHERE account_id = $1`:                                     0,
		`SELECT count(*) FROM analysis.account_numbers WHERE account_id = $1`:                                       0,
		`SELECT count(*) FROM analysis.audience_comments WHERE comment_key = 1 AND $1 <> ''`:                        0,
		`SELECT count(*) FROM analysis.audience_comments WHERE comment_key = 2 AND $1 <> ''`:                        1,
		`SELECT count(*) FROM analysis.audience_languages_monthly WHERE $1 <> ''`:                                   1,
	} {
		if n := count(t, s, q, erSubject); n != want {
			t.Fatalf("%s: %d, want %d", q, n, want)
		}
	}
	if n := count(t, s, `SELECT count(*) FROM analysis.accounts WHERE account_id IN ($1, $2)`, erPage, erOther); n != 2 {
		t.Fatal("other accounts' names went")
	}
	if n := count(t, s, `SELECT count(*) FROM analysis.persons WHERE name = 'Seeded'`); n != 1 {
		t.Fatal("the seeded person went: only its link to the account should")
	}
	// Its picture, with its analysis, mention and face, is gone; its post's
	// photo stays, with its face, under rep.
	for q, want := range map[string]int{
		`SELECT count(*) FROM analysis.media_jobs WHERE media_id = 'tt:media:pp'`:                                     0,
		`SELECT count(*) FROM analysis.media_analyses WHERE media_id = 'tt:media:pp'`:                                 0,
		`SELECT count(*) FROM analysis.entity_mentions WHERE content_id = 'media:tt:media:pp'`:                        0,
		`SELECT count(*) FROM analysis.face_files WHERE sha256 = '` + shas["tt:media:pp"] + `'`:                       0,
		`SELECT count(*) FROM analysis.face_crop_deletes WHERE crop_key LIKE '` + shas["tt:media:pp"] + `%'`:          1,
		`SELECT count(*) FROM analysis.media_jobs WHERE media_id = 'tt:media:ph' AND source_id = '` + erRep + `'`:     1,
		`SELECT count(*) FROM analysis.media_analyses WHERE media_id = 'tt:media:ph' AND source_id = '` + erRep + `'`: 1,
		`SELECT count(*) FROM analysis.face_media WHERE media_id = 'tt:media:ph' AND source_id = '` + erRep + `'`:     1,
		`SELECT count(*) FROM analysis.faces WHERE sha256 = '` + shas["tt:media:ph"] + `'`:                            1,
	} {
		if n := count(t, s, q); n != want {
			t.Fatalf("%s: %d, want %d", q, n, want)
		}
	}
	// On analysis.account_location.v1: a tombstone, and nothing kept of it.
	if st, pubs := takeLocations(t, s, false); st.Tombstones != 1 || len(pubs) != 1 || pubs[0].key != erSubject || pubs[0].msg != nil {
		t.Fatalf("location after the erasure: %+v %v", st, pubs)
	}
	if n := count(t, s, `SELECT count(*) FROM analysis.location_published WHERE account_id = $1`, erSubject); n != 0 {
		t.Fatal("what went out of its location is kept")
	}
	// On analysis.media_faces.v1: a tombstone for the picture, the photo
	// again under rep.
	ps = takeMediaPubs(t, s)
	if tb := lastPub(ps, topics.AnalysisMediaFaces, "tt:media:pp"); tb == nil || tb.msg != nil {
		t.Fatalf("the erased picture's media faces: %+v, want a tombstone", tb)
	}
	if ph := lastPub(ps, topics.AnalysisMediaFaces, "tt:media:ph"); ph == nil || ph.msg == nil ||
		ph.msg.(*analysisv1.MediaFaces).GetAccountId() != erRep || len(ph.msg.(*analysisv1.MediaFaces).GetFaces()) != 1 {
		t.Fatalf("the photo's media faces after the erasure: %+v", ph)
	}
	// The content stays, with its text, under rep; the account's name beside
	// its own items goes, other names stay.
	var source, author, name, text string
	if err := s.DB.QueryRow(ctx, `SELECT source_id, author_id, coalesce(source_name, ''), text FROM analysis.content_items WHERE content_id = $1`,
		own.ContentID).Scan(&source, &author, &name, &text); err != nil {
		t.Fatal(err)
	}
	if source != erRep || author != erRep || name != "" || text != own.Text {
		t.Fatalf("own post: %q %q %q %q", source, author, name, text)
	}
	if err := s.DB.QueryRow(ctx, `SELECT source_id, author_id, coalesce(source_name, '') FROM analysis.content_items WHERE content_id = $1`,
		byS.ContentID).Scan(&source, &author, &name); err != nil {
		t.Fatal(err)
	}
	if source != erPage || author != erRep || name != byS.SourceName {
		t.Fatalf("its comment: %q %q %q", source, author, name)
	}
	// Each item's analysis is under rep, the one it was published from and
	// its current copy (E2).
	if n := count(t, s, `SELECT count(*) FROM analysis.analyses WHERE source_id = $1 OR author_key = convert_to($1, 'UTF8')`, erRep); n != 6 {
		t.Fatalf("%d analyses under rep, want 6", n)
	}
	if n := count(t, s, `SELECT count(*) FROM analysis.analyses WHERE (source_id = $1 OR author_key = convert_to($1, 'UTF8'))
		AND is_current AND version = 2`, erRep); n != 3 {
		t.Fatalf("%d current analyses under rep at version 2, want 3", n)
	}
	if n := count(t, s, `SELECT count(*) FROM analysis.entity_mentions WHERE version = 2`); n != 3 {
		t.Fatalf("%d mentions moved to version 2, want 3", n)
	}
	// Published again (E2): every record that named it, under rep, with a
	// higher version and without its names; what waited is gone, and
	// nothing more is said about its author flags.
	prod := conformance.Options{}
	res := outboxOf(t, s, topics.AnalysisResult, func() *analysisv1.ItemAnalysis { return &analysisv1.ItemAnalysis{} })
	if len(res) != 3 {
		t.Fatalf("%d results in the outbox, want the 3 republished", len(res))
	}
	for _, m := range res {
		if m.GetProvenance().GetAnalysisVersion() != 2 || m.GetAccountId() == erSubject || m.GetAuthorId() == erSubject {
			t.Fatalf("republished %s: %+v", m.GetContentId(), m)
		}
		if (m.GetAccountId() == erRep && m.GetAccountName()+m.GetAccountHandle() != "") ||
			(m.GetAuthorId() == erRep && m.GetAuthorName()+m.GetAuthorHandle() != "") {
			t.Fatalf("republished %s keeps its names: %+v", m.GetContentId(), m)
		}
		if err := conformance.ItemAnalysis(m, prod); err != nil {
			t.Fatalf("republished %s: %v", m.GetContentId(), err)
		}
	}
	media := outboxOf(t, s, topics.AnalysisMedia, func() *analysisv1.MediaAnalysis { return &analysisv1.MediaAnalysis{} })
	if len(media) != 1 || media[0].GetMediaId() != photo.MediaID || media[0].GetProvenance().GetAnalysisVersion() != 2 ||
		media[0].GetAccountId() != erRep || media[0].GetAccountName() != "" {
		t.Fatalf("media in the outbox: %+v", media)
	}
	if err := conformance.MediaAnalysis(media[0], prod); err != nil {
		t.Fatalf("republished media: %v", err)
	}
	// The phone number in its pictures' QR codes is gone, someone else's
	// stays, and one read after the erasure isn't kept.
	if len(media[0].GetQrCodes()) != 0 {
		t.Fatalf("republished media keeps its QR codes: %v", media[0].GetQrCodes())
	}
	late := core.MediaJob{MediaID: "m-late", OwnerContentID: byS.ContentID, Platform: "tiktok", SourceID: erPage, Kind: "comment_photo", AckFormat: "fb"}
	if err := s.FinishMedia(ctx, MediaResult{Job: late, OwnerTime: at, Consumer: "analysis",
		Result: core.MediaResult{QRCodes: []core.QRCode{{Kind: core.QRPhone, Phone: "+9647701234567"}}},
		Prov:   core.Provenance{Provider: "p", Model: "m", AnalyzedAt: time.Now()}}); err != nil {
		t.Fatal(err)
	}
	for id, want := range map[string]int{photo.MediaID: 0, mine.MediaID: 0, late.MediaID: 0, theirs.MediaID: 1} {
		if n := count(t, s, `SELECT count(*) FROM analysis.media_analyses WHERE media_id = $1 AND result ? 'qr_codes'`, id); n != want {
			t.Errorf("%s: %d analyses with QR codes, want %d", id, n, want)
		}
	}
	if n := count(t, s, `SELECT count(*) FROM analysis.outbox WHERE topic = $1`, topics.AnalysisAuthor); n != 0 {
		t.Fatalf("%d author flags in the outbox, want none", n)
	}
	if n := count(t, s, `SELECT count(*) FROM analysis.outbox WHERE topic = $1 AND payload IS NOT NULL`, topics.AnalysisCandidateScore); n != 0 {
		t.Fatalf("%d candidate scores still waiting, want none", n)
	}
	var item []byte
	if err := s.DB.QueryRow(ctx, `SELECT item FROM analysis.comment_holds WHERE content_id = $1`, held.ContentID).Scan(&item); err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(item), erOther) || strings.Contains(string(item), "The Subject") {
		t.Fatalf("held comment: %s", item)
	}
	var subjectKey *string
	var hash []byte
	if err := s.DB.QueryRow(ctx, `SELECT subject_key, subject_hash FROM analysis.erasures WHERE request_id = 'req1' AND done_at IS NOT NULL`).
		Scan(&subjectKey, &hash); err != nil {
		t.Fatal(err)
	}
	if subjectKey != nil || string(hash) != string(s.SubjectHash(erSubject)) {
		t.Fatalf("erasure row keeps %v, hash %x", subjectKey, hash)
	}
	if n := count(t, s, `SELECT count(*) FROM analysis.rollup_dirty`); n == 0 {
		t.Fatal("no rollup day marked")
	}

	// Later records naming it: stored under rep, without its names; its
	// picture and profile not at all.
	later := erItem("tt:comment:3", core.KindComment, erPage, erSubject, at.Add(time.Minute), subj)
	st, err := s.Ingest(ctx, []*core.Item{later}, plan)
	if err != nil || st.Replaced != 1 || st.New != 1 {
		t.Fatalf("later item: %+v %v", st, err)
	}
	if n := count(t, s, `SELECT count(*) FROM analysis.content_items WHERE content_id = 'tt:comment:3' AND author_id = $1`, erRep); n != 1 {
		t.Fatal("later item not stored under rep")
	}
	pic2 := core.MediaJob{MediaID: "tt:media:pp2", OwnerContentID: erSubject, Platform: "tiktok", SourceID: erSubject, Kind: "image",
		Role: "profile_picture", Bucket: "b", Key: "pp2", AckFormat: core.AckContract}
	photo2 := core.MediaJob{MediaID: "tt:media:ph2", OwnerContentID: "tt:post:5", Platform: "tiktok", SourceID: erSubject, Kind: "image",
		Role: "content", Bucket: "b", Key: "ph2", AckFormat: core.AckContract}
	if _, err := s.InsertMediaJobs(ctx, []*core.MediaJob{&pic2, &photo2}, ContractConsumer); err != nil {
		t.Fatal(err)
	}
	if n := count(t, s, `SELECT count(*) FROM analysis.media_jobs WHERE media_id = 'tt:media:pp2'`); n != 0 {
		t.Fatal("a later picture of the erased account was kept")
	}
	if n := count(t, s, `SELECT count(*) FROM analysis.media_jobs WHERE media_id = 'tt:media:ph2' AND source_id = $1`, erRep); n != 1 {
		t.Fatal("a later photo not kept under rep")
	}
	if n, err := s.UpsertAccountProfiles(ctx, []core.AccountProfile{{Account: subj, Bio: "again", Version: 3}}); err != nil || n != 0 {
		t.Fatalf("profile stored again: %d %v", n, err)
	}
	if _, err := s.UpsertCandidates(ctx, []core.Candidate{{Key: "tt|" + erSubject, TargetPlatform: "tt", AccountID: erSubject, EventID: "e2",
		Record: []byte("r")}}); err != nil {
		t.Fatal(err)
	}
	if n := count(t, s, `SELECT count(*) FROM analysis.accounts WHERE account_id = $1`, erSubject) +
		count(t, s, `SELECT count(*) FROM analysis.candidates WHERE account_id = $1`, erSubject); n != 0 {
		t.Fatal("the erased account's names came back")
	}

	// Applied again, after a restore brought a row back: the same result.
	if _, err := s.DB.Exec(ctx, `UPDATE analysis.content_items SET source_id = $1, author_id = $1, author_key = convert_to($1, 'UTF8')
		WHERE content_id = $2`, erSubject, own.ContentID); err != nil {
		t.Fatal(err)
	}
	other := e
	other.RequestID, other.ReplacementID = "req2", "tt:account:erased:r2"
	stats, err := s.ErasePersonal(ctx, other, ContractConsumer)
	if err != nil || stats["items"] != 1 {
		t.Fatalf("again: %v %v", stats, err)
	}
	if n := count(t, s, `SELECT count(*) FROM analysis.content_items WHERE content_id = $1 AND source_id = $2`, own.ContentID, erRep); n != 1 {
		t.Fatal("a later request's replacement took the first one's place")
	}
}

// TestErasePersonalPerson: a person known by their face goes with their
// faces (linked to them, or in a group linked to them), crops, links and
// proposals; others' faces and the files stay.
func TestErasePersonalPerson(t *testing.T) {
	s := facesStore(t)
	s.ErasureMode = config.ErasureApply
	s.ErasureKey = []byte(strings.Repeat("k", 32))
	ctx := context.Background()
	shas := storePeople(t, s, []int{1, 2}, []int{1}, []int{3})
	if _, err := s.MatchFaces(ctx, testMatch, 100); err != nil {
		t.Fatal(err)
	}
	var person int64
	if err := s.DB.QueryRow(ctx, `INSERT INTO analysis.persons (person_id, name) VALUES (7, 'P') RETURNING person_id`).Scan(&person); err != nil {
		t.Fatal(err)
	}
	g1, _, _ := groupOf(t, s, shas[0], 0)
	g3, _, _ := groupOf(t, s, shas[2], 0)
	if _, err := s.DB.Exec(ctx, `UPDATE analysis.face_groups SET person_id = $1, state = 'linked' WHERE group_id = $2`, person, g1); err != nil {
		t.Fatal(err)
	}
	if _, err := s.DB.Exec(ctx, `INSERT INTO analysis.face_proposals (kind, group_id, person_id, score) VALUES ('possible_match', $1, $2, 0.5)`,
		g3, person); err != nil {
		t.Fatal(err)
	}
	stats, err := s.ErasePersonal(ctx, core.PersonalErasure{RequestID: "p1", Subject: core.ErasurePerson,
		SubjectID: fmt.Sprintf("person:%d", person)}, ContractConsumer)
	if err != nil || stats["faces"] != 2 || stats["persons"] != 1 {
		t.Fatalf("erase person: %v %v", stats, err)
	}
	for q, want := range map[string]int{
		`SELECT count(*) FROM analysis.faces WHERE group_id = $1`:                                                              0,
		`SELECT count(*) FROM analysis.face_groups WHERE group_id = $1 AND faces = 0 AND person_id IS NULL AND state = 'open'`: 1,
		`SELECT count(*) FROM analysis.face_crop_deletes WHERE $1 > 0`:                                                         2,
	} {
		if n := count(t, s, q, g1); n != want {
			t.Fatalf("%s: %d, want %d", q, n, want)
		}
	}
	if n := count(t, s, `SELECT count(*) FROM analysis.faces`); n != 2 {
		t.Fatalf("%d faces left, want the other two people's", n)
	}
	if n := count(t, s, `SELECT count(*) FROM analysis.face_files`); n != 3 {
		t.Fatalf("%d face files, want all 3 kept", n)
	}
	if n := count(t, s, `SELECT count(*) FROM analysis.persons`) + count(t, s, `SELECT count(*) FROM analysis.face_proposals WHERE person_id IS NOT NULL`); n != 0 {
		t.Fatal("the person or their proposals remain")
	}
}

// TestErasePersonalWithoutKey: in apply mode without the hash key, every
// request waits (owner D-098), and is applied once the key is there.
func TestErasePersonalWithoutKey(t *testing.T) {
	s := testStore(t)
	s.ErasureMode = config.ErasureApply
	ctx := context.Background()
	if st, err := s.ErasePersonal(ctx, core.PersonalErasure{RequestID: "a1", Subject: core.ErasureAccount, Platform: "tt",
		SubjectID: erSubject, ReplacementID: erRep}, ContractConsumer); err != nil || st["recorded"] != 1 {
		t.Fatalf("account without key: %v %v", st, err)
	}
	if st, err := s.ErasePersonal(ctx, core.PersonalErasure{RequestID: "p9", Subject: core.ErasurePerson, SubjectID: "person:9"},
		ContractConsumer); err != nil || st["recorded"] != 1 {
		t.Fatalf("person without key: %v %v", st, err)
	}
	if n, err := s.ApplyPendingErasures(ctx, 10, ContractConsumer); err != nil || n != 0 {
		t.Fatalf("applied %d %v without the key", n, err)
	}
	if _, err := s.ApplyErasureRequest(ctx, "p9", ContractConsumer); !errors.Is(err, ErrNoErasureKey) {
		t.Fatalf("the CLI applied without the key: %v", err)
	}
	if n, _ := s.PendingErasures(ctx); n != 2 {
		t.Fatalf("%d pending, want 2", n)
	}
	s.ErasureKey = []byte(strings.Repeat("k", 32))
	if n, err := s.ApplyPendingErasures(ctx, 10, ContractConsumer); err != nil || n != 2 {
		t.Fatalf("with the key: %d %v", n, err)
	}
	if n, _ := s.PendingErasures(ctx); n != 0 {
		t.Fatalf("%d still pending", n)
	}
}

// TestCommentReadAgainKeepsItsWriter: the ID of most Facebook commenters is
// a code that is another one a day later. A comment read again keeps its
// first writer in both fields, so an erasure finds it, and a new code never
// takes the place of the replacement.
func TestCommentReadAgainKeepsItsWriter(t *testing.T) {
	s := facesStore(t)
	s.ErasureKey = []byte(strings.Repeat("k", 32))
	ctx := context.Background()
	at := time.Now().UTC().Add(-2 * time.Hour)
	const page, first, rep = "fb:account:7", "fb:account:pfbidA", "fb:account:erased:r1"
	read := func(author, text string, version int64) {
		t.Helper()
		it := erItem("fb:comment:1", core.KindComment, page, author, at)
		it.Platform, it.ThreadID, it.ParentID, it.Text, it.Version = "facebook", "fb:post:1", "fb:post:1", text, version
		if _, err := s.Ingest(ctx, []*core.Item{it}, plan); err != nil {
			t.Fatal(err)
		}
	}
	writer := func(want string) {
		t.Helper()
		var id string
		var key []byte
		if err := s.DB.QueryRow(ctx, `SELECT author_id, author_key FROM analysis.content_items WHERE content_id = 'fb:comment:1'`).Scan(&id, &key); err != nil {
			t.Fatal(err)
		}
		if id != want || string(key) != want {
			t.Fatalf("writer %q, key %q; want %q in both", id, key, want)
		}
	}
	read(first, "نص التعليق الاول", 1)
	read("fb:account:pfbidB", "نص التعليق بعد التعديل", 2)
	writer(first)
	if _, err := s.ErasePersonal(ctx, core.PersonalErasure{RequestID: "r1", Subject: "account", SubjectID: first, Platform: "facebook",
		ReplacementID: rep, OrderRef: "D-098/r1", RequestedAt: at}, "analysis"); err != nil {
		t.Fatal(err)
	}
	if _, err := s.ApplyErasureRequest(ctx, "r1", "analysis"); err != nil {
		t.Fatal(err)
	}
	writer(rep)
	read("fb:account:pfbidC", "نص التعليق بعد تعديل اخر", 3)
	writer(rep)
}

// TestCommentTakesTheReplacement: a comment that the collector sends again
// under an erased account's replacement takes it, also with the same text.
func TestCommentTakesTheReplacement(t *testing.T) {
	s := testStore(t)
	ctx := context.Background()
	at := time.Now().UTC().Add(-2 * time.Hour)
	const rep = "fb:account:erased:r1"
	for i, again := range []string{"نص التعليق", "نص التعليق بعد التعديل"} {
		id := fmt.Sprintf("fb:comment:%d", i)
		for version, author := range []string{"", "fb:account:pfbidA", rep} {
			it := erItem(id, core.KindComment, "fb:account:7", author, at)
			it.Platform, it.ThreadID, it.ParentID, it.Text, it.Version = "facebook", "fb:post:1", "fb:post:1", "نص التعليق", int64(version+1)
			if author == "" {
				it.AuthorKey = nil
			}
			if author == rep {
				it.Text = again
			}
			if _, err := s.Ingest(ctx, []*core.Item{it}, plan); err != nil {
				t.Fatal(err)
			}
			var got string
			var key []byte
			if err := s.DB.QueryRow(ctx, `SELECT coalesce(author_id, ''), author_key FROM analysis.content_items WHERE content_id = $1`, id).
				Scan(&got, &key); err != nil {
				t.Fatal(err)
			}
			if got != author || string(key) != author {
				t.Fatalf("%s, version %d: writer %q, key %q; want %q in both", id, version+1, got, key, author)
			}
		}
	}
}

// TestFirstWriterMigration: migration 00061 brings the first writer back
// where a later ID took its place, and fills the keys. What the columns
// held is kept: the migration can be undone. An erasure deletes it.
func TestFirstWriterMigration(t *testing.T) {
	s := facesStore(t)
	s.ErasureKey = []byte(strings.Repeat("k", 32))
	ctx := context.Background()
	at := time.Now().UTC().Add(-2 * time.Hour).Truncate(time.Second)
	// Reading an item makes the month's partition.
	if _, err := s.Ingest(ctx, []*core.Item{erItem("tt:post:1", core.KindPost, "tt:account:1", "tt:account:1", at)}, plan); err != nil {
		t.Fatal(err)
	}
	migrateTo(t, s, 60)
	type writer struct{ id, key string }
	old := map[string]writer{
		"fb:comment:edited": {"fb:account:pfbidB", "fb:account:pfbidA"},
		"fb:comment:hashed": {"fb:account:42", "\x01\x02\x03"},
		"fb:comment:nokey":  {"fb:account:43", ""},
		"fb:comment:same":   {"fb:account:44", "fb:account:44"},
		"fb:comment:hidden": {"", ""},
	}
	for id, w := range old {
		if _, err := s.DB.Exec(ctx, `INSERT INTO analysis.content_items (created_at, content_id, platform, kind, source_id, text, status, first_seen_at, last_seen_at, author_id, author_key)
			VALUES ($1, $2, 'facebook', 'comment', 'fb:account:7', 'نص', 'visible', now(), now(), NULLIF($3, ''), $4)`,
			at, id, w.id, nilIfEmptyBytes([]byte(w.key))); err != nil {
			t.Fatal(err)
		}
	}
	check := func(want map[string]writer) {
		t.Helper()
		for id, w := range want {
			var got writer
			var key []byte
			if err := s.DB.QueryRow(ctx, `SELECT coalesce(author_id, ''), author_key FROM analysis.content_items WHERE content_id = $1`, id).
				Scan(&got.id, &key); err != nil {
				t.Fatal(err)
			}
			if got.key = string(key); got != w {
				t.Fatalf("%s: %q, want %q", id, got, w)
			}
		}
	}
	first := map[string]writer{
		"fb:comment:edited": {"fb:account:pfbidA", "fb:account:pfbidA"},
		"fb:comment:hashed": {"fb:account:42", "fb:account:42"},
		"fb:comment:nokey":  {"fb:account:43", "fb:account:43"},
		"fb:comment:same":   {"fb:account:44", "fb:account:44"},
		"fb:comment:hidden": {"", ""},
	}
	migrateTo(t, s, 61)
	check(first)
	migrateTo(t, s, 60)
	check(old)
	migrateTo(t, s, 61)
	check(first)
	if n := count(t, s, `SELECT count(*) FROM analysis.replaced_writers`); n != 3 {
		t.Fatalf("%d replaced writers kept, want 3", n)
	}
	migrateTo(t, s, 69) // what an erasure needs today
	// Erased, no ID of the person stays; the others' rows do.
	if _, err := s.ErasePersonal(ctx, core.PersonalErasure{RequestID: "r1", Subject: "account", SubjectID: "fb:account:pfbidA", Platform: "facebook",
		ReplacementID: "fb:account:erased:r1", OrderRef: "D-098/r1", RequestedAt: at}, "analysis"); err != nil {
		t.Fatal(err)
	}
	if _, err := s.ApplyErasureRequest(ctx, "r1", "analysis"); err != nil {
		t.Fatal(err)
	}
	if n := count(t, s, `SELECT count(*) FROM analysis.replaced_writers`); n != 2 {
		t.Fatalf("%d replaced writers after the erasure, want 2", n)
	}
	if n := count(t, s, `SELECT count(*) FROM analysis.content_items WHERE author_id LIKE 'fb:account:pfbid%'`); n != 0 {
		t.Fatal("the person's ID is still there")
	}
}
