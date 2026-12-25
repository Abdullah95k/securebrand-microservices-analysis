package main

import (
	"context"
	"flag"
	"fmt"
	"os"
	"text/tabwriter"

	"github.com/abdullah95k/securebrand-microservices-analysis/internal/app"
	"github.com/abdullah95k/securebrand-microservices-analysis/internal/core"
	"github.com/abdullah95k/securebrand-microservices-analysis/internal/store"
)

// erasuresCmd lists the erasure requests received, or applies a
// lifecycle.erasure.v1 request that analysis.erasure.mode "record" kept:
// the owner's explicit order. fb.erasure.v1 requests are only recorded
// (owner D-098).
func erasuresCmd(args []string) error {
	if len(args) == 0 {
		return fmt.Errorf("erasures: want list or apply")
	}
	sub, args := args[0], args[1:]
	fs := flag.NewFlagSet("erasures "+sub, flag.ExitOnError)
	limit := fs.Int("limit", 100, "list: at most this many")
	request := fs.String("request", "", "apply: the request id, as list prints it")
	confirm := fs.Bool("yes-delete", false, "apply: confirm that the subject's data is deleted for good (D-098: an account's personal data; its content stays under its replacement ID)")
	return withApp("erasures", args, fs, func(ctx context.Context, a *app.App) error {
		switch sub {
		case "list":
			rows, err := a.Store.RecordedErasures(ctx, *limit)
			if err != nil {
				return err
			}
			w := tabwriter.NewWriter(os.Stdout, 2, 4, 2, ' ', 0)
			_, _ = fmt.Fprintln(w, "RECEIVED (Iraq time)\tREQUEST\tSUBJECT\tMODE\tAPPLIED\tANSWER")
			for _, r := range rows {
				_, _ = fmt.Fprintf(w, "%s\t%s\t%s\t%s\t%v\t%s\n", r.ReceivedAt.In(a.Store.Loc).Format("2006-01-02 15:04"), r.RequestID,
					r.Subject, r.Mode, r.Done, erasureAnswer(r))
			}
			return w.Flush()
		case "apply":
			if *request == "" {
				return fmt.Errorf("apply: --request is required")
			}
			if !*confirm {
				return fmt.Errorf("apply deletes the subject's personal data for good: add --yes-delete to confirm")
			}
			r, err := a.Store.RecordedErasure(ctx, *request)
			if err != nil {
				return err
			}
			if r.Subject != core.ErasureAccount && r.Subject != core.ErasurePerson {
				return fmt.Errorf("erasure %s is an fb.erasure.v1 request: those are recorded, never applied (owner D-098)", *request)
			}
			// lifecycle.erasure.v1 (D-098): personal data goes, the content
			// stays under the replacement ID.
			stats, err := a.Store.ApplyErasureRequest(ctx, *request, a.Cfg.Analysis.Media.Consumer)
			if err != nil {
				return err
			}
			if stats["refused"] > 0 {
				return fmt.Errorf("erasure %s refused: its replacement ID already stands for another subject, or more accounts have its handle than one person can; it has to be sent again, corrected", *request)
			}
			fmt.Printf("erasure %s applied: %v\n", *request, stats)
			return nil
		}
		return fmt.Errorf("erasures: unknown %q (want list or apply)", sub)
	})
}

// erasureAnswer is what the portal was told about a request
// (lifecycle.erasure_outcomes.v1), for the list: "-" while there is nothing
// to answer yet, "waiting" while the answer is still to be queued.
func erasureAnswer(r store.RecordedErasure) string {
	switch {
	case r.Answer != "":
		return r.Answer
	case r.Subject != core.ErasureAccount && r.Subject != core.ErasurePerson:
		return "-"
	case r.Refusal != "":
		return "waiting (" + store.ErasureAnswerRefused + r.Refusal + ")"
	case r.Done:
		return "waiting"
	}
	return "-"
}
