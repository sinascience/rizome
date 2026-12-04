package postgres

import (
	"context"
	"database/sql"
	"fmt"
	"slices"
)

// EnsurePlpgsqlCheck installs plpgsql_check into the rizome_tools schema of a
// scratch database. It reports false when the server does not have it.
func EnsurePlpgsqlCheck(ctx context.Context, db *sql.DB) bool {
	_, err := db.ExecContext(ctx, "CREATE SCHEMA IF NOT EXISTS "+ToolsSchema+"; CREATE EXTENSION IF NOT EXISTS plpgsql_check SCHEMA "+ToolsSchema)
	return err == nil
}

// triggerTable returns a table that fires f, needed to analyse trigger functions.
func (c *Catalog) triggerTable(f *Function) int64 {
	for _, id := range sortedKeys(c.Triggers) {
		tg := c.Triggers[id]
		if slices.Contains(c.Graph.Uses(tg.ID), f.ID) {
			return tg.tableOID
		}
	}
	return 0
}

// AddPlpgsqlEdges adds the table- and function-level edges plpgsql_check
// sees in PL/pgSQL bodies (FN-2). Needs EnsurePlpgsqlCheck first.
func (c *Catalog) AddPlpgsqlEdges(ctx context.Context, db *sql.DB) (map[string][]string, error) {
	detected := map[string][]string{}
	for _, id := range sortedKeys(c.Functions) {
		f := c.Functions[id]
		if f.Lang != "plpgsql" {
			continue
		}
		rel := c.triggerTable(f)
		if f.Result == "trigger" && rel == 0 {
			continue // a trigger function no trigger uses cannot be analysed
		}
		rows, err := db.QueryContext(ctx, `SELECT type, oid::bigint FROM `+ToolsSchema+`.plpgsql_show_dependency_tb($1::oid::regprocedure, $2::oid::regclass)`, f.oid, rel)
		if err != nil {
			return nil, fmt.Errorf("plpgsql_check %s: %w", f.ID, err)
		}
		for rows.Next() {
			var typ string
			var oid int64
			if err := rows.Scan(&typ, &oid); err != nil {
				rows.Close()
				return nil, err
			}
			var to string
			switch typ {
			case "RELATION":
				to = c.oids[objKey{"pg_class", oid, 0}]
			case "FUNCTION":
				to = c.oids[objKey{"pg_proc", oid, 0}]
			}
			if to != "" && to != f.ID {
				c.Graph.Use(f.ID, to)
				detected[f.ID] = append(detected[f.ID], to)
			}
		}
		if err := rows.Err(); err != nil {
			rows.Close()
			return nil, err
		}
		rows.Close()
	}
	return detected, nil
}

// FunctionIssue is one plpgsql_check finding.
type FunctionIssue struct {
	Node, Level, Message, SQLState string
	Line                           int
}

// CheckFunctions runs plpgsql_check on every PL/pgSQL function (FN-4).
func (c *Catalog) CheckFunctions(ctx context.Context, db *sql.DB) ([]FunctionIssue, error) {
	var out []FunctionIssue
	for _, id := range sortedKeys(c.Functions) {
		f := c.Functions[id]
		if f.Lang != "plpgsql" {
			continue
		}
		rel := c.triggerTable(f)
		if f.Result == "trigger" && rel == 0 {
			continue
		}
		rows, err := db.QueryContext(ctx, `SELECT coalesce(level, ''), coalesce(message, ''), coalesce(sqlstate, ''), coalesce(lineno, 0)
			FROM `+ToolsSchema+`.plpgsql_check_function_tb($1::oid::regprocedure, $2::oid::regclass)`, f.oid, rel)
		if err != nil {
			return nil, fmt.Errorf("plpgsql_check %s: %w", f.ID, err)
		}
		for rows.Next() {
			is := FunctionIssue{Node: f.ID}
			if err := rows.Scan(&is.Level, &is.Message, &is.SQLState, &is.Line); err != nil {
				rows.Close()
				return nil, err
			}
			out = append(out, is)
		}
		if err := rows.Err(); err != nil {
			rows.Close()
			return nil, err
		}
		rows.Close()
	}
	return out, nil
}

func sortedKeys[V any](m map[string]V) []string {
	out := make([]string, 0, len(m))
	for k := range m {
		out = append(out, k)
	}
	slices.Sort(out)
	return out
}
