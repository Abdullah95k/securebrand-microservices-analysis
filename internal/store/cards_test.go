package store

import (
	"encoding/json"
	"testing"
	"time"

	"github.com/abdullah95k/securebrand-contracts/conformance"
	analysisv1 "github.com/abdullah95k/securebrand-contracts/gen/go/securebrand/analysis/v1"

	"github.com/abdullah95k/securebrand-microservices-analysis/internal/core"
	"github.com/abdullah95k/securebrand-microservices-analysis/internal/prompt"
	"github.com/abdullah95k/securebrand-microservices-analysis/internal/taxonomy"
)

// A screenshot and a news card reach the event whole, and whatever the
// model writes in their fields, the record passes the contract's checks.
func FuzzScreenshotAndCard(f *testing.F) {
	tax, err := taxonomy.Load("")
	if err != nil {
		f.Fatal(err)
	}
	f.Add(uint8(0), "DOWNLOAD 87.4 UPLOAD 12 PING 31", "87.4", "31", "Mbps", "2026-12-22", int64(90))
	f.Add(uint8(3), "فشل 25,000 IQD رقم 07701234567", "25,000", "", "IQD", "", int64(-5))
	f.Add(uint8(4), "عنوان الخبر 22/12/2026", "عنوان الخبر", "٢٢", "IQD", "2026-12-22", int64(1e18))
	f.Fuzz(func(t *testing.T, k uint8, ocr, a, b, c, date string, conf int64) {
		raw, err := json.Marshal(map[string]any{"ocr": ocr, "sent": "neutral",
			"ents": []any{map[string]any{"name": b, "type": "person_public", "sent": "neutral"}},
			"shot": []any{map[string]any{"kind": prompt.ScreenshotKinds[int(k)%len(prompt.ScreenshotKinds)], "name": b, "down": a, "up": b, "ping": b,
				"unit": "mbps", "amount": a, "currency": c, "error": ocr, "conf": conf}},
			"card": []any{map[string]any{"kind": prompt.NewsCardKinds[int(k)%len(prompt.NewsCardKinds)], "page": b, "text": a, "speaker": b, "date": date, "conf": conf}}})
		if err != nil {
			t.Skip()
		}
		r, _, err := prompt.ParseMedia(string(raw), tax, nil)
		if err != nil {
			t.Skip()
		}
		// As stored and read again.
		stored, err := json.Marshal(r)
		if err != nil {
			t.Fatal(err)
		}
		r = core.MediaResult{}
		if err := json.Unmarshal(stored, &r); err != nil {
			t.Fatal(err)
		}
		ev := mediaEvent(&MediaResult{Job: core.MediaJob{MediaID: "fb:media:1", OwnerContentID: "fb:post:1", SourceID: "fb:account:9", Kind: "photo"},
			Result: r, Prov: core.Provenance{Provider: "p", Model: "m", Route: core.RouteImage, AnalyzedAt: time.Now()}}, 1)
		if err := conformance.MediaAnalysis(ev, conformance.Options{}); err != nil {
			t.Fatalf("%v\nscreenshot %v\ncard %v", err, ev.GetScreenshot(), ev.GetNewsCard())
		}
	})
}

func TestScreenshotAndCardEvent(t *testing.T) {
	v := func(f float64) *float64 { return &f }
	ev := mediaEvent(&MediaResult{Job: core.MediaJob{MediaID: "fb:media:1", OwnerContentID: "fb:post:1", SourceID: "fb:account:9", Kind: "photo"},
		Result: core.MediaResult{
			Screenshot: &core.Screenshot{Kind: core.ShotFailedPayment, EntityID: "bank", EntityName: "Bank", DownloadMbps: v(1), UploadMbps: v(2), PingMS: v(3),
				Amount: v(25000), Currency: "IQD", ErrorText: "Error 51", Confidence: 0.5},
			NewsCard: &core.NewsCard{Kind: core.CardQuote, ClaimedID: "outlet", ClaimedName: "Outlet", Headline: "Words", SpeakerID: "min", SpeakerName: "Minister",
				PrintedDate: "2026-12-22", Confidence: 0.25}},
		Prov: core.Provenance{Provider: "p", Model: "m", Route: core.RouteImage, AnalyzedAt: time.Now()}}, 1)
	if err := conformance.MediaAnalysis(ev, conformance.Options{}); err != nil {
		t.Fatal(err)
	}
	s, c := ev.GetScreenshot(), ev.GetNewsCard()
	if s.GetKind() != analysisv1.ScreenshotKind_SCREENSHOT_KIND_FAILED_PAYMENT || s.GetEntityId() != "bank" || s.GetEntityName() != "Bank" ||
		s.GetDownloadMbps() != 1 || s.GetUploadMbps() != 2 || s.GetPingMs() != 3 || s.GetAmount() != 25000 || s.GetCurrency() != "IQD" ||
		s.GetErrorText() != "Error 51" || s.GetConfidence() != 0.5 {
		t.Errorf("screenshot %v", s)
	}
	if c.GetKind() != analysisv1.NewsCardKind_NEWS_CARD_KIND_QUOTE || c.GetClaimedEntityId() != "outlet" || c.GetClaimedName() != "Outlet" ||
		c.GetHeadline() != "Words" || c.GetSpeakerEntityId() != "min" || c.GetSpeakerName() != "Minister" || c.GetPrintedDate() != "2026-12-22" || c.GetConfidence() != 0.25 {
		t.Errorf("card %v", c)
	}
	// Every kind the model may choose has the contract's.
	for _, k := range prompt.ScreenshotKinds {
		if shotKinds[k] == 0 {
			t.Errorf("screenshot kind %s", k)
		}
	}
	for _, k := range prompt.NewsCardKinds {
		if cardKinds[k] == 0 {
			t.Errorf("card kind %s", k)
		}
	}
}
