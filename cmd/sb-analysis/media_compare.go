package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"io"
	"os"
	"slices"

	"github.com/abdullah95k/securebrand-microservices-analysis/internal/eval"
	"github.com/abdullah95k/securebrand-microservices-analysis/internal/store"
)

const mediaCompareUsage = `usage: sb-analysis media-compare report [--model m]
       sb-analysis media-compare covers [--posts 150] [--seed 1] [--max-usd 1]`

// mediaCompareCmd reports how far a second model agrees with today's on the
// same images (analysis.media.compare, D-108). Read-only; counts and scores
// only. With "covers" it asks whether a cover can be read with its video.
func mediaCompareCmd(args []string) error {
	if len(args) > 0 && args[0] == "covers" {
		return mediaCoversCmd(args[1:])
	}
	if len(args) == 0 || args[0] != "report" {
		return errors.New(mediaCompareUsage)
	}
	fs := flag.NewFlagSet("media-compare report", flag.ExitOnError)
	model := fs.String("model", "", "only this model's readings (default: every model, one report each)")
	open := openStore(fs, args[1:])
	st, closeDB, err := open()
	if err != nil {
		return err
	}
	defer closeDB()
	cs, err := st.MediaComparisons(context.Background(), *model)
	if err != nil {
		return err
	}
	return printMediaCompare(os.Stdout, cs)
}

// printMediaCompare prints one report per pair of models and version of the
// prompt: readings of different requests aren't added up.
func printMediaCompare(w io.Writer, cs []store.MediaComparison) error {
	if len(cs) == 0 {
		_, err := fmt.Fprintln(w, "no image compared yet")
		return err
	}
	type key struct{ model, reference, prompt string }
	var order []key
	pairs := map[key][]eval.ImagePair{}
	for i := range cs {
		c := &cs[i]
		k := key{c.Model, c.ReferenceModel, c.PromptVersion}
		if !slices.Contains(order, k) {
			order = append(order, k)
		}
		pairs[k] = append(pairs[k], eval.ImagePair{Kind: c.Kind, Outcome: c.Outcome, LatencyMS: c.LatencyMS, Reference: &c.Reference, Other: c.Result})
	}
	for _, k := range order {
		if err := eval.WriteImageReport(w, k.model, k.reference, pairs[k]); err != nil {
			return err
		}
		if _, err := fmt.Fprintf(w, "\nPrompt version %s.\n\n", k.prompt); err != nil {
			return err
		}
	}
	return nil
}
