package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"net/http"
	"os"
	"slices"
	"strconv"
	"strings"
	"text/tabwriter"
	"time"

	"github.com/abdullah95k/securebrand-microservices-analysis/internal/app"
	"github.com/abdullah95k/securebrand-microservices-analysis/internal/faces"
	"github.com/abdullah95k/securebrand-microservices-analysis/internal/platform/s3x"
	"github.com/abdullah95k/securebrand-microservices-analysis/internal/store"
)

// faceCompareCmd: face models side by side on a sample of the stored crops
// (the owner's D-133; docs/runbooks/analysis.md, "Another face model"). It
// writes to the test's own tables only, and prints counts only.
func faceCompareCmd(args []string) error {
	fs := flag.NewFlagSet("faces compare", flag.ExitOnError)
	sample := fs.String("sample", "1", "the sample's name; the same name goes on where it stopped, a new one draws new faces")
	n := fs.Int("faces", 20_000, "faces in the sample, besides the pages' and the people's")
	pages := fs.Int("pages", 600, "pages whose own pictures (at most 5 each, one face in each) are compared too; 0: none")
	people := fs.String("people", "", "a file with one person a line: their face numbers, and no name")
	without := fs.String("without", "", "models to leave out, with commas between, each with its +mirror form; vectors they have stay stored")
	url := fs.String("url", "http://127.0.0.1:8080", "the comparison's server (deploy/faces/compare.py)")
	atOnce := fs.Int("at-once", 1, "faces asked for at the same time: as many as the server has workers (FACES_WORKERS)")
	wait := fs.Duration("wait", 2*time.Minute, "how long the server may take to start, or to come back")
	return withApp("faces compare", args, fs, func(ctx context.Context, a *app.App) error {
		if *n < 1 || *pages < 0 || *sample == "" {
			return errors.New("faces compare: --faces must be at least 1, --pages 0 or more, and --sample a name")
		}
		var who [][]int64
		if *people != "" {
			b, err := os.ReadFile(*people)
			if err != nil {
				return fmt.Errorf("faces compare: the people's list: %w", err)
			}
			if who, err = readPeople(string(b)); err != nil {
				return err
			}
		}
		bucket := a.Cfg.Analysis.Faces.Bucket
		if bucket == "" {
			return errors.New("faces compare: no bucket of crops (analysis.faces.bucket)")
		}
		c := a.Cfg.S3
		s3, err := s3x.Open(ctx, c.Endpoint, c.AccessKey, c.SecretKey, c.Region, c.UseSSL)
		if err != nil {
			return err
		}
		sm, r, err := a.CompareFaces(ctx, app.FaceCompare{Sample: *sample, Faces: *n, Pages: *pages, People: who, AtOnce: *atOnce, Wait: *wait,
			Without: strings.FieldsFunc(*without, func(r rune) bool { return r == ',' || r == ' ' }),
			Server:  &faces.Compare{URL: *url, HTTP: &http.Client{Timeout: time.Minute}}, Crop: app.BucketCrops(s3, bucket)})
		if err != nil {
			return err
		}
		fmt.Print(compareReport(sm, r))
		return nil
	})
}

// readPeople reads face numbers, one person a line; # starts a remark. Its
// errors name the line, never a number.
func readPeople(s string) ([][]int64, error) {
	var out [][]int64
	seen := map[int64]bool{}
	for i, line := range strings.Split(s, "\n") {
		line, _, _ = strings.Cut(line, "#")
		var ids []int64
		for _, f := range strings.FieldsFunc(line, func(r rune) bool { return r == ' ' || r == ',' || r == '\t' || r == '\r' }) {
			id, err := strconv.ParseInt(f, 10, 64)
			if err != nil || id < 1 {
				return nil, fmt.Errorf("faces compare: the people's list, line %d: not all are face numbers", i+1)
			}
			if seen[id] {
				return nil, fmt.Errorf("faces compare: the people's list, line %d: a face that was given before", i+1)
			}
			seen[id] = true
			ids = append(ids, id)
		}
		if len(ids) > 0 {
			out = append(out, ids)
		}
	}
	return out, nil
}

// compareSame says where the pairs of one person come from, and what that
// means for the figures.
var compareSame = [3]struct{ name, note string }{
	store.SameByEye:  {"People picked by eye", ""},
	store.SameByPage: {"Pages' own pictures", " (some show somebody else: they say which model finds more, not how much)"},
	store.SameByName: {"People our team named", " (today's model put most of these together: another can hardly find more)"},
}

// foundRow is what a model finds of one person's pairs; today's has nothing
// to be compared with.
func foundRow(f store.FaceModelFound, c store.FaceSamePerson, today bool) string {
	ranged, more := "-", "-"
	if !today {
		more = fmt.Sprintf("%+.1f", 100*f.More)
	}
	if f.Ranged {
		ranged = fmt.Sprintf("%.1f to %.1f", 100*f.Low, 100*f.High)
		if !today {
			more += fmt.Sprintf(" (%+.1f to %+.1f)", 100*f.MoreLow, 100*f.MoreHigh)
		}
	}
	row := []string{fmt.Sprintf("%.1f", 100*f.Found), ranged, more}
	for n, v := range f.BySide {
		if c.BySide[n] == 0 {
			row = append(row, "-")
			continue
		}
		row = append(row, fmt.Sprintf("%.1f", 100*v))
	}
	return strings.Join(row, "\t")
}

// compareReport writes the comparison: counts and shares only.
func compareReport(sm store.FaceSample, r store.FaceComparison) string {
	var b strings.Builder
	fmt.Fprintf(&b, "Face models side by side, sample %q: %d faces chosen, %d without a crop, %d compared.\n", r.Sample, r.Chosen, r.Unreadable, r.Faces)
	fmt.Fprintf(&b, "Pairs of two people, set on / checked on: accounts' profile pictures %d / %d; faces of one picture %d / %d.\n",
		r.Accounts.SetOn, r.Accounts.CheckedOn, r.Pictures.SetOn, r.Pictures.CheckedOn)
	fmt.Fprintf(&b, "Left out: %d pairs as copies of one photo; as one person for every model, %d of accounts and %d of one picture.\n",
		r.Copies, r.Agreed[0], r.Agreed[1])
	for by, c := range r.Same {
		fmt.Fprintf(&b, "%s: %d with pairs, %d pairs (smaller face under 80 px: %d; 80 to 160: %d; larger: %d).\n",
			compareSame[by].name, c.People, c.Pairs, c.BySide[0], c.BySide[1], c.BySide[2])
	}
	if sm.NotFound > 0 {
		fmt.Fprintf(&b, "%d face numbers of the people's list not found.\n", sm.NotFound)
	}
	if r.Faces == 0 {
		return b.String()
	}
	b.WriteString("\n")
	w := tabwriter.NewWriter(&b, 2, 4, 2, ' ', 0)
	_, _ = fmt.Fprintln(w, "MODEL\tVALUES\tMS A FACE\tAS THE STORED VECTOR")
	for _, m := range r.Models {
		as := "-"
		if m.AsLive != 0 {
			as = fmt.Sprintf("%.3f", m.AsLive)
		}
		_, _ = fmt.Fprintf(w, "%s\t%d\t%.1f\t%s\n", m.Model, m.Dims, m.Millis, as)
	}
	_ = w.Flush()
	for _, k := range []struct {
		title string
		lines func(store.FaceModelResult) [3]store.FaceModelLine
	}{
		{"Mistakes counted on accounts' profile pictures", func(m store.FaceModelResult) [3]store.FaceModelLine { return m.ByAccounts }},
		{"Mistakes counted on faces of one picture (collages of one person are among them)",
			func(m store.FaceModelResult) [3]store.FaceModelLine { return m.ByPictures }},
	} {
		fmt.Fprintf(&b, "\n%s.\n", k.title)
		_, _ = fmt.Fprintln(w, "MISTAKES\tMODEL\tLINE\tCHECKED\tIN ONE PICTURE")
		each := func(row func(rate string, first bool, m store.FaceModelResult, l store.FaceModelLine)) {
			for i, rate := range store.FaceCompareRates {
				for j, m := range r.Models {
					row(fmt.Sprintf("1 in %.0f", 1/rate), j == 0, m, k.lines(m)[i])
				}
			}
			_ = w.Flush()
		}
		each(func(rate string, first bool, m store.FaceModelResult, l store.FaceModelLine) {
			inOne := "-"
			if r.Pictures.SetOn+r.Pictures.CheckedOn > 0 {
				inOne = fmt.Sprintf("%.2f%%", 100*l.InPicture)
			}
			if l.Enough {
				_, _ = fmt.Fprintf(w, "%s\t%s\t%.3f\t%.4f%%\t%s\n", rate, m.Model, l.Line, 100*l.Checked, inOne)
			} else if first {
				_, _ = fmt.Fprintf(w, "%s\ttoo few pairs\n", rate)
			}
		})
		for by, c := range r.Same {
			measured := func(l store.FaceModelLine) bool { return l.Enough }
			if lines := k.lines(r.Models[0]); c.People == 0 || !slices.ContainsFunc(lines[:], measured) {
				continue
			}
			fmt.Fprintf(&b, "\nFound of the pairs, in 100. %s%s.\n", compareSame[by].name, compareSame[by].note)
			_, _ = fmt.Fprintln(w, "MISTAKES\tMODEL\tFOUND\tRANGE\tMORE THAN TODAY\t<80 PX\t80-160\t>160")
			each(func(rate string, first bool, m store.FaceModelResult, l store.FaceModelLine) {
				if l.Enough {
					_, _ = fmt.Fprintf(w, "%s\t%s\t%s\n", rate, m.Model, foundRow(l.Same[by], c, first))
				}
			})
		}
	}
	b.WriteString("\nWhat today's grouping rules make of the sample, at lines as strict as today's.\n")
	_, _ = fmt.Fprintln(w, "MODEL\tJOIN / ONE / MEAN\tGROUPS\tOF 2 OR MORE\tFACES IN THOSE\tLARGEST\tKEPT OUT (ONE PICTURE)\tGROUPS A PERSON\tPEOPLE IN UP TO 3\tGROUPS OF TWO PEOPLE")
	for _, m := range r.Models {
		g := m.Groups
		spread, three, mixed := "-", "-", "-"
		if sm.People > 0 {
			spread, three, mixed = fmt.Sprintf("%.1f", g.Spread), fmt.Sprintf("%d of %d", g.UpToThree, sm.People), strconv.Itoa(g.Mixed)
		}
		_, _ = fmt.Fprintf(w, "%s\t%.3f / %.3f / %.3f\t%d\t%d\t%d\t%d\t%d\t%s\t%s\t%s\n", m.Model, g.Join, g.JoinOne, g.JoinMean,
			g.Groups, g.Shared, g.InShared, g.Largest, g.SamePicture, spread, three, mixed)
	}
	_ = w.Flush()
	b.WriteString("\nNothing live was changed: the vectors are in the test's own tables.\n")
	return b.String()
}
