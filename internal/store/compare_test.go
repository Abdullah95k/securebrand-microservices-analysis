package store

import (
	"context"
	"fmt"
	"sync"
	"testing"

	"github.com/abdullah95k/securebrand-microservices-analysis/internal/core"
)

func TestSaveMediaComparison(t *testing.T) {
	s := testStore(t)
	ctx := context.Background()
	const images, limit = 8, 5
	for i := range images {
		if _, err := s.DB.Exec(ctx, `INSERT INTO analysis.media_analyses (media_id, platform, kind, analyzed_at, provider, model, prompt_version,
			taxonomy_version, result) VALUES ($1, 'tiktok', 'image', now(), 'fake', 'today', 'p5', 't1', '{}')`, fmt.Sprintf("tt:media:%d", i)); err != nil {
			t.Fatal(err)
		}
	}
	save := func(id string) bool {
		ok, err := s.SaveMediaComparison(ctx, MediaComparison{MediaID: id, Platform: "tiktok", Kind: "content", Provider: "own", Model: "m",
			Outcome: CompareOK, PromptVersion: "p5", TaxonomyVersion: "t1", ReferenceModel: "today",
			Reference: core.MediaResult{Sentiment: "negative"}, Result: &core.MediaResult{Sentiment: "neutral"}}, limit)
		if err != nil {
			t.Error(err)
		}
		return ok
	}
	// An image whose analysis went (erased) meanwhile isn't kept.
	if save("tt:media:gone") {
		t.Fatal("kept without its analysis")
	}
	// Several processes at once never pass the limit.
	var wg sync.WaitGroup
	for i := range images {
		wg.Add(1)
		go func() {
			defer wg.Done()
			save(fmt.Sprintf("tt:media:%d", i))
		}()
	}
	wg.Wait()
	cs, err := s.MediaComparisons(ctx, "m")
	if err != nil || len(cs) != limit || cs[0].Reference.Sentiment != "negative" || cs[0].Result.Sentiment != "neutral" {
		t.Fatalf("%d kept, %v", len(cs), err)
	}
	// It goes with its analysis.
	if _, err := s.DB.Exec(ctx, `DELETE FROM analysis.media_analyses WHERE media_id = $1`, cs[0].MediaID); err != nil {
		t.Fatal(err)
	}
	if n, err := s.MediaCompared(ctx); err != nil || n != limit-1 {
		t.Fatalf("%d left, %v", n, err)
	}
}
