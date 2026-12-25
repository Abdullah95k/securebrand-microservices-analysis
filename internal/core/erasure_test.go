package core

import (
	"slices"
	"testing"

	analysisv1 "github.com/abdullah95k/securebrand-contracts/gen/go/securebrand/analysis/v1"

	"github.com/abdullah95k/securebrand-microservices-analysis/internal/location"
)

// An erased author's replacement carries nothing of it: not its name, nor
// what its name stated about where it is (D-101).
func TestReplaceAccountDropsAuthorLocation(t *testing.T) {
	it := &Item{SourceID: "tt:account:9", AuthorID: "tt:account:1", AuthorKey: []byte("tt:account:1"), AuthorNameRead: true,
		AuthorLocation: []location.Observation{{Kind: analysisv1.LocationSignalKind_LOCATION_SIGNAL_KIND_NAME, Country: "IQ"}},
		Accounts:       []Account{{ID: "tt:account:1", DisplayName: "قناة العراق"}}}
	if !it.ReplaceAccount("tt:account:1", "tt:account:erased:r1") {
		t.Fatal("nothing replaced")
	}
	if it.AuthorID != "tt:account:erased:r1" || it.AuthorNameRead || it.AuthorLocation != nil || len(it.Accounts) != 0 {
		t.Errorf("replaced: %+v", it)
	}
	// Another account replaced: the author's stay.
	it = &Item{SourceID: "tt:account:9", AuthorID: "tt:account:1", AuthorNameRead: true,
		AuthorLocation: []location.Observation{{Kind: analysisv1.LocationSignalKind_LOCATION_SIGNAL_KIND_NAME, Country: "IQ"}}}
	it.ReplaceAccount("tt:account:9", "tt:account:erased:r2")
	if !it.AuthorNameRead || len(it.AuthorLocation) != 1 {
		t.Errorf("the author's went with the source: %+v", it)
	}
}

// A post filed under its account's own number names the account; other
// platforms' posts, replacements and odd IDs never do.
func TestAccountPost(t *testing.T) {
	for account, post := range map[string]string{
		"fb:account:777":         "fb:post:777",
		"fb:account:erased:ab12": "",
		"fb:account:":            "",
		"fb:account:77x":         "",
		"tt:account:777":         "",
		"":                       "",
	} {
		if got := AccountPost(account); got != post {
			t.Errorf("AccountPost(%q) = %q, want %q", account, got, post)
		}
		if post != "" && PostAccount(post) != account {
			t.Errorf("PostAccount(%q) = %q, want %q", post, PostAccount(post), account)
		}
	}
	for _, id := range []string{"fb:post:erased:ab12", "tt:post:777", "fb:comment:777", ""} {
		if got := PostAccount(id); got != "" {
			t.Errorf("PostAccount(%q) = %q, want none", id, got)
		}
	}
	if got := ErasedPost("fb:account:erased:ab12"); got != "fb:post:erased:ab12" {
		t.Errorf("ErasedPost = %q", got)
	}
}

// TestAccountForms: a Facebook account is filed under the contract's form of
// its ID and under fbs's own; both name the same account.
func TestAccountForms(t *testing.T) {
	for id, want := range map[string][]string{
		"fb:page:9":                {"fb:account:9", "fb:page:9"},
		"fb:account:9":             {"fb:account:9", "fb:page:9"},
		"fb:account:erased:0a1b2c": {"fb:account:erased:0a1b2c"},
		"tt:account:9":             {"tt:account:9"},
		"":                         {""},
	} {
		if got := AccountForms(id); !slices.Equal(got, want) {
			t.Errorf("AccountForms(%q) = %q, want %q", id, got, want)
		}
	}
}
