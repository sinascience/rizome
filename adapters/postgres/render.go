package postgres

import (
	"cmp"
	"fmt"
	"slices"
	"strings"

	"github.com/sinascience/rizome/internal/core/model"
)

// Stmt is one rendered CREATE statement and the nodes it creates.
type Stmt struct {
	Kind   model.Kind // kind of the main node
	Main   string     // main node ID
	Nodes  []string
	SQL    string // without trailing semicolon
	File   string // suggested state file, e.g. tables/account.sql
	Target string // GRANT/REVOKE statements: the function they apply to
}

// Annotations gives the source annotations of a node (nil if none).
type Annotations func(id string) *model.Node

// Render turns the catalog into CREATE statements, one per object, in
// dependency order, keeping only nodes for which keep returns true (nil
// keeps all). With ann, the source annotations are written back as
// comments so the output is a valid state file.
func (c *Catalog) Render(order []string, keep func(string) bool, ann Annotations) []Stmt {
	if keep == nil {
		keep = func(string) bool { return true }
	}
	var out []Stmt
	for _, id := range order {
		if !keep(id) {
			continue
		}
		if st, ok := c.renderNode(id, keep, ann); ok {
			out = append(out, st)
			if f := c.Functions[id]; f != nil && f.ACL != "" {
				out = append(out, Stmt{Kind: "grant", SQL: strings.Join(f.grantSQL(), ";\n"), File: st.File, Target: id})
			}
		}
	}
	return out
}

// RenderScript is Render for one script that runs top to bottom: foreign
// keys go last as ALTER TABLE (like pg_dump), so a table may reference one
// that comes after it. State files keep them inline; build retries order.
func (c *Catalog) RenderScript(order []string, keep func(string) bool, ann Annotations) []Stmt {
	if keep == nil {
		keep = func(string) bool { return true }
	}
	out := c.Render(order, func(id string) bool { return keep(id) && !strings.HasPrefix(id, "fk:") }, ann)
	owner := map[string]*Table{}
	fks := map[string]*Constraint{}
	for _, t := range c.Tables {
		for _, k := range t.Constraints {
			if k.Type == "f" {
				owner[k.ID], fks[k.ID] = t, k
			}
		}
	}
	for _, id := range order {
		if k := fks[id]; k != nil && keep(id) {
			t := owner[id]
			out = append(out, Stmt{Kind: model.KindFK, Main: id, Nodes: []string{id},
				SQL:  "ALTER TABLE " + qname(t.Schema, t.Name) + " ADD CONSTRAINT " + QuoteIdent(k.Name) + " " + k.Def,
				File: inSchema(t.Schema, "tables/"+t.Name+".sql")})
		}
	}
	return out
}

func qname(schema, name string) string {
	if schema == DefaultSchema {
		return QuoteIdent(name)
	}
	return QuoteIdent(schema) + "." + QuoteIdent(name)
}

func annotationLines(n *model.Node, indent string, element bool) string {
	if n == nil {
		return ""
	}
	var b strings.Builder
	if n.Feature != "" {
		b.WriteString(indent + "-- @rizome:feature " + n.Feature + "\n")
	}
	if element {
		return b.String()
	}
	if len(n.Uses) > 0 {
		b.WriteString(indent + "-- @rizome:uses " + strings.Join(n.Uses, ", ") + "\n")
	}
	if n.Online {
		b.WriteString(indent + "-- @rizome:online\n")
	}
	for _, r := range n.Requires {
		b.WriteString(indent + "-- @rizome:requires " + r.SQL + "\n" + indent + "--   | " + r.Message + "\n")
	}
	return b.String()
}

func (c *Catalog) renderNode(id string, keep func(string) bool, ann Annotations) (Stmt, bool) {
	get := func(id string) *model.Node {
		if ann == nil {
			return nil
		}
		return ann(id)
	}
	head := annotationLines(get(id), "", false)
	switch {
	case c.Schemas[id] != nil:
		sc := c.Schemas[id]
		return Stmt{Kind: model.KindSchema, Main: id, Nodes: []string{id}, SQL: head + "CREATE SCHEMA " + QuoteIdent(sc.Name), File: sc.Name + "/schema.sql"}, true
	case c.Extensions[id] != nil:
		e := c.Extensions[id]
		sql := "CREATE EXTENSION " + QuoteIdent(e.Name)
		if e.Schema != DefaultSchema {
			sql += " SCHEMA " + QuoteIdent(e.Schema)
		}
		return Stmt{Kind: model.KindExtension, Main: id, Nodes: []string{id}, SQL: head + sql, File: "extensions/" + e.Name + ".sql"}, true
	case c.Tables[id] != nil:
		t := c.Tables[id]
		nodes := []string{id}
		var lines []string
		for _, col := range t.Columns {
			if !keep(col.ID) {
				continue
			}
			nodes = append(nodes, col.ID)
			pre := annotationLines(get(col.ID), "  ", true)
			if pre != "" && len(lines) > 0 {
				pre = "\n" + pre
			}
			lines = append(lines, pre+"  "+c.columnSQL(t, col))
		}
		for _, k := range t.Constraints {
			if !keep(k.ID) {
				continue
			}
			nodes = append(nodes, k.ID)
			pre := annotationLines(get(k.ID), "  ", true)
			lines = append(lines, pre+"  CONSTRAINT "+QuoteIdent(k.Name)+" "+k.Def)
		}
		sql := "CREATE TABLE " + qname(t.Schema, t.Name) + " (\n" + strings.Join(lines, ",\n") + "\n)"
		if t.Options != "" {
			sql += " WITH (" + t.Options + ")"
		}
		return Stmt{Kind: model.KindTable, Main: id, Nodes: nodes, SQL: head + sql, File: inSchema(t.Schema, "tables/"+t.Name+".sql")}, true
	case c.Indexes[id] != nil:
		ix := c.Indexes[id]
		t := c.Tables[ix.Table]
		return Stmt{Kind: model.KindIndex, Main: id, Nodes: []string{id}, SQL: head + ix.Def, File: inSchema(t.Schema, "tables/"+t.Name+".sql")}, true
	case c.Views[id] != nil:
		v := c.Views[id]
		sql := "CREATE VIEW " + qname(v.Schema, v.Name)
		if v.Options != "" {
			sql += " WITH (" + v.Options + ")"
		}
		sql += " AS\n" + v.Query
		return Stmt{Kind: model.KindView, Main: id, Nodes: []string{id}, SQL: head + sql, File: inSchema(v.Schema, "views/"+v.Name+".sql")}, true
	case c.Functions[id] != nil:
		f := c.Functions[id]
		def := strings.TrimSpace(f.Def)
		def = strings.Replace(def, "CREATE OR REPLACE FUNCTION public.", "CREATE FUNCTION ", 1)
		def = strings.Replace(def, "CREATE OR REPLACE FUNCTION ", "CREATE FUNCTION ", 1)
		name, _, _ := strings.Cut(id, "(")
		schema, name, _ := strings.Cut(strings.TrimPrefix(name, "function:"), ".")
		return Stmt{Kind: model.KindFunction, Main: id, Nodes: []string{id}, SQL: head + def, File: inSchema(schema, "functions/"+name+".sql")}, true
	case c.Triggers[id] != nil:
		tg := c.Triggers[id]
		t := c.Tables[tg.Table]
		name := id[strings.LastIndex(id, ".")+1:]
		return Stmt{Kind: model.KindTrigger, Main: id, Nodes: []string{id}, SQL: head + tg.Def, File: inSchema(t.Schema, "triggers/"+t.Name+"_"+name+".sql")}, true
	}
	return Stmt{}, false
}

// SequenceNote is a column's sequence that serial cannot spell exactly.
type SequenceNote struct {
	Column, Sequence string
	Want             string // serial's name for it, when Renamed
	Renamed          bool   // its name is not serial's <table>_<column>_seq
}

// Sequences lists serial columns whose sequence was renamed or has its own
// settings (start, increment, min, max, cache, cycle). State files have no
// sequence statements: a renamed one cannot round-trip (its name is in the
// column's default), custom settings are lost on databases built from files.
func (c *Catalog) Sequences() []SequenceNote {
	var out []SequenceNote
	for _, t := range c.Tables {
		for _, col := range t.Columns {
			if col.seq == "" {
				continue
			}
			want := t.Name + "_" + col.Name + "_seq"
			// ponytail: Postgres shortens names over 63 bytes its own way; those are not checked.
			renamed := len(want) <= 63 && col.seq != want
			if renamed || !col.seqPlain {
				out = append(out, SequenceNote{Column: col.ID, Sequence: qname(t.Schema, col.seq), Want: want, Renamed: renamed})
			}
		}
	}
	slices.SortFunc(out, func(a, b SequenceNote) int { return strings.Compare(a.Column, b.Column) })
	return out
}

// inSchema puts objects of schemas other than public in a folder named after
// the schema, next to its schema.sql, so one schema's files move together.
func inSchema(schema, file string) string {
	if schema == DefaultSchema {
		return file
	}
	return schema + "/" + file
}

func (c *Catalog) columnSQL(t *Table, col *Column) string {
	// Renders as serial; Sequences reports the sequences serial cannot spell.
	serial := ""
	if col.seq != "" {
		serial = map[string]string{"smallint": "smallserial", "integer": "serial", "bigint": "bigserial"}[col.Type]
	}
	s := QuoteIdent(col.Name) + " " + cmp.Or(serial, col.Type)
	if col.Collation != "" {
		s += " COLLATE " + QuoteIdent(col.Collation)
	}
	switch {
	case col.Identity == "a":
		s += " GENERATED ALWAYS AS IDENTITY"
	case col.Identity == "d":
		s += " GENERATED BY DEFAULT AS IDENTITY"
	case col.Generated == "s":
		s += " GENERATED ALWAYS AS (" + col.Default + ") STORED"
	case serial != "":
		// the default is the serial's own sequence
	case col.Default != "":
		s += " DEFAULT " + col.Default
	}
	if col.NotNull && !slices.ContainsFunc(col.Inline, func(k *Constraint) bool { return k.Type == "p" }) {
		s += " NOT NULL"
	}
	for _, k := range col.Inline {
		def := k.Def
		if k.Type == "p" || k.Type == "u" {
			def = strings.Replace(def, " ("+QuoteIdent(col.Name)+")", "", 1)
		}
		if k.Name != defaultConstraintName(k.Type, t.Name, col.Name) {
			def = "CONSTRAINT " + QuoteIdent(k.Name) + " " + def
		}
		s += " " + def
	}
	return s
}

// Script joins statements into one SQL script.
func Script(stmts []Stmt) string {
	var b strings.Builder
	for i, s := range stmts {
		if i > 0 {
			b.WriteString("\n")
		}
		fmt.Fprintf(&b, "%s;\n", s.SQL)
	}
	return b.String()
}
