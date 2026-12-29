package main

import (
	"fmt"
	"regexp"
	"strings"
	"testing"
	"time"

	"github.com/abdullah95k/securebrand-microservices-analysis/internal/core"
	"github.com/abdullah95k/securebrand-microservices-analysis/internal/store"
)

func speechPairs() (store.SpeechRun, []store.SpeechComparison) {
	run := store.SpeechRun{Model: "own/new-speech", StartedAt: time.Unix(1_700_000_000, 0), StopAt: time.Unix(1_700_259_200, 0), Videos: 30, LastPlace: 3}
	pair := func(place int, second bool, owner string, seconds float64) store.SpeechComparison {
		return store.SpeechComparison{MediaID: fmt.Sprint("m", place), Model: run.Model, Outcome: store.SpeechOK, Place: place, SecondFirst: second, Seconds: seconds,
			ReferenceModel: "today-speech", Reference: fmt.Sprintf("قديم%d", place), ReferenceMS: 30_000, Text: fmt.Sprintf("جديد%d", place), LatencyMS: 10_000,
			Owner: owner, Account: "fb:page:77", Pieces: &core.TranscriptPieces{Sent: 2}}
	}
	cs := []store.SpeechComparison{pair(1, true, "tt:post:7400000000000000001", 30), pair(2, false, "fb:post:100000000000001", 95), pair(3, true, "yt:post:dQw4w9WgXcQ", 60)}
	cs[2].Text = `</p><script>alert(1)</script><img src=x onerror=alert(1)>`
	return run, append(cs, store.SpeechComparison{MediaID: "m9", Model: run.Model, Outcome: store.SpeechTimeout, Reference: "لا يظهر", ReferenceModel: "today-speech"})
}

// The page: one file that asks the network for nothing, shows both texts of
// each video, and doesn't give away which model wrote which.
func TestSpeechSheet(t *testing.T) {
	run, cs := speechPairs()
	var b strings.Builder
	if n, err := writeSpeechSheet(&b, run, cs); err != nil || n != 3 {
		t.Fatal(n, err)
	}
	page := regexp.MustCompile(`sha256-[^"]+`).ReplaceAllString(b.String(), "") // any letters may stand in it
	if !strings.HasPrefix(page, "<!doctype html>") {
		t.Error("something before the page")
	}
	for _, not := range []string{run.Model, "today-speech", "new-speech", "fb:page:77", "m1", "لا يظهر", "<script>alert", "<img", "second", "@import", "url("} {
		if strings.Contains(page, not) {
			t.Errorf("the page holds %q", not)
		}
	}
	links := regexp.MustCompile(`(?:href|src|action)="([^"]*)"`).FindAllStringSubmatch(page, -1)
	for i, want := range []string{"https://www.tiktok.com/@_/video/7400000000000000001", "https://www.facebook.com/100000000000001", "https://www.youtube.com/watch?v=dQw4w9WgXcQ"} {
		if len(links) != 3 || links[i][1] != want {
			t.Fatalf("links %v", links)
		}
	}
	// A comes first: the new model's in pair 1, today's in pair 2.
	for _, order := range [][2]string{{"جديد1", "قديم1"}, {"قديم2", "جديد2"}} {
		if a, z := strings.Index(page, order[0]), strings.Index(page, order[1]); a < 0 || z < a {
			t.Errorf("%v at %d and %d", order, a, z)
		}
	}
	// A post that was erased has another ID, and no link.
	var gone strings.Builder
	cs[0].Owner = "tt:post:erased-1"
	if _, err := writeSpeechSheet(&gone, run, cs[:1]); err != nil || strings.Contains(gone.String(), "<a ") || strings.Contains(gone.String(), "erased") {
		t.Errorf("a link to a post that is gone (%v)", err)
	}
	length := b.Len()
	if n, err := writeSpeechSheet(&b, run, cs[3:]); err == nil || n != 0 || b.Len() != length {
		t.Errorf("a page without pairs: %d %v", n, err)
	}
}

func TestSpeechReport(t *testing.T) {
	run, cs := speechPairs()
	var b strings.Builder
	if err := printSpeechReport(&b, run, cs, 7, run.StartedAt.Add(time.Hour).UTC()); err != nil {
		t.Fatal(err)
	}
	got := b.String()
	for _, want := range []string{"3 of 30 videos have both texts, from 1 accounts (at most 3 from one); 0 failed, 1 timed out", "goes on until 17 November 22:13 (UTC)", "longer than a minute: 1 (at least 8",
		"model now: 7 ", "on the same 3 minutes of sound", "heard 6 pieces"} {
		if !strings.Contains(got, want) {
			t.Errorf("no %q in:\n%s", want, got)
		}
	}
	if strings.Contains(got, "قديم") || strings.Contains(got, "جديد") || strings.Contains(got, ":post:") {
		t.Errorf("the report holds a text or an ID:\n%s", got)
	}
}
