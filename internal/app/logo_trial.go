package app

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"os"
	"path/filepath"
	"strconv"
	"time"

	"github.com/abdullah95k/securebrand-microservices-analysis/internal/logos"
	"github.com/abdullah95k/securebrand-microservices-analysis/internal/media"
	"github.com/abdullah95k/securebrand-microservices-analysis/internal/store"
)

// LogoTrial is a run of the logo finder's test (docs/design/logos.md).
type LogoTrial struct {
	Run    string
	Sample store.LogoSample
	// Copies: a smaller copy is kept of the first so many pictures drawn at
	// random, for the page a person looks at.
	Copies int
	// Quiet: from when to when it rests, in minutes of the day (the
	// service's time zone); both 0: never.
	QuietFrom, QuietTo int
	Server             *logos.Client
	Files              media.Objects
	// Wait: how long the server may take to start, or to come back.
	Wait time.Duration
}

// rest is how much longer the run rests at now.
func (c LogoTrial) rest(now time.Time) time.Duration {
	at := time.Duration(now.Hour())*time.Hour + time.Duration(now.Minute())*time.Minute + time.Duration(now.Second())*time.Second
	from, to := time.Duration(c.QuietFrom)*time.Minute, time.Duration(c.QuietTo)*time.Minute
	switch {
	case from == to:
		return 0
	case from < to && at >= from && at < to:
		return to - at
	case from > to && at >= from: // past midnight
		return 24*time.Hour - at + to
	case from > to && at < to:
		return to - at
	}
	return 0
}

// sleep rests when it is a quiet hour.
func (c LogoTrial) sleep(ctx context.Context, loc *time.Location) error {
	d := c.rest(time.Now().In(loc))
	if d == 0 {
		return nil
	}
	slog.Info("logos: resting", "minutes", int(d.Minutes()))
	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-time.After(d):
		return nil
	}
}

// lot is what a picture was drawn for (a platform's at random, or a page's),
// and how many of them are wanted.
func (c LogoTrial) lot(p store.LogoPicture) (string, int) {
	if p.Part == store.LogoPage {
		return "page " + p.Job.Platform + " " + p.Job.SourceID, c.Sample.PerPage
	}
	return "any " + p.Job.Platform, c.Sample.Any
}

// TryLogos draws a run's pictures, once, and has the logo finder look at
// each that wasn't yet: a stopped run goes on where it was. All files are
// fetched before the first is looked at, since a collector deletes its file
// soon after the paid reading. It writes to the test's own tables only; its
// logs hold counts only.
func (a *App) TryLogos(ctx context.Context, c LogoTrial) error {
	if err := c.Server.Wait(ctx, c.Wait); err != nil {
		return err
	}
	drawn, err := a.Store.DrawLogoPictures(ctx, c.Run, c.Sample)
	if err != nil {
		return err
	}
	pics, err := a.Store.LogoPictures(ctx, c.Run)
	if err != nil {
		return err
	}
	dir, err := os.MkdirTemp("", "logos-")
	if err != nil {
		return err
	}
	defer func() { _ = os.RemoveAll(dir) }()
	fetched, spare, err := a.fetchLogoFiles(ctx, c, pics, dir)
	if err != nil {
		return err
	}
	slog.Info("logos: files fetched", "run", c.Run, "drawn", drawn, "fetched", len(fetched), "not_needed", len(spare))
	looked, said := 0, time.Now()
	for _, p := range fetched {
		if err := c.sleep(ctx, a.Store.Loc); err != nil {
			return err
		}
		img, err := os.ReadFile(logoPath(dir, p)) // #nosec G304 -- the run's own directory
		if err != nil {
			return err
		}
		r, err := c.find(ctx, img)
		if err != nil {
			return err
		}
		if err := a.Store.SaveLogoPicture(ctx, c.Run, p, r); err != nil {
			return err
		}
		looked++
		if time.Since(said) > 5*time.Minute {
			said = time.Now()
			slog.Info("logos: going on", "looked_at", looked, "of", len(fetched))
		}
	}
	if err := a.Store.SpareLogoPictures(ctx, c.Run, spare); err != nil {
		return err
	}
	slog.Info("logos: done", "run", c.Run, "looked_at", looked)
	return nil
}

func logoPath(dir string, p store.LogoPicture) string {
	return filepath.Join(dir, strconv.Itoa(p.Number)+".jpg")
}

// fetchLogoFiles puts the files that a run still needs into dir, and returns
// their pictures and the numbers of those it has enough without.
func (a *App) fetchLogoFiles(ctx context.Context, c LogoTrial, pics []store.LogoPicture, dir string) (fetched []store.LogoPicture, spare []int, err error) {
	have, copies, gone, said := map[string]int{}, 0, 0, time.Now()
	for _, p := range pics {
		if p.State == "done" {
			name, _ := c.lot(p)
			have[name]++
			if p.Copy != nil {
				copies++
			}
		}
	}
	w := &media.Worker{P: a.Pipeline, Objects: c.Files, Cfg: a.Cfg.Analysis.Media}
	for _, p := range pics {
		if p.State != "waiting" {
			continue
		}
		name, want := c.lot(p)
		if have[name] >= want {
			spare = append(spare, p.Number)
			continue
		}
		if err := c.sleep(ctx, a.Store.Loc); err != nil {
			return nil, nil, err
		}
		f, err := w.LogoFile(ctx, p.Job, p.Part == store.LogoAny && copies < c.Copies)
		if err != nil {
			return nil, nil, fmt.Errorf("logos: a file: %w", err)
		}
		if f == nil {
			gone++
			if err := a.Store.SaveLogoPicture(ctx, c.Run, p, nil); err != nil {
				return nil, nil, err
			}
			continue
		}
		p.Frame, p.FrameMS, p.Copy = f.Frame, f.FrameMS, f.Copy
		if err := os.WriteFile(logoPath(dir, p), f.Data, 0o600); err != nil {
			return nil, nil, err
		}
		have[name]++
		if p.Copy != nil {
			copies++
		}
		fetched = append(fetched, p)
		if time.Since(said) > 5*time.Minute {
			said = time.Now()
			slog.Info("logos: fetching files", "fetched", len(fetched), "gone", gone)
		}
	}
	return fetched, spare, nil
}

// find asks the server, and again when it was away; nil: it can't read the
// picture.
func (c LogoTrial) find(ctx context.Context, img []byte) (*logos.Result, error) {
	for try := 1; ; try++ {
		r, err := c.Server.Find(ctx, img)
		switch {
		case err == nil:
			return r, nil
		case errors.Is(err, logos.ErrUnreadable):
			return nil, nil
		case errors.Is(err, logos.ErrRefused), try == 3, ctx.Err() != nil:
			return nil, err
		}
		slog.Warn("logos: the server failed, asking again", "err", err)
		if err := c.Server.Wait(ctx, c.Wait); err != nil {
			return nil, err
		}
	}
}
