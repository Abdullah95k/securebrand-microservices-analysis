package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"io"
	"os"
	"strconv"
	"strings"
	"time"

	"github.com/abdullah95k/securebrand-microservices-analysis/internal/app"
	"github.com/abdullah95k/securebrand-microservices-analysis/internal/core"
	"github.com/abdullah95k/securebrand-microservices-analysis/internal/media"
	"github.com/abdullah95k/securebrand-microservices-analysis/internal/pipeline"
	"github.com/abdullah95k/securebrand-microservices-analysis/internal/platform/s3x"
)

// serverLoad is "sb-analysis server-load".
type serverLoad struct {
	load   pipeline.ServerLoad
	levels string
	rounds int
	need   int
	// pictures: our own stored pictures of the last days, not made-up comments.
	pictures bool
	days     int
}

func serverLoadCmd(args []string) error {
	var c serverLoad
	fs := flag.NewFlagSet("server-load", flag.ExitOnError)
	fs.StringVar(&c.load.Provider, "provider", "textserver", "the server (analysis.providers, one with server: vllm)")
	fs.StringVar(&c.load.Model, "model", "", "the model it runs")
	fs.StringVar(&c.levels, "at-once", "4,8,16,32", "how many requests at once, comma-separated: each is measured")
	fs.IntVar(&c.rounds, "rounds", 3, "requests one after another in each place")
	fs.IntVar(&c.load.Comments, "comments", 20, "made-up comments in a request")
	fs.BoolVar(&c.load.SkipEmpty, "skip-empty", false, "answers without the fields that have nothing to say, also while analysis.answers.skip_empty is off")
	fs.BoolVar(&c.pictures, "pictures", false, "requests about our own stored pictures, one each, as the image route sends them, instead of made-up comments; they go to that server alone")
	fs.IntVar(&c.days, "days", 3, "with --pictures: those announced in the last days")
	fs.IntVar(&c.need, "need", 0, "the comments (or pictures) a day it must read: prints what share of its time they take")
	fs.Uint64Var(&c.load.Seed, "seed", 1, "another seed makes up other comments, or draws other pictures")
	return withApp("server-load", args, fs, func(ctx context.Context, a *app.App) error {
		if err := a.RefreshTaxonomy(ctx); err != nil {
			return err
		}
		c.load.P = a.Pipeline
		route := core.RouteComment
		if c.pictures {
			route = core.RouteImage
		}
		if c.load.Model == "" { // the route's, once it is there
			if r := a.Cfg.Analysis.Routes[route]; r.Provider == c.load.Provider {
				c.load.Model = r.Model
			}
		}
		if !c.pictures {
			return c.run(ctx, nil, os.Stdout)
		}
		if err := a.RefreshEntities(ctx); err != nil {
			return err
		}
		files, err := openFiles(ctx, a)
		if err != nil {
			return err
		}
		return c.run(ctx, files, os.Stdout)
	})
}

// openFiles opens the storage that the collectors put their files in.
func openFiles(ctx context.Context, a *app.App) (media.Objects, error) {
	s := a.Cfg.S3
	s3, err := s3x.Open(ctx, s.Endpoint, s.AccessKey, s.SecretKey, s.Region, s.UseSSL)
	if err != nil {
		return nil, err
	}
	return media.MinioObjects{Client: s3}, nil
}

func (c serverLoad) run(ctx context.Context, files media.Objects, w io.Writer) error {
	var levels []int
	for s := range strings.SplitSeq(c.levels, ",") {
		n, err := strconv.Atoi(strings.TrimSpace(s))
		if err != nil || n < 1 || n > 256 {
			return fmt.Errorf("--at-once: %q is no number from 1 to 256", s)
		}
		levels = append(levels, n)
	}
	if c.rounds < 1 {
		return errors.New("--rounds must be at least 1")
	}
	if err := c.load.Check(); err != nil {
		return err
	}
	each, asked := "comment", fmt.Sprintf("made-up comments, %d in a request", c.load.Comments)
	if c.pictures {
		each, asked = "picture", "our own pictures, one a request"
		n := 1 // the first request's
		for _, l := range levels {
			n += l * c.rounds
		}
		var err error
		if c.load.Pictures, err = (&media.Worker{P: c.load.P, Objects: files, Cfg: c.load.P.Cfg.Media}).LoadPictures(ctx, n, time.Now().AddDate(0, 0, -c.days), c.load.Seed); err != nil {
			return err
		}
		if have := len(c.load.Pictures); have < n {
			return fmt.Errorf("%d pictures with their files still there, and %d are needed, each asked about once: fewer --at-once or --rounds, or more --days", have, n)
		}
	}
	// The server reads the instructions once before anything is measured.
	first, err := c.load.Level(ctx, 1, 1)
	if err != nil {
		return err
	}
	if first.Failed > 0 {
		return fmt.Errorf("the first request failed: %w", first.Err)
	}
	o := &ew{w: w}
	o.printf("%s at %s: %s\n\n", c.load.Model, c.load.Provider, asked)
	o.printf("%7s %8s %6s %10s %8s %8s %8s %10s %14s %10s", "at once", "requests", "failed", "tokens/s", "median", "95 in 100", "tokens", "unreadable", each+"s a day", "from cache")
	if c.need > 0 {
		o.printf(" %8s", "its time")
	}
	o.printf("\n")
	for _, n := range levels {
		l, err := c.load.Level(ctx, n, n*c.rounds)
		if err != nil {
			return errors.Join(err, o.err)
		}
		in := l.Usage.InputTokens + l.Usage.CacheReadTokens
		o.printf("%7d %8d %6d %10.0f %7.0fs %8.0fs %8.0f %9.1f%% %14.0f %9.0f%%", n, l.Requests, l.Failed, l.PerSecond, l.Median.Seconds(), l.Slow.Seconds(),
			l.TokensEach(), 100*float64(l.Unread)/float64(max(l.Asked, 1)), l.PerDay(), 100*float64(l.Usage.CacheReadTokens)/float64(max(in, 1)))
		if c.need > 0 && l.PerDay() > 0 {
			o.printf(" %7.0f%%", 100*float64(c.need)/l.PerDay())
		}
		o.printf("\n")
		if l.Failed > 0 {
			o.printf("        the last failure: %v\n", l.Err)
		}
		if l.Failed == l.Requests {
			return errors.Join(errors.New("no request was answered"), o.err)
		}
	}
	o.printf("\ntokens: written about a %s. tokens/s: while every place was taken. Over about 70%% of its time nothing is left for a busy evening.\n", each)
	o.printf("0%% from the cache: the server runs without --enable-prompt-tokens-details, or keeps nothing of what it has read.\n")
	if timeout := c.load.P.Cfg.Providers[c.load.Provider].Timeout; timeout > 0 {
		o.printf("A request may take %s (analysis.providers.%s.timeout).\n", timeout.Round(time.Second), c.load.Provider)
	}
	return o.err
}
