package prompt

import (
	"bytes"
	"encoding/json"
	"slices"

	"github.com/abdullah95k/securebrand-microservices-analysis/internal/taxonomy"
)

// The schemas use only what every structured-output implementation accepts
// (types, enums, required, additionalProperties: false); ranges and list
// lengths are enforced by the validation in this package.

func str() map[string]any               { return map[string]any{"type": "string"} }
func integer() map[string]any           { return map[string]any{"type": "integer"} }
func enum(vals []string) map[string]any { return map[string]any{"type": "string", "enum": vals} }
func array(items map[string]any) map[string]any {
	return map[string]any{"type": "array", "items": items}
}

func object(props map[string]any, order []string) map[string]any {
	return map[string]any{
		"type":                 "object",
		"properties":           ordered{keys: order, m: props},
		"required":             order,
		"additionalProperties": false,
	}
}

// ordered keeps the declared property order in the JSON schema
// (encoding/json would sort a map's keys). Models write fields in schema
// order, so "i" comes first and every label before its score and
// confidence.
type ordered struct {
	keys []string
	m    map[string]any
}

func (o ordered) MarshalJSON() ([]byte, error) {
	var b bytes.Buffer
	b.WriteByte('{')
	for i, k := range o.keys {
		if i > 0 {
			b.WriteByte(',')
		}
		key, _ := json.Marshal(k)
		val, err := json.Marshal(o.m[k])
		if err != nil {
			return nil, err
		}
		b.Write(key)
		b.WriteByte(':')
		b.Write(val)
	}
	b.WriteByte('}')
	return b.Bytes(), nil
}

func entitySchema() map[string]any {
	return object(map[string]any{
		"name":   str(),
		"type":   enum(EntityTypes),
		"id":     str(),
		"sent":   enum(Sentiments),
		"score":  integer(),
		"aspect": enum(Aspects),
	}, []string{"name", "type", "id", "sent", "score", "aspect"})
}

// ItemFields are the per-item output fields, in schema order. The format
// is compact because output tokens are most of the cost: one language
// code instead of language and dialect, the rare yes/no signals as a list
// of flags (usually empty), scores as whole numbers, and no script (the
// service detects it). Keywords ("kw") are asked only on the post route;
// comments get them from their text.
// New-topic proposals ("new_topics") follow the topics and are usually [].
var ItemFields = []string{"i", "lng", "sent", "score", "conf", "ents", "topics", "new_topics", "intent", "emotion", "tox", "flags", "ppl"}

// TopicIDs says where the schema of the text routes lists the topic IDs once
// more. The model reads them in the list of the system prompt anyway, and
// ParseText checks every answer against the list; but the schema goes along
// with each request, so each copy costs money.
type TopicIDs string

const (
	// TopicIDsAll: as the topics allowed, and as the parents allowed for a
	// proposal.
	TopicIDsAll TopicIDs = "all"
	// TopicIDsTopics: as the topics allowed. An unknown parent is repaired
	// (NewTopics).
	TopicIDsTopics TopicIDs = "topics"
	// TopicIDsNone: not at all. A topic that isn't on the list is dropped.
	TopicIDsNone TopicIDs = "none"
)

// TopicIDsWays are the values of analysis.topics.schema_ids.
var TopicIDsWays = []TopicIDs{TopicIDsAll, TopicIDsTopics, TopicIDsNone}

// optionalFields may be missing from an item's answer with Form.SkipEmpty,
// which then says what they say when empty: [], none or 0. They come last: the
// model writes the fields in the schema's order and can't go back to one.
var optionalFields = []string{"new_topics", "emotion", "tox", "flags", "ppl"}

// TextSchema is the output schema of the text routes: {"items": [...]}.
// keywords adds "kw" after "topics" (the post route), and with Form.Named
// "named" before "ents"; the form says which fields list the topic IDs and
// whether empty ones may be missing. With Form.Whole only WholeFields are
// asked for.
func TextSchema(tax *taxonomy.Taxonomy, keywords bool, f Form) map[string]any {
	listed := f.IDs
	topic, parent := str(), str()
	if listed != TopicIDsNone {
		topic = enum(tax.IDs())
	}
	if f.Whole {
		props := wholeProps(topic)
		props["i"] = integer()
		return object(map[string]any{"items": array(object(props, concat([]string{"i"}, WholeFields)))}, []string{"items"})
	}
	if listed != TopicIDsNone && listed != TopicIDsTopics {
		parent = enum(tax.ParentIDs())
	}
	props := map[string]any{
		"i":      integer(),
		"lng":    enum(LangCodes),
		"sent":   enum(Sentiments),
		"score":  integer(),
		"conf":   integer(),
		"ents":   array(entitySchema()),
		"topics": array(topic),
		"new_topics": array(object(map[string]any{"en": str(), "ar": str(), "parent": parent},
			[]string{"en", "ar", "parent"})),
		"intent":  enum(Intents),
		"emotion": enum(Emotions),
		"tox":     enum(Toxicities),
		"flags":   array(enum(Flags)),
		"ppl":     integer(),
	}
	order := ItemFields
	if keywords {
		props["kw"] = array(str())
		order = make([]string, 0, len(ItemFields)+1)
		for _, f := range ItemFields {
			order = append(order, f)
			if f == "topics" {
				order = append(order, "kw")
			}
		}
	}
	if keywords && f.Named {
		props["named"] = array(object(map[string]any{"id": str(), "about": map[string]any{"type": "boolean"}, "sent": enum(Sentiments),
			"score": integer(), "aspect": enum(Aspects)}, []string{"id", "about", "sent", "score", "aspect"}))
		order = slices.Insert(slices.Clone(order), slices.Index(order, "ents"), "named")
	}
	item := object(props, order)
	if f.SkipEmpty {
		required := slices.DeleteFunc(slices.Clone(order), func(k string) bool { return slices.Contains(optionalFields, k) })
		item["properties"], item["required"] = ordered{keys: concat(required, optionalFields), m: props}, required
	}
	return object(map[string]any{"items": array(item)}, []string{"items"})
}

// MediaSchema is the output schema of the image and video routes. The
// optional parts come last, after the text they are checked against.
func MediaSchema(tax *taxonomy.Taxonomy, parts MediaParts) map[string]any {
	logoProps, logoOrder := map[string]any{"name": str(), "id": str(), "conf": integer()}, []string{"name", "id", "conf"}
	if parts.LogoTypes {
		logoProps["type"], logoOrder = enum(LogoTypes), []string{"name", "id", "type", "conf"}
	}
	props := map[string]any{
		"logos":  array(object(logoProps, logoOrder)),
		"ocr":    str(),
		"desc":   str(),
		"labels": array(str()),
		"people": integer(),
	}
	order := []string{"logos", "ocr", "desc", "labels", "people", "ents", "flags"}
	if parts.Perceive {
		props["ents"], props["flags"] = array(seenEntitySchema()), array(enum(VisualFlags))
		if parts.NameMoods {
			props["ents"] = array(entitySchema())
		}
	} else {
		props["sent"], props["score"], props["conf"] = enum(Sentiments), integer(), integer()
		props["ents"], props["topics"], props["flags"] = array(entitySchema()), array(enum(tax.IDs())), array(enum(MediaFlags))
		order = []string{"logos", "ocr", "desc", "labels", "people", "sent", "score", "conf", "ents", "topics", "flags"}
	}
	if parts.Screenshots {
		props["shot"] = shotSchema()
		order = append(order, "shot")
	}
	if parts.NewsCards {
		props["card"] = cardSchema()
		order = append(order, "card")
	}
	if parts.Whole {
		// The topics stand in the schema once: twice was too much for the
		// provider (TopicIDsAll). One that isn't on the list is dropped.
		props["post"] = object(wholeProps(str()), WholeFields)
		order = append(order, "post")
	}
	return object(props, order)
}
