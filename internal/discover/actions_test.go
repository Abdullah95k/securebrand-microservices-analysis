package discover_test

import (
	"context"
	"testing"
	"time"

	"github.com/google/uuid"
	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/types/known/timestamppb"

	contracts "github.com/abdullah95k/securebrand-contracts"
	"github.com/abdullah95k/securebrand-contracts/conformance"
	analysisv1 "github.com/abdullah95k/securebrand-contracts/gen/go/securebrand/analysis/v1"
	portalv1 "github.com/abdullah95k/securebrand-contracts/gen/go/securebrand/portal/v1"

	"github.com/abdullah95k/securebrand-microservices-analysis/internal/config"
	"github.com/abdullah95k/securebrand-microservices-analysis/internal/discover"
	"github.com/abdullah95k/securebrand-microservices-analysis/internal/store"
	"github.com/abdullah95k/securebrand-microservices-analysis/internal/testenv"
	"github.com/abdullah95k/securebrand-microservices-analysis/internal/topics"
)

// TestKeywordActions applies the portal's keyword actions
// (portal.keyword_actions.v1, contracts v1.10.0) to the discovered terms:
//   - our admin's add pins a new term (with its entity), a pin pins a found
//     term, a block by its words blocks it in every group, an unblock lifts
//     that, and a removal lifts the pin and rejects the term as a person,
//     so it is withdrawn and asked again only after ask_again_after;
//   - refused, and only kept: an organisation's user, the owner's own
//     keyword (by its ID) and its variant (by its words), an unknown
//     keyword ID, a group not in the list, a term that folds to nothing,
//     and adding a blocked term;
//   - the same action again changes nothing; an action older than one
//     already applied to its term is stale;
//   - the changes go out on analysis.keyword_overrides.v1 and
//     analysis.discovered_keywords.v1 at once;
//   - with outcomes on (contracts v1.17.0), every action is answered on
//     analysis.keyword_action_outcomes.v1, those applied before too, and one
//     read again gets its first answer.
func TestKeywordActions(t *testing.T) {
	db := testenv.Postgres(t)
	ctx := context.Background()
	if err := store.Migrate(ctx, db); err != nil {
		t.Fatal(err)
	}
	loc, _ := time.LoadLocation("Asia/Baghdad")
	s := store.New(db, loc)
	exec := func(sql string, args ...any) {
		t.Helper()
		if _, err := db.Exec(ctx, sql, args...); err != nil {
			t.Fatal(err)
		}
	}
	count := func(sql string, args ...any) int {
		t.Helper()
		var n int
		if err := db.QueryRow(ctx, sql, args...).Scan(&n); err != nil {
			t.Fatal(err)
		}
		return n
	}
	ownID := contracts.KeywordID("zain-iraq", "ar", "زين")
	if _, err := s.SyncKeywords(ctx, []store.Keyword{{ID: ownID, Keyword: "زين", Group: "zain-iraq", Language: "ar"}}); err != nil {
		t.Fatal(err)
	}
	exec(`INSERT INTO analysis.keyword_variants (keyword_id, variant_id, spelling, language, script, kind, confidence, first_version, last_version)
		SELECT keyword_id, $1, 'zain', 'ar-Latn', 'latin', 'arabizi', 0.9, version, version FROM analysis.keywords`,
		contracts.KeywordID("zain-iraq", "ar-Latn", "zain"))
	// A term discovery found and the model accepted: active.
	found := contracts.KeywordID("zain-iraq", "ar", "#زين_كاش")
	exec(`WITH d AS (INSERT INTO analysis.discovered_keyword_decisions (grp, term, decision, accepted, to_grp, relevance, language, script,
			items, authors, sources, model, prompt_version)
		VALUES ('zain-iraq', '#زين_كاش', 'accept', true, 'zain-iraq', 0.9, 'ar', 'arabic', 12, 6, 4, 'haiku', 'v1') RETURNING decision_id)
		INSERT INTO analysis.discovered_keywords (grp, term, kind, source, spelling, keyword_id, language, script, items, authors, sources,
			last_matched_at, decision_id, decided_at, state)
		SELECT 'zain-iraq', '#زين_كاش', 'hashtag', 'hashtag', '#زين_كاش', $1, 'ar', 'arabic', 12, 6, 4, now(), decision_id, now(), 'accepted'
		FROM d`, found)
	cfg := config.AnalysisDiscover{ExpireAfter: 45 * 24 * time.Hour, AskAgainAfter: 30 * 24 * time.Hour, Publish: true}
	acts := &discover.Actions{Store: s, Cfg: cfg}
	if st, err := s.SettleDiscovered(ctx, time.Now(), store.Lifecycle{ExpireAfter: cfg.ExpireAfter, Publish: true}); err != nil ||
		st.Activated != 1 {
		t.Fatalf("setup: %+v (%v)", st, err)
	}
	exec(`DELETE FROM analysis.outbox`)

	t0 := time.Now().Add(-time.Hour)
	n := 0
	act := func(typ portalv1.KeywordActionType) *portalv1.KeywordAction {
		n++
		return &portalv1.KeywordAction{EventId: uuid.NewString(), ActionId: uuid.NewString(), Action: typ,
			OccurredAt: timestamppb.New(t0.Add(time.Duration(n) * time.Minute)), ActorUserId: "u1",
			ActorRole: portalv1.ActorRole_ACTOR_ROLE_STAFF_ADMIN, ActorEntityId: conformance.StaffEntity, Surface: "staff_console",
			ClientBuild: "test"}
	}
	apply := func(ms ...*portalv1.KeywordAction) {
		t.Helper()
		for _, m := range ms {
			if err := conformance.KeywordAction(m, conformance.Options{Production: true}); err != nil {
				t.Fatalf("the test's action %v fails the contract: %v", m, err)
			}
		}
		if err := acts.ApplyKeywordActions(ctx, ms); err != nil {
			t.Fatal(err)
		}
	}
	outcome := func(m *portalv1.KeywordAction) string {
		t.Helper()
		var o string
		if err := db.QueryRow(ctx, `SELECT outcome FROM analysis.keyword_actions WHERE action_id = $1`, m.GetActionId()).Scan(&o); err != nil {
			t.Fatalf("action %s: %v", m.GetAction(), err)
		}
		return o
	}
	outbox := func(topic string) int {
		t.Helper()
		return count(`WITH d AS (DELETE FROM analysis.outbox WHERE topic = $1 RETURNING 1) SELECT count(*) FROM d`, topic)
	}

	// Adds and pins, and the refusals.
	add := act(portalv1.KeywordActionType_KEYWORD_ACTION_TYPE_ADD)
	add.Spelling, add.Group, add.Language, add.EntityId, add.Reason = "#زين_الجديد", "zain-iraq", "ar", "org:zain", "launch"
	org := act(portalv1.KeywordActionType_KEYWORD_ACTION_TYPE_PIN)
	org.KeywordId, org.ActorRole, org.ActorEntityId, org.Surface = found, portalv1.ActorRole_ACTOR_ROLE_ORG_ADMIN, "org:zain", "portal"
	own := act(portalv1.KeywordActionType_KEYWORD_ACTION_TYPE_PIN)
	own.KeywordId = ownID
	variant := act(portalv1.KeywordActionType_KEYWORD_ACTION_TYPE_ADD)
	variant.Spelling, variant.Group, variant.Language = "Zain", "zain-iraq", "ar"
	unknown := act(portalv1.KeywordActionType_KEYWORD_ACTION_TYPE_PIN)
	unknown.KeywordId = contracts.KeywordID("zain-iraq", "ar", "غير موجود")
	group := act(portalv1.KeywordActionType_KEYWORD_ACTION_TYPE_ADD)
	group.Spelling, group.Group, group.Language = "#كورك", "korek", "ar"
	empty := act(portalv1.KeywordActionType_KEYWORD_ACTION_TYPE_ADD)
	empty.Spelling, empty.Group, empty.Language = "#12", "zain-iraq", "ar"
	pin := act(portalv1.KeywordActionType_KEYWORD_ACTION_TYPE_PIN)
	pin.KeywordId = found
	again := act(portalv1.KeywordActionType_KEYWORD_ACTION_TYPE_PIN)
	again.KeywordId = found
	apply(add, org, own, variant, unknown, group, empty, pin, again)
	for m, want := range map[*portalv1.KeywordAction]string{add: "applied", org: "refused_organisation", own: "refused_listed",
		variant: "refused_listed", unknown: "refused_unknown_keyword", group: "refused_unknown_group", empty: "refused_invalid_term",
		pin: "applied", again: "unchanged"} {
		if got := outcome(m); got != want {
			t.Errorf("%s (%s): %s, want %s", m.GetAction(), m.GetSpelling()+m.GetKeywordId(), got, want)
		}
	}
	if count(`SELECT count(*) FROM analysis.discovered_keywords WHERE grp = 'zain-iraq' AND term = '#زين_الجديد' AND source = 'pinned'
			AND entity_id = 'org:zain' AND state = 'active' AND keyword_id = $1`, contracts.KeywordID("zain-iraq", "ar", "#زين_الجديد")) != 1 {
		t.Error("the added term is not active with its entity and keyword ID")
	}
	if count(`SELECT count(*) FROM analysis.keyword_overrides WHERE action = 'pin' AND lifted_at IS NULL AND by_whom = 'portal:u1'
			AND set_by_action IN ($1, $2)`, add.GetActionId(), pin.GetActionId()) != 2 {
		t.Error("the add and the pin set no live pins by their actions")
	}
	if count(`SELECT count(*) FROM analysis.keyword_actions WHERE action_id = $1 AND target_term IS NULL AND actor_role = 'org_admin'`,
		org.GetActionId()) != 1 {
		t.Error("the refused action is not kept as it came")
	}
	if got := outbox(topics.AnalysisKeywordOverrides); got != 2 {
		t.Errorf("%d override records after the add and the pin, want 2", got)
	}
	if got := outbox(topics.AnalysisDiscoveredKeywords); got != 2 {
		t.Errorf("%d term records after the add and the pin, want 2 (the new term, the found one now pinned)", got)
	}

	// The same action again changes nothing.
	apply(pin)
	if count(`SELECT count(*) FROM analysis.keyword_overrides`) != 2 || outbox(topics.AnalysisKeywordOverrides) != 0 {
		t.Error("a replay changed the overrides")
	}

	// Blocked in every group by its words: adding it is refused; the
	// unblock lifts the block.
	block := act(portalv1.KeywordActionType_KEYWORD_ACTION_TYPE_BLOCK)
	block.Spelling, block.Language, block.Reason = "#زين_كاش", "ar", "spam"
	refused := act(portalv1.KeywordActionType_KEYWORD_ACTION_TYPE_ADD)
	refused.Spelling, refused.Group, refused.Language = "#زين_كاش", "zain-iraq", "ar"
	apply(block, refused)
	if outcome(block) != "applied" || outcome(refused) != "refused_blocked" {
		t.Errorf("block %s, add of the blocked term %s", outcome(block), outcome(refused))
	}
	if count(`SELECT count(*) FROM analysis.discovered_keywords WHERE term = '#زين_كاش' AND state = 'blocked'`) != 1 {
		t.Error("the term is not blocked")
	}
	if got := outbox(topics.AnalysisKeywordOverrides); got != 1 {
		t.Errorf("%d override records after the block, want 1", got)
	}
	unblock := act(portalv1.KeywordActionType_KEYWORD_ACTION_TYPE_UNBLOCK)
	unblock.Spelling, unblock.Language = "#زين_كاش", "ar"
	apply(unblock)
	if outcome(unblock) != "applied" || count(`SELECT count(*) FROM analysis.discovered_keywords WHERE term = '#زين_كاش' AND state = 'active'`) != 1 {
		t.Errorf("unblock %s: the pinned term is not active again", outcome(unblock))
	}
	outbox(topics.AnalysisKeywordOverrides)
	outbox(topics.AnalysisDiscoveredKeywords)

	// Removed: the pin lifted by the removal, a person's reject, the term
	// withdrawn (a last record, then a tombstone).
	remove := act(portalv1.KeywordActionType_KEYWORD_ACTION_TYPE_REMOVE)
	remove.KeywordId, remove.Reason = found, "not ours"
	apply(remove)
	if outcome(remove) != "applied" {
		t.Fatalf("remove: %s", outcome(remove))
	}
	if count(`SELECT count(*) FROM analysis.keyword_overrides WHERE term = '#زين_كاش' AND action = 'pin' AND lifted_by_action = $1`,
		remove.GetActionId()) != 1 {
		t.Error("the removal lifted no pin")
	}
	if count(`SELECT count(*) FROM analysis.discovered_keywords d JOIN analysis.discovered_keyword_decisions k USING (decision_id)
			WHERE d.term = '#زين_كاش' AND d.state = 'rejected' AND k.model = 'person' AND k.request_id = $1::uuid AND NOT k.accepted
			AND k.reason = 'not ours' AND d.next_ask_at > now() + interval '29 days'`, remove.GetActionId()) != 1 {
		t.Error("the removed term is not rejected by a person, asked again in 30 days")
	}
	if got := count(`SELECT count(*) FROM analysis.outbox WHERE topic = $1 AND payload IS NULL`, topics.AnalysisDiscoveredKeywords); got != 1 {
		t.Errorf("%d tombstones after the removal, want 1", got)
	}
	exec(`DELETE FROM analysis.outbox`)

	// Out of order: the unpin (later) is read before the pin (earlier).
	added := contracts.KeywordID("zain-iraq", "ar", "#زين_الجديد")
	early := act(portalv1.KeywordActionType_KEYWORD_ACTION_TYPE_PIN)
	early.KeywordId = added
	late := act(portalv1.KeywordActionType_KEYWORD_ACTION_TYPE_UNPIN)
	late.KeywordId = added
	apply(late, early)
	if outcome(late) != "applied" || outcome(early) != "stale" {
		t.Errorf("unpin %s, the older pin %s, want applied and stale", outcome(late), outcome(early))
	}
	if count(`SELECT count(*) FROM analysis.keyword_overrides WHERE term = '#زين_الجديد' AND lifted_at IS NULL`) != 0 {
		t.Error("the stale pin was applied")
	}

	// Off, nothing is answered. Turned on, every action applied before gets
	// its answer, once.
	answers := func() map[string]*analysisv1.KeywordActionOutcome {
		t.Helper()
		rows, err := db.Query(ctx, `DELETE FROM analysis.outbox WHERE topic = $1 RETURNING key, payload`, topics.AnalysisKeywordActionOutcomes)
		if err != nil {
			t.Fatal(err)
		}
		defer rows.Close()
		out := map[string]*analysisv1.KeywordActionOutcome{}
		for rows.Next() {
			var key string
			var b []byte
			if err := rows.Scan(&key, &b); err != nil {
				t.Fatal(err)
			}
			var m analysisv1.KeywordActionOutcome
			if err := proto.Unmarshal(b, &m); err != nil {
				t.Fatal(err)
			}
			if err := conformance.KeywordActionOutcome(&m, conformance.Options{Production: true}); err != nil {
				t.Errorf("answer: %v", err)
			}
			if key != m.GetActionId() || out[key] != nil {
				t.Errorf("answer to %s keyed %s, or answered twice", m.GetActionId(), key)
			}
			out[key] = &m
		}
		return out
	}
	if got := answers(); len(got) != 0 {
		t.Errorf("%d answers while outcomes are off", len(got))
	}
	malformed := act(portalv1.KeywordActionType_KEYWORD_ACTION_TYPE_BLOCK)
	malformed.Spelling, malformed.Language, malformed.Group = "#زين_كاش", "ar", "zain-iraq"
	if err := acts.RefuseRecord(ctx, malformed.GetActionId()); err != nil {
		t.Fatal(err)
	}
	if n, err := s.AnswerKeptKeywordActions(ctx); err != nil || n != 0 || count(`SELECT count(*) FROM analysis.keyword_action_outcomes`) != 0 {
		t.Errorf("%d actions answered while outcomes are off (%v)", n, err)
	}
	s.KeywordOutcomes = true
	kept := count(`SELECT count(*) FROM analysis.keyword_actions`)
	if n, err := s.AnswerKeptKeywordActions(ctx); err != nil || n != kept {
		t.Fatalf("%d of %d kept actions answered: %v", n, kept, err)
	}
	const (
		applied   = analysisv1.KeywordActionResult_KEYWORD_ACTION_RESULT_APPLIED
		unchanged = analysisv1.KeywordActionResult_KEYWORD_ACTION_RESULT_UNCHANGED
		refusedR  = analysisv1.KeywordActionResult_KEYWORD_ACTION_RESULT_REFUSED
	)
	first := answers()
	if len(first) != kept {
		t.Errorf("%d answers for %d kept actions", len(first), kept)
	}
	for _, c := range []struct {
		m      *portalv1.KeywordAction
		result analysisv1.KeywordActionResult
		reason string
		id     string
	}{
		{add, applied, "UNSPECIFIED", added},
		{org, refusedR, "NOT_ALLOWED", found},
		{own, refusedR, "LISTED", ownID},
		{variant, refusedR, "LISTED", contracts.KeywordID("zain-iraq", "ar-Latn", "zain")},
		{unknown, refusedR, "NOT_FOUND", unknown.GetKeywordId()},
		{group, refusedR, "UNKNOWN_GROUP", contracts.KeywordID("korek", "ar", "#كورك")},
		{again, unchanged, "UNSPECIFIED", found},
		{block, applied, "UNSPECIFIED", ""}, // over every group: no single term
		{refused, refusedR, "BLOCKED", found},
		{early, refusedR, "SUPERSEDED", added},
	} {
		got := first[c.m.GetActionId()]
		if got.GetResult() != c.result || got.GetReason().String() != "KEYWORD_ACTION_REFUSAL_"+c.reason || got.GetKeywordId() != c.id {
			t.Errorf("%s: %s %s for the term expected: %v", c.m.GetAction(), got.GetResult(), got.GetReason(), got.GetKeywordId() == c.id)
		}
	}
	if got := first[empty.GetActionId()]; got.GetReason() != analysisv1.KeywordActionRefusal_KEYWORD_ACTION_REFUSAL_INVALID {
		t.Errorf("an unusable term: %s", got.GetReason())
	}
	if n, err := s.AnswerKeptKeywordActions(ctx); err != nil || n != 0 || len(answers()) != 0 {
		t.Errorf("%d answered a second time (%v)", n, err)
	}

	// Read again, an action gets its first answer again.
	apply(add)
	if got := answers()[add.GetActionId()]; !proto.Equal(got, first[add.GetActionId()]) {
		t.Errorf("the answer to a replay changed: %v", got.GetResult())
	}
	// A new one is answered as it is applied. A malformed record is refused
	// for good: a corrected one with the same ID changes nothing.
	block2 := act(portalv1.KeywordActionType_KEYWORD_ACTION_TYPE_BLOCK)
	block2.Spelling, block2.Language, block2.Group = "#زين_كاش", "ar", "zain-iraq"
	apply(block2)
	if got := answers()[block2.GetActionId()]; got.GetResult() != applied || got.GetKeywordId() != found {
		t.Errorf("a new action: %s", got.GetResult())
	}
	if err := acts.RefuseRecord(ctx, malformed.GetActionId()); err != nil {
		t.Fatal(err)
	}
	if err := acts.RefuseRecord(ctx, add.GetActionId()); err != nil {
		t.Fatal(err)
	}
	got := answers()
	if m := got[malformed.GetActionId()]; m.GetReason() != analysisv1.KeywordActionRefusal_KEYWORD_ACTION_REFUSAL_INVALID {
		t.Errorf("a malformed record: %s", m.GetReason())
	}
	if !proto.Equal(got[add.GetActionId()], first[add.GetActionId()]) {
		t.Error("a malformed record changed the answer of an action applied before")
	}
	apply(malformed)
	if m := answers()[malformed.GetActionId()]; m.GetReason() != analysisv1.KeywordActionRefusal_KEYWORD_ACTION_REFUSAL_INVALID ||
		count(`SELECT count(*) FROM analysis.keyword_actions WHERE action_id = $1`, malformed.GetActionId()) != 0 {
		t.Error("an action refused as malformed was applied later")
	}
}
