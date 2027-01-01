package places

import (
	"context"
	"fmt"
	"reflect"
	"testing"
	"time"

	contentv1 "github.com/abdullah95k/securebrand-contracts/gen/go/securebrand/content/v1"

	"github.com/abdullah95k/securebrand-microservices-analysis/internal/location"
)

func handled(id, handle string) *contentv1.Account {
	return &contentv1.Account{Envelope: &contentv1.Envelope{Id: id, Platform: id[:2]}, Handle: handle}
}

// crowd are accounts with one sign each: a bio on every platform, many handles,
// a few .krd sites on one platform only.
func crowd() *clickHouse {
	ch := &clickHouse{}
	for _, p := range platforms {
		for i := range 300 {
			ch.accounts = append(ch.accounts, account(fmt.Sprintf("%s:account:bio%03d", p, i), 1, false, "", "من البصرة"))
		}
		for i := range 300 {
			ch.accounts = append(ch.accounts, handled(fmt.Sprintf("%s:account:handle%03d", p, i), "mosul.cars"))
		}
		ch.accounts = append(ch.accounts, account(p+":account:no", 1, false, "", "اهلا"), account(p+":account:partial", 1, true, "", "من البصرة"))
	}
	for i := range 3 {
		ch.accounts = append(ch.accounts, &contentv1.Account{Envelope: &contentv1.Envelope{Id: fmt.Sprintf("fb:account:krd%d", i), Platform: "fb"},
			Links: []*contentv1.Link{{Domain: "shop.krd"}}})
	}
	ch.accounts = append(ch.accounts, handled("yt:account:x", "unreadable"))
	return ch
}

// TestSample: half of the cards are by the new signs, a rare sign is there too,
// the platforms have about as many each, and a commenter isn't drawn.
func TestSample(t *testing.T) {
	defer func(n int) { walkAccounts = n }(walkAccounts)
	walkAccounts = 50
	lists, err := location.Default()
	if err != nil {
		t.Fatal(err)
	}
	draw := func(seed uint64) (*Sample, []Card) {
		s := NewSample(lists, seed, 200)
		bad, err := Walk(context.Background(), crowd(), 1_000_000, s.Add)
		if err != nil || bad != 1 {
			t.Fatalf("%d unreadable, %v", bad, err)
		}
		return s, s.Draw(200, 8)
	}
	s, cards := draw(1)
	if s.Accounts != 4*601+3 || s.Known != 4*600+3 || !reflect.DeepEqual(s.Found, map[location.Sign]int{location.SignBio: 1200, location.SignHandle: 1200, location.SignKRD: 3}) {
		t.Errorf("%d accounts, %d known, %v", s.Accounts, s.Known, s.Found)
	}
	signs, half := map[location.Sign]int{}, map[bool]map[string]int{true: {}, false: {}}
	for _, c := range cards {
		signs[c.Sign]++
		half[c.Sign.Unchecked()][c.Platform]++
		if c.Place.Country != "IQ" {
			t.Errorf("%+v", c)
		}
	}
	if want := map[location.Sign]int{location.SignBio: 100, location.SignHandle: 97, location.SignKRD: 3}; !reflect.DeepEqual(signs, want) {
		t.Errorf("signs %v, want %v", signs, want)
	}
	for _, h := range half {
		for _, p := range platforms {
			if h[p] < 24 || h[p] > 26 {
				t.Errorf("platforms %v", h)
			}
		}
	}
	if _, again := draw(1); !reflect.DeepEqual(again, cards) {
		t.Error("the same seed draws others")
	}
	if _, other := draw(2); reflect.DeepEqual(other, cards) {
		t.Error("another seed draws the same")
	}
}

// TestSampleSmall: what there is too little of isn't made up for.
func TestSampleSmall(t *testing.T) {
	lists, err := location.Default()
	if err != nil {
		t.Fatal(err)
	}
	s := NewSample(lists, 1, 10)
	for i := range 20 {
		s.Add(account(fmt.Sprintf("tt:account:%d", i), 1, false, "", "من البصرة"))
	}
	s.Add(handled("tt:account:h", "mosul.cars"))
	cards := s.Draw(10, 2)
	if len(cards) != 6 {
		t.Errorf("%d cards, want 5 and 1", len(cards))
	}
	if more := s.Draw(10, 2); len(more) != 5 { // none twice
		t.Errorf("%d more", len(more))
	}
}

// TestWalkWaits: it waits when the hour's rows are used up, and ends with its
// context.
func TestWalkWaits(t *testing.T) {
	defer func(n int, d time.Duration) { walkAccounts, walkWait = n, d }(walkAccounts, walkWait)
	walkAccounts, walkWait = 2, time.Millisecond
	ctx, stop := context.WithTimeout(context.Background(), 50*time.Millisecond)
	defer stop()
	seen := 0
	if _, err := Walk(ctx, crowd(), 5, func(*contentv1.Account) { seen++ }); err == nil || seen != 4 {
		t.Errorf("%d seen, %v", seen, err)
	}
}
