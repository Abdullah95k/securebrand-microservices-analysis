# REQ-027: a keyword list that grows — design note

*sb-analysis, 20 December 2026, for the master session. The owner's D-094, item 3.*

**The master's answers (20 Dec, 14:50 Iraq time), all under D-027:**
1. A separate compacted topic, `analysis.discovered_keywords.v1` (platform PR #244 creates it, 3 partitions). The proto in section 6 goes into contracts v1.7.0 as written.
2. Section 1 is right, and held D-093 comments count as evidence.
3. The defaults in section 3 stand.
4. Portal pins and blocks come later, on a compacted topic from the client service keyed by `keyword_id`; the CLI until then.
5. No person approves each term: terms go live automatically (the master tells the owner). The model rejects private persons' names, and blocking stays possible.

**Built:** PR 1 (counting and candidates, #90), with these refinements:
- A phrase holding one of the owner's keywords as whole words is never a candidate (a search for the keyword already finds it).
- Rising terms also need 2 sources, and a rising phrase needs the lift.
- An approved entity is never a private person.

**Built:** PR 2 (the model check and the lifecycle), with these refinements:
- The extracts come only from items analysis reads, never from comments held unread (D-093), and contact details are masked.
- The model may move a term to another group shown; it is then accepted there and rejected where it was found.
- An expired term's last match is followed for 30 days, so it comes back without a model call when items match it again; once its decision is over 30 days old it is rechecked.
- A term the model leaves out of its answer is asked again 6 hours later.
- Blocking a pinned term lifts the pin; an unpinned term goes to the model like any other.

**The owner's D-095 (20 Dec, relayed by the master at 15:30 Iraq time), built in PR 2.** It replaces the caps, the expiry and the 7-day thresholds of sections 2 and 4 (the rest stands):
- "No limit for the terms per brand": no cap per group and no cap in all. `max_per_group` and `max_active` default to 0 (no cap) and stay as an emergency lever.
- "Only drop after 45 days, not 14": `expire_after` is 45 days.
- "5 times, without a timeframe": a hashtag or phrase qualifies once it has been in 5 matched items in all, over every day counted, with no window and no author or source rule; an approved entity's name at 5 too. A running total per group and term (`analysis.keyword_term_totals`, migration 00021) adds each counted day's terms, those seen once that day included. The lift, the generic filters and the model check stay. Rising stays, and is checked first.

**Built:** PR 3 (publishing on `analysis.discovered_keywords.v1`, contracts v1.7.0), with these refinements:
- The changes go out in the lifecycle pass's own transaction (the outbox); `published_version` and a new `live` column (migration 00022) say what went out, so a term that stops being active gets a tombstone only when the topic holds it.
- A term's language stays the one its keyword ID was made with; a later decision in another language is kept in the decisions only, so a record always matches its key.
- A pinned term the model never weighed has score 1, and its decision time is the pin's.
- **Follow-up (the master's proposal, for the platform's ClickHouse table, which can't store tombstones):** before each tombstone, the term goes out one last time at its new version, not pinned, with `expires_at` = `decided_at` = the time it was withdrawn. A table keeping each term's highest version then shows it ended (live while `expires_at` is empty or later than now). The same change fixed a record that could break conformance: a term a pin added, once unpinned and accepted by the model, went out as `PINNED` with `pinned` false; it now goes out by its own form (entity, hashtag or phrase).
- `analysis.keywords.discover.publish` (on) can hold the records back without losing any.
- D-095 made two comments of v1.7.0 out of date (the top 20, and 7-day evidence). The master agreed: the evidence carries the totals over every day counted, and contracts v1.7.1 (comments only, same wire format) says so. PR 3 builds on v1.7.1.

## In one paragraph

Once a day, analysis counts the hashtags and short phrases in items already matched to a keyword group, and spots the terms that keep coming back or are rising against their own 7-day baseline. It also takes the names of entities the 6-hourly job has just approved. Each candidate goes to Claude Haiku on the keywords route. The model says which group or entity it belongs to, how relevant it is, and whether it is generic, spam or unsafe to search. Accepted terms become active search terms, at most 20 per group, best first, and expire after 14 days without new matching items. They go to the collectors on their own compacted topic, marked as discovered. The owner's list and its variants never change, every candidate and decision is kept, and pinned or blocked terms always win.

## 1. Which items count as "matched"

An item is matched to group G when at least one of these is true:
- its text has one of G's keywords from the owner's list, or one of their current variants (the same matcher as the D-093 brand reason);
- it mentions the tracked entity whose ID is G (entity IDs and group slugs are the same, for example `zain-iraq`).

**Discovered terms never count as a match for finding more terms.** Otherwise a wrong term would bring in items that grow more wrong terms (drift). Candidates come only from the owner's list, its variants and tracked entities.

Analysis also does not use discovered terms for its own reading choices (the D-093 brand reason) or for candidate scores, for now. Collectors search for them. Analysis reads what comes back under the usual rules.

## 2. Finding candidates (daily job, no AI cost)

The job reads stored items (posts and the comments kept under D-093) from the last day. It normalises their text the same way keyword matching does: Arabic letter forms, diacritics, tatweel, and Latin case. It counts, per group:

| Candidate source | What qualifies (defaults, all config) |
|---|---|
| `hashtag` | A hashtag in at least 15 matched items in 7 days, from at least 5 authors and 2 accounts or pages. |
| `phrase` | A 1- to 3-word phrase (stop words removed: Arabic, Kurdish, English) with the same support, and at least 3× more common in G's matched items than in all items (log-odds against the day's background). Very common words fall out here. |
| `rising` | A hashtag or phrase whose count in G's matched items today is at least 3× its average over the 7 days before, with at least 10 items today. This catches new campaigns and product names. |
| `entity` | An entity the 6-hourly curation just approved whose name or alias appears in G's matched items, or whose parent is G's entity. |

Terms already in the owner's list or its variants, numbers alone, URLs, phone numbers, e-mail addresses and @handles are left out.

**Stored (counts, no item text):**
- `analysis.keyword_term_daily` (day, group, term, kind; items, authors, sources);
- `analysis.term_background_daily` (day, term; items), only for terms that reach the first table.

## 3. The model check (keywords route, Claude Haiku)

Up to 25 candidates go in one request. For each one the model sees:
- the group's name, its keywords and their variants (as the variants job already sends them);
- the entity's name and type, if any;
- the evidence counts and the 7-day trend;
- up to 3 short snippets (200 characters each) from matching items.

The model answers, per candidate:
- `decision`: accept or reject;
- `group` (or `entity_id`) it belongs to, which may differ from where it was found;
- `relevance`, 0 to 1;
- `generic`, `spam`, `unsafe`: unsafe covers a private person's name, a slur, sexual or violent terms, and anything a collector shouldn't search;
- `language`, `script`, `ambiguous` (also a common word);
- a short `reason`.

**Accepted** means: decision accept, relevance at least 0.7, and not generic, spam or unsafe. The term's **score** is its relevance × its evidence (1 − e^(−items/20)).

**Asked again:**
- A rejected term is not sent again for 30 days, unless its evidence triples.
- An accepted term is checked again after 30 days active.

**Cost:** about 4k input and 1.5k output tokens per request, about $0.0012 at Haiku's prices. At about 200 candidates a day that is about $0.01 a day. It fits in the keywords route's current $1 line, so **no raise to $2 is needed**.

## 4. Active terms, caps and expiry

- **Active:** accepted, not blocked, with a matching item in the last 14 days, and among its group's 20 best by score.
  - Pinned terms are always active, first, and don't count toward the 20.
  - Blocked terms are never active.
- **Leaving:** a term whose last match is more than 14 days old expires. One pushed out of the top 20 waits as accepted, not active. Both can come back without a new model call while their decision is under 30 days old.
- **Pins and blocks:** `analysis.keyword_overrides` (term or group plus spelling, pinned or blocked, who, when, note). For now `sb-analysis keywords pin|block|unpin|unblock`. Later the portal writes the same rows (see question 4).
- **Global safety cap:** at most 500 active discovered terms in all (config), best score first.

## 5. Kept (nothing deleted)

| Table | Holds |
|---|---|
| `analysis.discovered_keywords` | One row per term: ID, group, entity, spelling, language, script, source, state (candidate, accepted, active, rejected, expired, blocked), score, first seen, last matched, expiry, current decision, version published. |
| `analysis.discovered_keyword_decisions` | Every model decision, append-only, with its evidence counts, model, prompt version and request ID. |
| `analysis.keyword_term_daily`, `analysis.term_background_daily` | The daily counts above. |

Erasure in apply mode touches none of these: they hold counts and public terms, not items or authors. Snippets go to the model only and are not stored.

## 6. Contract shape (proposal)

**Recommended: a separate compacted topic, `analysis.discovered_keywords.v1`, one record per active term, keyed by its keyword ID; a tombstone when it stops being active** (expired, blocked, out of the top 20).

Why not a new variant kind on `analysis.keyword_variants.v1`:
- **No source keyword.** A record there is the whole variant set of one listed keyword. A discovered term belongs to a group, and a group may have several listed keywords, or none: an approved entity outside the owner's list has no record to join.
- **Churn.** Terms come and go daily. Each change would republish a keyword's whole set with a new version, and its `input_hash` would no longer mean "what the variants were made from".
- **Expiry fits tombstones.** Per-term records disappear cleanly from a compacted topic.
- **The owner's list stays apart.** Collectors can treat discovered terms as lower trust, with their own rate or limit.

The cost for collectors: one more topic to read, whose records they handle exactly like a variant (spelling, language, group; match reports `keyword_id`).

```proto
// DiscoveredKeyword is a search term analysis found in items matched to a
// keyword group and a model accepted (owner D-094, REQ-027). Topic
// analysis.discovered_keywords.v1, compacted, keyed by keyword_id; a
// tombstone when the term stops being active (expired, blocked, or out of
// its group's top 20). The owner's list and its variants are not here.
message DiscoveredKeyword {
  string event_id = 1;
  // contracts.KeywordID(group, language, spelling): matches made with the
  // term report this ID.
  string keyword_id = 2;
  string spelling = 3;
  // The keyword group it searches for; an entity's ID when the group is
  // that entity's.
  string group = 4;
  // ar, ar-Latn (Arabizi), ckb, kmr, en.
  string language = 5;
  // arabic or latin.
  string script = 6;
  // The tracked or approved entity it is tied to, if any.
  string entity_id = 7;
  DiscoverySource source = 8;
  // 0 to 1: the model's relevance times the evidence; collectors may search
  // the best first.
  float score = 9;
  // Also a common word or another name: match it only with other evidence.
  bool ambiguous = 10;
  // Pinned by a person: no expiry, outside the cap.
  bool pinned = 11;
  google.protobuf.Timestamp first_seen_at = 12;
  google.protobuf.Timestamp last_matched_at = 13;
  // When it stops being searched unless new items match it (unset when
  // pinned).
  google.protobuf.Timestamp expires_at = 14;
  DiscoveryEvidence evidence = 15;
  Provenance provenance = 16;
  // Grows by one each time the record changes; keep the highest.
  uint32 version = 17;
  google.protobuf.Timestamp decided_at = 18;
}

enum DiscoverySource {
  DISCOVERY_SOURCE_UNSPECIFIED = 0;
  DISCOVERY_SOURCE_HASHTAG = 1;
  DISCOVERY_SOURCE_PHRASE = 2;
  DISCOVERY_SOURCE_RISING = 3;
  DISCOVERY_SOURCE_ENTITY = 4;
  DISCOVERY_SOURCE_PINNED = 5; // added by a person, not found
}

// The counts behind a term, over the last 7 days of matched items.
message DiscoveryEvidence {
  uint32 items = 1;
  uint32 authors = 2;
  uint32 sources = 3;
  // Today's count over its 7-day average (rising terms); 0 when unknown.
  float trend = 4;
}
```

**If one topic matters more to the collectors,** the fallback is:
- `VARIANT_KIND_DISCOVERED = 8`, plus `score`, `expires_at` and `source` on `KeywordVariant`;
- each group's discovered terms on the record of the group's first listed keyword;
- a group-level record keyed `group:<group>` for groups with no listed keyword.

It works, but it is clumsier for the reasons above.

## 7. PR plan and estimate

| PR | What | Depends on | Estimate |
|---|---|---|---|
| 1 | Counting and candidates: migration (the five tables), the daily job (hashtags, phrases, rising, approved entities), `sb-analysis keywords discovered` (counts by group and state, no terms in logs), metrics. | Answers to questions 1 and 2. | About half a day, CI included. |
| 2 | The model check and the lifecycle: prompt and schema on the keywords route, decisions kept, scores, caps, expiry, pins and blocks with the CLI, runbook. | PR 1. | About half a day. |
| 3 | Publishing: the outbox with tombstones, `conformance.DiscoveredKeyword`, an end-to-end test. | Contracts with the message (the master), and the topic created. | About two hours after the contracts tag. |

All three are additions only. Off by default (`analysis.keywords.discover.enabled`); the master turns it on in the pin.

## 8. Questions for the master

1. **Topic and shape:** the separate topic `analysis.discovered_keywords.v1`, per-term records with tombstones? Or the variant-kind fallback?
2. **Matched items:** is the definition in section 1 right (owner's list, its variants and tracked entities; not discovered terms)? Should comments held unread (D-093) be counted too? That gives more evidence, from text the AI never reads.
3. **Thresholds:** are the defaults acceptable as a start (15 items, 5 authors, 2 sources, ×3 lift, ×3 rising, relevance 0.7, 20 per group, 14 days, 500 in all)? All are config.
4. **Pins and blocks from the portal, later:** a compacted topic from the platform, for example `platform.keyword_overrides.v1`, that analysis reads? Or rows written to analysis's database? Until then, the CLI.
5. **Legal point, for the owner to decide:** discovered terms come from public posts and comments, and the model rejects private persons' names. Collectors will search for terms nobody on the team chose, within the caps and the block list. Is a human review needed before a term goes live? If so, we would publish only after a person's approval: a `pending_review` state, and the portal approves.

## 9. Built: pins and blocks published (contracts v1.10.0)

Contracts v1.10.0 (tagged 20 Dec, `f9be1d6`) adds the portal's keyword actions (`portal.keyword_actions.v1`) and asks analysis to publish its pins and blocks, so the portal can list live blocks (blocked terms never reach `analysis.discovered_keywords.v1`) and offer to lift them.
- **Topic:** `analysis.keyword_overrides.v1`, compacted, key `kwo:<n>`, written in the lifecycle pass's transaction with `analysis.keywords.discover.publish`. Each override goes out when set (version 1) and once more when lifted (version 2, `lifted_at` set); the row stays, as before.
- **New columns** (migration 00032): the language an override was set in, the portal actions that set and lifted it (empty from the CLI), and its version and published version. The CLI's block now needs `--language`, like a pin. The language is kept and published; it doesn't narrow the block, since terms and overrides are per group and folded spelling.
- **Before 20 Dec:** overrides without a language take that of their term's keyword ID; one whose term was never found stays off the topic (counted in the log line).
- **Next:** reading `portal.keyword_actions.v1` (add, pin, unpin, block, unblock, remove; our admin and team only for now; refusals logged with the action ID only).

## 10. Built: the portal's keyword actions (contracts v1.10.0)

The ingest role reads `portal.keyword_actions.v1` in its own consumer group (`analysis.keywords.discover.actions`, on by default; the platform made the topic and gave analysis read access on 20 Dec, #266), from the start, and applies each action once. This follows the master's answers of 20 Dec.
- **Add** pins a new term in its group (source `pinned`, with the entity it names). **Pin** keeps a found term active, by its keyword ID. **Unpin** lifts the pin. **Block** blocks a term by its keyword ID (in its group) or by its words (in its group, or in every group), and lifts a pin there. **Unblock** lifts a block the same way. **Remove** lifts the pin and records a person's reject: the term is withdrawn now, and it may be found again (the model is not asked about it before `ask_again_after` unless its items triple).
- **Kept:** every action, its actor, what it named and its outcome, in `analysis.keyword_actions` (migration 00033). The same action again changes nothing. One older than an action already applied to its term is stale and changes nothing, since actions keyed by their ID can arrive out of order.
- **Refused** (kept; logged with the action ID only; nothing goes back to the portal): an organisation's user (option a: until keyword groups are linked to client entities); the owner's keyword or a current variant, in any group; a keyword ID no term has; a group not in the list; words that make no term; add or pin of a blocked term.
- Each batch is settled and published at once, on `analysis.discovered_keywords.v1` and `analysis.keyword_overrides.v1` (whose records carry the action's ID).

## 11. Built: everyday words kept from counting alone (2 January 2027, off)

The checks of sections 2 and 3 let words of ordinary news Arabic through: the lift compares with our own items, which are nearly all Iraqi, and the model sees only extracts about the group. The platform found 25 such terms on 2 January and blocked them. Since then a second comparison tells them: how often a term, or a variant of the list, stands at accounts tied to Iraq against accounts from abroad. An everyday word isn't refused. It goes out as ambiguous, so it counts only beside another term and is never searched. No contract change, no cost, and the list still grows by itself. Switches, lines and how to look first: the [runbook](../runbooks/analysis.md#the-keyword-list-that-grows-req-027), "Everyday words".
