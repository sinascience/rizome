package postgres

import (
	"context"
	"regexp"

	"github.com/sinascience/rizome/internal/core/graph"
	"github.com/sinascience/rizome/internal/core/model"
)

// Analysis is a schema built on a scratch database and read back.
type Analysis struct {
	Catalog  *Catalog
	Hashes   map[string]graph.Hashes
	Order    []string
	Warnings model.Errors
	Verified bool // plpgsql_check was available
}

// Warning codes.
const (
	CodeExecuteWithoutUses = "EXECUTE_WITHOUT_USES"
	CodeUsesIncomplete     = "USES_INCOMPLETE"
	CodeUnverified         = "PLPGSQL_UNVERIFIED"
)

var executeRe = regexp.MustCompile(`(?i)\bEXECUTE\b(\s+(FUNCTION|PROCEDURE)\b)?`)

// Analyze builds s on db (an empty scratch database), reads the catalog,
// adds PL/pgSQL and declared edges and computes hashes.
func Analyze(ctx context.Context, db *TempDB, s *model.Schema) (*Analysis, model.Errors) {
	if errs := Build(ctx, db.DB, s); len(errs) > 0 {
		return nil, errs
	}
	cat, err := ReadCatalog(ctx, db.DB, func(id string) bool { return s.Nodes[id] != nil })
	if err != nil {
		return nil, model.Errors{{Code: CodeScratch, Msg: err.Error()}}
	}
	a := &Analysis{Catalog: cat}
	var detected map[string][]string
	if EnsurePlpgsqlCheck(ctx, db.DB) {
		a.Verified = true
		if detected, err = cat.AddPlpgsqlEdges(ctx, db.DB); err != nil {
			return nil, model.Errors{{Code: CodeScratch, Msg: err.Error()}}
		}
	}
	if errs := cat.Graph.Attach(s); len(errs) > 0 {
		return nil, errs
	}
	order, err := cat.Graph.Order()
	if err != nil {
		return nil, model.Errors{{Code: graph.CodeCycle, Msg: err.Error(), Fix: "break the cycle; one of these nodes must not use the next"}}
	}
	a.Order = order
	a.Hashes = cat.Graph.Compute()

	for _, id := range sortedKeys(cat.Functions) {
		f, src := cat.Functions[id], s.Nodes[id]
		if f.Lang == "sql" || src == nil {
			continue
		}
		if !a.Verified && f.Lang == "plpgsql" {
			a.Warnings = append(a.Warnings, &model.Error{Code: CodeUnverified, Node: id, Pos: src.Pos,
				Msg: "plpgsql_check is not installed on the scratch server; edges and errors inside this function are unknown",
				Fix: "use the rizome scratch image"})
		}
		hasExecute := false
		for _, m := range executeRe.FindAllStringSubmatch(f.Body, -1) {
			if m[2] == "" {
				hasExecute = true
			}
		}
		if (hasExecute || f.Lang != "plpgsql") && len(src.Uses) == 0 {
			a.Warnings = append(a.Warnings, &model.Error{Code: CodeExecuteWithoutUses, Node: id, Pos: src.Pos,
				Msg: "the body runs dynamic SQL (or a language rizome cannot read) and declares no edges",
				Fix: "add -- @rizome:uses <node>, ... above " + src.Pos.String()})
		}
		if len(src.Uses) > 0 {
			for _, d := range detected[id] {
				if !covers(cat.Graph, src.Uses, d) {
					a.Warnings = append(a.Warnings, &model.Error{Code: CodeUsesIncomplete, Node: id, Pos: src.Pos,
						Msg: "plpgsql_check sees " + d + " but @rizome:uses does not list it",
						Fix: "add " + d + " to @rizome:uses in " + src.Pos.String()})
				}
			}
		}
	}
	return a, nil
}

// covers reports whether a declared uses list names d or one of its columns.
func covers(g *graph.Graph, uses []string, d string) bool {
	for _, u := range uses {
		if u == d {
			return true
		}
		if n := g.Nodes[u]; n != nil && n.Src != nil && n.Src.Parent == d {
			return true
		}
	}
	return false
}
