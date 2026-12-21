package store

import (
	"context"
	"encoding/json"
	"errors"
	"testing"
	"time"
)

func TestDialectModels(t *testing.T) {
	s := testStore(t)
	ctx := context.Background()
	if _, err := s.DialectModelByID(ctx, 0); !errors.Is(err, ErrNoDialectModel) {
		t.Fatalf("none kept: %v", err)
	}
	from := time.Date(2026, 9, 1, 0, 0, 0, 0, time.UTC)
	m := DialectModel{Source: "clickhouse", WindowStart: from, WindowEnd: from.AddDate(0, 3, 0), Kinds: []string{"comment"},
		Classes: []string{"iraqi", "gulf"}, MaxN: 4, MinDF: 5, Bits: 22, Temperature: 20, Features: 3,
		Trained: json.RawMessage(`{"iraqi":10,"gulf":4}`), Evaluation: json.RawMessage(`{"items":2}`), RowsRead: 99, Model: []byte{1, 2, 3}}
	id1, err := s.SaveDialectModel(ctx, m)
	if err != nil {
		t.Fatal(err)
	}
	m.Model, m.Temperature = []byte{4, 5}, 50
	id2, err := s.SaveDialectModel(ctx, m)
	if err != nil || id2 <= id1 {
		t.Fatalf("ids %d, %d: %v", id1, id2, err)
	}
	got, err := s.DialectModelByID(ctx, 0)
	if err != nil || got.ID != id2 || string(got.Model) != "\x04\x05" || got.Temperature != 50 || got.Bits != 22 {
		t.Fatalf("newest %+v: %v", got, err)
	}
	got, err = s.DialectModelByID(ctx, id1)
	if err != nil || string(got.Model) != "\x01\x02\x03" || !got.WindowStart.Equal(from) || got.Classes[1] != "gulf" {
		t.Fatalf("first %+v: %v", got, err)
	}
	if _, err := s.DialectModelByID(ctx, id2+1); !errors.Is(err, ErrNoDialectModel) {
		t.Fatalf("unknown id: %v", err)
	}
	list, err := s.DialectModels(ctx, 10)
	if err != nil || len(list) != 2 || list[0].ID != id2 || list[0].Model != nil || string(list[1].Trained) != `{"gulf": 4, "iraqi": 10}` {
		t.Fatalf("list %+v: %v", list, err)
	}
}
