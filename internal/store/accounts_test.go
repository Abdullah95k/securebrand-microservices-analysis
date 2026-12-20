package store

import (
	"context"
	"testing"
	"time"

	"github.com/abdullah95k/securebrand-microservices-analysis/internal/core"
)

// TestAccountsKeepTheirLatestName: an account named by several records is
// kept once, by its latest handle and name; a record that names it again
// unchanged writes nothing, and one that says less keeps what is known.
func TestAccountsKeepTheirLatestName(t *testing.T) {
	s := testStore(t)
	ctx := context.Background()
	at := time.Now().UTC().Add(-time.Hour).Truncate(time.Second)
	post := func(id string, accounts ...core.Account) {
		it := &core.Item{ContentID: id, Platform: "instagram", Kind: core.KindPost, SourceID: "ig:account:1", CreatedAt: at,
			ObservedAt: at, Text: "synthetic " + id, Status: core.StatusVisible, Accounts: accounts}
		if _, err := s.Ingest(ctx, []*core.Item{it}, plan); err != nil {
			t.Fatal(err)
		}
	}
	read := func(id string) (handle, name, url string, updated time.Time) {
		t.Helper()
		if err := s.DB.QueryRow(ctx, `SELECT coalesce(handle, ''), coalesce(display_name, ''), coalesce(url, ''), updated_at
			FROM analysis.accounts WHERE account_id = $1`, id).Scan(&handle, &name, &url, &updated); err != nil {
			t.Fatalf("%s: %v", id, err)
		}
		return
	}
	post("ig:post:1", core.Account{ID: "ig:account:1", Platform: "instagram", Handle: "page.one", DisplayName: "Page One", URL: "https://example.invalid/1"},
		core.Account{ID: "ig:account:2", Platform: "instagram", Handle: "mentioned"})
	h, n, u, first := read("ig:account:1")
	if h != "page.one" || n != "Page One" || u != "https://example.invalid/1" {
		t.Fatalf("first: %q %q %q", h, n, u)
	}
	// The same names again: nothing written.
	post("ig:post:2", core.Account{ID: "ig:account:1", Platform: "instagram", Handle: "page.one", DisplayName: "Page One"})
	if _, _, _, again := read("ig:account:1"); !again.Equal(first) {
		t.Fatalf("an unchanged account was written again (%v, then %v)", first, again)
	}
	// A new name; the handle and link, not given, are kept.
	post("ig:post:3", core.Account{ID: "ig:account:1", Platform: "instagram", DisplayName: "Page One Renamed"})
	if h, n, u, _ := read("ig:account:1"); h != "page.one" || n != "Page One Renamed" || u != "https://example.invalid/1" {
		t.Fatalf("renamed: %q %q %q", h, n, u)
	}
	// Two records in one batch naming the same account: one row, the later name.
	a := &core.Item{ContentID: "ig:post:4", Platform: "instagram", Kind: core.KindPost, SourceID: "ig:account:1", CreatedAt: at, ObservedAt: at,
		Text: "synthetic 4", Status: core.StatusVisible, Accounts: []core.Account{{ID: "ig:account:2", Platform: "instagram", Handle: "first"}}}
	b := &core.Item{ContentID: "ig:post:5", Platform: "instagram", Kind: core.KindPost, SourceID: "ig:account:1", CreatedAt: at, ObservedAt: at,
		Text: "synthetic 5", Status: core.StatusVisible, Accounts: []core.Account{{ID: "ig:account:2", Platform: "instagram", Handle: "second"}}}
	if _, err := s.Ingest(ctx, []*core.Item{a, b}, plan); err != nil {
		t.Fatal(err)
	}
	if h, _, _, _ := read("ig:account:2"); h != "second" {
		t.Fatalf("two in a batch: %q, want the later", h)
	}
	var n2 int
	if err := s.DB.QueryRow(ctx, `SELECT count(*) FROM analysis.accounts`).Scan(&n2); err != nil || n2 != 2 {
		t.Fatalf("%d accounts (%v), want 2", n2, err)
	}
}
