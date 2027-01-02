package pipeline

import (
	"context"
	"slices"
	"strings"
	"unicode/utf8"

	"github.com/abdullah95k/securebrand-microservices-analysis/internal/core"
	"github.com/abdullah95k/securebrand-microservices-analysis/internal/entities"
	"github.com/abdullah95k/securebrand-microservices-analysis/internal/prompt"
	"github.com/abdullah95k/securebrand-microservices-analysis/internal/store"
	"github.com/abdullah95k/securebrand-microservices-analysis/internal/textnorm"
)

// Shown puts together what was read in a post's pictures and videos, in the
// post's order. A video's cover only counts while nothing else of the post was
// read, and the platform's captions are its speech when no file brought one.
// limit is how many letters are kept (prompt.CapShown).
func Shown(post *core.Item, files []store.PostMedia, limit int) []prompt.Shown {
	files, names := slices.Clone(files), post.Files()
	place := func(m store.PostMedia) int {
		if i := slices.Index(names, core.FileID(m.MediaID)); i >= 0 {
			return i
		}
		return len(names) // announced, but not named by the post: after the others
	}
	slices.SortStableFunc(files, func(a, b store.PostMedia) int { return place(a) - place(b) })
	cover := func(m store.PostMedia) bool {
		return m.Role == "cover" || m.Role == "thumbnail" || m.Kind == "cover" || m.Kind == "thumbnail"
	}
	content := slices.ContainsFunc(files, func(m store.PostMedia) bool { return m.MediaID != "" && !cover(m) })
	var out []prompt.Shown
	captions, spoken := "", false
	for _, m := range files {
		if m.MediaID == "" {
			captions = oneLine(m.Speech)
			continue
		}
		if content && cover(m) {
			continue
		}
		s := prompt.Shown{Kind: prompt.ShownImage, Desc: oneLine(m.Description), OCR: oneLine(m.Writing), Speech: oneLine(m.Speech)}
		switch job := (core.MediaJob{Kind: m.Kind}); {
		case cover(m):
			s.Kind = prompt.ShownCover
		case job.IsVideo():
			s.Kind = prompt.ShownVideo
		}
		if slices.Contains(out, s) {
			continue // the same file twice
		}
		spoken = spoken || s.Speech != ""
		out = append(out, s)
	}
	if captions != "" && !spoken {
		at := slices.IndexFunc(out, func(s prompt.Shown) bool { return s.Kind != prompt.ShownImage })
		if at < 0 {
			at = len(out)
			out = append(out, prompt.Shown{Kind: prompt.ShownVideo})
		}
		out[at].Speech = captions
	}
	return prompt.CapShown(out, limit)
}

func oneLine(s string) string { return strings.Join(strings.Fields(s), " ") }

// postShows is what a post's pictures and videos show, and in how many of them
// it was read.
type postShows struct {
	list  []prompt.Shown
	files int16
}

// spoken is how many letters are said in the one of them that says most, of
// what goes along.
func (s postShows) spoken() int {
	n := 0
	for _, x := range s.list {
		n = max(n, utf8.RuneCountInString(x.Speech))
	}
	return n
}

// shows is what the pictures and videos of these posts show, as it may leave
// the service: under the same rules as the posts' texts (Outbound).
func (p *Pipeline) shows(ctx context.Context, posts []core.Item) (map[string]postShows, error) {
	files, err := p.Store.PostsMedia(ctx, ids(posts))
	if err != nil {
		return nil, err
	}
	return p.showsIn(posts, files), nil
}

// showsIn is shows from what was read in the posts' files. files is changed.
func (p *Pipeline) showsIn(posts []core.Item, files map[string][]store.PostMedia) map[string]postShows {
	out := map[string]postShows{}
	for i := range posts {
		post := &posts[i]
		if len(files[post.ContentID]) == 0 {
			continue
		}
		hide, of := p.hidden(post), files[post.ContentID]
		var s postShows
		for k := range of { // before anything is cut: half a number isn't found
			if of[k].MediaID != "" { // not the platform's captions
				s.files++
			}
			for _, text := range []*string{&of[k].Description, &of[k].Writing, &of[k].Speech} {
				*text = p.mask(hide.Replace(oneLine(*text)))
			}
		}
		s.list = Shown(post, of, p.Cfg.MediaContext.MaxChars)
		out[post.ContentID] = s
	}
	return out
}

// nameOrigins says of each name in the readings of posts that were read with
// their pictures and videos where it stands (core.Entity.Origin): in the post's
// own text, else in the first of them that shows, writes or says it. What names
// it in neither is the text's, as without them, unless the post has no word.
func (p *Pipeline) nameOrigins(ctx context.Context, results []store.ItemResult) error {
	reg := p.Entities()
	open := map[string][]*core.Entity{} // by post: the names its text doesn't hold
	var posts []core.Item
	for i := range results {
		r := &results[i]
		if r.MediaSeen == nil || r.Item.Kind != core.KindPost {
			continue
		}
		id, in := r.Item.ContentID, namesIn(reg, r.Item.Text)
		for k := range r.Result.Entities {
			if e := &r.Result.Entities[k]; !in(e) {
				open[id] = append(open[id], e)
			}
		}
		if open[id] != nil {
			posts = append(posts, r.Item)
		}
	}
	if len(posts) == 0 {
		return nil
	}
	shows, err := p.shows(ctx, posts)
	if err != nil {
		return err
	}
	for _, post := range posts {
		for i, s := range shows[post.ContentID].list {
			origin := "image"
			if s.Kind == prompt.ShownVideo {
				origin = "video"
			}
			in := namesIn(reg, prompt.ShownText([]prompt.Shown{s}))
			wordless := i == 0 && textnorm.Normalize(post.Text) == ""
			open[post.ContentID] = slices.DeleteFunc(open[post.ContentID], func(e *core.Entity) bool {
				found := in(e)
				if found || wordless {
					e.Origin = origin
				}
				return found
			})
		}
	}
	return nil
}

// namesIn says whether a text holds a name: by one of the registry's spellings
// for it, or as the reading gives it.
func namesIn(reg *entities.Registry, text string) func(*core.Entity) bool {
	ids := map[string]bool{}
	for _, m := range reg.Find(text) {
		ids[m.EntityID] = true
	}
	words := textnorm.Tokens(textnorm.Normalize(text))
	return func(e *core.Entity) bool {
		if ent, ok := reg.Get(e.ID); ok && ids[ent.ID] {
			return true
		}
		return slices.ContainsFunc(entities.NameKeys(e.Name), func(key string) bool {
			name := strings.Fields(key)
			if len(name) == 0 {
				return false
			}
			for i := 0; i+len(name) <= len(words); i++ {
				if (words[i] == name[0] || textnorm.StripClitic(words[i]) == name[0]) && slices.Equal(words[i+1:i+len(name)], name[1:]) {
					return true
				}
			}
			return false
		})
	}
}

// hidden replaces the names of the people tagged in a post, where they come
// again in its pictures and videos (privacy.mask_tagged_users).
func (p *Pipeline) hidden(post *core.Item) *strings.Replacer {
	var pairs []string
	if p.Cfg.Privacy.MaskTaggedUsers {
		for _, sp := range post.RemoveSpans {
			if sp.Start < 0 || sp.End > len(post.Text) || sp.End <= sp.Start {
				continue
			}
			name := strings.TrimLeft(post.Text[sp.Start:sp.End], "@")
			if utf8.RuneCountInString(name) > 2 && !p.Entities().Known(name) {
				pairs = append(pairs, name, textnorm.TagPlaceholder)
			}
		}
	}
	return strings.NewReplacer(pairs...)
}
