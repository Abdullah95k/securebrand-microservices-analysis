package store

import (
	"context"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/abdullah95k/securebrand-contracts/conformance"
	analysisv1 "github.com/abdullah95k/securebrand-contracts/gen/go/securebrand/analysis/v1"
	"github.com/jackc/pgx/v5"
	"google.golang.org/protobuf/proto"

	"github.com/abdullah95k/securebrand-microservices-analysis/internal/config"
	"github.com/abdullah95k/securebrand-microservices-analysis/internal/core"
	"github.com/abdullah95k/securebrand-microservices-analysis/internal/topics"
)

const portalClient = "00000000-0000-4000-8000-0000000000aa"

// takeAcks takes the acknowledgements queued, oldest first, each checked
// against the contract.
func takeAcks(t *testing.T, s *Store) []*analysisv1.ClientSourcesApplied {
	t.Helper()
	rows, err := s.DB.Query(context.Background(), `DELETE FROM analysis.outbox WHERE topic = $1 RETURNING id, key, payload`,
		topics.AnalysisClientSourcesApplied)
	if err != nil {
		t.Fatal(err)
	}
	type row struct {
		id  int64
		key string
		b   []byte
	}
	got, err := pgx.CollectRows(rows, func(r pgx.CollectableRow) (row, error) {
		var x row
		return x, r.Scan(&x.id, &x.key, &x.b)
	})
	if err != nil {
		t.Fatal(err)
	}
	slices.SortFunc(got, func(a, b row) int { return int(a.id - b.id) })
	var out []*analysisv1.ClientSourcesApplied
	for _, x := range got {
		var m analysisv1.ClientSourcesApplied
		if err := proto.Unmarshal(x.b, &m); err != nil {
			t.Fatal(err)
		}
		if x.key != m.GetClientId() {
			t.Errorf("acknowledgement keyed %q for %q", x.key, m.GetClientId())
		}
		if err := conformance.ClientSourcesApplied(&m, conformance.Options{Production: true}); err != nil {
			t.Errorf("acknowledgement fails the contract: %v", err)
		}
		out = append(out, &m)
	}
	return out
}

// lastAck takes the acknowledgements queued and gives the last, failing
// unless there are want of them.
func lastAck(t *testing.T, s *Store, want int) *analysisv1.ClientSourcesApplied {
	t.Helper()
	acks := takeAcks(t, s)
	if len(acks) != want {
		t.Fatalf("%d acknowledgements, want %d", len(acks), want)
	}
	if want == 0 {
		return nil
	}
	return acks[len(acks)-1]
}

func checkAck(t *testing.T, a *analysisv1.ClientSourcesApplied, held string, state analysisv1.ClientSourcesState, rejected string, accounts, leftOut uint32) {
	t.Helper()
	if a.GetAppliedEventId() != held || a.GetState() != state || a.GetRejectedEventId() != rejected ||
		a.GetAccounts() != accounts || a.GetLeftOut() != leftOut {
		t.Errorf("acknowledgement %q %v rejected %q accounts %d left out %d, want %q %v %q %d %d", a.GetAppliedEventId(), a.GetState(),
			a.GetRejectedEventId(), a.GetAccounts(), a.GetLeftOut(), held, state, rejected, accounts, leftOut)
	}
}

// clientSources lists a client's client_sources rows as "id" (ours) or
// "id/portal".
func clientSources(t *testing.T, s *Store, client string) []string {
	t.Helper()
	rows, err := s.DB.Query(context.Background(), `SELECT source_id || coalesce('/' || managed_by, '') FROM analysis.client_sources
		WHERE client_id = $1 ORDER BY 1`, client)
	if err != nil {
		t.Fatal(err)
	}
	out, err := pgx.CollectRows(rows, pgx.RowTo[string])
	if err != nil {
		t.Fatal(err)
	}
	return out
}

// portalRows lists a client's portal_sources rows as "id:role" or
// "id:role:removed".
func portalRows(t *testing.T, s *Store, client string) []string {
	t.Helper()
	rows, err := s.DB.Query(context.Background(), `SELECT account_id || ':' || role || CASE WHEN removed_at IS NULL THEN '' ELSE ':removed' END
		FROM analysis.portal_sources WHERE client_id = $1 ORDER BY 1`, client)
	if err != nil {
		t.Fatal(err)
	}
	out, err := pgx.CollectRows(rows, pgx.RowTo[string])
	if err != nil {
		t.Fatal(err)
	}
	return out
}

func portalSet(event string, accounts ...string) ClientSet {
	set := ClientSet{ClientID: portalClient, EventID: event, SentAt: time.Now().UTC()}
	for _, a := range accounts {
		id, role, _ := strings.Cut(a, "/")
		set.Accounts = append(set.Accounts, PortalAccount{ID: id, Role: role})
	}
	return set
}

func storeSet(t *testing.T, s *Store, set ClientSet, apply bool, want ClientSetResult) {
	t.Helper()
	got, err := s.StoreClientSet(context.Background(), set, apply)
	if err != nil {
		t.Fatal(err)
	}
	if got != want {
		t.Errorf("record %s: %+v, want %+v", set.EventID, got, want)
	}
}

func TestPortalSourceIDs(t *testing.T) {
	if got := PortalSourceIDs("fb:account:1"); !slices.Equal(got, []string{"fb:account:1", "fb:page:1"}) {
		t.Errorf("facebook: %v", got)
	}
	if got := PortalSourceIDs("tt:account:2"); !slices.Equal(got, []string{"tt:account:2"}) {
		t.Errorf("tiktok: %v", got)
	}
}

// TestPortalSources: a record is stored and answered; it counts only while
// applying is on; a page dropped keeps its row, marked removed; our team's
// rows stay ours; a record passed over is named and the set kept; closing
// keeps every row and counts none.
func TestPortalSources(t *testing.T) {
	s := testStore(t)
	ctx := context.Background()
	const (
		stored  = analysisv1.ClientSourcesState_CLIENT_SOURCES_STATE_STORED
		applied = analysisv1.ClientSourcesState_CLIENT_SOURCES_STATE_APPLIED
		closed  = analysisv1.ClientSourcesState_CLIENT_SOURCES_STATE_CLOSED
	)
	// The first start, applying off: nothing to sync.
	if turned, n, err := s.SyncPortalSources(ctx, false); err != nil || !turned || n != 0 {
		t.Fatalf("first sync: %v %d %v", turned, n, err)
	}

	// Stored, not applied.
	storeSet(t, s, portalSet("e1", "fb:account:1/own", "tt:account:2/watched"), false,
		ClientSetResult{Outcome: ClientSetStored, Accounts: 2, Added: 2})
	checkAck(t, lastAck(t, s, 1), "e1", stored, "", 2, 0)
	if got := clientSources(t, s, portalClient); len(got) != 0 {
		t.Errorf("applied while off: %v", got)
	}
	// The same record again changes nothing.
	storeSet(t, s, portalSet("e1", "fb:account:1/own", "tt:account:2/watched"), false, ClientSetResult{Outcome: ClientSetRepeated})
	lastAck(t, s, 0)

	// Applying turned on: the held set counts, a Facebook page under both IDs.
	if turned, n, err := s.SyncPortalSources(ctx, true); err != nil || !turned || n != 1 {
		t.Fatalf("sync on: %v %d %v", turned, n, err)
	}
	checkAck(t, lastAck(t, s, 1), "e1", applied, "", 2, 0)
	if got := clientSources(t, s, portalClient); !slices.Equal(got, []string{"fb:account:1/portal", "fb:page:1/portal", "tt:account:2/portal"}) {
		t.Errorf("applied: %v", got)
	}
	if n := count(t, s, `SELECT count(*) FROM analysis.clients WHERE client_id = $1 AND name = $1`, portalClient); n != 1 {
		t.Error("no client row named by its ID")
	}
	if turned, _, err := s.SyncPortalSources(ctx, true); err != nil || turned {
		t.Fatalf("sync unchanged: %v %v", turned, err)
	}
	lastAck(t, s, 0)

	// A new set: one page dropped (its row kept), one added, a role changed.
	storeSet(t, s, portalSet("e2", "ig:account:3/watched", "tt:account:2/own"), true,
		ClientSetResult{Outcome: ClientSetApplied, Accounts: 2, Added: 1, Removed: 1})
	checkAck(t, lastAck(t, s, 1), "e2", applied, "", 2, 0)
	if got := portalRows(t, s, portalClient); !slices.Equal(got, []string{"fb:account:1:own:removed", "ig:account:3:watched", "tt:account:2:own"}) {
		t.Errorf("portal rows: %v", got)
	}
	if got := clientSources(t, s, portalClient); !slices.Equal(got, []string{"ig:account:3/portal", "tt:account:2/portal"}) {
		t.Errorf("applied: %v", got)
	}

	// Our team monitors a page the portal gave: it becomes ours and stays
	// when the portal drops it.
	if err := s.MonitorSource(ctx, portalClient, "ig:account:3"); err != nil {
		t.Fatal(err)
	}
	storeSet(t, s, portalSet("e3", "tt:account:2/own"), true, ClientSetResult{Outcome: ClientSetApplied, Accounts: 1, Removed: 1})
	takeAcks(t, s)
	if got := clientSources(t, s, portalClient); !slices.Equal(got, []string{"ig:account:3", "tt:account:2/portal"}) {
		t.Errorf("after our team's monitor: %v", got)
	}

	// A record passed over: named, the set kept.
	if err := s.RejectClientSet(ctx, portalClient, "bad1", true); err != nil {
		t.Fatal(err)
	}
	checkAck(t, lastAck(t, s, 1), "e3", applied, "bad1", 1, 0)
	if got := clientSources(t, s, portalClient); !slices.Equal(got, []string{"ig:account:3", "tt:account:2/portal"}) {
		t.Errorf("after a record passed over: %v", got)
	}
	// The held record failing again (it can't, but) changes nothing.
	if err := s.RejectClientSet(ctx, portalClient, "e3", true); err != nil {
		t.Fatal(err)
	}
	lastAck(t, s, 0)

	// Closed: no page counts, every row kept, our team's row untouched.
	set := portalSet("e4")
	set.Closed = true
	storeSet(t, s, set, true, ClientSetResult{Outcome: ClientSetClosed, Removed: 1})
	checkAck(t, lastAck(t, s, 1), "e4", closed, "", 0, 0)
	if got := clientSources(t, s, portalClient); !slices.Equal(got, []string{"ig:account:3"}) {
		t.Errorf("closed: %v", got)
	}
	if got := portalRows(t, s, portalClient); len(got) != 3 {
		t.Errorf("closed lost rows: %v", got)
	}

	// Reopened, applying off: stored; a page listed again counts again in
	// the set, and nothing is copied.
	if turned, n, err := s.SyncPortalSources(ctx, false); err != nil || !turned || n != 1 {
		t.Fatalf("sync off: %v %d %v", turned, n, err)
	}
	checkAck(t, lastAck(t, s, 1), "e4", closed, "", 0, 0)
	storeSet(t, s, portalSet("e5", "fb:account:1/watched"), false, ClientSetResult{Outcome: ClientSetStored, Accounts: 1, Added: 1})
	checkAck(t, lastAck(t, s, 1), "e5", stored, "", 1, 0)
	if got := portalRows(t, s, portalClient); !slices.Equal(got, []string{"fb:account:1:watched", "ig:account:3:watched:removed", "tt:account:2:own:removed"}) {
		t.Errorf("reopened: %v", got)
	}
	if got := clientSources(t, s, portalClient); !slices.Equal(got, []string{"ig:account:3"}) {
		t.Errorf("reopened, applying off: %v", got)
	}
	// Turning applying off removed only the portal's rows.
	storeSet(t, s, portalSet("e6", "fb:account:1/watched"), false, ClientSetResult{Outcome: ClientSetStored, Accounts: 1})
	if _, _, err := s.SyncPortalSources(ctx, true); err != nil {
		t.Fatal(err)
	}
	if got := clientSources(t, s, portalClient); !slices.Equal(got, []string{"fb:account:1/portal", "fb:page:1/portal", "ig:account:3"}) {
		t.Errorf("on again: %v", got)
	}
	if _, _, err := s.SyncPortalSources(ctx, false); err != nil {
		t.Fatal(err)
	}
	if got := clientSources(t, s, portalClient); !slices.Equal(got, []string{"ig:account:3"}) {
		t.Errorf("off again: %v", got)
	}
}

// TestPortalSourcesFirstRecordRejected: an organisation whose first record
// fails is answered with no set held.
func TestPortalSourcesFirstRecordRejected(t *testing.T) {
	s := testStore(t)
	if err := s.RejectClientSet(context.Background(), portalClient, "bad1", false); err != nil {
		t.Fatal(err)
	}
	checkAck(t, lastAck(t, s, 1), "", analysisv1.ClientSourcesState_CLIENT_SOURCES_STATE_STORED, "bad1", 0, 0)
}

// TestPortalSourcesErasure: an erased account never counts in a portal
// set: one erased before a record is left out, never stored under its ID;
// one erased after takes its replacement, marked removed, and the set is
// applied again. Our team's row keeps the account under its replacement.
func TestPortalSourcesErasure(t *testing.T) {
	s := testStore(t)
	s.ErasureKey = []byte(strings.Repeat("k", 32))
	ctx := context.Background()
	if _, _, err := s.SyncPortalSources(ctx, true); err != nil {
		t.Fatal(err)
	}
	if err := s.MonitorSource(ctx, "acme", erSubject); err == nil {
		t.Fatal("monitored for a client with no row")
	}
	if _, err := s.DB.Exec(ctx, `INSERT INTO analysis.clients (client_id, name) VALUES ('acme', 'Acme')`); err != nil {
		t.Fatal(err)
	}
	if err := s.MonitorSource(ctx, "acme", erSubject); err != nil {
		t.Fatal(err)
	}
	storeSet(t, s, portalSet("e1", erSubject+"/own", "tt:account:5/watched"), true,
		ClientSetResult{Outcome: ClientSetApplied, Accounts: 2, Added: 2})
	takeAcks(t, s)

	e := core.PersonalErasure{EventID: "ev1", RequestID: "req1", Subject: core.ErasureAccount, Platform: "tt", SubjectID: erSubject,
		ReplacementID: erRep, OrderRef: "D-098/1"}
	s.ErasureMode = config.ErasureApply
	stats, err := s.ErasePersonal(ctx, e, ContractConsumer)
	if err != nil || stats["portal_sources"] != 1 {
		t.Fatalf("erase: %v %v", stats, err)
	}
	checkAck(t, lastAck(t, s, 1), "e1", analysisv1.ClientSourcesState_CLIENT_SOURCES_STATE_APPLIED, "", 1, 1)
	if got := portalRows(t, s, portalClient); !slices.Equal(got, []string{"tt:account:5:watched", erRep + ":own:removed"}) {
		t.Errorf("portal rows: %v", got)
	}
	if got := clientSources(t, s, portalClient); !slices.Equal(got, []string{"tt:account:5/portal"}) {
		t.Errorf("portal client sources: %v", got)
	}
	if got := clientSources(t, s, "acme"); !slices.Equal(got, []string{erRep}) {
		t.Errorf("our team's row: %v", got)
	}

	// A later record still naming it: left out, never stored.
	storeSet(t, s, portalSet("e2", erSubject+"/own", "tt:account:5/watched"), true,
		ClientSetResult{Outcome: ClientSetApplied, Accounts: 1, LeftOut: 1})
	checkAck(t, lastAck(t, s, 1), "e2", analysisv1.ClientSourcesState_CLIENT_SOURCES_STATE_APPLIED, "", 1, 1)
	if n := count(t, s, `SELECT count(*) FROM analysis.portal_sources WHERE account_id = $1`, erSubject); n != 0 {
		t.Error("an erased account stored under its own ID")
	}

	// The replacement held already (a suppression gone missing): the erased
	// row goes rather than clash, and the erasure doesn't stop.
	const other, otherRep = "tt:account:7", "tt:account:erased:r2"
	if _, err := s.DB.Exec(ctx, `INSERT INTO analysis.portal_sources (client_id, account_id, role, removed_at)
		VALUES ($1, $2, 'watched', NULL), ($1, $3, 'watched', now())`, portalClient, other, otherRep); err != nil {
		t.Fatal(err)
	}
	e = core.PersonalErasure{EventID: "ev2", RequestID: "req2", Subject: core.ErasureAccount, Platform: "tt", SubjectID: other,
		ReplacementID: otherRep, OrderRef: "D-098/2"}
	if stats, err := s.ErasePersonal(ctx, e, ContractConsumer); err != nil || stats["portal_sources"] != 1 {
		t.Fatalf("erase with the replacement held: %v %v", stats, err)
	}
	checkAck(t, lastAck(t, s, 1), "e2", analysisv1.ClientSourcesState_CLIENT_SOURCES_STATE_APPLIED, "", 1, 2)
	if got := portalRows(t, s, portalClient); !slices.Equal(got,
		[]string{"tt:account:5:watched", erRep + ":own:removed", otherRep + ":watched:removed"}) {
		t.Errorf("portal rows with the replacement held: %v", got)
	}
}
