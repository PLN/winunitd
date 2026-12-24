package core

import (
	"maps"
	"slices"
	"testing"

	"github.com/PLN/winunitd/internal/unit"
)

func TestOrderingCycleMembersFindsOverlappingCyclesOnly(t *testing.T) {
	g, err := Build([]*unit.Unit{
		// Two cycles that share b, which one witness path would not show.
		{Name: "a.service", After: []string{"b.service"}},
		{Name: "b.service", After: []string{"a.service", "c.service"}},
		{Name: "c.service", After: []string{"b.service"}},
		{Name: "self.service", After: []string{"self.service"}},
		// Between, after and before cycles, but in none.
		{Name: "between.service", After: []string{"a.service"}, Before: []string{"self.service"}},
		{Name: "after.service", After: []string{"c.service"}},
		{Name: "before.service", Before: []string{"a.service"}},
	})
	if err != nil {
		t.Fatal(err)
	}
	got := g.OrderingCycleMembers()
	if names := slices.Sorted(maps.Keys(got)); !slices.Equal(names, []string{"a.service", "b.service", "c.service", "self.service"}) {
		t.Fatalf("members = %v", names)
	}
	if got["a.service"] != "b.service" || got["c.service"] != "b.service" || got["self.service"] != "self.service" {
		t.Fatalf("peers = %v", got)
	}
}
