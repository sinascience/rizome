package postgres

import (
	"strings"

	"github.com/sinascience/rizome/internal/core/model"
)

// maxIdent is Postgres's NAMEDATALEN-1: longer generated names get truncated
// by Postgres in ways we do not reproduce, so we ask for an explicit name.
const maxIdent = 63

type cursor struct {
	toks []token
	i    int
}

func (c *cursor) peek() token {
	if c.i < len(c.toks) {
		return c.toks[c.i]
	}
	t := c.toks[len(c.toks)-1]
	return token{kind: tPunct, val: "", line: t.line, start: t.end, end: t.end}
}

func (c *cursor) next() token { t := c.peek(); c.i++; return t }

// accept consumes the keyword sequence if it is next.
func (c *cursor) accept(kws ...string) bool {
	for j, kw := range kws {
		if c.i+j >= len(c.toks) || !c.toks[c.i+j].is(kw) {
			return false
		}
	}
	c.i += len(kws)
	return true
}

func (c *cursor) punct(v string) bool {
	if t := c.peek(); t.kind == tPunct && t.val == v {
		c.i++
		return true
	}
	return false
}

// name reads one identifier.
func (c *cursor) name() (string, bool) {
	t := c.peek()
	if t.kind != tIdent && t.kind != tQuoted {
		return "", false
	}
	c.i++
	return t.val, true
}

// qualified reads [schema.]name.
func (c *cursor) qualified() (schema, name string, ok bool) {
	a, ok := c.name()
	if !ok {
		return "", "", false
	}
	if c.punct(".") {
		b, ok := c.name()
		return a, b, ok
	}
	return DefaultSchema, a, true
}

// group returns the tokens inside the parenthesis at the cursor, split on
// top-level commas, and moves past the closing parenthesis.
func (c *cursor) group() ([][]token, bool) {
	if !c.punct("(") {
		return nil, false
	}
	var out [][]token
	var cur []token
	depth := 1
	for c.i < len(c.toks) {
		t := c.next()
		if t.kind == tPunct {
			switch t.val {
			case "(", "[":
				depth++
			case ")", "]":
				depth--
				if depth == 0 {
					if len(cur) > 0 || len(out) > 0 {
						out = append(out, cur)
					}
					return out, true
				}
			case ",":
				if depth == 1 {
					out = append(out, cur)
					cur = nil
					continue
				}
			}
		}
		cur = append(cur, t)
	}
	return nil, false
}

func (p *parser) expected(t token, what string) {
	got := t.val
	if got == "" {
		got = "end of statement"
	}
	p.fail(t, model.CodeSyntax, "", "expected "+what+", found "+quoteTok(got), "fix the SQL; Postgres must accept the file as-is")
}

func quoteTok(s string) string { return "\"" + s + "\"" }

// index: CREATE [UNIQUE] INDEX [CONCURRENTLY] [IF NOT EXISTS] name ON [ONLY] table ...
func (p *parser) index(c *cursor) *model.Node {
	c.accept("unique")
	c.accept("index")
	online := c.accept("concurrently")
	c.accept("if", "not", "exists")
	if c.peek().is("on") {
		p.fail(c.peek(), model.CodeUnnamedObject, "", "index has no name",
			"name it: CREATE INDEX <name> ON ...; the name is the node ID")
		return nil
	}
	name, ok := c.name()
	if !ok || !c.accept("on") {
		p.expected(c.peek(), "index name and ON")
		return nil
	}
	c.accept("only")
	ts, tn, ok := c.qualified()
	if !ok {
		p.expected(c.peek(), "table name")
		return nil
	}
	return &model.Node{ID: model.ID(model.KindIndex, ts, name, ""), Kind: model.KindIndex,
		Schema: ts, Name: name, Parent: model.ID(model.KindTable, ts, tn, ""), Online: online}
}

// view: CREATE [OR REPLACE] VIEW name ...
func (p *parser) view(c *cursor) *model.Node {
	s, n, ok := c.qualified()
	if !ok {
		p.expected(c.peek(), "view name")
		return nil
	}
	return &model.Node{ID: model.ID(model.KindView, s, n, ""), Kind: model.KindView, Schema: s, Name: n}
}

// trigger: CREATE [CONSTRAINT] TRIGGER name ... ON table ...
func (p *parser) trigger(c *cursor) *model.Node {
	c.accept("constraint")
	if !c.accept("trigger") {
		p.expected(c.peek(), "TRIGGER")
		return nil
	}
	name, ok := c.name()
	if !ok {
		p.expected(c.peek(), "trigger name")
		return nil
	}
	for c.i < len(c.toks) && !c.peek().is("on") {
		c.next()
	}
	if !c.accept("on") {
		p.expected(c.peek(), "ON <table>")
		return nil
	}
	s, t, ok := c.qualified()
	if !ok {
		p.expected(c.peek(), "table name")
		return nil
	}
	return &model.Node{ID: model.ID(model.KindTrigger, s, t, name), Kind: model.KindTrigger,
		Schema: s, Name: t, Sub: name, Parent: model.ID(model.KindTable, s, t, "")}
}

// schema: CREATE SCHEMA [IF NOT EXISTS] name [AUTHORIZATION role]
func (p *parser) schema(c *cursor) *model.Node {
	c.accept("if", "not", "exists")
	if c.peek().is("authorization") {
		p.fail(c.peek(), model.CodeUnnamedObject, "", "schema has no name", "write CREATE SCHEMA <name>")
		return nil
	}
	name, ok := c.name()
	if !ok {
		p.expected(c.peek(), "schema name")
		return nil
	}
	return &model.Node{ID: model.ID(model.KindSchema, name, name, ""), Kind: model.KindSchema, Schema: name, Name: name}
}

// extension: CREATE EXTENSION [IF NOT EXISTS] name [WITH] [SCHEMA s] ...
func (p *parser) extension(c *cursor) *model.Node {
	c.accept("if", "not", "exists")
	name, ok := c.name()
	if !ok {
		p.expected(c.peek(), "extension name")
		return nil
	}
	schema := DefaultSchema
	c.accept("with")
	if c.accept("schema") {
		if schema, ok = c.name(); !ok {
			p.expected(c.peek(), "schema name")
			return nil
		}
	}
	return &model.Node{ID: model.ID(model.KindExtension, schema, name, ""), Kind: model.KindExtension,
		Schema: schema, Name: name}
}

// function: CREATE [OR REPLACE] FUNCTION name(args) ...
// The ID carries the identity argument types in Postgres's regprocedure
// spelling, e.g. function:public.f(integer,text).
func (p *parser) function(c *cursor) *model.Node {
	id, ok := p.funcSig(c)
	if !ok {
		return nil
	}
	_, rest, _ := strings.Cut(strings.TrimPrefix(id, "function:"), ".")
	s := strings.TrimPrefix(id, "function:")
	s = s[:len(s)-len(rest)-1]
	return &model.Node{ID: id, Kind: model.KindFunction, Schema: s, Name: rest}
}

// funcSig reads name(args) and returns the function node ID.
func (p *parser) funcSig(c *cursor) (string, bool) {
	s, name, ok := c.qualified()
	if !ok {
		p.expected(c.peek(), "function name")
		return "", false
	}
	argTok := c.peek()
	args, ok := c.group()
	if !ok {
		p.expected(argTok, "argument list")
		return "", false
	}
	var types []string
	for _, a := range args {
		t, ok := identityArg(a)
		if !ok {
			p.fail(argTok, model.CodeSyntax, "", "cannot read function argument "+quoteTok(join(a)),
				"write arguments as [mode] [name] type [DEFAULT value]")
			return "", false
		}
		if t != "" {
			types = append(types, t)
		}
	}
	sig := name + "(" + strings.Join(types, ",") + ")"
	return model.ID(model.KindFunction, s, sig, ""), true
}

// grant reads GRANT privs ON FUNCTION f(args)[, ...] TO roles [WITH GRANT OPTION]
// or REVOKE [GRANT OPTION FOR] privs ON FUNCTION ... FROM roles [CASCADE].
// Only function privileges are part of this release (FN-6); grants on other
// objects are P1.
func (p *parser) grant(c *cursor, revoke bool) *model.Grant {
	verb := "GRANT"
	if revoke {
		verb = "REVOKE"
		c.accept("grant", "option", "for")
	}
	for c.i < len(c.toks) && !c.peek().is("on") && !c.peek().is("to") && !c.peek().is("from") {
		c.next()
	}
	if !c.accept("on") {
		p.fail(c.peek(), model.CodeUnsupportedStmt, "", verb+" of a role is not supported in state files",
			"manage role membership outside rizome")
		return nil
	}
	if !c.accept("function") && !c.accept("routine") {
		what := strings.ToUpper(c.peek().val)
		p.fail(c.peek(), model.CodeUnsupportedStmt, "", verb+" ON "+what+" is not supported in this release; only function privileges are",
			"remove it, or keep it outside schema/")
		return nil
	}
	g := &model.Grant{Revoke: revoke}
	for {
		id, ok := p.funcSig(c)
		if !ok {
			return nil
		}
		g.Targets = append(g.Targets, id)
		if !c.punct(",") {
			break
		}
	}
	if !c.accept("to") && !c.accept("from") {
		p.expected(c.peek(), "TO or FROM")
		return nil
	}
	for {
		t := c.next()
		switch {
		case t.is("public"):
		case t.is("current_user") || t.is("session_user") || t.is("current_role"):
			p.fail(t, model.CodeUnsupportedStmt, "", strings.ToUpper(t.val)+" differs per database", "name the role")
			return nil
		case t.kind == tIdent || t.kind == tQuoted:
			g.Roles = append(g.Roles, t.val)
		default:
			p.expected(t, "role name")
			return nil
		}
		if !c.punct(",") {
			break
		}
	}
	return g
}

// multiWord are type names whose first word is not an argument name.
var multiWord = map[string]bool{
	"double precision": true, "character varying": true, "char varying": true, "bit varying": true,
	"timestamp with": true, "timestamp without": true, "time with": true, "time without": true,
	"national character": true, "national char": true,
}

// identityArg returns the normalised type of one argument, or "" for OUT
// arguments (not part of the identity).
func identityArg(a []token) (string, bool) {
	if len(a) == 0 {
		return "", false
	}
	switch a[0].val {
	case "out":
		return "", true
	case "in", "inout", "variadic":
		a = a[1:]
	}
	for i, t := range a {
		if t.is("default") || (t.kind == tPunct && t.val == "=") {
			a = a[:i]
			break
		}
	}
	if len(a) == 0 {
		return "", false
	}
	if len(a) > 1 {
		next := a[1]
		named := (next.kind != tPunct || (next.val != "(" && next.val != "[" && next.val != ".")) &&
			!multiWord[a[0].val+" "+next.val]
		if named {
			a = a[1:]
		}
	}
	return normType(a), true
}

// normType renders a type the way format_type/regprocedure print it:
// canonical names, no typmods, no pg_catalog/public prefix.
func normType(a []token) string {
	var words []string
	array := ""
	depth := 0
	dot := false
	for _, t := range a {
		switch {
		case depth == 0 && t.kind == tPunct && t.val == ".":
			dot = true
		case dot && len(words) > 0 && (t.kind == tIdent || t.kind == tQuoted):
			words[len(words)-1] += "." + t.val
			dot = false
		case t.kind == tPunct && t.val == "(":
			depth++
		case t.kind == tPunct && t.val == ")":
			depth--
		case depth > 0:
		case t.kind == tPunct && t.val == "[":
			array += "[]"
		case t.kind == tPunct || t.kind == tNumber:
		case t.is("array"):
			array += "[]"
		default:
			words = append(words, t.val)
		}
	}
	w := strings.Join(words, " ")
	w = strings.TrimPrefix(strings.TrimPrefix(w, "pg_catalog."), "public.")
	if canon, ok := typeAliases[w]; ok {
		w = canon
	}
	return w + array
}

var typeAliases = map[string]string{
	"int": "integer", "int4": "integer",
	"int2": "smallint", "int8": "bigint",
	"float4": "real", "float8": "double precision", "float": "double precision",
	"bool": "boolean", "decimal": "numeric",
	"varchar": "character varying", "char varying": "character varying",
	"char": "character", "bpchar": "character",
	"timestamptz": "timestamp with time zone", "timestamp": "timestamp without time zone",
	"timetz": "time with time zone", "time": "time without time zone",
}

func join(ts []token) string {
	parts := make([]string, len(ts))
	for i, t := range ts {
		parts[i] = t.val
	}
	return strings.Join(parts, " ")
}
