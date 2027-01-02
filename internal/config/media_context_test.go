package config

import (
	"testing"
	"time"
)

// TestMediaContext: what a post does until its pictures and videos are read
// needs the posts' own switch, and sensible times.
func TestMediaContext(t *testing.T) {
	good := MediaContext{Posts: true, MaxChars: 900, Wait: 4 * time.Hour, FirstWait: 30 * time.Minute, AgainDaily: 5000,
		AgainWithin: 72 * time.Hour, WithoutText: true}
	for _, c := range []struct {
		name   string
		change func(*MediaContext)
		ok     bool
	}{
		{"all on", func(*MediaContext) {}, true},
		{"all off", func(m *MediaContext) { *m = MediaContext{} }, true},
		{"only comments", func(m *MediaContext) { *m = MediaContext{Comments: true, MaxChars: 900} }, true},
		{"waits without posts", func(m *MediaContext) { m.Posts = false }, false},
		{"longer than a day", func(m *MediaContext) { m.Wait = 25 * time.Hour }, false},
		{"no first wait", func(m *MediaContext) { m.FirstWait = 0 }, false},
		{"again without a limit in time", func(m *MediaContext) { m.AgainWithin = 0 }, false},
		{"fewer than none a day", func(m *MediaContext) { m.AgainDaily = -1 }, false},
		{"too few letters", func(m *MediaContext) { m.MaxChars = 100 }, false},
		{"comments under speech", func(m *MediaContext) { m.Comments, m.CommentsSpeech = true, 60 }, true},
		{"more speech than goes along", func(m *MediaContext) { m.Comments, m.CommentsSpeech = true, 451 }, false},
		{"less than no speech", func(m *MediaContext) { m.CommentsSpeech = -1 }, false},
	} {
		m := good
		c.change(&m)
		if errs := m.validate(); (len(errs) == 0) != c.ok {
			t.Errorf("%s: %v", c.name, errs)
		}
	}
}
