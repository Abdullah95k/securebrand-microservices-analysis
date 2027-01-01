package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"io"
	"os"
	"text/tabwriter"

	"github.com/abdullah95k/securebrand-microservices-analysis/internal/app"
	"github.com/abdullah95k/securebrand-microservices-analysis/internal/media"
	"github.com/abdullah95k/securebrand-microservices-analysis/internal/pipeline"
	"github.com/abdullah95k/securebrand-microservices-analysis/internal/platform/s3x"
)

// mediaCoversCmd reads some posts' covers and videos in requests of their own and
// together in one (analysis.media.video.with_cover), twice each, and prints
// what the one request keeps of what the cover gives today. It makes paid
// calls, inside the day's budget; it stores no reading and takes no file from
// the queue. Counts only.
func mediaCoversCmd(args []string) error {
	c := media.CoverTrial{}
	fs := flag.NewFlagSet("media-compare covers", flag.ExitOnError)
	fs.IntVar(&c.Posts, "posts", 150, "posts to read, of those whose cover and video both wait")
	fs.Uint64Var(&c.Seed, "seed", 1, "another seed draws other posts")
	fs.Float64Var(&c.MaxUSD, "max-usd", 1, "stop above this cost")
	return withApp("media-compare", args, fs, func(ctx context.Context, a *app.App) error {
		if err := a.RefreshTaxonomy(ctx); err != nil {
			return err
		}
		if err := a.RefreshEntities(ctx); err != nil {
			return err
		}
		m := a.Cfg.S3
		s3, err := s3x.Open(ctx, m.Endpoint, m.AccessKey, m.SecretKey, m.Region, m.UseSSL)
		if err != nil {
			return err
		}
		c.W = &media.Worker{P: a.Pipeline, Objects: media.MinioObjects{Client: s3}, Cfg: a.Cfg.Analysis.Media}
		return compareCovers(ctx, &c, os.Stdout)
	})
}

func compareCovers(ctx context.Context, c *media.CoverTrial, w io.Writer) error {
	p := c.W.P
	if c.Posts < 1 || c.MaxUSD <= 0 {
		return errors.New("--posts and --max-usd must be above 0")
	}
	if ok, err := p.Budget.Allow(ctx, pipeline.RouteCompare, c.MaxUSD, false); err != nil {
		return err
	} else if !ok {
		return fmt.Errorf("today's budget doesn't have $%.2f any more", c.MaxUSD)
	}
	posts, ways, gone, asked := c.Run(ctx)
	if len(posts) == 0 {
		return errors.Join(asked, fmt.Errorf("no post read: %d had a file that is gone or can't be read", gone))
	}
	// What was answered is shown, however it ended.
	return errors.Join(asked, printCovers(w, posts, ways, gone))
}

func printCovers(w io.Writer, posts []media.CoverReading, ways [3]media.CoverWay, gone int) error {
	kinds, read := media.CoverCounts(posts)
	o := &ew{w: w}
	o.printf("%d posts with a cover and a video, each read twice every way; %d of them have all six answers and are counted below\n", len(posts), read)
	o.printf("%d others passed over: a file gone or unreadable. What is said in the videos is in none of the requests\n\n", gone)
	table := func(head string, rows func(t *ew)) error {
		if o.err != nil {
			return o.err
		}
		tw := tabwriter.NewWriter(w, 2, 4, 2, ' ', 0)
		t := &ew{w: tw}
		t.printf("%s\n", head)
		rows(t)
		t.printf("\n")
		return errors.Join(t.err, tw.Flush())
	}
	if err := table("way\trequests\tfailed\tfixed\tpictures and text\tanswer\t1,000 posts in real time\tin batches", func(t *ew) {
		usd := func(x media.CoverWay) float64 { return 1000 * x.USD / float64(max(x.Requests-x.Failed, 1)) }
		for _, x := range ways {
			n := max(x.Requests-x.Failed, 1)
			t.printf("%s\t%d\t%d\t%d\t%d\t%d\t$%.3f\t$%.3f\n", x.Name, x.Requests, x.Failed, (x.Usage.CacheReadTokens+x.Usage.CacheWriteTokens)/n,
				x.Usage.InputTokens/n, x.Usage.OutputTokens/n, usd(x), usd(x)/2)
		}
		saved := usd(ways[0]) + usd(ways[1]) - usd(ways[2])
		t.printf("saved by one request\t\t\t\t\t\t$%.3f\t$%.3f\n", saved, saved/2)
	}); err != nil {
		return err
	}
	today, together := media.CoverText(posts)
	if err := table("a post has\ttoday, cover and video\tin one request", func(t *ew) {
		for _, k := range kinds {
			t.printf("%s\t%.2f\t%.2f\n", k.Name, k.Today, k.Together)
		}
		t.printf("characters of text\t%.0f\t%.0f\n", today, together)
	}); err != nil {
		return err
	}
	shares := func(of func(media.CoverKind) media.Share) func(t *ew) {
		return func(t *ew) {
			for _, k := range kinds {
				s := of(k)
				verdict := "within the noise"
				switch {
				case s.Of == 0:
					verdict = "none"
				case s.Lost():
					verdict = "LOST MORE THAN THE NOISE"
				}
				t.printf("%s\t%.1f%%\t%.1f%%\t%+.1f ± %.1f\t%s\n", k.Name, 100*s.Again, 100*s.Kept, 100*(s.Kept-s.Again), 100*s.Margin, verdict)
			}
		}
	}
	if err := table("of all that a reading of today gives\tanother one of today gives again\tone request gives\tdifference\t",
		shares(func(k media.CoverKind) media.Share { return k.All })); err != nil {
		return err
	}
	if err := table("of what only the cover gives\tthe cover again\tone request gives\tdifference\t",
		shares(func(k media.CoverKind) media.Share { return k.Only })); err != nil {
		return err
	}
	if err := table("only the cover gives\tin so many of 100 posts\tsurely (both readings of the cover, none of the video)\tof those, one request gives", func(t *ew) {
		for _, k := range kinds {
			t.printf("%s\t%.0f\t%d\t%.1f%%\n", k.Name, k.CoverPosts, k.Sure.Of, 100*k.Sure.Kept)
		}
	}); err != nil {
		return err
	}
	again, with, margin := media.CoverMoods(posts)
	o.printf("the video's mood differs between two readings of the video alone in %.1f of 100 posts, and with the cover in %.1f (%+.1f ± %.1f)\n\n",
		100*again, 100*with, 100*(with-again), 100*margin)
	for _, k := range kinds {
		if !k.Decides {
			continue
		}
		verdict := "PASSES"
		if read == 0 || k.All.Lost() || k.Only.Lost() {
			verdict = "DOESN'T PASS"
		}
		o.printf("%s: %s\n", k.Name, verdict)
	}
	return o.err
}
