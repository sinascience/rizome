package postgres

import (
	"context"
	"database/sql"
	"fmt"
	"strings"
)

// Prune drops every node keep rejects, dependents first, leaving the
// subset a profile selects. Folded constraints go with their column.
func Prune(ctx context.Context, db *sql.DB, declared Declared, keep func(string) bool) error {
	cat, err := ReadCatalog(ctx, db, declared)
	if err != nil {
		return err
	}
	order, err := cat.Graph.Order()
	if err != nil {
		return err
	}
	dropped := map[string]bool{}
	for i := len(order) - 1; i >= 0; i-- {
		id := order[i]
		if keep(id) {
			continue
		}
		stmt := cat.dropSQL(id)
		switch {
		case stmt != "":
		case cat.Extensions[id] != nil:
			stmt = "DROP EXTENSION " + QuoteIdent(cat.Extensions[id].Name)
		case cat.Tables[id] != nil:
			t := cat.Tables[id]
			stmt = "DROP TABLE " + qname(t.Schema, t.Name)
		default:
			t, sub := cat.parentOf(id)
			if t == nil || dropped[t.ID] || !keep(t.ID) {
				continue // the table goes, and its parts with it
			}
			if strings.HasPrefix(id, "column:") {
				stmt = "ALTER TABLE " + qname(t.Schema, t.Name) + " DROP COLUMN " + QuoteIdent(sub)
			} else {
				stmt = "ALTER TABLE " + qname(t.Schema, t.Name) + " DROP CONSTRAINT " + QuoteIdent(sub)
			}
		}
		if _, err := db.ExecContext(ctx, stmt); err != nil {
			return fmt.Errorf("prune %s: %w", id, err)
		}
		dropped[id] = true
	}
	return nil
}

// parentOf returns the table of a column or constraint node and its name.
func (c *Catalog) parentOf(id string) (*Table, string) {
	for _, t := range c.Tables {
		for _, col := range t.Columns {
			if col.ID == id {
				return t, col.Name
			}
		}
		for _, k := range t.Constraints {
			if k.ID == id {
				return t, k.Name
			}
		}
	}
	return nil, ""
}
