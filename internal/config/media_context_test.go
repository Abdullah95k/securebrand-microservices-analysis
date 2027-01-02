package config

import (
	"strings"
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
		{"a day and a half", func(m *MediaContext) { m.Wait, m.ClientWait = 36*time.Hour, time.Hour }, true},
		{"longer than two days", func(m *MediaContext) { m.Wait = 49 * time.Hour }, false},
		{"a client's longer than the others'", func(m *MediaContext) { m.ClientWait = 5 * time.Hour }, false},
		{"a client's less than none", func(m *MediaContext) { m.ClientWait = -1 }, false},
		{"platforms that name all files", func(m *MediaContext) { m.NamesFiles = []string{"instagram", "youtube"} }, true},
		{"no platform", func(m *MediaContext) { m.NamesFiles = []string{"ig"} }, false},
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

// Clients' posts wait only an hour because their files go before all others.
func TestClientWaitNeedsPagesFirst(t *testing.T) {
	c, err := Load("")
	if err != nil {
		t.Fatal(err)
	}
	m := &c.Analysis.MediaContext
	m.Posts, m.Wait = true, 36*time.Hour
	if err := c.Validate(); err != nil {
		t.Errorf("without client_wait: %v", err)
	}
	m.ClientWait = time.Hour
	if err := c.Validate(); err == nil || !strings.Contains(err.Error(), "pages_first") {
		t.Errorf("without pages_first: %v", err)
	}
	c.Analysis.Media.PagesFirst = true
	if err := c.Validate(); err != nil {
		t.Errorf("with pages_first: %v", err)
	}
}
