package discover

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"strings"
	"time"

	contracts "github.com/abdullah95k/securebrand-contracts"
	portalv1 "github.com/abdullah95k/securebrand-contracts/gen/go/securebrand/portal/v1"

	"github.com/abdullah95k/securebrand-microservices-analysis/internal/ametrics"
	"github.com/abdullah95k/securebrand-microservices-analysis/internal/config"
	"github.com/abdullah95k/securebrand-microservices-analysis/internal/keywords"
	"github.com/abdullah95k/securebrand-microservices-analysis/internal/prompt"
	"github.com/abdullah95k/securebrand-microservices-analysis/internal/store"
)

// NewOverride checks a pin, block, unpin or unblock of a term by its words
// and gives the term its key and kind; to pin or block, its language (kept
// with the override and published on analysis.keyword_overrides.v1; "ar"
// written in Latin letters is "ar-Latn", and the other way round) and
// script; to pin, its keyword ID. A pin or unpin needs a group; a block or
// unblock without one is on every group.
func NewOverride(action, spelling, group, lang, by, note string) (store.Override, error) {
	spelling = strings.Join(strings.Fields(spelling), " ")
	o := store.Override{Group: group, Spelling: spelling, By: by, Note: note, Action: strings.TrimPrefix(action, "un")}
	if strings.HasPrefix(spelling, "#") {
		o.Kind, o.Term = KindHashtag, HashtagKey(spelling)
	} else {
		o.Kind, o.Term = KindPhrase, PhraseKey(spelling)
	}
	if o.Term == "" {
		return o, errors.New("a term is required (a hashtag with its #, or a phrase)")
	}
	if group != "" && contracts.KeywordGroup(group) != group {
		return o, fmt.Errorf("the group must be written as in the list (%s)", contracts.KeywordGroup(group))
	}
	if o.Action == "pin" && group == "" {
		return o, errors.New("the group is required")
	}
	if action != "pin" && action != "block" {
		return o, nil
	}
	o.Script = prompt.Script(spelling)
	o.Language = store.TermLanguage(keywords.Language(lang), o.Script)
	switch o.Language {
	case "ar", "ar-Latn", "ckb", "kmr", "en":
	default:
		return o, errors.New("the language must be ar, ar-Latn, ckb, kmr or en")
	}
	if action == "block" {
		return o, nil
	}
	if o.KeywordID = contracts.KeywordID(group, o.Language, spelling); !contracts.ValidKeywordID(o.KeywordID) {
		return o, errors.New("the term gives no valid keyword ID")
	}
	return o, nil
}

// Actions applies the portal's keyword actions (portal.keyword_actions.v1,
// contracts v1.10.0; the master's answers of 20 Dec 2026): each is kept,
// with its outcome, and the changes are settled and published at once.
// Refused, and only kept: actions by an organisation's users (until
// keyword groups are linked to client entities), on one of the owner's
// keywords or their variants (in any group: the owner's list is never
// changed here), on a keyword ID no term has, on a group not in the list,
// and pinning or adding a blocked term. Logs carry the action ID, the
// action and the outcome only: never a term, a group or a keyword ID.
type Actions struct {
	Store *store.Store
	Cfg   config.AnalysisDiscover
	// Now is the clock (tests); nil is time.Now.
	Now func() time.Time
}

// actionNames are the contract's actions, as kept.
var actionNames = map[portalv1.KeywordActionType]string{
	portalv1.KeywordActionType_KEYWORD_ACTION_TYPE_ADD:     "add",
	portalv1.KeywordActionType_KEYWORD_ACTION_TYPE_PIN:     "pin",
	portalv1.KeywordActionType_KEYWORD_ACTION_TYPE_UNPIN:   "unpin",
	portalv1.KeywordActionType_KEYWORD_ACTION_TYPE_BLOCK:   "block",
	portalv1.KeywordActionType_KEYWORD_ACTION_TYPE_UNBLOCK: "unblock",
	portalv1.KeywordActionType_KEYWORD_ACTION_TYPE_REMOVE:  "remove",
}

// roleNames are the contract's actor roles, as kept.
var roleNames = map[portalv1.ActorRole]string{
	portalv1.ActorRole_ACTOR_ROLE_STAFF_ADMIN: "staff_admin",
	portalv1.ActorRole_ACTOR_ROLE_STAFF_TEAM:  "staff_team",
	portalv1.ActorRole_ACTOR_ROLE_ORG_ADMIN:   "org_admin",
	portalv1.ActorRole_ACTOR_ROLE_ORG_MEMBER:  "org_member",
}

// ApplyKeywordActions applies a batch of actions in order (each already
// checked against the contract), then runs one lifecycle pass when any
// changed something, so the changes go out on
// analysis.discovered_keywords.v1 and analysis.keyword_overrides.v1. When
// another replica is settling, the discovery job's next pass publishes
// them. A store failure stops the batch, to be tried again: actions
// already kept are then replays.
func (a *Actions) ApplyKeywordActions(ctx context.Context, ms []*portalv1.KeywordAction) error {
	kws, err := a.Store.DiscoveryKeywords(ctx)
	if err != nil {
		return err
	}
	own := ownTerms(kws)
	changed := false
	for _, m := range ms {
		ka, err := a.resolve(ctx, m, own)
		if err != nil {
			return fmt.Errorf("keyword action %s: %w", m.GetActionId(), err)
		}
		outcome, err := a.Store.ApplyKeywordAction(ctx, ka, a.Cfg.AskAgainAfter)
		if err != nil {
			return fmt.Errorf("keyword action %s: %w", m.GetActionId(), err)
		}
		ametrics.KeywordActions.WithLabelValues(ka.Action, outcome).Inc()
		changed = changed || outcome == store.ActionApplied
		if strings.HasPrefix(outcome, store.RefusedPrefix) {
			slog.Warn("analysis: portal keyword action refused", "action_id", ka.ActionID, "action", ka.Action, "outcome", outcome)
		} else {
			slog.Info("analysis: portal keyword action", "action_id", ka.ActionID, "action", ka.Action, "outcome", outcome)
		}
	}
	if !changed {
		return nil
	}
	st, err := a.Store.SettleDiscovered(ctx, a.now(), store.Lifecycle{ExpireAfter: a.Cfg.ExpireAfter, MaxPerGroup: a.Cfg.MaxPerGroup,
		MaxActive: a.Cfg.MaxActive, Publish: a.Cfg.Publish, Everyday: a.Cfg.Everyday.Apply})
	if err != nil {
		return err
	}
	countSettled(st)
	if !st.Skipped {
		slog.Info("analysis: keyword actions settled", "activated", st.Activated, "deactivated", st.Deactivated, "blocked", st.Blocked,
			"published", st.Published, "withdrawn", st.Withdrawn, "overrides", st.Overrides)
	}
	return nil
}

// RefuseRecord answers an action whose record fails the contract but names a
// well-formed action ID, when outcomes are published.
func (a *Actions) RefuseRecord(ctx context.Context, actionID string) error {
	return a.Store.RefuseKeywordRecord(ctx, actionID)
}

func (a *Actions) now() time.Time {
	if a.Now != nil {
		return a.Now()
	}
	return time.Now()
}

// resolve turns an action into what the store keeps and applies: the
// term it acts on, or why it is refused. An error is the store's.
func (a *Actions) resolve(ctx context.Context, m *portalv1.KeywordAction, own ownList) (store.KeywordAction, error) {
	ka := store.KeywordAction{ActionID: m.GetActionId(), Action: actionNames[m.GetAction()], OccurredAt: m.GetOccurredAt().AsTime(),
		ActorUserID: m.GetActorUserId(), ActorRole: roleNames[m.GetActorRole()], ActorEntityID: m.GetActorEntityId(),
		Surface: m.GetSurface(), ClientBuild: m.GetClientBuild(), KeywordID: m.GetKeywordId(), Spelling: m.GetSpelling(),
		Group: m.GetGroup(), Language: m.GetLanguage(), EntityID: m.GetEntityId(), Reason: m.GetReason()}
	if ka.Action == "" {
		ka.Action = strings.ToLower(m.GetAction().String())
	}
	staff := m.GetActorRole() == portalv1.ActorRole_ACTOR_ROLE_STAFF_ADMIN || m.GetActorRole() == portalv1.ActorRole_ACTOR_ROLE_STAFF_TEAM
	by := "portal:" + ka.ActorUserID
	switch {
	case !staff:
		// Until keyword groups are linked to client entities (the master,
		// 20 Dec: option a).
		ka.Refused = "organisation"
	case ka.KeywordID != "" && ka.Spelling == "":
		if own.ids[ka.KeywordID] {
			ka.Refused = "listed"
			break
		}
		t, ok, err := a.Store.KeywordTerm(ctx, ka.KeywordID)
		if err != nil {
			return ka, err
		}
		if !ok {
			ka.Refused = "unknown_keyword"
			break
		}
		t.By, t.Note = by, ka.Reason
		if ka.Action == "block" || ka.Action == "unblock" || ka.Action == "unpin" || ka.Action == "remove" {
			t.KeywordID, t.Script = "", ""
		}
		ka.Target = t
	default:
		// By its words: add, and a block or unblock of a term never found.
		action := ka.Action
		if action == "add" {
			action = "pin"
		}
		t, err := NewOverride(action, ka.Spelling, ka.Group, ka.Language, by, ka.Reason)
		if err != nil {
			ka.Refused = "invalid_term"
			break
		}
		if ka.Action == "add" {
			t.EntityID = ka.EntityID
		}
		ka.Target = t
	}
	if ka.Refused == "" && (ka.Action == "add" || ka.Action == "pin" || ka.Action == "block") && own.terms[ka.Target.Term] {
		ka.Refused = "listed"
	}
	return ka, nil
}

// ownList is the owner's listed keywords and their current variants, in
// every group: their keyword IDs (listed keywords) and their keys as a
// phrase and as a hashtag (with and without "_" for a space).
type ownList struct {
	ids, terms map[string]bool
}

func ownTerms(kws []store.GroupKeyword) ownList {
	own := ownList{ids: map[string]bool{}, terms: map[string]bool{}}
	for _, k := range kws {
		if !k.Variant {
			own.ids[k.ID] = true
		}
		own.terms[PhraseKey(k.Spelling)] = true
		own.terms[HashtagKey("#"+k.Spelling)] = true
		own.terms[HashtagKey("#"+strings.ReplaceAll(k.Spelling, " ", ""))] = true
	}
	delete(own.terms, "")
	return own
}
