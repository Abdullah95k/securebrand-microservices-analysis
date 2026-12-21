package ingest

import (
	"context"
	"testing"

	portalv1 "github.com/abdullah95k/securebrand-contracts/gen/go/securebrand/portal/v1"
	"github.com/twmb/franz-go/pkg/kgo"
	"google.golang.org/protobuf/proto"
)

type fakeFaceApplier struct {
	applied []*portalv1.FaceAction
	refused []string
}

func (f *fakeFaceApplier) ApplyFaceActions(_ context.Context, actions []*portalv1.FaceAction) error {
	f.applied = append(f.applied, actions...)
	return nil
}

func (f *fakeFaceApplier) RefuseRecord(_ context.Context, id string) error {
	f.refused = append(f.refused, id)
	return nil
}

// TestFaceActionsInvalidRecords: a record failing the contract is passed
// over, answered as invalid when its action ID is well formed; one with no
// readable ID, and a tombstone, aren't answered.
func TestFaceActionsInvalidRecords(t *testing.T) {
	const id = "00000000-0000-4000-8000-0000000000aa"
	bad, err := proto.Marshal(&portalv1.FaceAction{ActionId: id}) // no action, actor or time
	if err != nil {
		t.Fatal(err)
	}
	noID, err := proto.Marshal(&portalv1.FaceAction{ActionId: "Not-A-UUID"})
	if err != nil {
		t.Fatal(err)
	}
	f := &fakeFaceApplier{}
	c := &FaceActions{apply: f}
	recs := []*kgo.Record{{Value: bad}, {Value: noID}, {Value: []byte{0xff, 0xff}}, {Value: nil}}
	if err := c.Handle(context.Background(), recs); err != nil {
		t.Fatal(err)
	}
	if len(f.refused) != 1 || f.refused[0] != id || len(f.applied) != 0 {
		t.Fatalf("refused %v, applied %d", f.refused, len(f.applied))
	}
}
