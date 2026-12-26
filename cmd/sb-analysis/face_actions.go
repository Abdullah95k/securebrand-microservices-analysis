package main

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"errors"
	"flag"
	"fmt"
	"os"
	"sort"
	"strconv"
	"strings"
	"text/tabwriter"

	"github.com/abdullah95k/securebrand-microservices-analysis/internal/app"
	"github.com/abdullah95k/securebrand-microservices-analysis/internal/config"
	"github.com/abdullah95k/securebrand-microservices-analysis/internal/store"
)

// The face actions (REQ-028 F3b, design note section 5), taken as our team
// (role team) under the name given with --by. Each is kept with who took
// it, and can be undone with `faces undo --action ID` (except erase-person).
var faceActionKinds = map[string]string{
	"person-add":    store.FaceActPersonAdd,
	"link":          store.FaceActLink,
	"define":        store.FaceActDefine,
	"merge":         store.FaceActMerge,
	"merge-persons": store.FaceActMergePersons,
	"move":          store.FaceActMove,
	"not-a-face":    store.FaceActNotFace,
	"unlink":        store.FaceActUnlink,
	"accept":        store.FaceActAccept,
	"reject":        store.FaceActReject,
	"seed":          store.FaceActSeed,
	"erase-person":  store.FaceActErasePerson,
	"undo":          store.FaceActUndo,
}

const faceActionsUsage = "person-add, link, define, merge, merge-persons, move, not-a-face, unlink, accept, reject, seed, erase-person, undo, proposals, show, log, calibrate or compare"

// faceActionFlags reads an action's flags. The action's id is --id, or a
// new random one.
func faceActionFlags(sub string, fs *flag.FlagSet, args []string) (func() (store.FaceAction, error), error) {
	kind, ok := faceActionKinds[sub]
	if !ok {
		return nil, fmt.Errorf("faces: unknown %q: %s", sub, faceActionsUsage)
	}
	id := fs.String("id", "", "the action's id (default a new one): the same id again changes nothing")
	by := fs.String("by", "", "who takes the action (required): kept with it")
	note := fs.String("note", "", "why (kept with the action; don't write a private person's name)")
	group := fs.Int64("group", 0, "an unknown group's number")
	into := fs.Int64("into", 0, "the group it goes into")
	face := fs.Int64("face", 0, "a face's id (faces show prints them)")
	person := fs.Int64("person", 0, "a known person's id")
	intoPerson := fs.Int64("into-person", 0, "move, merge-persons: the known person it goes to")
	fromGroup := fs.Int64("from-group", 0, "move: the group the face is in (checked)")
	fromPerson := fs.Int64("from-person", 0, "move: the person the face is linked to (checked)")
	proposal := fs.Int64("proposal", 0, "a proposal's id (faces proposals prints them)")
	newGroup := fs.Bool("new", false, "move: to a new group")
	name := fs.String("name", "", "a new person's name")
	entity := fs.String("entity", "", "a new person's tracked entity id, if any")
	account := fs.String("account", "", "seed, define: a monitored account's id")
	undo := fs.String("action", "", "undo: the action's id (faces log prints them)")
	yes := fs.Bool("yes-delete", false, "erase-person: confirm the person's faces, crops and record are deleted for good")
	return func() (store.FaceAction, error) {
		if strings.TrimSpace(*by) == "" {
			return store.FaceAction{}, fmt.Errorf("faces %s: --by is required (who takes the action)", sub)
		}
		if kind == store.FaceActErasePerson && !*yes {
			return store.FaceAction{}, errors.New("faces erase-person deletes the person's faces, crops and record for good, and can't be undone: add --yes-delete to confirm")
		}
		a := store.FaceAction{ID: *id, Kind: kind, Actor: store.FaceActor{ID: strings.TrimSpace(*by), Role: store.FaceRoleTeam},
			Group: *group, Into: *into, Face: *face, Person: *person, Proposal: *proposal, NewGroup: *newGroup,
			IntoPerson: *intoPerson, FromGroup: *fromGroup, FromPerson: *fromPerson,
			Name: *name, Entity: *entity, Account: *account, Undo: *undo, Note: *note}
		if a.ID == "" {
			b := make([]byte, 8)
			if _, err := rand.Read(b); err != nil {
				return a, err
			}
			a.ID = "cli:" + hex.EncodeToString(b)
		}
		return a, nil
	}, nil
}

// faceActionsCmd runs the face actions and the read-only proposals, show
// and log, against the analysis database.
func faceActionsCmd(sub string, args []string) error {
	fs := flag.NewFlagSet("faces "+sub, flag.ExitOnError)
	switch sub {
	case "proposals":
		kind := fs.String("kind", "", "merge, possible_match, seed or confirm_link (default all)")
		limit := fs.Int("limit", 50, "at most this many")
		return withApp("faces", args, fs, func(ctx context.Context, a *app.App) error {
			rows, err := a.Store.OpenFaceProposals(ctx, *kind, *limit)
			if err != nil {
				return err
			}
			w := tabwriter.NewWriter(os.Stdout, 2, 4, 2, ' ', 0)
			_, _ = fmt.Fprintln(w, "PROPOSAL\tKIND\tGROUP\tOTHER GROUP\tFACE\tPERSON\tLINKED BY ENTITY\tSCORE\tSINCE (Iraq time)")
			for _, r := range rows {
				by := r.Entity
				if by == "" {
					by = "-"
				}
				_, _ = fmt.Fprintf(w, "%d\t%s\t%s\t%s\t%s\t%s\t%s\t%.3f\t%s\n", r.ID, r.Kind, idOrDash(r.Group), idOrDash(r.Other), idOrDash(r.Face),
					personLabel(r.Person, r.PersonName), by, r.Score, r.At.In(a.Store.Loc).Format("2006-01-02 15:04"))
			}
			return w.Flush()
		})
	case "show":
		group := fs.Int64("group", 0, "an unknown group's number")
		person := fs.Int64("person", 0, "a known person's id")
		limit := fs.Int("limit", 20, "faces shown, the best first")
		return withApp("faces", args, fs, func(ctx context.Context, a *app.App) error {
			if (*group == 0) == (*person == 0) {
				return errors.New("faces show: give --group or --person")
			}
			// The CLI is our team's: it sees everything, with the links an
			// entity's user made, not yet confirmed, marked.
			x, err := a.Store.ShowFaces(ctx, store.FaceActor{ID: "cli", Role: store.FaceRoleTeam}, *group, *person, *limit)
			if err != nil {
				return err
			}
			if x.Group != 0 {
				fmt.Printf("Unknown person #%d: %s, %d faces", x.Group, x.State, x.Faces)
				if x.Person != 0 {
					fmt.Printf(", linked to %s", personLabel(x.Person, x.PersonName))
					if x.LinkEntity != "" {
						fmt.Printf(" (%s)", linkMark(x.LinkEntity, x.Rejected))
					}
				}
				if x.MergedInto != 0 {
					fmt.Printf(", merged into #%d", x.MergedInto)
				}
				fmt.Println()
			} else {
				fmt.Printf("%s: %s, %d faces (%d linked, %d of them by an entity: %d to confirm, %d not confirmed by SecureBrand; %d reference faces)\n",
					personLabel(x.Person, x.PersonName), x.State, x.Faces, x.Linked, x.Unconfirmed, x.Unconfirmed-x.NotConfirmed, x.NotConfirmed, x.References)
			}
			w := tabwriter.NewWriter(os.Stdout, 2, 4, 2, ' ', 0)
			_, _ = fmt.Fprintln(w, "FACE\tGROUP\tMATCH\tQUALITY\tCROP (faces bucket)")
			for _, c := range x.Crops {
				m := c.Match
				if c.LinkEntity != "" {
					m += " (" + linkMark(c.LinkEntity, c.Rejected) + ")"
				}
				_, _ = fmt.Fprintf(w, "%d\t%s\t%s\t%.2f\t%s\n", c.Face, idOrDash(c.Group), m, c.Quality, c.CropKey)
			}
			return w.Flush()
		})
	case "calibrate":
		embedder := fs.String("embedder", "", "the embedder whose faces are measured (default the one with the most faces)")
		pairs := fs.Int("pairs", 5000, "at most this many pairs of each kind")
		return withApp("faces", args, fs, func(ctx context.Context, a *app.App) error {
			c, err := a.Store.CalibrateFaces(ctx, *embedder, *pairs)
			if err != nil {
				return err
			}
			fmt.Print(calibrationReport(c, a.Cfg.Analysis.Faces))
			return nil
		})
	case "log":
		limit := fs.Int("limit", 50, "at most this many, the newest first")
		return withApp("faces", args, fs, func(ctx context.Context, a *app.App) error {
			rows, err := a.Store.FaceActions(ctx, *limit)
			if err != nil {
				return err
			}
			w := tabwriter.NewWriter(os.Stdout, 2, 4, 2, ' ', 0)
			_, _ = fmt.Fprintln(w, "WHEN (Iraq time)\tACTION\tKIND\tBY\tTARGETS\tCHANGED\tUNDO")
			for _, r := range rows {
				by := r.Actor + " (" + r.Role
				if r.Entity != "" {
					by += ", " + r.Entity
				}
				by += ")"
				undo := "no"
				switch {
				case r.UndoneBy != "":
					undo = "undone by " + r.UndoneBy
				case r.Undoable:
					undo = "yes"
				}
				_, _ = fmt.Fprintf(w, "%s\t%s\t%s\t%s\t%s\t%d\t%s\n", r.At.In(a.Store.Loc).Format("2006-01-02 15:04"), r.ID, r.Kind, by,
					targetsLabel(r.Targets), r.Changed, undo)
			}
			return w.Flush()
		})
	}
	read, err := faceActionFlags(sub, fs, args)
	if err != nil {
		return err
	}
	return withApp("faces", args, fs, func(ctx context.Context, a *app.App) error {
		act, err := read()
		if err != nil {
			return err
		}
		res, err := a.Store.FaceAct(ctx, act)
		if err != nil {
			return err
		}
		switch {
		case res.Replayed:
			fmt.Printf("action %s was taken before: nothing changed\n", act.ID)
		case res.Erased != nil:
			fmt.Printf("action %s: person %d erased: %v (can't be undone)\n", act.ID, res.Person, res.Erased)
		default:
			fmt.Printf("action %s (%s): %d decisions changed", act.ID, act.Kind, res.Changed)
			if res.Person != 0 {
				fmt.Printf(", person %d", res.Person)
			}
			if res.Group != 0 {
				fmt.Printf(", group #%d", res.Group)
			}
			fmt.Printf("; undo with: sb-analysis faces undo --action %s --by NAME\n", act.ID)
		}
		return nil
	})
}

func idOrDash(id int64) string {
	if id == 0 {
		return "-"
	}
	return fmt.Sprint(id)
}

func personLabel(id int64, name string) string {
	if id == 0 {
		return "-"
	}
	if name == "" {
		return fmt.Sprintf("person %d", id)
	}
	return fmt.Sprintf("%s (person %d)", name, id)
}

func targetsLabel(t map[string]any) string {
	keys := make([]string, 0, len(t))
	for k := range t {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	parts := make([]string, 0, len(keys))
	for _, k := range keys {
		v := t[k]
		if n, ok := v.(float64); ok { // a person's number, in full
			v = strconv.FormatFloat(n, 'f', -1, 64)
		}
		parts = append(parts, fmt.Sprintf("%s=%v", k, v))
	}
	return strings.Join(parts, " ")
}

// calibrationReport is the calibration's error rates, marking the
// thresholds set now (analysis.faces.match, and video_same), and its
// recommendation. It changes nothing: the thresholds are settings,
// changed by a release.
func calibrationReport(c store.FaceCalibration, f config.AnalysisFaces) string {
	m := f.Match
	var b strings.Builder
	if c.Embedder == "" {
		return "No faces yet: nothing to measure.\n"
	}
	fmt.Fprintf(&b, "Faces of embedder %s: %d known people with linked faces.\n", c.Embedder, c.Persons)
	fmt.Fprintf(&b, "Pairs: %d of the same person; %d of different people (%d of them rejected possible matches).\n", c.Same, c.Different, c.Hard)
	if c.Same == 0 || c.Different == 0 {
		b.WriteString("Not enough to measure: link faces to at least two known people first (faces link, define, or seed and accept).\n")
		return b.String()
	}
	fmt.Fprintf(&b, "Similarity, the middle pair: same person %.3f; different people %.3f.\n\n", c.SameMedian, c.DiffMedian)
	// Each setting is shown at the step it falls in: the highest
	// threshold not above it.
	set := make([][]string, len(c.Rates))
	for _, n := range []struct {
		name string
		v    float64
	}{{"possible", m.Possible}, {"link", m.Link}, {"join", m.Join}, {"join_one", m.JoinOne}, {"merge", m.Merge}, {"video_same", f.VideoSame}} {
		i := 0
		for j, r := range c.Rates {
			if float64(r.Threshold) <= n.v+1e-6 {
				i = j
			}
		}
		set[i] = append(set[i], fmt.Sprintf("%s %.3f", n.name, n.v))
	}
	w := tabwriter.NewWriter(&b, 2, 4, 2, ' ', 0)
	_, _ = fmt.Fprintln(w, "THRESHOLD\tDIFFERENT PEOPLE MATCHED\tSAME PERSON MISSED\tSET NOW")
	for i, r := range c.Rates {
		_, _ = fmt.Fprintf(w, "%.3f\t%.2f%%\t%.2f%%\t%s\n", r.Threshold, 100*r.FalseMatch, 100*r.FalseNonMatch, strings.Join(set[i], ", "))
	}
	_ = w.Flush()
	b.WriteString("\n")
	if !c.Enough {
		fmt.Fprintf(&b, "Not enough pairs for a recommendation: %d of each kind are needed (about 500 in all). Label more faces first.\n", store.FaceCalibrationMin)
		return b.String()
	}
	if c.Possible > 0 {
		fmt.Fprintf(&b, "Recommended possible: %.3f (the highest that misses at most 5%% of the same person's pairs).\n", c.Possible)
	} else {
		b.WriteString("Recommended possible: none of these misses at most 5% of the same person's pairs.\n")
	}
	if c.Link > 0 {
		fmt.Fprintf(&b, "Recommended link: %.3f (the lowest that matches at most 0.1%% of different people's pairs).\n", c.Link)
	} else {
		b.WriteString("Recommended link: none of these matches at most 0.1% of different people's pairs.\n")
	}
	b.WriteString("Nothing was changed. The thresholds are settings (analysis.faces.match); auto_link stays off until the master decides.\n")
	return b.String()
}

// linkMark is how an entity's user's link is marked: waiting for our team,
// or rejected by it ("not confirmed by SecureBrand", the master's words).
func linkMark(entity string, rejected bool) string {
	if rejected {
		return "by entity " + entity + ", not confirmed by SecureBrand"
	}
	return "by entity " + entity + ", to confirm"
}
