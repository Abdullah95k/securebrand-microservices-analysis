package prompt

import (
	"strings"

	"github.com/abdullah95k/securebrand-microservices-analysis/internal/taxonomy"
)

// Form is how the text routes ask for their readings. Each part that is on
// costs less for the same texts and the same fields (the owner's wish of 1
// January 2027); with none, the instructions, the schema and their versions are
// exactly those before.
type Form struct {
	// IDs is where the schema lists the topic IDs (analysis.topics.schema_ids).
	IDs TopicIDs
	// ShortNames lists a topic without the names that say nothing more than
	// its ID (taxonomy.ShortPrompt; analysis.topics.short_names).
	ShortNames bool
	// SkipEmpty lets an item's answer leave out the fields with nothing to say
	// (optionalFields; analysis.answers.skip_empty).
	SkipEmpty bool
	// Threads: a request may hold the comments of several posts, each under its
	// own (TextThreads; analysis.grouping.pack_items).
	Threads bool
	// CommentMedia tells what the pictures and videos of a post show when its
	// comments are read, PostMedia when the post itself is (Shown;
	// analysis.media_context).
	CommentMedia, PostMedia bool
	// Named asks a post's reading about each clear name of our list in its text
	// on its own line: whether the post is about it, and the mood toward it only
	// then. So leaving one out is an answer and no oversight (on trial only;
	// needs PostMedia).
	Named bool
	// Whole asks only what a post as a whole is about, its text together with
	// its pictures and videos, and for no name (WholeFields; on trial only;
	// needs PostMedia).
	Whole bool
}

// PromptVersion is what a text's reading is recorded with: another form is a
// change of prompt.
func (f Form) PromptVersion() string {
	v := PromptVersion
	if f.ShortNames {
		v += "+names"
	}
	if f.SkipEmpty {
		v += "+skip"
	}
	if f.Threads {
		v += "+threads"
	}
	switch {
	case f.CommentMedia && f.PostMedia:
		v += "+media"
	case f.CommentMedia:
		v += "+cmedia"
	case f.PostMedia:
		v += "+pmedia"
	}
	if f.Named {
		v += "+named"
	}
	if f.Whole {
		v += "+whole"
	}
	return v
}

// SchemaVersion is PromptVersion's schema.
func (f Form) SchemaVersion() string {
	v := SchemaVersion
	if f.SkipEmpty {
		v += "+skip"
	}
	if f.Named {
		v += "+named"
	}
	if f.Whole {
		v += "+whole"
	}
	return v
}

// threadsChange and skipChanges are what the instructions say differently.
var threadsChange = [2]string{
	"The context only explains the items: do not analyse it unless it is itself listed as an item.\n",
	"The context only explains the items: do not analyse it unless it is itself listed as an item. A request can hold several threads, each in its own <thread> with its own context and items: read an item only in the light of its own thread, never of another one, and answer the items of all threads in one list.\n",
}

var skipChanges = [][2]string{
	{"goes under services.electricity). Usually []. Never propose", "goes under services.electricity). Usually none. Never propose"},
	{"- flags: list only what applies, usually none ([]).\n", "- flags: list only what applies, usually nothing.\n"},
	{"Answer only with the JSON object the schema requires. Never translate",
		"Answer only with the JSON object the schema requires. Leave a field out of an item when it has nothing to say: new_topics without a proposal, emotion and tox when they are none, flags when none applies, ppl when it is 0. Never translate"},
}

// namesHead is the heading of the topic list, and the one of the short list.
var namesHead = [2]string{
	"TAXONOMY (id: English / Arabic)\n",
	"TAXONOMY (id: its English name where the id doesn't say it / its Arabic one where that says more)\n",
}

func change(s string, c [2]string) string { return strings.Replace(s, c[0], c[1], 1) }

// topicList is the heading and the list as the instructions end with it.
func topicList(instructions string, tax *taxonomy.Taxonomy, short bool) string {
	if short {
		return change(instructions, namesHead) + tax.ShortPrompt()
	}
	return instructions + tax.Prompt()
}

// Thread is a post's part of a request: what its comments answer to, and the
// comments. The items' numbers run on through all threads.
type Thread struct {
	Context Context
	Items   []ItemInput
}

// TextThreads renders the user message of a request with the comments of
// several posts. One thread alone is rendered as ever (TextUser).
func TextThreads(threads []Thread) string {
	if len(threads) == 1 {
		return TextUser(threads[0].Context, threads[0].Items)
	}
	var b strings.Builder
	for i, t := range threads {
		if i > 0 {
			b.WriteByte('\n')
		}
		b.WriteString("<thread>\n")
		b.WriteString(TextUser(t.Context, t.Items))
		b.WriteString("\n</thread>")
	}
	return b.String()
}
