package core

import "testing"

func TestPostLink(t *testing.T) {
	for id, want := range map[string]string{
		"fb:post:100000000000001":     "https://www.facebook.com/100000000000001",
		"tt:post:7400000000000000001": "https://www.tiktok.com/@_/video/7400000000000000001",
		"yt:post:dQw4w9WgXcQ":         "https://www.youtube.com/watch?v=dQw4w9WgXcQ",
		"ig:post:64":                  "https://www.instagram.com/p/BA/",
		"ig:post:3000000000000000001": "https://www.instagram.com/p/CmiJBr2LAAB/",
		"ig:post:0":                   "",
		"fb:comment:1":                "",
		"fb:post:1/../x":              "",
		"yt:post:short":               "",
		"x:post:1":                    "",
		"":                            "",
	} {
		if got := PostLink(id); got != want {
			t.Errorf("%s: %q, want %q", id, got, want)
		}
	}
}
