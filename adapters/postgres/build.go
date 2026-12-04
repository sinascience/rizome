package postgres

import (
	"context"
	"database/sql"
	"errors"
	"slices"
	"strings"

	"github.com/jackc/pgx/v5/pgconn"
	"github.com/sinascience/rizome/internal/core/model"
)

// Schemas that belong to rizome and are never part of a user schema.
const (
	StateSchema = "rizome_migration" // engine state on targets
	ToolsSchema = "rizome_tools"     // plpgsql_check on scratch databases
)

var kindOrder = map[model.Kind]int{
	model.KindSchema: -1, model.KindExtension: 0, model.KindFunction: 1, model.KindTable: 2,
	model.KindView: 3, model.KindIndex: 4, model.KindTrigger: 5,
}

// Build runs every statement of s on an empty database. State files carry
// no order, so statements are tried in kind order and failed ones retried
// until a round makes no progress; what is left is reported with file:line.
func Build(ctx context.Context, db *sql.DB, s *model.Schema) model.Errors {
	conn, err := db.Conn(ctx)
	if err != nil {
		return model.Errors{{Code: CodeScratch, Msg: err.Error(), Fix: "check that the scratch database is running"}}
	}
	defer conn.Close()
	if _, err := conn.ExecContext(ctx, "SET check_function_bodies = off"); err != nil {
		return model.Errors{{Code: CodeScratch, Msg: err.Error()}}
	}
	pending := slices.Clone(s.Statements)
	slices.SortStableFunc(pending, func(a, b *model.Statement) int {
		return kindOrder[a.Nodes[0].Kind] - kindOrder[b.Nodes[0].Kind]
	})
	failures := map[*model.Statement]error{}
	for len(pending) > 0 {
		var next []*model.Statement
		for _, st := range pending {
			if _, err := conn.ExecContext(ctx, st.SQL); err != nil {
				failures[st] = err
				next = append(next, st)
				continue
			}
			delete(failures, st)
		}
		if len(next) == len(pending) {
			break
		}
		pending = next
	}
	var errs model.Errors
	for _, st := range pending {
		errs = append(errs, statementError(st, failures[st]))
	}
	if len(errs) > 0 || len(s.Grants) == 0 {
		return errs
	}
	// Privileges last: every object exists now. Grantees are created on the
	// scratch server (roles are cluster-wide); never on a target.
	roles := map[string]bool{}
	for _, g := range s.Grants {
		for _, r := range g.Grant.Roles {
			roles[r] = true
		}
	}
	for _, r := range sortedSet(roles) {
		q := `DO $r$ BEGIN CREATE ROLE ` + QuoteIdent(r) + ` NOLOGIN; EXCEPTION WHEN duplicate_object OR unique_violation THEN NULL; END $r$`
		if _, err := conn.ExecContext(ctx, q); err != nil {
			return model.Errors{{Code: CodeScratch, Msg: "create role " + r + " on scratch: " + err.Error()}}
		}
	}
	for _, g := range s.Grants {
		if _, err := conn.ExecContext(ctx, g.SQL); err != nil {
			e := statementError(g, err)
			e.Node = g.Grant.Targets[0]
			errs = append(errs, e)
		}
	}
	return errs
}

// Error codes of the Postgres adapter.
const (
	CodeScratch           = "SCRATCH_UNAVAILABLE"
	CodeBuildFailed       = "BUILD_FAILED"
	CodeMissingDependency = "DEPENDENT_BLOCKS"
)

func statementError(st *model.Statement, err error) *model.Error {
	node := ""
	if len(st.Nodes) > 0 {
		node = st.Nodes[0].ID
	}
	e := &model.Error{Code: CodeBuildFailed, Node: node, Pos: st.Pos, Msg: err.Error(),
		Fix: "fix " + st.Pos.String() + " so Postgres accepts it, then rizome check"}
	var pe *pgconn.PgError
	if errors.As(err, &pe) {
		e.Msg = pe.Message
		switch pe.Code {
		case "42P01", "42703", "42883", "42704", "3F000":
			e.Code = CodeMissingDependency
			e.Msg = "uses something that is not in the schema: " + pe.Message
			e.Fix = "update " + st.Pos.String() + " (or restore what it uses), then rizome check"
		}
	}
	return e
}

// QuoteIdent quotes an identifier when Postgres would need it.
func QuoteIdent(s string) string {
	plain := s != ""
	for i, r := range s {
		if r != '_' && (r < 'a' || r > 'z') && (i == 0 || r < '0' || r > '9') {
			plain = false
			break
		}
	}
	if plain && !reserved[s] {
		return s
	}
	return `"` + strings.ReplaceAll(s, `"`, `""`) + `"`
}

// reserved holds the reserved keywords most likely to show up as names.
var reserved = map[string]bool{
	"all": true, "and": true, "any": true, "array": true, "as": true, "asc": true, "case": true, "check": true,
	"column": true, "constraint": true, "create": true, "default": true, "desc": true, "distinct": true, "do": true,
	"else": true, "end": true, "for": true, "foreign": true, "from": true, "grant": true, "group": true,
	"having": true, "in": true, "into": true, "limit": true, "not": true, "null": true, "offset": true, "on": true,
	"or": true, "order": true, "primary": true, "references": true, "select": true, "table": true, "then": true,
	"to": true, "union": true, "unique": true, "user": true, "using": true, "when": true, "where": true, "with": true,
}

func sortedSet(m map[string]bool) []string {
	out := make([]string, 0, len(m))
	for k := range m {
		out = append(out, k)
	}
	slices.Sort(out)
	return out
}
