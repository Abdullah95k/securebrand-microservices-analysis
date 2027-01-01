package ingest

import (
	"testing"

	"github.com/abdullah95k/securebrand-microservices-analysis/internal/core"
	"github.com/abdullah95k/securebrand-microservices-analysis/internal/location"
)

// Each item's author's display name is read for where it is from (D-101):
// the author's own entry among the accounts the item names; an item
// without it changes nothing.
func TestReadAuthorNames(t *testing.T) {
	l, err := location.Default()
	if err != nil {
		t.Fatal(err)
	}
	named := &core.Item{AuthorID: "tt:account:1", Accounts: []core.Account{{ID: "tt:account:9", DisplayName: "Iraq News"},
		{ID: "tt:account:1", DisplayName: "حيدر 🇮🇶"}}}
	plain := &core.Item{AuthorID: "tt:account:2", Accounts: []core.Account{{ID: "tt:account:2", DisplayName: "علي"}}}
	nameless := &core.Item{AuthorID: "tt:account:3", Accounts: []core.Account{{ID: "tt:account:3", Handle: "ali"}}}
	hashed := &core.Item{AuthorKey: []byte{1, 2}}
	handled := &core.Item{AuthorID: "tt:account:4", Accounts: []core.Account{{ID: "tt:account:4", DisplayName: "ورد", Handle: "basra.flowers"}}}
	readAuthorNames(l, []*core.Item{named, plain, nameless, hashed, handled})
	if !handled.AuthorNameRead || len(handled.AuthorLocation) != 1 || handled.AuthorLocation[0].Subdivision != "IQ-BA" {
		t.Errorf("a handle naming a city: %v %+v", handled.AuthorNameRead, handled.AuthorLocation)
	}
	if !named.AuthorNameRead || len(named.AuthorLocation) != 1 || named.AuthorLocation[0].Country != "IQ" || !named.AuthorLocation[0].FlagLike {
		t.Errorf("named: %v %+v", named.AuthorNameRead, named.AuthorLocation)
	}
	if !plain.AuthorNameRead || len(plain.AuthorLocation) != 0 {
		t.Errorf("a name stating nothing: %v %+v", plain.AuthorNameRead, plain.AuthorLocation)
	}
	if nameless.AuthorNameRead || hashed.AuthorNameRead {
		t.Error("read without a name")
	}
}
