package postgres

import (
	"context"
	"fmt"
	"regexp"
	"slices"
	"strings"

	"github.com/sinascience/rizome/internal/core/model"
	"github.com/stripe/pg-schema-diff/pkg/diff"
)

// Step is one execution unit of a plan.
type Step struct {
	Online     bool     `json:"online"`         // runs outside the transaction
	Node       string   `json:"node,omitempty"` // online steps: the index node
	Statements []string `json:"statements"`     // without trailing semicolons
	Hazards    []string `json:"hazards,omitempty"`
}

// Hazard is a named risk that needs approval (AP-3).
type Hazard struct {
	Type    string `json:"type"`
	Message string `json:"message"`
}

// Plan moves a database from one schema to another.
type Plan struct {
	Steps   []Step   `json:"steps"`
	Hazards []Hazard `json:"hazards"`
	Cost    string   `json:"cost"`
	Dropped []string `json:"recreated,omitempty"` // dependents dropped and recreated (AP-4)
}

// Empty reports whether the plan does nothing.
func (p *Plan) Empty() bool {
	for _, s := range p.Steps {
		if len(s.Statements) > 0 {
			return false
		}
	}
	return true
}

// SQL renders the plan as a script with step headers.
func (p *Plan) SQL() string {
	var b strings.Builder
	n := len(p.Steps)
	for i, s := range p.Steps {
		if s.Online {
			fmt.Fprintf(&b, "-- step %d of %d · outside transaction (@rizome:online)\n", i+1, n)
			for _, st := range s.Statements {
				b.WriteString(st + ";\n")
			}
			continue
		}
		fmt.Fprintf(&b, "-- step %d of %d · one transaction\nBEGIN;\n", i+1, n)
		for _, st := range s.Statements {
			b.WriteString(st + ";\n")
		}
		b.WriteString("COMMIT;\n")
	}
	return b.String()
}

// Plan error codes.
const (
	CodePlanFailed  = "PLAN_FAILED"
	CodePlanInvalid = "PLAN_INVALID"
)

var (
	createIndexRe = regexp.MustCompile(`(?is)^\s*CREATE\s+(UNIQUE\s+)?INDEX\s+(CONCURRENTLY\s+)?(IF NOT EXISTS\s+)?("?[^\s"]+"?(\."?[^\s"]+"?)?)\s+ON\s+(?:ONLY\s+)?("?[^\s"(]+"?(\."?[^\s"(]+"?)?)`)
	extUpdateRe   = regexp.MustCompile(`(?is)^\s*ALTER\s+EXTENSION\s+\S+\s+UPDATE`)
	extVersionRe  = regexp.MustCompile(`(?i)^(\s*CREATE\s+EXTENSION\s.*?)\s+VERSION\s+"[^"]*"`)
)

// MakePlan plans from -> to. from must be a scratch database holding the
// current state (it is modified: the plan is executed on it to validate
// it). to holds the desired state. declared decides constraint folding
// (see ReadCatalog) on both sides. online lists index nodes to build
// CONCURRENTLY in their own steps.
func MakePlan(ctx context.Context, from, to *TempDB, declared Declared, online map[string]bool) (*Plan, model.Errors) {
	fail := func(err error) model.Errors {
		return model.Errors{{Code: CodePlanFailed, Msg: err.Error(), Fix: "report this plan failure; the schemas involved build fine on their own"}}
	}
	toCat, err := ReadCatalog(ctx, to.DB, declared)
	if err != nil {
		return nil, fail(err)
	}
	fromCat, err := ReadCatalog(ctx, from.DB, declared)
	if err != nil {
		return nil, fail(err)
	}

	// Pass 1 (AP-4): drop dependents of nodes whose interface changes or
	// that go away; pass 2 recreates them.
	var changed []string
	for id, n := range fromCat.Graph.Nodes {
		if m := toCat.Graph.Nodes[id]; m == nil || string(m.Iface) != string(n.Iface) {
			changed = append(changed, id)
		}
	}
	slices.Sort(changed)
	order, err := fromCat.Graph.Order()
	if err != nil {
		return nil, fail(err)
	}
	dropSet := map[string]bool{}
	var deps []string
	for _, id := range changed {
		deps = append(deps, fromCat.Graph.Dependents(id)...)
	}
	for _, id := range deps {
		switch fromCat.Graph.Nodes[id].Kind {
		case model.KindView, model.KindTrigger:
			dropSet[id] = true
		case model.KindIndex:
			// Postgres would rebuild it inside the transaction; an online
			// index is dropped there and rebuilt CONCURRENTLY afterwards.
			dropSet[id] = online[id]
		case model.KindFunction:
			if fromCat.Functions[id].Lang == "sql" {
				dropSet[id] = true
			}
		}
	}
	p := &Plan{Steps: []Step{{}}}
	for i := len(order) - 1; i >= 0; i-- {
		id := order[i]
		if !dropSet[id] {
			continue
		}
		stmt := fromCat.dropSQL(id)
		if _, err := from.DB.ExecContext(ctx, stmt); err != nil {
			return nil, fail(fmt.Errorf("drop dependent %s: %w", id, err))
		}
		p.Steps[0].Statements = append(p.Steps[0].Statements, stmt)
		p.Dropped = append(p.Dropped, id)
	}
	slices.Sort(p.Dropped)

	schemas := map[string]bool{DefaultSchema: true}
	for _, c := range []*Catalog{fromCat, toCat} {
		for _, n := range c.Graph.Nodes {
			schemas[strings.SplitN(strings.SplitN(n.ID, ":", 2)[1], ".", 2)[0]] = true
		}
	}
	gen, err := diff.Generate(ctx, diff.DBSchemaSource(from.DB), diff.DBSchemaSource(to.DB),
		diff.WithDoNotValidatePlan(), diff.WithNoConcurrentIndexOps(), diff.WithIncludeSchemas(sortedSet(schemas)...))
	if err != nil {
		return nil, fail(err)
	}

	seen := map[string]bool{}
	addHazard := func(h Hazard) {
		k := h.Type + "|" + h.Message
		if !seen[k] {
			seen[k] = true
			p.Hazards = append(p.Hazards, h)
		}
	}
	for _, s := range gen.Statements {
		ddl := strings.TrimSuffix(strings.TrimSpace(s.DDL), ";")
		if extUpdateRe.MatchString(ddl) {
			continue // extension versions follow the server, not the schema
		}
		ddl = extVersionRe.ReplaceAllString(ddl, "$1")
		var hz []string
		m := createIndexRe.FindStringSubmatch(ddl)
		goesOnline := m != nil && online[indexID(m[4], m[6])]
		for _, h := range s.Hazards {
			if goesOnline && h.Type == "ACQUIRES_SHARE_LOCK" {
				continue // built CONCURRENTLY instead
			}
			hz = append(hz, h.Type)
			addHazard(Hazard{Type: h.Type, Message: h.Message})
		}
		if m != nil {
			id := indexID(m[4], m[6])
			if goesOnline {
				conc := createIndexRe.ReplaceAllStringFunc(ddl, func(h string) string {
					return strings.Replace(h, "INDEX ", "INDEX CONCURRENTLY ", 1)
				})
				if m[2] != "" {
					conc = ddl
				}
				p.Steps = append(p.Steps, Step{Online: true, Node: id, Statements: []string{conc}, Hazards: hz})
				continue
			}
		}
		p.Steps[0].Statements = append(p.Steps[0].Statements, ddl)
		p.Steps[0].Hazards = append(p.Steps[0].Hazards, hz...)
	}
	for _, s := range p.Steps[1:] {
		if fromCat.Graph.Nodes[s.Node] != nil {
			addHazard(Hazard{Type: "INDEX_GAP", Message: "queries using " + s.Node + " run without it between step 1 and step " + fmt.Sprint(len(p.Steps))})
		}
	}
	if len(p.Steps[0].Statements) == 0 && len(p.Steps) > 1 {
		p.Steps = p.Steps[1:]
	}
	slices.SortFunc(p.Hazards, func(a, b Hazard) int { return strings.Compare(a.Type+a.Message, b.Type+b.Message) })
	p.Cost = cost(p)

	// Validate: run the plan on the copy and compare every node with the target.
	if err := p.runOn(ctx, from); err != nil {
		return nil, model.Errors{{Code: CodePlanInvalid, Msg: "plan fails on the scratch copy: " + err.Error() + "\n" + p.SQL(),
			Fix: "update or drop the dependents the error names, then rizome check"}}
	}
	after, err := ReadCatalog(ctx, from.DB, declared)
	if err != nil {
		return nil, fail(err)
	}
	// Function privileges (FN-6): pg-schema-diff does not plan them, and a
	// recreated function starts from the default, so compare after the DDL.
	var fix []string
	for _, id := range sortedKeys(toCat.Functions) {
		a, t := after.Functions[id], toCat.Functions[id]
		if a == nil || a.ACL == t.ACL {
			continue
		}
		sig := strings.TrimPrefix(id, "function:")
		fix = append(fix, "REVOKE ALL ON FUNCTION "+sig+" FROM PUBLIC")
		for _, e := range a.grants() {
			if who, _, _ := strings.Cut(e, "="); who != "PUBLIC" {
				fix = append(fix, "REVOKE ALL ON FUNCTION "+sig+" FROM "+who)
			}
		}
		if t.ACL == "" {
			fix = append(fix, "GRANT EXECUTE ON FUNCTION "+sig+" TO PUBLIC")
		} else {
			fix = append(fix, t.grantSQL()[1:]...)
		}
	}
	if len(fix) > 0 {
		for _, q := range fix {
			if _, err := from.DB.ExecContext(ctx, q); err != nil {
				return nil, fail(fmt.Errorf("%s: %w", q, err))
			}
		}
		if p.Steps[0].Online {
			p.Steps = append([]Step{{}}, p.Steps...)
		}
		p.Steps[0].Statements = append(p.Steps[0].Statements, fix...)
		p.Steps[0].Hazards = append(p.Steps[0].Hazards, "AUTHZ_UPDATE")
		addHazard(Hazard{Type: "AUTHZ_UPDATE", Message: "function privileges change"})
		slices.SortFunc(p.Hazards, func(a, b Hazard) int { return strings.Compare(a.Type+a.Message, b.Type+b.Message) })
		p.Cost = cost(p)
		if after, err = ReadCatalog(ctx, from.DB, declared); err != nil {
			return nil, fail(err)
		}
	}
	var errs model.Errors
	for _, id := range toCat.Graph.IDs() {
		a, want := after.Graph.Nodes[id], toCat.Graph.Nodes[id]
		if a == nil || string(a.Def) != string(want.Def) {
			errs = append(errs, &model.Error{Code: CodePlanInvalid, Node: id,
				Msg: "after the plan, the node does not match the desired schema", Fix: "report this plan; it needs a manual step"})
		}
	}
	for id := range after.Graph.Nodes {
		if toCat.Graph.Nodes[id] == nil {
			errs = append(errs, &model.Error{Code: CodePlanInvalid, Node: id,
				Msg: "after the plan, the node still exists", Fix: "report this plan; it needs a manual step"})
		}
	}
	if len(errs) > 0 {
		return nil, errs
	}
	return p, nil
}

// indexID names the index node of a CREATE INDEX. An unqualified index name
// lives in its table's schema.
func indexID(name, table string) string {
	name = strings.ReplaceAll(name, `"`, "")
	if !strings.Contains(name, ".") {
		schema := DefaultSchema
		if s, _, ok := strings.Cut(strings.ReplaceAll(table, `"`, ""), "."); ok {
			schema = s
		}
		name = schema + "." + name
	}
	return "index:" + name
}

func cost(p *Plan) string {
	var parts []string
	online := 0
	for _, s := range p.Steps {
		if s.Online {
			online++
		}
	}
	switch {
	case p.Empty():
		return "nothing to do"
	case online == 0:
		parts = append(parts, "catalog-only · 1 transaction")
	default:
		parts = append(parts, fmt.Sprintf("1 transaction + %d online step(s)", online))
	}
	for _, h := range p.Hazards {
		if h.Type == "IMPACTS_DATABASE_PERFORMANCE" && strings.Contains(strings.ToLower(h.Message), "rewrite") {
			parts = append(parts, "may rewrite a table")
			break
		}
	}
	if len(p.Dropped) > 0 {
		parts = append(parts, fmt.Sprintf("%d dependent(s) recreated", len(p.Dropped)))
	}
	return strings.Join(parts, " · ")
}

// runOn executes the plan on the scratch copy (pass-1 drops already ran).
// Inside the transaction step, a statement that fails is retried after the
// others, and the order that worked becomes the plan's order: pg-schema-diff
// can emit a BEGIN ATOMIC function before a table its body reads.
func (p *Plan) runOn(ctx context.Context, db *TempDB) error {
	for i := range p.Steps {
		s := &p.Steps[i]
		if s.Online {
			for _, st := range s.Statements {
				if _, err := db.DB.ExecContext(ctx, st); err != nil {
					return fmt.Errorf("%s: %w", firstLine(st), err)
				}
			}
			continue
		}
		skip := 0
		if i == 0 {
			skip = len(p.Dropped)
		}
		done := slices.Clone(s.Statements[:skip])
		pending := s.Statements[skip:]
		var lastErr error
		for len(pending) > 0 {
			var next []string
			for _, st := range pending {
				if _, err := db.DB.ExecContext(ctx, st); err != nil {
					next = append(next, st)
					lastErr = fmt.Errorf("%s: %w", firstLine(st), err)
					continue
				}
				done = append(done, st)
			}
			if len(next) == len(pending) {
				return lastErr
			}
			pending = next
		}
		s.Statements = done
	}
	return nil
}

func firstLine(s string) string {
	if i := strings.IndexByte(s, '\n'); i >= 0 {
		return s[:i] + " ..."
	}
	return s
}

// dropSQL drops one dependent (views, triggers, SQL functions).
func (c *Catalog) dropSQL(id string) string {
	switch {
	case c.Views[id] != nil:
		v := c.Views[id]
		return "DROP VIEW " + qname(v.Schema, v.Name)
	case c.Triggers[id] != nil:
		tg := c.Triggers[id]
		t := c.Tables[tg.Table]
		return "DROP TRIGGER " + QuoteIdent(id[strings.LastIndex(id, ".")+1:]) + " ON " + qname(t.Schema, t.Name)
	case c.Functions[id] != nil:
		return "DROP FUNCTION " + strings.TrimPrefix(id, "function:")
	case c.Schemas[id] != nil:
		return "DROP SCHEMA " + QuoteIdent(c.Schemas[id].Name)
	case c.Indexes[id] != nil:
		return "DROP INDEX " + strings.TrimPrefix(strings.TrimPrefix(id, "index:"), DefaultSchema+".")
	}
	return ""
}
