package store

import (
	"context"
	"strings"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"google.golang.org/protobuf/types/known/timestamppb"

	contracts "github.com/abdullah95k/securebrand-contracts"
	analysisv1 "github.com/abdullah95k/securebrand-contracts/gen/go/securebrand/analysis/v1"

	"github.com/abdullah95k/securebrand-microservices-analysis/internal/core"
	"github.com/abdullah95k/securebrand-microservices-analysis/internal/topics"
)

// discoveredKeywordType is the message type of
// analysis.discovered_keywords.v1.
var discoveredKeywordType = string((&analysisv1.DiscoveredKeyword{}).ProtoReflect().Descriptor().FullName())

// discoverySources maps a stored source to the contract's.
var discoverySources = map[string]analysisv1.DiscoverySource{
	"hashtag": analysisv1.DiscoverySource_DISCOVERY_SOURCE_HASHTAG,
	"phrase":  analysisv1.DiscoverySource_DISCOVERY_SOURCE_PHRASE,
	"rising":  analysisv1.DiscoverySource_DISCOVERY_SOURCE_RISING,
	"entity":  analysisv1.DiscoverySource_DISCOVERY_SOURCE_ENTITY,
	"pinned":  analysisv1.DiscoverySource_DISCOVERY_SOURCE_PINNED,
}

// publishDiscovered writes every discovered term changed since it was last
// published to the outbox for analysis.discovered_keywords.v1 (compacted,
// keyed by keyword_id), in the caller's transaction: an active term's
// record, or a tombstone for a term the topic holds that is no longer
// active (expired, blocked, rechecked and rejected, moved, or out of a
// cap). It reports how many of each it wrote.
func publishDiscovered(ctx context.Context, tx pgx.Tx) (records, tombstones int, err error) {
	rows, err := tx.Query(ctx, `SELECT d.grp, d.term, coalesce(d.keyword_id, ''), d.spelling, coalesce(d.script, ''), d.entity_id,
			d.source, d.score, d.ambiguous, d.state = 'active', d.live, d.version, d.items, d.authors, d.sources, d.trend,
			d.first_seen_at, d.last_matched_at, d.expires_at, d.decided_at, p.created_at,
			coalesce(k.model, ''), coalesce(k.prompt_version, ''), coalesce(r.provider, '')
		FROM analysis.discovered_keywords d
		LEFT JOIN analysis.keyword_overrides p ON p.lifted_at IS NULL AND p.action = 'pin' AND p.grp = d.grp AND p.term = d.term
		LEFT JOIN analysis.discovered_keyword_decisions k ON k.decision_id = d.decision_id
		LEFT JOIN analysis.provider_requests r ON r.request_id = k.request_id
		WHERE d.version > d.published_version
		ORDER BY d.grp, d.term`)
	if err != nil {
		return 0, 0, err
	}
	type change struct {
		grp, term, key string
		version        int
		msg            *analysisv1.DiscoveredKeyword // nil: a tombstone, or nothing
		live, wasLive  bool
	}
	changes, err := pgx.CollectRows(rows, func(r pgx.CollectableRow) (change, error) {
		var c change
		var spelling, script, entity, source, model, pv, provider string
		var score *float32
		var ambiguous, active bool
		var items, authors, sources int
		var trend float32
		var first time.Time
		var matched, expires, decided, pinnedAt *time.Time
		if err := r.Scan(&c.grp, &c.term, &c.key, &spelling, &script, &entity, &source, &score, &ambiguous, &active, &c.wasLive,
			&c.version, &items, &authors, &sources, &trend, &first, &matched, &expires, &decided, &pinnedAt, &model, &pv,
			&provider); err != nil {
			return c, err
		}
		language := keywordLanguage(c.key)
		// An active term without its keyword ID (taken by another term) has
		// no key to go out under.
		if !active || language == "" || contracts.KeywordID(c.grp, language, spelling) != c.key {
			return c, nil
		}
		c.live = true
		m := &analysisv1.DiscoveredKeyword{EventId: uuid.Must(uuid.NewV7()).String(), KeywordId: c.key, Spelling: spelling,
			Group: c.grp, Language: language, Script: script, EntityId: entity, Source: discoverySources[source],
			Ambiguous: ambiguous, Pinned: pinnedAt != nil, FirstSeenAt: timestamppb.New(first),
			Version: uint32(c.version), // #nosec G115 -- a term's change count
			Evidence: &analysisv1.DiscoveryEvidence{Items: count32(items), Authors: count32(authors), Sources: count32(sources),
				Trend: max(trend, 0)}}
		if m.Source == analysisv1.DiscoverySource_DISCOVERY_SOURCE_UNSPECIFIED {
			m.Source = analysisv1.DiscoverySource_DISCOVERY_SOURCE_PHRASE
		}
		switch {
		case score != nil:
			m.Score = min(max(*score, 0), 1)
		case m.Pinned:
			m.Score = 1 // a person's choice, never weighed by a model
		}
		if matched != nil {
			m.LastMatchedAt = timestamppb.New(*matched)
		}
		// A pinned term has no expiry; a person decided it when pinning.
		at := decided
		if m.Pinned {
			at = pinnedAt
		} else if expires != nil {
			m.ExpiresAt = timestamppb.New(*expires)
		} else if matched != nil {
			m.ExpiresAt = timestamppb.New(*matched)
		} else {
			m.ExpiresAt = m.FirstSeenAt
		}
		if at == nil {
			at = &first
		}
		m.DecidedAt = timestamppb.New(*at)
		if m.Pinned {
			model, pv, provider = "", "", ""
		}
		m.Provenance = &analysisv1.Provenance{Producer: Producer, ProducerVersion: ProducerVersion, Provider: provider,
			Model: model, PromptVersion: pv, Route: core.RouteKeywords, Lane: core.LaneBatch, AnalyzedAt: m.DecidedAt,
			AnalysisVersion: m.Version, Purpose: "current"}
		c.msg = m
		return c, nil
	})
	if err != nil {
		return 0, 0, err
	}
	for _, c := range changes {
		switch {
		case c.msg != nil:
			if err := outbox(ctx, tx, topics.AnalysisDiscoveredKeywords, c.key, c.msg); err != nil {
				return 0, 0, err
			}
			records++
		case c.wasLive && c.key != "":
			if _, err := tx.Exec(ctx, `INSERT INTO analysis.outbox (topic, key, type, payload) VALUES ($1, $2, $3, NULL)`,
				topics.AnalysisDiscoveredKeywords, c.key, discoveredKeywordType); err != nil {
				return 0, 0, err
			}
			tombstones++
		}
		// The version read, not the row's: a change made meanwhile goes out
		// at the next pass.
		if _, err := tx.Exec(ctx, `UPDATE analysis.discovered_keywords SET published_version = $3, live = $4
			WHERE grp = $1 AND term = $2`, c.grp, c.term, c.version, c.live); err != nil {
			return 0, 0, err
		}
	}
	return records, tombstones, nil
}

// keywordLanguage is the language part of a keyword ID, as the contract
// writes it ("ar-Latn"); "" when the ID has none.
func keywordLanguage(id string) string {
	parts := strings.SplitN(id, ":", 3)
	if len(parts) != 3 || !contracts.ValidKeywordID(id) {
		return ""
	}
	if parts[1] == "ar-latn" {
		return "ar-Latn"
	}
	return parts[1]
}

func count32(n int) uint32 {
	return uint32(max(n, 0)) // #nosec G115 -- counts of items, never negative
}
