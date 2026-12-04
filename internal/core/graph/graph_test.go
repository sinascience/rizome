package graph

import (
	"errors"
	"slices"
	"testing"

	"github.com/sinascience/rizome/internal/core/model"
)

func build(defs map[string]string, ifaces map[string]string, edges [][2]string) *Graph {
	g := New()
	for id, d := range defs {
		i := ifaces[id]
		if i == "" {
			i = d
		}
		g.Add(&Node{ID: id, Kind: model.KindColumn, Def: []byte(d), Iface: []byte(i)})
	}
	for _, e := range edges {
		g.Use(e[0], e[1])
	}
	return g
}

func TestOrderAndDependents(t *testing.T) {
	g := build(map[string]string{"a": "1", "b": "2", "c": "3", "d": "4"}, nil,
		[][2]string{{"c", "b"}, {"b", "a"}, {"d", "a"}})
	order, err := g.Order()
	if err != nil || !slices.Equal(order, []string{"a", "b", "c", "d"}) {
		t.Fatalf("order %v %v", order, err)
	}
	if got := g.Dependents("a"); !slices.Equal(got, []string{"b", "c", "d"}) {
		t.Errorf("dependents %v", got)
	}
}

func TestCycle(t *testing.T) {
	g := build(map[string]string{"a": "1", "b": "2", "c": "3"}, nil, [][2]string{{"a", "b"}, {"b", "c"}, {"c", "a"}})
	_, err := g.Order()
	var ce *CycleError
	if !errors.As(err, &ce) || len(ce.Path) != 4 || ce.Path[0] != ce.Path[3] {
		t.Fatalf("got %v", err)
	}
}

// GR-4: a body change (same interface) does not ripple; an interface change does.
func TestInterfaceRipple(t *testing.T) {
	edges := [][2]string{{"view", "fn"}}
	base := build(map[string]string{"fn": "body1", "view": "v"}, map[string]string{"fn": "sig"}, edges).Compute()
	body := build(map[string]string{"fn": "body2", "view": "v"}, map[string]string{"fn": "sig"}, edges).Compute()
	sig := build(map[string]string{"fn": "body2", "view": "v"}, map[string]string{"fn": "sig2"}, edges).Compute()
	if base["fn"].Full == body["fn"].Full || base["view"] != body["view"] {
		t.Error("body edit must change the function only")
	}
	if body["view"].Full == sig["view"].Full {
		t.Error("interface change must change dependents")
	}
	if Snapshot(map[string]string{"a": "1", "b": "2"}) != Snapshot(map[string]string{"b": "2", "a": "1"}) {
		t.Error("snapshot not deterministic")
	}
}
