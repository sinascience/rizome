// Package graph is the dependency graph of schema nodes and the hashes
// computed over it. It is database-neutral: adapters fill it with each
// node's canonical definition and the edges they detect.
package graph

import (
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"slices"
	"strings"

	"github.com/sinascience/rizome/internal/core/model"
)

// Node is one schema object as read from a catalog.
type Node struct {
	ID    string
	Kind  model.Kind
	Def   []byte // canonical definition (JSON); the full hash covers it
	Iface []byte // the part dependents rely on (JSON); the interface hash covers it
	SQL   string // CREATE statement that rebuilds the node, from the catalog
	Src   *model.Node
}

// Graph holds nodes and "uses" edges.
type Graph struct {
	Nodes map[string]*Node
	uses  map[string]map[string]bool
	used  map[string]map[string]bool
}

// New returns an empty graph.
func New() *Graph {
	return &Graph{Nodes: map[string]*Node{}, uses: map[string]map[string]bool{}, used: map[string]map[string]bool{}}
}

// Add adds a node.
func (g *Graph) Add(n *Node) { g.Nodes[n.ID] = n }

// Use records that from uses to. Self edges are ignored.
func (g *Graph) Use(from, to string) {
	if from == to || from == "" || to == "" {
		return
	}
	if g.uses[from] == nil {
		g.uses[from] = map[string]bool{}
	}
	if g.used[to] == nil {
		g.used[to] = map[string]bool{}
	}
	g.uses[from][to] = true
	g.used[to][from] = true
}

// Uses lists what id uses, sorted.
func (g *Graph) Uses(id string) []string { return keys(g.uses[id]) }

// UsedBy lists what uses id, sorted.
func (g *Graph) UsedBy(id string) []string { return keys(g.used[id]) }

// IDs lists every node, sorted.
func (g *Graph) IDs() []string {
	out := make([]string, 0, len(g.Nodes))
	for id := range g.Nodes {
		out = append(out, id)
	}
	slices.Sort(out)
	return out
}

// Dependents returns everything that transitively uses any of ids, sorted,
// not including ids themselves.
func (g *Graph) Dependents(ids ...string) []string {
	seen := map[string]bool{}
	start := map[string]bool{}
	stack := slices.Clone(ids)
	for _, id := range ids {
		start[id] = true
	}
	for len(stack) > 0 {
		id := stack[len(stack)-1]
		stack = stack[:len(stack)-1]
		for _, d := range g.UsedBy(id) {
			if !seen[d] {
				seen[d] = true
				stack = append(stack, d)
			}
		}
	}
	var out []string
	for id := range seen {
		if !start[id] {
			out = append(out, id)
		}
	}
	slices.Sort(out)
	return out
}

// CycleError reports a dependency cycle.
type CycleError struct{ Path []string }

func (e *CycleError) Error() string {
	return "dependency cycle: " + strings.Join(e.Path, " -> ")
}

// Order returns every node in dependency order (what a node uses comes
// first); ties are broken by ID, so the order is deterministic.
func (g *Graph) Order() ([]string, error) {
	indeg := map[string]int{}
	for id := range g.Nodes {
		n := 0
		for _, u := range g.Uses(id) {
			if g.Nodes[u] != nil {
				n++
			}
		}
		indeg[id] = n
	}
	var ready, out []string
	for _, id := range g.IDs() {
		if indeg[id] == 0 {
			ready = append(ready, id)
		}
	}
	for len(ready) > 0 {
		id := ready[0]
		ready = ready[1:]
		out = append(out, id)
		var next []string
		for _, d := range g.UsedBy(id) {
			if g.Nodes[d] == nil {
				continue
			}
			if indeg[d]--; indeg[d] == 0 {
				next = append(next, d)
			}
		}
		ready = append(ready, next...)
		slices.Sort(ready)
	}
	if len(out) < len(g.Nodes) {
		return nil, &CycleError{Path: g.cycle(indeg)}
	}
	return out, nil
}

// cycle finds one cycle among the nodes left with indegree > 0.
func (g *Graph) cycle(indeg map[string]int) []string {
	var start string
	for _, id := range g.IDs() {
		if indeg[id] > 0 {
			start = id
			break
		}
	}
	pos := map[string]int{}
	var path []string
	for id := start; ; {
		if i, ok := pos[id]; ok {
			return append(path[i:], id)
		}
		pos[id] = len(path)
		path = append(path, id)
		for _, u := range g.Uses(id) {
			if indeg[u] > 0 {
				id = u
				break
			}
		}
	}
}

// Hashes of one node.
type Hashes struct {
	Full  string // migration hash: definition + interface hashes of what it uses
	Iface string // interface hash
}

// HashLen is the number of hex characters kept from sha256.
const HashLen = 12

func sum(parts ...string) string {
	h := sha256.New()
	for _, p := range parts {
		fmt.Fprintf(h, "%d:%s\n", len(p), p)
	}
	return hex.EncodeToString(h.Sum(nil))[:HashLen]
}

// Compute returns the hashes of every node (GR-4). A node's migration hash
// covers its own definition and only the interface hashes of what it uses,
// so a function body edit does not change its dependents.
func (g *Graph) Compute() map[string]Hashes {
	out := map[string]Hashes{}
	iface := map[string]string{}
	for id, n := range g.Nodes {
		iface[id] = sum("rizome/iface/v1", string(n.Kind), id, string(n.Iface))
	}
	for id, n := range g.Nodes {
		parts := []string{"rizome/node/v1", string(n.Kind), id, string(n.Def)}
		for _, u := range g.Uses(id) {
			parts = append(parts, u+"@"+iface[u])
		}
		out[id] = Hashes{Full: sum(parts...), Iface: iface[id]}
	}
	return out
}

// LiveHash hashes a definition alone. Targets record it to detect drift:
// it needs no edges, so it can be computed from any catalog.
func LiveHash(n *Node) string { return sum("rizome/live/v1", string(n.Kind), n.ID, string(n.Def)) }

// Snapshot hashes a set of node hashes (versions, targets).
func Snapshot(hashes map[string]string) string {
	parts := []string{"rizome/snapshot/v1"}
	for _, id := range keys(boolSet(hashes)) {
		parts = append(parts, id+"="+hashes[id])
	}
	return sum(parts...)
}

func boolSet(m map[string]string) map[string]bool {
	out := make(map[string]bool, len(m))
	for k := range m {
		out[k] = true
	}
	return out
}

func keys(m map[string]bool) []string {
	out := make([]string, 0, len(m))
	for k := range m {
		out = append(out, k)
	}
	slices.Sort(out)
	return out
}

// Error codes for graph problems.
const (
	CodeUnknownUses  = "UNKNOWN_NODE"
	CodeCycle        = "DEPENDENCY_CYCLE"
	CodeNotInCatalog = "NODE_NOT_BUILT"
	CodeNotInSource  = "NODE_NOT_DECLARED"
)

// Attach links the parsed source nodes to the catalog nodes, adds the
// declared @rizome:uses edges and reports nodes that exist on only one side.
func (g *Graph) Attach(s *model.Schema) model.Errors {
	var errs model.Errors
	for _, id := range s.IDs() {
		src := s.Nodes[id]
		n := g.Nodes[id]
		if n == nil {
			errs = append(errs, &model.Error{Code: CodeNotInCatalog, Node: id, Pos: src.Pos,
				Msg: "the statement builds, but Postgres did not create this object under this name",
				Fix: "check the object name in " + src.Pos.String()})
			continue
		}
		n.Src = src
		for _, u := range src.Uses {
			if g.Nodes[u] == nil {
				errs = append(errs, &model.Error{Code: CodeUnknownUses, Node: id, Pos: src.Pos,
					Msg: "@rizome:uses names " + u + ", which is not in the schema",
					Fix: "fix the node ID in " + src.Pos.String() + "; rizome show lists IDs"})
				continue
			}
			g.Use(id, u)
		}
	}
	for _, id := range g.IDs() {
		if s.Nodes[id] == nil {
			errs = append(errs, &model.Error{Code: CodeNotInSource, Node: id,
				Msg: "Postgres created an object no statement declares",
				Fix: "declare it in schema/ (for example name the constraint), then rizome check"})
		}
	}
	return errs
}

// Feature returns a node's effective feature: its own label, else its
// parent table's (columns, constraints and indexes inherit).
func (g *Graph) Feature(id string) string {
	n := g.Nodes[id]
	if n == nil || n.Src == nil {
		return ""
	}
	if n.Src.Feature != "" || n.Src.Parent == "" {
		return n.Src.Feature
	}
	if p := g.Nodes[n.Src.Parent]; p != nil && p.Src != nil {
		return p.Src.Feature
	}
	return ""
}
