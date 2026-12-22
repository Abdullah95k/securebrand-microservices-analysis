package store

import (
	"testing"
	"time"

	"github.com/abdullah95k/securebrand-contracts/conformance"
	analysisv1 "github.com/abdullah95k/securebrand-contracts/gen/go/securebrand/analysis/v1"

	"github.com/abdullah95k/securebrand-microservices-analysis/internal/core"
)

// TestMatchedBy (contracts v1.4.0, the master's confirmation of 20 Dec):
// a text mention of an entity the entity finder saw in the text was found
// by keyword (score 1); any other mention, an unlinked one, and every
// image or video mention, by the AI (score: the model's confidence, kept
// within 0 to 1). Each topic is an AI topic match with score 0. The
// records pass the contract's checks.
func TestMatchedBy(t *testing.T) {
	at := time.Now().UTC()
	it := &core.Item{ContentID: "fb:comment:1", Platform: "facebook", Kind: core.KindComment, SourceID: "fb:account:9",
		ThreadID: "fb:post:1", ParentID: "fb:post:1", AuthorID: "fb:account:5", CreatedAt: at, Version: 1}
	x := &core.Result{Lang: "ar", Sentiment: "negative", Topics: []string{"services.network", "pricing"},
		Entities: []core.Entity{
			{ID: "asiacell", Name: "Asiacell", Type: "brand", Sentiment: "negative", Confidence: 0.7}, // the finder saw it
			{ID: "zain", Name: "Zain", Type: "brand", Confidence: 0.6},                                // the model alone
			{Name: "سوق الشورجة", Type: "place", Confidence: 1.4},                                     // unlinked; confidence kept to 1
			{ID: "korek", Name: "Korek", Type: "brand", Origin: "image", Confidence: 0.5},             // seen in an image
		}}
	p := &core.Provenance{Provider: "p", Model: "m", Lane: core.LaneBatch, AnalyzedAt: at,
		MatchedEntityIDs: []string{"asiacell"}, KeywordEntityIDs: []string{"asiacell", "korek"}}
	ev := ItemEvent(it, x, p, core.RouteComment, []byte{1}, 1)
	want := []struct {
		by    string
		score float32
	}{{"keyword", 1}, {"ai", 0.6}, {"ai", 1}, {"ai", 0.5}}
	for i, w := range want {
		if e := ev.GetEntities()[i]; e.GetMatchedBy() != w.by || e.GetMatchScore() != w.score {
			t.Fatalf("entity %d: %q %v, want %q %v", i, e.GetMatchedBy(), e.GetMatchScore(), w.by, w.score)
		}
	}
	tm := ev.GetTopicMatches()
	if len(tm) != 2 || tm[0].GetTopicId() != "services.network" || tm[1].GetMatchedBy() != "ai" || tm[1].GetScore() != 0 {
		t.Fatalf("topic matches %+v", tm)
	}
	if err := conformance.ItemAnalysis(ev, conformance.Options{}); err != nil {
		t.Fatalf("conformance: %v", err)
	}

	m := mediaEvent(&MediaResult{Job: core.MediaJob{MediaID: "fb:media:1", OwnerContentID: "fb:post:1", SourceID: "fb:account:9", Kind: "photo"},
		Result: core.MediaResult{Description: "x", Entities: []core.Entity{{ID: "asiacell", Name: "Asiacell", Type: "brand", Origin: "image", Confidence: 0.8}},
			QRCodes: []core.QRCode{{Kind: core.QRLink, Content: "https://wa.me/9647701234567", Domain: "wa.me", Phone: "+9647701234567", FrameMS: 2000},
				{Kind: core.QRPhone, Phone: "+9647701234567"}, {Kind: core.QRPayment, Content: "Shop", MerchantID: "S1", Withheld: true},
				{Kind: core.QRWiFi, Content: "Cafe", Withheld: true}, {Kind: core.QROther, Withheld: true}}},
		Prov:   core.Provenance{Provider: "p", Model: "m", Route: core.RouteImage, AnalyzedAt: at}}, 1)
	if e := m.GetEntities()[0]; e.GetMatchedBy() != "ai" || e.GetMatchScore() != 0.8 {
		t.Fatalf("media mention %q %v", e.GetMatchedBy(), e.GetMatchScore())
	}
	if err := conformance.MediaAnalysis(m, conformance.Options{}); err != nil {
		t.Fatalf("media conformance: %v", err)
	}
	q := m.GetQrCodes()
	if len(q) != 5 || q[0].GetKind() != analysisv1.QrKind_QR_KIND_LINK || q[0].GetDomain() != "wa.me" || q[0].GetPhone() == "" || q[0].GetFrameMs() != 2000 ||
		q[2].GetMerchantId() != "S1" || !q[3].GetContentWithheld() || q[4].GetKind() != analysisv1.QrKind_QR_KIND_OTHER {
		t.Fatalf("QR codes %v", q)
	}
}
