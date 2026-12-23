package store

import (
	"context"
	"testing"
	"time"

	analysisv1 "github.com/abdullah95k/securebrand-contracts/gen/go/securebrand/analysis/v1"

	"github.com/abdullah95k/securebrand-microservices-analysis/internal/core"
	"github.com/abdullah95k/securebrand-microservices-analysis/internal/testenv"
	"github.com/abdullah95k/securebrand-microservices-analysis/internal/topics"
)

// TestPublishedRecordsCarryNames (contracts v1.3.0/v1.4.0; the owner, 20
// Dec 2026: names, not only IDs): analysis.result.v1 carries the account's
// and the author's handle and name, read from analysis.accounts (an item
// loaded for analysis has no names of its own); an author the platform
// hid gets none. analysis.media.v1 carries the account's names and, for
// a comment's file, the comment's author (ID, handle, name); a post's file
// by the account itself has no author. analysis.author.v1 carries the
// author's names.
func TestPublishedRecordsCarryNames(t *testing.T) {
	s := testStore(t)
	testenv.VersionsFromOne(t, s.DB)
	ctx := context.Background()
	at := time.Now().UTC().Add(-time.Hour).Truncate(time.Second)
	page, user := "tt:account:7001", "tt:account:8001"
	accounts := []core.Account{{ID: page, Platform: "tiktok", Handle: "asiacell", DisplayName: "Asiacell"},
		{ID: user, Platform: "tiktok", Handle: "ali.k", DisplayName: "Ali K"}}
	post := &core.Item{ContentID: "tt:post:1", Platform: "tiktok", Kind: core.KindPost, SourceID: page, AuthorID: page,
		AuthorKey: []byte(page), CreatedAt: at, ObservedAt: at, Text: "عرض جديد", Status: core.StatusVisible, Version: 1, Accounts: accounts[:1]}
	cmt := &core.Item{ContentID: "tt:comment:1", Platform: "tiktok", Kind: core.KindComment, SourceID: page, ThreadID: post.ContentID,
		ParentID: post.ContentID, AuthorID: user, AuthorKey: []byte(user), CreatedAt: at, ObservedAt: at, Text: "الشبكة ضعيفة",
		Status: core.StatusVisible, Version: 1, Accounts: accounts}
	hidden := &core.Item{ContentID: "tt:comment:2", Platform: "tiktok", Kind: core.KindComment, SourceID: page, ThreadID: post.ContentID,
		ParentID: post.ContentID, CreatedAt: at, ObservedAt: at, Text: "تعليق", Status: core.StatusVisible, Version: 1, Accounts: accounts[:1]}
	items := []*core.Item{post, cmt, hidden}
	if _, err := s.Ingest(ctx, items, plan); err != nil {
		t.Fatal(err)
	}
	var results []ItemResult
	for _, it := range items {
		loaded := *it
		loaded.Accounts = nil // as an item loaded for analysis
		results = append(results, ItemResult{Item: loaded, Route: core.RouteComment, InputHash: loaded.InputHash(),
			Result: core.Result{Sentiment: "neutral"}, Prov: core.Provenance{Provider: "p", Model: "m", AnalyzedAt: time.Now()}})
	}
	if st, err := s.WriteResults(ctx, results, RequestOutcome{}); err != nil || st.Written != 3 {
		t.Fatalf("write: %+v %v", st, err)
	}
	got := map[string]*analysisv1.ItemAnalysis{}
	for _, m := range outboxOf(t, s, topics.AnalysisResult, func() *analysisv1.ItemAnalysis { return &analysisv1.ItemAnalysis{} }) {
		got[m.GetContentId()] = m
	}
	for id, want := range map[string][4]string{
		post.ContentID:   {"asiacell", "Asiacell", "asiacell", "Asiacell"},
		cmt.ContentID:    {"asiacell", "Asiacell", "ali.k", "Ali K"},
		hidden.ContentID: {"asiacell", "Asiacell", "", ""},
	} {
		m := got[id]
		if m == nil || m.GetAccountHandle() != want[0] || m.GetAccountName() != want[1] || m.GetAuthorHandle() != want[2] || m.GetAuthorName() != want[3] {
			t.Fatalf("%s: %+v", id, m)
		}
	}

	// Files: the comment's photo has the comment's author; the post's,
	// by the account itself, has none.
	jobs := []*core.MediaJob{
		{MediaID: "tt:media:c1", OwnerContentID: cmt.ContentID, Platform: "tiktok", SourceID: page, Kind: "comment_photo", Bucket: "b", Key: "c1", AckFormat: core.AckContract},
		{MediaID: "tt:media:p1", OwnerContentID: post.ContentID, Platform: "tiktok", SourceID: page, Kind: "photo", Bucket: "b", Key: "p1", AckFormat: core.AckContract},
	}
	if _, err := s.InsertMediaJobs(ctx, jobs, ContractConsumer); err != nil {
		t.Fatal(err)
	}
	for _, j := range jobs {
		if err := s.FinishMedia(ctx, MediaResult{Job: *j, Result: core.MediaResult{Description: "صورة"}, OwnerTime: at, Consumer: ContractConsumer,
			Prov: core.Provenance{Provider: "p", Model: "m", Route: core.RouteImage, AnalyzedAt: time.Now()}}); err != nil {
			t.Fatal(err)
		}
	}
	media := map[string]*analysisv1.MediaAnalysis{}
	for _, m := range outboxOf(t, s, topics.AnalysisMedia, func() *analysisv1.MediaAnalysis { return &analysisv1.MediaAnalysis{} }) {
		media[m.GetMediaId()] = m
	}
	if m := media["tt:media:c1"]; m == nil || m.GetAccountHandle() != "asiacell" || m.GetAccountName() != "Asiacell" ||
		m.GetAuthorId() != user || m.GetAuthorHandle() != "ali.k" || m.GetAuthorName() != "Ali K" {
		t.Fatalf("comment's photo: %+v", m)
	}
	if m := media["tt:media:p1"]; m == nil || m.GetAccountName() != "Asiacell" || m.GetAuthorId() != "" || m.GetAuthorName() != "" ||
		m.GetProvenance().GetAnalysisVersion() != 1 {
		t.Fatalf("post's photo: %+v", m)
	}
	// Analysed again, the file's record has the next version (consumers
	// keep the highest) and an event id of its own.
	if err := s.FinishMedia(ctx, MediaResult{Job: *jobs[1], Result: core.MediaResult{Description: "صورة ثانية"}, OwnerTime: at,
		Consumer: ContractConsumer, Prov: core.Provenance{Provider: "p", Model: "m", Route: core.RouteImage, AnalyzedAt: time.Now()}}); err != nil {
		t.Fatal(err)
	}
	again := outboxOf(t, s, topics.AnalysisMedia, func() *analysisv1.MediaAnalysis { return &analysisv1.MediaAnalysis{} })
	if m := again[len(again)-1]; m.GetMediaId() != "tt:media:p1" || m.GetProvenance().GetAnalysisVersion() != 2 || m.GetEventId() != "tt:media:p1:2" {
		t.Fatalf("analysed again: %+v", m)
	}

	// The author's bot level changes: the flag names the author.
	if err := s.OverrideAuthor(ctx, "tiktok", []byte(user), "bot", "test", ""); err != nil {
		t.Fatal(err)
	}
	flags := outboxOf(t, s, topics.AnalysisAuthor, func() *analysisv1.AuthorFlag { return &analysisv1.AuthorFlag{} })
	if len(flags) != 1 || flags[0].GetAuthorId() != user || flags[0].GetAuthorHandle() != "ali.k" || flags[0].GetAuthorName() != "Ali K" {
		t.Fatalf("author flags %+v", flags)
	}
}
