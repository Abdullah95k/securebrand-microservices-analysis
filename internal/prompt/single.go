package prompt

import (
	"encoding/json"
	"maps"
	"slices"
	"strings"
)

// Open models fill in every field that must be answered, but leave the list
// of flags empty where today's model finds something ("usually none"). For
// them a trial can ask for each signal and for the kind of advertising on its
// own. They also stop at the first topic more often, and list names only
// because a hint does; a sentence each speaks to that. Production asks for the
// list, which costs less.

// singleChanges turn the instructions' list of flags into questions, and add
// the sentences on topics and names.
var singleChanges = [][2]string{
	{"copy its id exactly; otherwise id is \"\".\n",
		"copy its id exactly; otherwise id is \"\". A hint alone is no reason to list an entity: list it only when the item itself names or clearly means it, not because it is the page or stands in the context.\n"},
	{"Most items have one to three; at most 10;",
		"Most items have one to three: after the first, go through the areas once more and add every other topic that the item says something about; at most 10;"},
	{"label the intended meaning and add the sarcasm flag.", "label the intended meaning and answer sarcasm with true."},
	{"- flags: list only what applies, usually none ([]).\n  Signals:\n", "- Check every item for each of these, and answer each with true or false:\n"},
	{"  Advertising (mainly posts; for comments use spam), at most one:\n",
		"- ad: the kind of advertising the item is (mainly posts; for comments use spam), exactly one:\n  - none: it advertises, sells and offers nothing;\n"},
	{"  Possible legal or platform-policy breaches, for human review (hate speech and threats are already covered by the hate and threat signals). Flag",
		"- flags: list only what applies, usually none ([]). Possible legal or platform-policy breaches, for human review (hate speech and threats are already covered by hate and threat). Flag"},
}

// SingleSystem is TextSystem, asking for each signal on its own.
func SingleSystem(system string) string {
	skipped := skipChanges[1]
	system = strings.Replace(system, skipped[1], skipped[0], 1) // Form.SkipEmpty
	for _, c := range singleChanges {
		system = strings.Replace(system, c[0], c[1], 1)
	}
	return system
}

// SingleSchema is a TextSchema with a field for each signal and one for the
// kind of advertising; the possible breaches stay a list.
func SingleSchema(text map[string]any) map[string]any {
	items := text["properties"].(ordered).m["items"].(map[string]any)["items"].(map[string]any)
	fields := items["properties"].(ordered)
	props := maps.Clone(fields.m)
	for _, f := range SignalFlags {
		props[f] = map[string]any{"type": "boolean"}
	}
	props["ad"] = enum(concat([]string{"none"}, AdFlags))
	props["flags"] = array(enum(LegalFlags))
	order := slices.Insert(slices.Clone(fields.keys), slices.Index(fields.keys, "flags"), concat(SignalFlags, []string{"ad"})...)
	return object(map[string]any{"items": array(object(props, order))}, []string{"items"})
}

// FromSingle turns an answer in a SingleSchema into one that ParseText
// reads. What isn't such an answer stays as it is.
func FromSingle(answer string) string {
	js, err := ExtractJSON(answer)
	if err != nil {
		return answer
	}
	var doc struct {
		Items []map[string]json.RawMessage `json:"items"`
	}
	if json.Unmarshal([]byte(js), &doc) != nil {
		return answer
	}
	for _, it := range doc.Items {
		if it == nil {
			continue
		}
		var flags []string
		var ad string
		_ = json.Unmarshal(it["flags"], &flags)
		_ = json.Unmarshal(it["ad"], &ad)
		for _, f := range SignalFlags {
			if string(it[f]) == "true" {
				flags = append(flags, f)
			}
			delete(it, f)
		}
		if ad != "" && ad != "none" {
			flags = append(flags, ad)
		}
		delete(it, "ad")
		it["flags"], _ = json.Marshal(flags)
	}
	out, err := json.Marshal(doc)
	if err != nil {
		return answer
	}
	return string(out)
}
