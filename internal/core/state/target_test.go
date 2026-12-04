package state

import (
	"reflect"
	"testing"
)

func TestDriftCountsAdditionsToManagedTables(t *testing.T) {
	stored := map[string]NodeState{
		"table:public.t":    {LiveHash: "a"},
		"column:public.t.x": {LiveHash: "b"},
	}
	live := map[string]string{
		"table:public.t":             "a",
		"column:public.t.x":          "b",
		"column:public.t.hotfix":     "c", // added by hand to a managed table
		"index:public.t_extra":       "d", // same
		"column:public.t._tmp":       "e", // ignored
		"table:public.partman_p1":    "f", // someone else's table
		"column:public.partman_p1.a": "g",
	}
	parent := map[string]string{
		"column:public.t.x": "table:public.t", "column:public.t.hotfix": "table:public.t",
		"index:public.t_extra": "table:public.t", "column:public.t._tmp": "table:public.t",
		"column:public.partman_p1.a": "table:public.partman_p1",
	}
	got := Drift(stored, live, parent, []string{"*:public.t._*"})
	want := []DriftItem{
		{Node: "column:public.t.hotfix", Stored: "-", Live: "c"},
		{Node: "index:public.t_extra", Stored: "-", Live: "d"},
	}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("got %+v", got)
	}
}
