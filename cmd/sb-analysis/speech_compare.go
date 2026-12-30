package main

import (
	"context"
	"crypto/sha256"
	_ "embed"
	"encoding/base64"
	"errors"
	"flag"
	"fmt"
	"html/template"
	"io"
	"os"
	"slices"
	"strings"
	"time"

	"github.com/abdullah95k/securebrand-microservices-analysis/internal/core"
	"github.com/abdullah95k/securebrand-microservices-analysis/internal/eval"
	"github.com/abdullah95k/securebrand-microservices-analysis/internal/media"
	"github.com/abdullah95k/securebrand-microservices-analysis/internal/store"
)

const speechCompareUsage = `usage: sb-analysis speech-compare report [--model m]
       sb-analysis speech-compare sheet [--model m] > speech-sheet.html
       sb-analysis speech-compare score [--model m] "1A 2= 3B 4x"`

// speechCompareCmd shows how two speech models did on the same videos
// (analysis.media.video.compare). Read-only. Only sheet prints what was
// said, as the reader's page, and only on standard output.
func speechCompareCmd(args []string) error {
	if len(args) == 0 || !slices.Contains([]string{"report", "sheet", "score"}, args[0]) {
		return errors.New(speechCompareUsage)
	}
	fs := flag.NewFlagSet("speech-compare "+args[0], flag.ExitOnError)
	model := fs.String("model", "", "the second model (default: the one compared last)")
	open := openStore(fs, args[1:])
	var marks map[int]eval.Mark
	if args[0] == "score" {
		var err error
		if marks, err = eval.ParseMarks(strings.Join(fs.Args(), " ")); err != nil {
			return err
		}
	}
	st, closeDB, err := open()
	if err != nil {
		return err
	}
	defer closeDB()
	ctx := context.Background()
	runs, err := st.SpeechRuns(ctx)
	if err != nil {
		return err
	}
	runs = slices.DeleteFunc(runs, func(r store.SpeechRun) bool { return *model != "" && r.Model != *model })
	waiting, err := st.WaitingVideos(ctx, 0)
	if err != nil {
		return err
	}
	if len(runs) == 0 {
		return fmt.Errorf("no video compared yet (%d videos of new posts wait for today's model; the comparison waits while more than %d do)", waiting, media.SpeechWaiting)
	}
	run := runs[0]
	cs, err := st.SpeechComparisons(ctx, run.Model)
	if err != nil {
		return err
	}
	switch args[0] {
	case "sheet":
		n, err := writeSpeechSheet(os.Stdout, run, cs)
		if err != nil {
			return err
		}
		fmt.Fprintf(os.Stderr, "%d videos on the page. It holds what people said: keep it on this computer, out of chats and git, and delete it once the marks are sent.\n", n)
		return nil
	case "score":
		var pairs []eval.TextPair
		first := ""
		for _, c := range cs {
			if c.Outcome == store.SpeechOK {
				first = c.ReferenceModel
				pairs = append(pairs, eval.TextPair{Place: c.Place, SecondFirst: c.SecondFirst, Long: c.Seconds > store.SpeechLong.Seconds(), Loud: c.LoudBackground, Account: c.Account})
			}
		}
		return eval.WriteMarks(os.Stdout, run.Model, first, pairs, run.LastPlace, marks)
	}
	return printSpeechReport(os.Stdout, run, cs, waiting, time.Now().In(st.Loc))
}

//go:embed speech_sheet.html
var speechSheetHTML string

// The style and the script of the pages for a reader (also models_sheet.html).
//
//go:embed sheet.css
var sheetCSS string

//go:embed sheet.js
var sheetJS string

var speechSheet = template.Must(template.New("sheet").Parse(speechSheetHTML))

// writeSheet fills a reader's page: one file that needs nothing from the
// network. Only our script may run on it, whatever a text holds.
func writeSheet(w io.Writer, page *template.Template, values map[string]any) error {
	return writePage(w, page, sheetCSS, sheetJS, values)
}

// writePage is writeSheet with a style and a script of its own; pictures may
// be in the page itself.
func writePage(w io.Writer, page *template.Template, css, js string, values map[string]any) error {
	sum := sha256.Sum256([]byte(js))
	values["Policy"] = "default-src 'none'; img-src data:; style-src 'unsafe-inline'; base-uri 'none'; form-action 'none'; script-src 'sha256-" + base64.StdEncoding.EncodeToString(sum[:]) + "'"
	values["Script"] = template.JS(js)  // #nosec G203 -- our own file
	values["Style"] = template.CSS(css) // #nosec G203 -- our own file
	var b strings.Builder
	if err := page.Execute(&b, values); err != nil {
		return err
	}
	_, err := io.WriteString(w, b.String())
	return err
}

type speechSheetPair struct {
	Place              int
	Length, Link, Site string
	A, B               string
}

// writeSpeechSheet writes the page on which a person marks the better text
// of each video: one file that needs nothing from the network. It doesn't
// say which model wrote which text, nowhere in its source either.
func writeSpeechSheet(w io.Writer, run store.SpeechRun, cs []store.SpeechComparison) (n int, err error) {
	sites := map[string]string{"fb": "فيسبوك", "ig": "إنستغرام", "tt": "تيك توك", "yt": "يوتيوب"}
	var pairs []speechSheetPair
	for _, c := range cs {
		if c.Outcome != store.SpeechOK {
			continue
		}
		p := speechSheetPair{Place: c.Place, Length: fmt.Sprintf("%d:%02d", int(c.Seconds)/60, int(c.Seconds)%60), Link: core.PostLink(c.Owner), A: c.Reference, B: c.Text}
		platform, _, _ := strings.Cut(c.Owner, ":")
		p.Site = sites[platform]
		if c.SecondFirst {
			p.A, p.B = p.B, p.A
		}
		pairs = append(pairs, p)
	}
	if len(pairs) == 0 {
		return 0, errors.New("no video has both texts yet: no page made")
	}
	return len(pairs), writeSheet(w, speechSheet, map[string]any{"Pairs": pairs, "Key": run.StartedAt.Unix()})
}

// printSpeechReport prints how far the comparison is and how fast both
// models were on the same videos. Counts only.
func printSpeechReport(w io.Writer, run store.SpeechRun, cs []store.SpeechComparison, waiting int, now time.Time) error {
	var done, failed, timeouts, long, loud, silent, cut, pieces, full int
	var sound float64
	var took, before []float64 // the time a minute of sound took, in seconds
	var tookAll, beforeAll int64
	first, accounts, mostOne := "", map[string]int{}, 0
	for _, c := range cs {
		switch c.Outcome {
		case store.SpeechFailed:
			failed++
			continue
		case store.SpeechTimeout:
			timeouts++
			continue
		}
		done++
		first = c.ReferenceModel
		accounts[c.Account]++
		mostOne = max(mostOne, accounts[c.Account])
		if c.Seconds > store.SpeechLong.Seconds() {
			long++
		}
		if c.LoudBackground {
			loud++
		}
		if c.Text == "" {
			silent++
		}
		if c.Pieces != nil {
			cut++
			pieces += c.Pieces.Sent
			full += c.Pieces.AtLimit
		}
		sound += c.Seconds
		tookAll += c.LatencyMS
		beforeAll += c.ReferenceMS
		took = append(took, float64(c.LatencyMS)/1000/(c.Seconds/60))
		before = append(before, float64(c.ReferenceMS)/1000/(c.Seconds/60))
	}
	var b strings.Builder
	at := func(t time.Time) string {
		return t.In(now.Location()).Format("2 January 15:04") + " (" + now.Location().String() + ")"
	}
	state := fmt.Sprintf("goes on until %s at the latest", at(run.StopAt))
	if done >= run.Videos {
		state = "all done"
	} else if !now.Before(run.StopAt) {
		state = "ended, its time is up"
	}
	fmt.Fprintf(&b, "%s: %d of %d videos have both texts, from %d accounts (at most %d from one); %d failed, %d timed out\n", run.Model, done, run.Videos, len(accounts), mostOne, failed, timeouts)
	fmt.Fprintf(&b, "began %s; %s\n", at(run.StartedAt), state)
	want := media.SpeechWanted(run.Videos)
	fmt.Fprintf(&b, "longer than a minute: %d (at least %d wanted); music or noise behind the speech: %d (at least %d wanted; told from the sound, right about 7 times in 10)\n", long, want, loud, want)
	fmt.Fprintf(&b, "new posts' videos waiting for today's model now: %d (the comparison waits while more than %d do)\n", waiting, media.SpeechWaiting)
	if done == 0 || sound == 0 {
		_, err := io.WriteString(w, b.String())
		return err
	}
	slices.Sort(took)
	slices.Sort(before)
	fmt.Fprintf(&b, "\non the same %.0f minutes of sound:\n%-52s %14s %10s %10s\n", sound/60, "", "a minute takes", "median", "slowest")
	for _, r := range []struct {
		name string
		all  int64
		each []float64
	}{{run.Model, tookAll, took}, {first + " (today's)", beforeAll, before}} {
		fmt.Fprintf(&b, "%-52s %12.0f s %8.0f s %8.0f s\n", r.name, float64(r.all)/1000/(sound/60), r.each[len(r.each)/2], r.each[len(r.each)-1])
	}
	fmt.Fprintf(&b, "\n%s wrote nothing for %d of them", run.Model, silent)
	if cut > 0 {
		fmt.Fprintf(&b, "; it heard %d pieces, %d of them cut off at the most a piece may have", pieces, full)
	}
	b.WriteString("\n")
	_, err := io.WriteString(w, b.String())
	return err
}
