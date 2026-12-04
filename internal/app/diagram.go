package app

import (
	"encoding/json"
	"fmt"
	"slices"
	"strings"

	"github.com/sinascience/rizome/internal/core/changeset"
	"github.com/sinascience/rizome/internal/core/graph"
	"github.com/sinascience/rizome/internal/core/model"
)

// mermaid node IDs must be simple; label shows the node.
func mid(id string) string {
	r := strings.NewReplacer(":", "_", ".", "_", "(", "_", ")", "_", ",", "_", " ", "_", "[", "_", "]", "_")
	return r.Replace(id)
}

func label(id string) string {
	kind, rest, _ := strings.Cut(id, ":")
	if i := strings.Index(rest, "."); i >= 0 && !strings.Contains(rest[:i], "(") {
		rest = rest[i+1:]
	}
	if kind == "column" {
		return rest
	}
	return kind + " " + rest
}

const classDefs = `  classDef new fill:#bbf7d0,stroke:#15803d
  classDef changed fill:#fde68a,stroke:#b45309
  classDef affected fill:#e0e7ff,stroke:#4338ca
  classDef removed fill:#fecaca,stroke:#b91c1c,stroke-dasharray:4 3`

// Diagram draws the nodes of a changeset and the edges between them
// (scoped Mermaid diagram, CS-3). Arrows point from a node to what uses it.
func Diagram(base, cur *graph.Tree, nodes []changeset.NodeChange) string {
	in := map[string]string{}
	for _, n := range nodes {
		switch {
		case n.Base == "-":
			in[n.ID] = "new"
		case n.New == "-":
			in[n.ID] = "removed"
		case cur.Nodes[n.ID] != nil && base.Nodes[n.ID] != nil && string(cur.Nodes[n.ID].Def) == string(base.Nodes[n.ID].Def):
			in[n.ID] = "affected"
		default:
			in[n.ID] = "changed"
		}
	}
	var b strings.Builder
	b.WriteString("flowchart LR\n")
	ids := slices.Sorted(func(yield func(string) bool) {
		for id := range in {
			if !yield(id) {
				return
			}
		}
	})
	for _, id := range ids {
		fmt.Fprintf(&b, "  %s[%q]:::%s\n", mid(id), label(id), in[id])
	}
	for _, id := range ids {
		t := cur
		if in[id] == "removed" {
			t = base
		}
		for _, u := range t.Nodes[id].Uses {
			if in[u] != "" {
				fmt.Fprintf(&b, "  %s --> %s\n", mid(u), mid(id))
			}
		}
	}
	b.WriteString(classDefs + "\n")
	return b.String()
}

// GraphDiagram draws a whole tree; nodes outside keep are drawn dashed.
func GraphDiagram(t *graph.Tree, keep func(string) bool) string {
	var b strings.Builder
	b.WriteString("flowchart LR\n")
	features := map[string]bool{}
	for _, id := range t.Order {
		n := t.Nodes[id]
		class := "f_" + mid(n.Feature)
		if n.Feature == "" {
			class = "shared"
		}
		if keep != nil && !keep(id) {
			class = "out"
		} else if n.Feature != "" {
			features[n.Feature] = true
		}
		fmt.Fprintf(&b, "  %s[%q]:::%s\n", mid(id), label(id), class)
	}
	for _, id := range t.Order {
		for _, u := range t.Nodes[id].Uses {
			arrow := "-->"
			if keep != nil && (!keep(id) || !keep(u)) {
				arrow = "-.->"
			}
			fmt.Fprintf(&b, "  %s %s %s\n", mid(u), arrow, mid(id))
		}
	}
	palette := []string{"#e5e7eb,stroke:#374151", "#bfdbfe,stroke:#1d4ed8", "#fde68a,stroke:#b45309", "#bbf7d0,stroke:#15803d",
		"#fbcfe8,stroke:#be185d", "#ddd6fe,stroke:#6d28d9", "#fed7aa,stroke:#c2410c", "#a5f3fc,stroke:#0e7490"}
	for i, f := range slices.Sorted(func(yield func(string) bool) {
		for f := range features {
			if !yield(f) {
				return
			}
		}
	}) {
		fmt.Fprintf(&b, "  classDef f_%s fill:%s\n", mid(f), palette[i%len(palette)])
	}
	b.WriteString("  classDef shared fill:#ffffff,stroke:#374151\n")
	b.WriteString("  classDef out fill:#ffffff,stroke:#9ca3af,stroke-dasharray:4 3,color:#9ca3af\n")
	return b.String()
}

var erdTypes = map[string]string{
	"timestamp with time zone": "timestamptz", "timestamp without time zone": "timestamp",
	"character varying": "varchar", "double precision": "float8", "time with time zone": "timetz",
	"time without time zone": "time",
}

// ERD draws tables, columns (in file order) and foreign keys.
func ERD(t *graph.Tree) string {
	var b strings.Builder
	b.WriteString("erDiagram\n")
	tables := map[string][]string{}
	var order []string
	for _, id := range t.Order {
		n := t.Nodes[id]
		switch n.Kind {
		case model.KindTable:
			order = append(order, id)
		case model.KindColumn:
			tables[n.Parent] = append(tables[n.Parent], id)
		}
	}
	for _, cols := range tables {
		slices.SortStableFunc(cols, func(a, b string) int { return t.Nodes[a].Pos.Line - t.Nodes[b].Pos.Line })
	}
	upper := func(id string) string { return strings.ToUpper(mid(strings.TrimPrefix(id, "table:public."))) }
	for _, tid := range order {
		fmt.Fprintf(&b, "  %s {\n", upper(tid))
		for _, cid := range tables[tid] {
			def := defMap(t.Nodes[cid])
			typ := fmt.Sprint(def["type"])
			if i := strings.Index(typ, "("); i > 0 {
				typ = typ[:i]
			}
			if short, ok := erdTypes[typ]; ok {
				typ = short
			}
			typ = strings.ReplaceAll(typ, " ", "_")
			key := ""
			if strings.Contains(fmt.Sprint(def["constraints"]), "PRIMARY KEY") {
				key = " PK"
			}
			for _, u := range t.UsedBy(cid) {
				if strings.HasPrefix(u, "fk:") && t.Nodes[u].Parent == tid {
					key += " FK"
					break
				}
			}
			fmt.Fprintf(&b, "    %s %s%s\n", typ, cid[strings.LastIndex(cid, ".")+1:], key)
		}
		b.WriteString("  }\n")
	}
	for _, id := range t.Order {
		n := t.Nodes[id]
		if n.Kind != model.KindFK {
			continue
		}
		for _, u := range n.Uses {
			if un := t.Nodes[u]; un != nil && un.Kind == model.KindColumn && un.Parent != n.Parent {
				fmt.Fprintf(&b, "  %s ||--o{ %s : %q\n", upper(un.Parent), upper(n.Parent), id[strings.LastIndex(id, ".")+1:])
				break
			}
		}
	}
	return b.String()
}

func defMap(n *graph.TreeNode) map[string]any {
	var m map[string]any
	_ = json.Unmarshal(n.Def, &m)
	return m
}
