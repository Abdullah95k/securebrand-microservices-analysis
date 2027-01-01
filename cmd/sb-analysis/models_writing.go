package main

import (
	"context"
	"errors"
	"fmt"
	"io"
	"slices"
	"strings"
	"time"
	"unicode"

	"github.com/abdullah95k/securebrand-microservices-analysis/internal/core"
	"github.com/abdullah95k/securebrand-microservices-analysis/internal/media"
	"github.com/abdullah95k/securebrand-microservices-analysis/internal/pipeline"
	"github.com/abdullah95k/securebrand-microservices-analysis/internal/store"
	"github.com/abdullah95k/securebrand-microservices-analysis/internal/textnorm"
	"github.com/abdullah95k/securebrand-microservices-analysis/internal/writing"
)

// writingSide: our own reader gets a picture with its longer side at most
// this long. The paid models get analysis.media.image_max_side.
const writingSide = 2400

// writingCopies: a small copy is kept of so many of a run's pictures, for the
// page (some have no writing, and some are erased before it is made).
const writingCopies = 80

// readWriting has our own reader read the writing of a run's pictures that it
// hasn't read, and keeps it as one more way, which gives nothing else. It
// costs nothing and sends nothing outside.
func readWriting(ctx context.Context, st *store.Store, run string, server *writing.Client, plan []pipeline.TrialQuestion, w io.Writer) error {
	before, err := st.TrialRequests(ctx, run)
	if err != nil {
		return err
	}
	copied, err := st.TrialCopied(ctx, run)
	if err != nil {
		return err
	}
	done := map[int]bool{}
	for _, r := range before {
		if strings.HasPrefix(r.Way, pipeline.TrialWriting) && r.Outcome == store.TrialOK {
			done[r.Request] = true
		}
	}
	read, unreadable := 0, 0
	for _, q := range plan {
		if q.Picture == nil {
			continue
		}
		// The first ones are also kept small, for a person's page: their files
		// are soon gone.
		if q.Request <= writingCopies && !copied[q.Picture.MediaID] {
			small, err := media.TrialCopy(q.Picture.JPEG)
			if err != nil {
				return err
			}
			if err := st.SaveTrialCopy(ctx, run, q.Picture.MediaID, small); err != nil {
				return err
			}
		}
		if done[q.Request] {
			continue
		}
		began := time.Now()
		var got *writing.Result
		for try := 1; ; try++ {
			if got, err = server.Read(ctx, q.Picture.JPEG); err == nil || errors.Is(err, writing.ErrUnreadable) {
				break
			}
			if try == 3 || ctx.Err() != nil {
				return err
			}
			if err := server.Wait(ctx, time.Minute); err != nil { // it may have been away
				return err
			}
			began = time.Now()
		}
		if got == nil {
			unreadable++
			continue
		}
		if err := st.SaveTrialRequest(ctx, run, store.TrialRequest{Way: pipeline.TrialWriting + got.Reader, Pass: 1, Request: q.Request, Model: got.Reader,
			Outcome: store.TrialOK, Texts: 1, Answered: 1, LatencyMS: time.Since(began).Milliseconds()},
			map[string]any{q.Picture.MediaID: core.MediaResult{TextInImage: got.Text}}, true); err != nil {
			return err
		}
		read++
	}
	_, err = fmt.Fprintf(w, "our own reader: read %d pictures, %d it had before, %d it couldn't open\n", read, len(done), unreadable)
	return err
}

// Kinds of words, as the report tells them apart.
var wordKinds = []string{"Arabic words", "numbers", "other words"}

func wordKind(w string) string {
	arabic := false
	for _, r := range w {
		if unicode.IsDigit(r) {
			return wordKinds[1]
		}
		arabic = arabic || unicode.Is(unicode.Arabic, r)
	}
	if arabic {
		return wordKinds[0]
	}
	return wordKinds[2]
}

// wordsOf counts a writing's words, folded as for matching.
func wordsOf(text string) map[string]int {
	m := map[string]int{}
	for _, w := range strings.Fields(textnorm.Normalize(text)) {
		m[w]++
	}
	return m
}

// both are the words in a and in b, as often as in each of them.
func both(a, b map[string]int) map[string]int {
	m := map[string]int{}
	for w, n := range a {
		if k := min(n, b[w]); k > 0 {
			m[w] = k
		}
	}
	return m
}

// found is how much of some words is in others, by kind.
type found struct{ words, there, more int }

func (f *found) add(want, got map[string]int, kind string) {
	for w, n := range want {
		if kind == "" || wordKind(w) == kind {
			f.words += n
			f.there += min(n, got[w])
		}
	}
	for w, n := range got {
		if kind == "" || wordKind(w) == kind {
			f.more += n - min(n, want[w])
		}
	}
}

func (f found) String() string {
	if f.words == 0 {
		return fmt.Sprintf("0: -, +%d", f.more)
	}
	return fmt.Sprintf("%d: %.1f%%, +%d", f.words, 100*float64(f.there)/float64(f.words), f.more)
}

// writeWriting prints how much of the writing each reader finds: beside each
// other one, and beside what two different other models both read, which is
// the nearest thing to the truth without a person.
func writeWriting(o *ew, order []trialPass, by map[trialPass]map[string]*core.MediaResult) error {
	var ways []int
	seen := map[int]map[string]map[string]int{} // way, picture: its words
	for i, k := range order {
		if len(by[k]) == 0 {
			continue
		}
		ways = append(ways, i)
		seen[i] = map[string]map[string]int{}
		for id, r := range by[k] {
			seen[i][id] = wordsOf(r.TextInImage)
		}
	}
	o.printf("\nthe writing alone, every reader beside every other: how many words the one on the left read, how many of them the one above read too, then how many more it read\n")
	t := table(o)
	t.row(ways, "", mark)
	for _, left := range ways {
		t.row(ways, mark(left), func(i int) string {
			if i == left {
				return "-"
			}
			var f found
			for id, want := range seen[left] {
				if got, ok := seen[i][id]; ok {
					f.add(want, got, "")
				}
			}
			return f.String()
		})
	}
	t.end()
	o.printf("\nwords that two other models both read: how many of them each reader has. What only it read isn't counted against it: the two may have missed it\n")
	t = table(o)
	t.row(ways, "", mark)
	kinds := append([]string{"all"}, wordKinds...)
	sure := map[int]map[string]*found{}
	for _, i := range ways {
		sure[i] = map[string]*found{}
		for _, kind := range kinds {
			sure[i][kind] = &found{}
		}
		for id, got := range seen[i] {
			want := map[string]int{}
			for a, x := range ways {
				for _, y := range ways[a+1:] {
					// Two different models, and neither of them this one.
					if a, b, c := modelOf(order[x].way), modelOf(order[y].way), modelOf(order[i].way); a == b || a == c || b == c {
						continue
					}
					for w, n := range both(seen[x][id], seen[y][id]) {
						want[w] = max(want[w], n)
					}
				}
			}
			for _, kind := range kinds {
				k := kind
				if k == "all" {
					k = ""
				}
				sure[i][kind].add(want, got, k)
			}
		}
	}
	for _, kind := range kinds {
		t.row(ways, kind, func(i int) string {
			f := sure[i][kind]
			if f.words == 0 {
				return "0: -"
			}
			return fmt.Sprintf("%d: %.1f%%", f.words, 100*float64(f.there)/float64(f.words))
		})
	}
	t.end()
	return o.err
}

// modelOf is a way's model, without how it was asked.
func modelOf(way string) string {
	if i := strings.IndexAny(way, "@+ "); i > 0 {
		return way[:i]
	}
	return way
}

// hasWriting: one of the ways gives a picture's writing and nothing else.
func hasWriting(order []trialPass) bool {
	return slices.ContainsFunc(order, func(k trialPass) bool { return strings.HasPrefix(k.way, pipeline.TrialWriting) })
}
