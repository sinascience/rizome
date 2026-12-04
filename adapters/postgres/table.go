package postgres

import (
	"strings"

	"github.com/sinascience/rizome/internal/core/model"
)

// table parses CREATE TABLE [IF NOT EXISTS] name ( elements ) and adds the
// table, column, constraint and FK nodes to st.
//
// Constraint rule: a constraint written inside a column definition (NOT NULL,
// UNIQUE, PRIMARY KEY, CHECK, DEFAULT) is part of that column's node. A
// table-level constraint clause is its own node. Foreign keys are always fk
// nodes, inline or not, because other nodes depend on them as edges.
func (p *parser) table(c *cursor, st *model.Statement, all []token, anns []model.Annotation) bool {
	c.accept("if", "not", "exists")
	s, name, ok := c.qualified()
	if !ok {
		p.expected(c.peek(), "table name")
		return false
	}
	open := c.peek()
	if open.kind != tPunct || open.val != "(" {
		p.fail(open, model.CodeUnsupportedStmt, "", "only CREATE TABLE name (columns ...) is supported",
			"write the columns out; PARTITION OF, OF type and AS query are not supported in this release")
		return false
	}
	if _, ok := c.group(); !ok {
		p.expected(open, "closing parenthesis")
		return false
	}
	for c.i < len(c.toks) {
		if t := c.next(); t.is("inherits") || t.is("partition") {
			p.fail(t, model.CodeUnsupportedStmt, "", strings.ToUpper(t.val)+" is not supported in this release",
				"remove it")
			return false
		}
	}

	tableID := model.ID(model.KindTable, s, name, "")
	tbl := &model.Node{ID: tableID, Kind: model.KindTable, Schema: s, Name: name, Pos: st.Pos}
	p.errs = append(p.errs, model.Apply(tbl, anns, model.TargetStatement)...)
	st.Nodes = append(st.Nodes, tbl)

	// Elements, split again over the token stream that still has comments.
	k := 0
	for all[k].start != open.start {
		k++
	}
	for _, el := range splitElements(all[k+1:]) {
		lead, body, trail := el.lead, el.body, el.trail
		elAnns, errs := model.ParseAnnotations(p.comments(lead))
		p.errs = append(p.errs, errs...)
		for _, t := range trail {
			if isAnnotation(t.val) {
				p.fail(t, model.CodeDanglingAnnotation, tableID, "annotation is not followed by a column or constraint",
					"move it above a column or remove it")
			}
		}
		if len(body) == 0 {
			for _, a := range elAnns {
				p.errs = append(p.errs, &model.Error{Code: model.CodeDanglingAnnotation, Node: tableID, Pos: a.Pos,
					Msg: "annotation is not followed by a column or constraint", Fix: "move it above a column or remove it"})
			}
			continue
		}
		var code []token
		for _, t := range body {
			if t.kind == tComment {
				if isAnnotation(t.val) {
					p.fail(t, model.CodeMisplacedAnnotation, tableID, "annotation inside a column definition",
						"move it to its own line above the column")
				}
				continue
			}
			code = append(code, t)
		}
		for _, n := range p.element(s, name, code) {
			n.Pos = p.pos(code[0])
			p.errs = append(p.errs, model.Apply(n, elAnns, model.TargetElement)...)
			st.Nodes = append(st.Nodes, n)
		}
	}
	return true
}

type element struct{ lead, body, trail []token }

// splitElements splits the tokens after "(" of CREATE TABLE into elements
// up to the matching ")". Leading comments come before the element's first
// code token, trailing ones after its last (only kept on the last element).
func splitElements(toks []token) []element {
	var out []element
	var cur []token
	depth := 1
	flush := func() {
		var e element
		i := 0
		for i < len(cur) && cur[i].kind == tComment {
			i++
		}
		j := len(cur)
		for j > i && cur[j-1].kind == tComment {
			j--
		}
		e.lead, e.body, e.trail = cur[:i], cur[i:j], cur[j:]
		out = append(out, e)
		cur = nil
	}
	for _, t := range toks {
		if t.kind == tPunct {
			switch t.val {
			case "(", "[":
				depth++
			case ")", "]":
				depth--
				if depth == 0 {
					flush()
					return out
				}
			case ",":
				if depth == 1 {
					// comments after the last code token belong to the next element
					j := len(cur)
					for j > 0 && cur[j-1].kind == tComment {
						j--
					}
					moved := append([]token(nil), cur[j:]...)
					cur = cur[:j]
					flush()
					cur = moved
					continue
				}
			}
		}
		cur = append(cur, t)
	}
	flush()
	return out
}

func (p *parser) comments(ts []token) []model.Comment {
	out := make([]model.Comment, len(ts))
	for i, t := range ts {
		out[i] = p.comment(t)
	}
	return out
}

// element builds the nodes of one column or table constraint.
func (p *parser) element(schema, table string, code []token) []*model.Node {
	tableID := model.ID(model.KindTable, schema, table, "")
	mk := func(k model.Kind, sub string) *model.Node {
		return &model.Node{ID: model.ID(k, schema, table, sub), Kind: k, Schema: schema, Name: table, Sub: sub, Parent: tableID}
	}
	c := &cursor{toks: code}
	named := ""
	if c.accept("constraint") {
		n, ok := c.name()
		if !ok {
			p.expected(c.peek(), "constraint name")
			return nil
		}
		named = n
	}
	switch t := c.peek(); {
	case t.is("primary") || t.is("unique") || t.is("check") || t.is("exclude") || t.is("foreign"):
		kind := model.KindConstraint
		var suffix string
		switch t.val {
		case "primary":
			c.accept("primary", "key")
			if named == "" {
				named = table + "_pkey"
			}
		case "unique":
			c.accept("unique")
			c.accept("nulls", "not", "distinct")
			c.accept("nulls", "distinct")
			suffix = "key"
		case "foreign":
			c.accept("foreign", "key")
			kind, suffix = model.KindFK, "fkey"
		}
		if named == "" && suffix != "" {
			cols, ok := c.group()
			if ok {
				parts := []string{table}
				for _, col := range cols {
					if len(col) > 0 {
						parts = append(parts, col[0].val)
					}
				}
				named = strings.Join(append(parts, suffix), "_")
			}
		}
		if named == "" || len(named) > maxIdent {
			p.fail(t, model.CodeUnnamedObject, tableID, strings.ToUpper(t.val)+" constraint needs a name",
				"write CONSTRAINT <name> "+strings.ToUpper(t.val)+" ...; the name is the node ID")
			return nil
		}
		return []*model.Node{mk(kind, named)}
	case t.is("like"):
		p.fail(t, model.CodeUnsupportedStmt, tableID, "LIKE in CREATE TABLE is not supported", "write the columns out")
		return nil
	case named != "":
		p.expected(t, "PRIMARY KEY, UNIQUE, CHECK, EXCLUDE or FOREIGN KEY")
		return nil
	}

	col, ok := c.name()
	if !ok {
		p.expected(c.peek(), "column name")
		return nil
	}
	out := []*model.Node{mk(model.KindColumn, col)}
	// Inline REFERENCES become fk nodes; everything else stays on the column.
	depth := 0
	pending := ""
	for c.i < len(c.toks) {
		t := c.next()
		switch {
		case t.kind == tPunct && t.val == "(":
			depth++
		case t.kind == tPunct && t.val == ")":
			depth--
		case depth > 0:
		case t.is("constraint"):
			pending, _ = c.name()
		case t.is("references"):
			fk := pending
			if fk == "" {
				fk = table + "_" + col + "_fkey"
			}
			if len(fk) > maxIdent {
				p.fail(t, model.CodeUnnamedObject, tableID, "foreign key needs a name",
					"write CONSTRAINT <name> REFERENCES ...; the name is the node ID")
				continue
			}
			out = append(out, mk(model.KindFK, fk))
			pending = ""
		case t.is("not") || t.is("null") || t.is("unique") || t.is("primary") || t.is("check") || t.is("default"):
			pending = ""
		}
	}
	return out
}
