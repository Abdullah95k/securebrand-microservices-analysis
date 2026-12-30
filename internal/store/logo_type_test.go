package store

import (
	"testing"

	"github.com/abdullah95k/securebrand-microservices-analysis/internal/core"
)

// A logo is a mention of a brand, unless its type is known; one that the
// answer names as an entity too is mentioned once.
func TestLogoMentions(t *testing.T) {
	m := &core.MediaResult{
		Entities: []core.Entity{{Name: "A Ministry", Type: "organization"}},
		Logos:    []core.Logo{{Name: "A Ministry", Type: "organization"}, {Name: "A Channel", Type: "media_outlet"}, {Name: "A Shop"}},
	}
	got := map[string]string{}
	ents := mediaEntities(m, "image")
	for _, e := range ents {
		got[e.Name] = e.Type
	}
	if len(ents) != 3 || got["A Ministry"] != "organization" || got["A Channel"] != "media_outlet" || got["A Shop"] != "brand" {
		t.Fatalf("mentions %+v", ents)
	}
}
