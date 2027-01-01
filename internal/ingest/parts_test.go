package ingest

import (
	"context"
	"fmt"
	"slices"
	"sync"
	"testing"
	"time"

	"github.com/twmb/franz-go/pkg/kadm"
	"github.com/twmb/franz-go/pkg/kgo"

	"github.com/abdullah95k/securebrand-microservices-analysis/internal/adapter"
	"github.com/abdullah95k/securebrand-microservices-analysis/internal/platform/kafka"
	"github.com/abdullah95k/securebrand-microservices-analysis/internal/testenv"
	"github.com/abdullah95k/securebrand-microservices-analysis/internal/topics"
)

// TestPartsReadEveryTopicOnce: the two readers together read what one does,
// each topic once, and the comments' one reads nothing that must not wait.
func TestPartsReadEveryTopicOnce(t *testing.T) {
	for _, inputs := range [][]string{{"content"}, {"content", "fb-media"}, {"fb"}} {
		dec := adapter.NewDecoder(inputs)
		dec.CommentMetrics, dec.Candidates = true, true
		all := topicsOf(dec, true, PartAll)
		first, comments := topicsOf(dec, true, PartFirst), topicsOf(dec, true, PartComments)
		both := append(slices.Clone(first), comments...)
		slices.Sort(all)
		slices.Sort(both)
		if !slices.Equal(all, both) {
			t.Errorf("%v: the two readers read %v, one reads %v", inputs, both, all)
		}
		if len(first) == 0 || len(comments) == 0 {
			t.Errorf("%v: a reader without topics: %v and %v", inputs, first, comments)
		}
		for _, tp := range append(append(dec.PostTopics(), dec.MediaTopics()...), topics.Erasure) {
			if slices.Contains(comments, tp) {
				t.Errorf("%v: %s waits behind the comments", inputs, tp)
			}
		}
	}
	dec := adapter.NewDecoder([]string{"content"})
	dec.CommentMetrics = true
	if got, want := topicsOf(dec, true, PartComments), []string{topics.ContentComment, topics.ContentMetrics}; !slices.Equal(got, want) {
		t.Errorf("the comments' reader reads %v, want %v", got, want)
	}
}

// TestShares: a post's records stay with one worker in their order, none is
// lost, and the posts spread over the workers.
func TestShares(t *testing.T) {
	var recs []*kgo.Record
	for i := range 4000 {
		recs = append(recs, &kgo.Record{Key: fmt.Appendf(nil, "tt:post:%d", i%200), Offset: int64(i)})
	}
	recs = append(recs, &kgo.Record{Offset: 4000}, &kgo.Record{Offset: 4001}) // without a key
	got := shares(recs, 4)
	if len(got) != 4 {
		t.Fatalf("%d shares, want 4", len(got))
	}
	worker, n := map[string]int{}, 0
	for w, share := range got {
		last := int64(-1)
		for _, r := range share {
			if was, ok := worker[string(r.Key)]; ok && was != w {
				t.Fatalf("%q is with workers %d and %d", r.Key, was, w)
			}
			worker[string(r.Key)] = w
			if r.Offset <= last {
				t.Fatalf("offset %d after %d", r.Offset, last)
			}
			last = r.Offset
			n++
		}
		if len(share) < 400 || len(share) > 1800 {
			t.Errorf("worker %d has %d of %d records", w, len(share), len(recs))
		}
	}
	if n != len(recs) {
		t.Errorf("%d records shared out, want %d", n, len(recs))
	}
	if one := shares(recs, 1); len(one) != 1 || len(one[0]) != len(recs) {
		t.Error("one worker doesn't get the whole batch")
	}
	// A batch of one post: one share, no empty ones.
	if one := shares(recs[:1], 4); len(one) != 1 || len(one[0]) != 1 {
		t.Errorf("a single record makes %d shares", len(one))
	}
}

// TestCommentsJoinAfterTheRest: the comments' reader stays out of the group
// until the other one is in. In first, it would keep posts and files out of it
// for as long as its first batch takes.
func TestCommentsJoinAfterTheRest(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), time.Minute)
	defer cancel()
	kc := kafka.ClientConfig{Brokers: testenv.Kafka(t), ClientID: "parts", TopicPrefix: testenv.TopicPrefix()}
	cl, err := kgo.NewClient(kc.Opts()...)
	if err != nil {
		t.Fatal(err)
	}
	defer cl.Close()
	adm := kadm.NewClient(cl)
	dec := adapter.NewDecoder([]string{"content"})
	for _, tp := range topicsOf(dec, true, PartAll) {
		if _, err := adm.CreateTopic(ctx, 2, 1, nil, kc.TopicPrefix+tp); err != nil {
			t.Fatal(err)
		}
	}
	cfg := Config{Kafka: kc, Group: "parts", Decoder: dec, Media: true, Part: PartFirst}
	first, err := New(cfg)
	if err != nil {
		t.Fatal(err)
	}
	cfg.Part, cfg.After = PartComments, first
	comments, err := New(cfg)
	if err != nil {
		t.Fatal(err)
	}
	var wg sync.WaitGroup
	run := func(c *Consumer) {
		wg.Go(func() {
			if err := c.Run(ctx); err != nil {
				t.Error(err)
			}
		})
	}
	members := func() int {
		gs, err := adm.DescribeGroups(ctx, kc.TopicPrefix+cfg.Group)
		if err != nil {
			t.Fatal(err)
		}
		return len(gs[kc.TopicPrefix+cfg.Group].Members)
	}
	run(comments)
	time.Sleep(3 * time.Second)
	if n := members(); n != 0 {
		t.Errorf("%d readers in the group before the first one runs", n)
	}
	run(first)
	for members() != 2 {
		if ctx.Err() != nil {
			t.Fatal("the two readers aren't both in the group")
		}
		time.Sleep(200 * time.Millisecond)
	}
	cancel()
	wg.Wait()
}
