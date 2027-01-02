package pipeline

import (
	"testing"

	"github.com/abdullah95k/securebrand-microservices-analysis/internal/core"
	"github.com/abdullah95k/securebrand-microservices-analysis/internal/entities"
)

func TestNamesIn(t *testing.T) {
	reg := entities.New([]entities.Entity{{ID: "zain", Name: "Zain Iraq", Type: "brand"}}, []entities.Alias{{EntityID: "zain", Alias: "زين"}}, map[string]string{"old": "zain"})
	for name, c := range map[string]struct {
		text string
		e    core.Entity
		want bool
	}{
		"by a spelling of the list":      {"عرض من زين اليوم", core.Entity{ID: "zain", Name: "Zain Iraq"}, true},
		"one that became another":        {"عرض من زين اليوم", core.Entity{ID: "old", Name: "Zain"}, true},
		"by its name":                    {"Offer by ZAIN Iraq!", core.Entity{ID: "zain", Name: "Zain Iraq"}, true},
		"not there":                      {"عرض اليوم", core.Entity{ID: "zain", Name: "Zain Iraq"}, false},
		"not on the list":                {"افتتاح مول النخيل، اليوم", core.Entity{Name: "مول النخيل"}, true},
		"not on the list, with a letter": {"اليوم بمول النخيل", core.Entity{Name: "مول النخيل"}, true},
		"only its first word":            {"افتتاح مول اليوم", core.Entity{Name: "مول النخيل"}, false},
		"the text ends within it":        {"افتتاح مول", core.Entity{Name: "مول النخيل"}, false},
		"part of a longer word":          {"النخيلية", core.Entity{Name: "النخيل"}, false},
		"a name without a letter":        {"!!", core.Entity{Name: "!"}, false},
		"no longer on the list, by name": {"Korek offer", core.Entity{ID: "gone", Name: "Korek"}, true},
		"no text":                        {"", core.Entity{ID: "zain", Name: "Zain Iraq"}, false},
	} {
		if got := namesIn(reg, c.text)(&c.e); got != c.want {
			t.Errorf("%s: %v", name, got)
		}
	}
}
