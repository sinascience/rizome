package graph

import (
	"encoding/json"
	"fmt"
	"slices"
	"strings"

	"github.com/sinascience/rizome/internal/core/model"
)

// Tree is the hashed view of one schema tree (a ref or the working tree).
// It is what gets cached in .rizome/objects and what changesets, conflicts,
// profiles and versions are computed from.
type Tree struct {
	Nodes    map[string]*TreeNode `json:"nodes"`
	Order    []string             `json:"order"`
	Warnings model.Errors         `json:"warnings,omitempty"`
	Verified bool                 `json:"verified"`
}

// TreeNode is one node of a Tree.
type TreeNode struct {
	Kind     model.Kind          `json:"kind"`
	Hash     string              `json:"hash"`
	Iface    string              `json:"iface"`
	Uses     []string            `json:"uses,omitempty"`
	Feature  string              `json:"feature,omitempty"` // effective (inherited from the table)
	Own      string              `json:"own_feature,omitempty"`
	Parent   string              `json:"parent,omitempty"`
	Pos      model.Pos           `json:"pos"`
	Online   bool                `json:"online,omitempty"`
	Requires []model.Requirement `json:"requires,omitempty"`
	Declared []string            `json:"declared_uses,omitempty"`
	Def      json.RawMessage     `json:"def"`
}

// NewTree summarises a graph whose nodes are attached to their source.
func NewTree(g *Graph, order []string, verified bool, warnings model.Errors) *Tree {
	hashes := g.Compute()
	t := &Tree{Nodes: map[string]*TreeNode{}, Order: order, Verified: verified, Warnings: warnings}
	for id, n := range g.Nodes {
		tn := &TreeNode{Kind: n.Kind, Hash: hashes[id].Full, Iface: hashes[id].Iface, Uses: g.Uses(id),
			Feature: g.Feature(id), Def: n.Def}
		if s := n.Src; s != nil {
			tn.Own, tn.Parent, tn.Pos, tn.Online, tn.Requires, tn.Declared = s.Feature, s.Parent, s.Pos, s.Online, s.Requires, s.Uses
		}
		t.Nodes[id] = tn
	}
	return t
}

// Hash returns a node's hash, or "-" when the node does not exist.
func (t *Tree) Hash(id string) string {
	if t == nil || t.Nodes[id] == nil {
		return "-"
	}
	return t.Nodes[id].Hash
}

// UsedBy lists the nodes using id, sorted.
func (t *Tree) UsedBy(id string) []string {
	var out []string
	for other, n := range t.Nodes {
		if slices.Contains(n.Uses, id) {
			out = append(out, other)
		}
	}
	slices.Sort(out)
	return out
}

// IDs lists node IDs in dependency order.
func (t *Tree) IDs() []string { return t.Order }

// Change is one node that differs between two trees.
type Change struct {
	ID     string `json:"node"`
	Base   string `json:"base"`
	New    string `json:"new"`
	Change string `json:"change"`
	Op     string `json:"op"` // created, removed, changed, recreated
}

// Diff lists the nodes that differ from base to cur, in dependency order
// (removed nodes last). Descriptions are one line each (CS-2).
func Diff(base, cur *Tree) []Change {
	var out []Change
	for _, id := range cur.Order {
		n := cur.Nodes[id]
		b := base.Hash(id)
		if b == n.Hash {
			continue
		}
		c := Change{ID: id, Base: b, New: n.Hash}
		switch {
		case b == "-":
			c.Op, c.Change = "created", "created"
		case string(base.Nodes[id].Def) == string(n.Def):
			c.Op, c.Change = "recreated", recreated(base, cur, id)
		default:
			c.Op, c.Change = "changed", describe(n.Kind, base.Nodes[id], n)
		}
		out = append(out, c)
	}
	var removed []string
	if base != nil {
		for id := range base.Nodes {
			if cur.Nodes[id] == nil {
				removed = append(removed, id)
			}
		}
	}
	slices.Sort(removed)
	for _, id := range removed {
		out = append(out, Change{ID: id, Base: base.Hash(id), New: "-", Op: "removed", Change: "removed"})
	}
	return out
}

func short(id string) string {
	s := id[strings.Index(id, ":")+1:]
	if i := strings.Index(s, "."); i >= 0 && !strings.Contains(s[:i], "(") {
		s = s[i+1:]
	}
	return s
}

func recreated(base, cur *Tree, id string) string {
	var why []string
	for _, u := range cur.Nodes[id].Uses {
		if bu := base.Nodes[u]; bu == nil || bu.Iface != cur.Nodes[u].Iface {
			why = append(why, short(u))
		}
	}
	verb := "recreated"
	if cur.Nodes[id].Kind == model.KindIndex {
		verb = "rebuilt"
	}
	if len(why) == 0 {
		return verb
	}
	return verb + " (uses " + strings.Join(why, ", ") + ")"
}

func describe(k model.Kind, a, b *TreeNode) string {
	var x, y map[string]any
	_ = json.Unmarshal(a.Def, &x)
	_ = json.Unmarshal(b.Def, &y)
	var parts []string
	if k == model.KindColumn {
		if x["type"] != y["type"] {
			parts = append(parts, fmt.Sprintf("type %v → %v", x["type"], y["type"]))
		}
		if x["not_null"] != y["not_null"] {
			if y["not_null"] == true {
				parts = append(parts, "now NOT NULL")
			} else {
				parts = append(parts, "now nullable")
			}
		}
		if x["default"] != y["default"] {
			parts = append(parts, fmt.Sprintf("default %q → %q", x["default"], y["default"]))
		}
		if fmt.Sprint(x["constraints"]) != fmt.Sprint(y["constraints"]) {
			parts = append(parts, "constraints changed")
		}
		if x["identity"] != y["identity"] || x["generated"] != y["generated"] || x["collation"] != y["collation"] {
			parts = append(parts, "identity/generated/collation changed")
		}
	}
	if k == model.KindFunction {
		if x["def"] == y["def"] {
			return "privileges changed"
		}
		if a.Iface == b.Iface {
			return "body changed"
		}
		return "signature changed"
	}
	if k == model.KindView && fmt.Sprint(x["columns"]) != fmt.Sprint(y["columns"]) {
		return "columns changed"
	}
	if len(parts) == 0 {
		return "definition changed"
	}
	return strings.Join(parts, ", ")
}
