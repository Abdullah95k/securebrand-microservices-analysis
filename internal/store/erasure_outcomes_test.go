package store

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"testing"
	"time"

	"google.golang.org/protobuf/proto"

	"github.com/abdullah95k/securebrand-contracts/conformance"
	lifecyclev1 "github.com/abdullah95k/securebrand-contracts/gen/go/securebrand/lifecycle/v1"

	"github.com/abdullah95k/securebrand-microservices-analysis/internal/config"
	"github.com/abdullah95k/securebrand-microservices-analysis/internal/core"
	"github.com/abdullah95k/securebrand-microservices-analysis/internal/topics"
)

// answer lets the answer job run once, takes the answers it queued off the
// outbox, checks each against the contract and returns them by request. The
// other records stay.
func answer(t *testing.T, s *Store) map[string]*lifecyclev1.ErasureOutcome {
	t.Helper()
	ctx := context.Background()
	counts, err := s.AnswerErasures(ctx, 100)
	if err != nil {
		t.Fatal(err)
	}
	rows, err := s.DB.Query(ctx, `DELETE FROM analysis.outbox WHERE topic = $1 RETURNING key, type, payload`, topics.LifecycleErasureOutcomes)
	if err != nil {
		t.Fatal(err)
	}
	defer rows.Close()
	out := map[string]*lifecyclev1.ErasureOutcome{}
	for rows.Next() {
		var key, typ string
		var b []byte
		if err := rows.Scan(&key, &typ, &b); err != nil {
			t.Fatal(err)
		}
		m := &lifecyclev1.ErasureOutcome{}
		if err := proto.Unmarshal(b, m); err != nil {
			t.Fatal(err)
		}
		if err := conformance.ErasureOutcome(m, conformance.Options{Production: true}); err != nil {
			t.Errorf("answer to %s: %v", m.GetRequestId(), err)
		}
		if key != m.GetRequestId()+":analysis" || typ != "securebrand.lifecycle.v1.ErasureOutcome" || m.GetService() != "analysis" {
			t.Errorf("answer %q of type %q by %q", key, typ, m.GetService())
		}
		if raw := key + string(b); strings.Contains(raw, ":account:") || strings.Contains(raw, "person:") {
			t.Errorf("the answer to %s names somebody", m.GetRequestId())
		}
		out[m.GetRequestId()] = m
	}
	if err := rows.Err(); err != nil {
		t.Fatal(err)
	}
	n := 0
	for _, c := range counts {
		n += c
	}
	if n != len(out) {
		t.Errorf("%d answers counted, %d queued", n, len(out))
	}
	return out
}

// send publishes everything due in the outbox.
func send(t *testing.T, s *Store) {
	t.Helper()
	if _, _, err := s.DrainOutbox(context.Background(), 1000, func(context.Context, []OutboxRecord) []error { return nil }); err != nil {
		t.Fatal(err)
	}
}

func applyStore(t *testing.T) *Store {
	t.Helper()
	s := facesStore(t)
	s.ErasureMode, s.ErasureKey = config.ErasureApply, []byte(strings.Repeat("k", 32))
	return s
}

func accountErasure(request, subject, rep string) core.PersonalErasure {
	return core.PersonalErasure{EventID: "ev-" + request, RequestID: request, Subject: core.ErasureAccount, Platform: "tt",
		SubjectID: subject, ReplacementID: rep, OrderRef: "D-098/" + request}
}

const (
	resDone    = lifecyclev1.ErasureResult_ERASURE_RESULT_DONE
	resNothing = lifecyclev1.ErasureResult_ERASURE_RESULT_NOTHING_HELD
	resRefused = lifecyclev1.ErasureResult_ERASURE_RESULT_REFUSED
)

// erasedAccount sets up an account with everything an erasure has to wait for (a
// post in the rollups, a profile picture with a face, a location, all
// published), and erases it.
func erasedAccount(t *testing.T) *Store {
	t.Helper()
	s := applyStore(t)
	ctx := context.Background()
	at := time.Now().UTC().Add(-2 * time.Hour)
	post := erItem("tt:post:1", core.KindPost, erSubject, erSubject, at)
	if _, err := s.Ingest(ctx, []*core.Item{post}, plan); err != nil {
		t.Fatal(err)
	}
	if _, err := s.WriteResults(ctx, []ItemResult{{Item: *post, Route: core.RouteComment, InputHash: post.InputHash(),
		Result: core.Result{Sentiment: "neutral"}, Prov: core.Provenance{Provider: "p", Model: "m", AnalyzedAt: time.Now()}}},
		RequestOutcome{}); err != nil {
		t.Fatal(err)
	}
	pic := core.MediaJob{MediaID: "tt:media:pp", OwnerContentID: erSubject, SourceID: erSubject, Platform: "tiktok", Kind: "image",
		Role: "profile_picture", Bucket: "b", Key: "pp", AckFormat: core.AckContract}
	if _, err := s.InsertMediaJobs(ctx, []*core.MediaJob{&pic}, ContractConsumer); err != nil {
		t.Fatal(err)
	}
	storeJob(t, s, 5, pic)
	if _, err := s.MatchFaces(ctx, testMatch, 100); err != nil {
		t.Fatal(err)
	}
	if _, err := s.PublishFaces(ctx, 1000); err != nil {
		t.Fatal(err)
	}
	upsertRecords(t, s, core.LocationRecord{AccountID: erSubject, Version: 1, Observations: basra})
	decide(t, s)
	if st, err := s.PublishLocations(ctx, 1000, false); err != nil || st.Records != 1 {
		t.Fatalf("location: %+v %v", st, err)
	}
	if _, err := s.RecomputeDirtyDays(ctx, 50, 0); err != nil {
		t.Fatal(err)
	}
	send(t, s)
	if n := count(t, s, `SELECT count(*) FROM analysis.rollup_source_daily WHERE source_id = $1`, erSubject); n == 0 {
		t.Fatal("no rollup names the account: nothing to wait for")
	}
	if _, err := s.ErasePersonal(ctx, accountErasure("r1", erSubject, erRep), ContractConsumer); err != nil {
		t.Fatal(err)
	}
	for _, kind := range []string{waitDay, waitFace, waitLocation} {
		if n := count(t, s, `SELECT count(*) FROM analysis.erasure_waits WHERE kind = $1`, kind); n == 0 {
			t.Fatalf("no waits of kind %s", kind)
		}
	}
	if left := rowsNaming(t, s, erSubject); left["erasure_waits"] > 0 || left["erasures"] > 0 {
		t.Fatalf("the waits name the account: %v", left)
	}
	return s
}

// TestAnswerErasureWaits: an account's erasure is answered only once
// everything is finished: the rollups of its days, the face records and the
// location that went out before, the crops, and all that was queued to be
// published. Each in turn is the only thing left, and holds the answer back.
// By the time it is answered, nothing here names the account.
func TestAnswerErasureWaits(t *testing.T) {
	type step struct {
		name string
		do   func(ctx context.Context, s *Store) error
	}
	steps := []step{
		{"rollups", func(ctx context.Context, s *Store) error { _, err := s.RecomputeDirtyDays(ctx, 50, 0); return err }},
		{"face records", func(ctx context.Context, s *Store) error { _, err := s.PublishFaces(ctx, 1000); return err }},
		{"location", func(ctx context.Context, s *Store) error { _, err := s.PublishLocations(ctx, 1000, false); return err }},
		{"crops", func(ctx context.Context, s *Store) error {
			crops, err := s.FaceCropDeletes(ctx, 100)
			if err != nil || len(crops) == 0 {
				return fmt.Errorf("crops to delete: %v %w", crops, err)
			}
			return s.FaceCropsDeleted(ctx, crops)
		}},
		{"outbox", func(context.Context, *Store) error { return nil }},
	}
	for _, last := range steps {
		t.Run(last.name, func(t *testing.T) {
			s := erasedAccount(t)
			ctx := context.Background()
			// A day that keeps being marked again, as a busy one is, doesn't
			// pass for one rebuilt.
			if _, err := s.DB.Exec(ctx, `UPDATE analysis.rollup_dirty SET marked_at = clock_timestamp()`); err != nil {
				t.Fatal(err)
			}
			for _, st := range steps {
				if st.name != last.name {
					if err := st.do(ctx, s); err != nil {
						t.Fatalf("%s: %v", st.name, err)
					}
				}
			}
			if last.name != "outbox" {
				send(t, s)
			}
			for range 2 {
				if got := answer(t, s); len(got) > 0 {
					t.Fatalf("answered without the %s: %v", last.name, got)
				}
			}
			if n, err := s.UnansweredErasures(ctx); err != nil || n != 1 {
				t.Fatalf("%d waiting (%v), want 1", n, err)
			}
			if err := last.do(ctx, s); err != nil {
				t.Fatal(err)
			}
			send(t, s)
			m := answer(t, s)["r1"]
			if m.GetResult() != resDone || m.GetPlatform() != "tt" || m.GetEventId() != "r1:analysis:1" ||
				time.Since(m.GetFinishedAt().AsTime()) > time.Minute {
				t.Fatalf("answer: %v", m)
			}
			if left := rowsNaming(t, s, erSubject); len(left) > 0 {
				t.Fatalf("answered done, but these still name the account: %v", left)
			}
			if again := answer(t, s); len(again) > 0 {
				t.Fatalf("answered twice: %v", again)
			}
			if n, _ := s.UnansweredErasures(ctx); n != 0 {
				t.Fatalf("%d waiting", n)
			}
		})
	}
}

// TestAnswerErasureAgain: a request read again finds nothing new and is
// answered again, still done. What is queued to be published after all is
// finished doesn't hold the answer back.
func TestAnswerErasureAgain(t *testing.T) {
	s := erasedAccount(t)
	ctx := context.Background()
	finish := func() {
		t.Helper()
		crops, err := s.FaceCropDeletes(ctx, 100)
		if err != nil {
			t.Fatal(err)
		}
		if err := s.FaceCropsDeleted(ctx, crops); err != nil {
			t.Fatal(err)
		}
		if _, err := s.RecomputeDirtyDays(ctx, 50, 0); err != nil {
			t.Fatal(err)
		}
		if _, err := s.PublishFaces(ctx, 1000); err != nil {
			t.Fatal(err)
		}
		if _, err := s.PublishLocations(ctx, 1000, false); err != nil {
			t.Fatal(err)
		}
	}
	finish()
	if got := answer(t, s); len(got) > 0 { // it notes how far the outbox has to empty
		t.Fatalf("answered with records unsent: %v", got)
	}
	send(t, s)
	if _, err := s.DB.Exec(ctx, `INSERT INTO analysis.outbox (topic, key, type, payload) VALUES ($1, 'later', 'x', '\x01')`, topics.AnalysisResult); err != nil {
		t.Fatal(err)
	}
	if m := answer(t, s)["r1"]; m.GetResult() != resDone {
		t.Fatalf("held back by a later record: %v", m)
	}
	send(t, s)
	if st, err := s.ErasePersonal(ctx, accountErasure("r1", erSubject, erRep), ContractConsumer); err != nil || st["items"] != 0 {
		t.Fatalf("again: %v %v", st, err)
	}
	finish()
	send(t, s)
	if m := answer(t, s)["r1"]; m.GetResult() != resDone || m.GetEventId() != "r1:analysis:2" {
		t.Fatalf("second answer: %v", m)
	}
}

// TestAnswerErasureResults: nothing held, a person's erasure, a request that
// fails the contract's checks, and a replacement that already stands for
// somebody else, which erases nothing until it is sent again with a new one.
func TestAnswerErasureResults(t *testing.T) {
	s := applyStore(t)
	ctx := context.Background()
	at := time.Now().UTC().Add(-2 * time.Hour)
	for i, id := range []string{erSubject, erOther} {
		if _, err := s.Ingest(ctx, []*core.Item{erItem(fmt.Sprintf("tt:post:%d", i), core.KindPost, id, id, at)}, plan); err != nil {
			t.Fatal(err)
		}
	}
	finish := func() map[string]*lifecyclev1.ErasureOutcome {
		t.Helper()
		if _, err := s.RecomputeDirtyDays(ctx, 50, 0); err != nil {
			t.Fatal(err)
		}
		send(t, s)
		return answer(t, s)
	}
	erase := func(e core.PersonalErasure) map[string]int64 {
		t.Helper()
		st, err := s.ErasePersonal(ctx, e, ContractConsumer)
		if err != nil {
			t.Fatal(err)
		}
		return st
	}

	erase(accountErasure("r-done", erSubject, erRep))
	erase(accountErasure("r-none", "tt:account:999", "tt:account:erased:r9"))
	erase(core.PersonalErasure{RequestID: "p-none", Subject: core.ErasurePerson, SubjectID: "person:77"})
	var person int64
	if err := s.DB.QueryRow(ctx, `INSERT INTO analysis.persons (person_id, name) VALUES (7, 'P') RETURNING person_id`).Scan(&person); err != nil {
		t.Fatal(err)
	}
	erase(core.PersonalErasure{RequestID: "p-done", Subject: core.ErasurePerson, SubjectID: fmt.Sprintf("person:%d", person)})
	if st := erase(accountErasure("r-taken", erOther, erRep)); st["refused"] != 1 {
		t.Fatalf("a replacement that stands for somebody else: %v", st)
	}
	if n := count(t, s, `SELECT count(*) FROM analysis.content_items WHERE source_id = $1`, erOther); n != 1 {
		t.Fatal("a refused erasure changed data")
	}
	if n := count(t, s, `SELECT count(*) FROM analysis.erasures WHERE request_id = 'r-taken' AND subject_key IS NULL AND replacement_id IS NULL`); n != 1 {
		t.Fatal("the refused request keeps its subject")
	}
	if err := s.RefuseInvalidErasure(ctx, core.PersonalErasure{RequestID: "r-bad", Subject: core.ErasureAccount, Platform: "ig"}); err != nil {
		t.Fatal(err)
	}
	got := finish()
	for id, want := range map[string]lifecyclev1.ErasureResult{"r-done": resDone, "r-none": resNothing, "p-none": resNothing, "p-done": resDone,
		"r-taken": resRefused, "r-bad": resRefused} {
		if got[id].GetResult() != want {
			t.Errorf("%s: %v, want %s", id, got[id], want)
		}
	}
	if len(got) != 6 || got["r-taken"].GetReason() != lifecyclev1.ErasureRefusal_ERASURE_REFUSAL_REPLACEMENT_TAKEN ||
		got["r-bad"].GetReason() != lifecyclev1.ErasureRefusal_ERASURE_REFUSAL_INVALID || got["r-bad"].GetPlatform() != "ig" {
		t.Errorf("answers: %v", got)
	}

	// A refused request isn't tried again, not by hand either.
	if n, err := s.ApplyPendingErasures(ctx, 10, ContractConsumer); err != nil || n != 0 {
		t.Fatalf("applied %d %v", n, err)
	}
	if n, _ := s.PendingErasures(ctx); n != 0 {
		t.Fatalf("%d pending", n)
	}
	if _, err := s.ApplyErasureRequest(ctx, "r-taken", ContractConsumer); err == nil || !strings.Contains(err.Error(), "refused") {
		t.Fatalf("by hand: %v", err)
	}
	// An invalid record under an applied request's ID doesn't take its answer
	// back.
	if err := s.RefuseInvalidErasure(ctx, core.PersonalErasure{RequestID: "r-done", Subject: core.ErasureAccount, Platform: "tt"}); err != nil {
		t.Fatal(err)
	}
	// Sent again, corrected, it is applied.
	erase(accountErasure("r-taken", erOther, "tt:account:erased:r3"))
	got = finish()
	if len(got) != 1 || got["r-taken"].GetResult() != resDone || got["r-taken"].GetEventId() != "r-taken:analysis:2" {
		t.Fatalf("after the correction: %v", got)
	}
	rows, err := s.RecordedErasures(ctx, 10)
	if err != nil {
		t.Fatal(err)
	}
	for _, r := range rows {
		if r.RequestID == "r-taken" && (r.Answer != ErasureAnswerDone || r.Refusal != "") || r.RequestID == "r-bad" && r.Answer != "refused_invalid" {
			t.Errorf("listed: %+v", r)
		}
	}
}

// TestAnswerErasureRetries: an answer Kafka refuses stays queued and goes out
// later, and holds back no other request's answer.
func TestAnswerErasureRetries(t *testing.T) {
	s := applyStore(t)
	ctx := context.Background()
	if _, err := s.ErasePersonal(ctx, accountErasure("a", "tt:account:901", "tt:account:erased:a"), ContractConsumer); err != nil {
		t.Fatal(err)
	}
	if n, err := s.AnswerErasures(ctx, 10); err != nil || n[ErasureAnswerNothing] != 1 {
		t.Fatalf("%v %v", n, err)
	}
	if _, failed, err := s.DrainOutbox(ctx, 10, func(_ context.Context, recs []OutboxRecord) []error {
		return []error{errors.New("not authorized")}
	}); err != nil || failed != 1 {
		t.Fatalf("%d failed, %v", failed, err)
	}
	if n, _ := s.UnansweredErasures(ctx); n != 1 {
		t.Fatalf("%d waiting, want the refused answer", n)
	}
	if _, err := s.ErasePersonal(ctx, accountErasure("b", "tt:account:902", "tt:account:erased:b"), ContractConsumer); err != nil {
		t.Fatal(err)
	}
	if n, err := s.AnswerErasures(ctx, 10); err != nil || n[ErasureAnswerNothing] != 1 {
		t.Fatalf("held back by another answer: %v %v", n, err)
	}
	if _, err := s.DB.Exec(ctx, `UPDATE analysis.outbox SET not_before = now()`); err != nil {
		t.Fatal(err)
	}
	if n, _, err := s.DrainOutbox(ctx, 10, func(context.Context, []OutboxRecord) []error { return nil }); err != nil || n != 2 {
		t.Fatalf("%d sent, %v", n, err)
	}
	if n, _ := s.UnansweredErasures(ctx); n != 0 {
		t.Fatalf("%d waiting", n)
	}
}

// TestRecordModeKeepsRefusals: in record mode nothing is applied and nothing
// answered (the app asks for answers in apply mode only); an invalid request
// is kept to be answered then, and one sent again, corrected, waits like any
// other.
func TestRecordModeKeepsRefusals(t *testing.T) {
	s := applyStore(t)
	s.ErasureMode = config.ErasureRecord
	ctx := context.Background()
	bad := core.PersonalErasure{RequestID: "r1", Subject: core.ErasureAccount, Platform: "tt"}
	if err := s.RefuseInvalidErasure(ctx, bad); err != nil {
		t.Fatal(err)
	}
	if n, _ := s.PendingErasures(ctx); n != 0 {
		t.Fatalf("%d pending", n)
	}
	if _, err := s.ErasePersonal(ctx, accountErasure("r1", erSubject, erRep), ContractConsumer); err != nil {
		t.Fatal(err)
	}
	if err := s.RefuseInvalidErasure(ctx, bad); err != nil {
		t.Fatal(err)
	}
	if n, _ := s.PendingErasures(ctx); n != 1 {
		t.Fatalf("%d pending, want the corrected request", n)
	}
	if got := answer(t, s); len(got) != 0 {
		t.Fatalf("a recorded request was answered: %v", got)
	}
	s.ErasureMode = config.ErasureOff
	if err := s.RefuseInvalidErasure(ctx, core.PersonalErasure{RequestID: "r2", Subject: core.ErasurePerson}); err != nil {
		t.Fatal(err)
	}
	if n := count(t, s, `SELECT count(*) FROM analysis.erasures`); n != 1 {
		t.Fatalf("%d requests kept, want 1", n)
	}
}

// TestEraseSoundCovers: the cover of a sound a person made is often their
// profile picture, so it goes with them: its analysis, faces and crops, and
// any that comes later. Another account's sound stays.
func TestEraseSoundCovers(t *testing.T) {
	s := applyStore(t)
	ctx := context.Background()
	cover := func(id, maker string) core.MediaJob {
		return core.MediaJob{MediaID: "tt:media:" + id, OwnerContentID: "tt:audio:" + id, OwnerKind: "audio", SourceID: maker, Platform: "tiktok",
			Kind: "image", Role: "cover", Bucket: "b", Key: id, AckFormat: core.AckContract}
	}
	mine, theirs := cover("1", erSubject), cover("2", erOther)
	for i, j := range []core.MediaJob{mine, theirs} {
		if _, err := s.InsertMediaJobs(ctx, []*core.MediaJob{&j}, ContractConsumer); err != nil {
			t.Fatal(err)
		}
		if err := s.FinishMedia(ctx, MediaResult{Job: j, Consumer: ContractConsumer, Result: core.MediaResult{Description: "وجه"},
			Prov: core.Provenance{Provider: "p", Model: "m", Route: core.RouteImage, AnalyzedAt: time.Now()}}); err != nil {
			t.Fatal(err)
		}
		storeJob(t, s, i+1, j)
	}
	st, err := s.ErasePersonal(ctx, accountErasure("r1", erSubject, erRep), ContractConsumer)
	if err != nil || st["pictures"] != 1 || st["picture_analyses"] != 1 || st["picture_faces"] != 1 {
		t.Fatalf("%v %v", st, err)
	}
	for _, tb := range []string{"media_jobs", "media_analyses", "face_media"} {
		if n := count(t, s, `SELECT count(*) FROM analysis.`+tb+` WHERE media_id = $1`, mine.MediaID); n != 0 {
			t.Errorf("%s keeps the erased maker's cover", tb)
		}
		if n := count(t, s, `SELECT count(*) FROM analysis.`+tb+` WHERE media_id = $1`, theirs.MediaID); n != 1 {
			t.Errorf("%s lost another maker's cover", tb)
		}
	}
	if n := count(t, s, `SELECT count(*) FROM analysis.face_crop_deletes`); n != 1 {
		t.Errorf("%d crops to delete, want 1", n)
	}
	later := cover("3", erSubject)
	if n, err := s.InsertMediaJobs(ctx, []*core.MediaJob{&later}, ContractConsumer); err != nil || n != 0 {
		t.Errorf("a later cover was kept: %d %v", n, err)
	}
}
