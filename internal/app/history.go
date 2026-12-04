package app

import (
	"context"
	"strings"

	"github.com/sinascience/rizome/internal/core/changeset"
	"github.com/sinascience/rizome/internal/core/graph"
	"github.com/sinascience/rizome/internal/core/model"
)

// NodeCard is rizome show <node>.
type NodeCard struct {
	ID       string              `json:"node"`
	Kind     model.Kind          `json:"kind"`
	Pos      model.Pos           `json:"pos"`
	Feature  string              `json:"feature,omitempty"`
	Own      string              `json:"own_feature,omitempty"`
	Hash     string              `json:"hash"`
	Iface    string              `json:"interface_hash"`
	Uses     []string            `json:"uses"`
	UsedBy   []string            `json:"used_by"`
	Declared []string            `json:"declared_uses,omitempty"`
	Online   bool                `json:"online,omitempty"`
	Requires []model.Requirement `json:"requires,omitempty"`
	SQL      string              `json:"sql"`
	History  []changeset.Entry   `json:"history"`
	Current  string              `json:"current_changeset"` // changeset that produced the current hash, or "uncommitted"
}

func (p *Project) resolveNode(l *Loaded, id string) (string, model.Errors) {
	if l.Tree.Nodes[id] != nil {
		return id, nil
	}
	// Accept short forms: "account.email" or "public.account.email".
	var hits []string
	for full := range l.Tree.Nodes {
		rest := full[strings.Index(full, ":")+1:]
		if rest == id || strings.TrimPrefix(rest, "public.") == id {
			hits = append(hits, full)
		}
	}
	if len(hits) == 1 {
		return hits[0], nil
	}
	return "", Fail(UnknownNode, "no single node matches "+id, "use a full ID like column:public.account.email (rizome render --format sql lists them)")
}

// UnknownNode is the code for an ID that matches nothing.
const UnknownNode = "UNKNOWN_NODE"

// Show builds a node card.
func (p *Project) Show(ctx context.Context, id string) (*NodeCard, model.Errors) {
	l, errs := p.Load(ctx, p.WorkingTree())
	if len(errs) > 0 {
		return nil, errs
	}
	id, errs = p.resolveNode(l, id)
	if len(errs) > 0 {
		return nil, errs
	}
	n := l.Tree.Nodes[id]
	c := &NodeCard{ID: id, Kind: n.Kind, Pos: n.Pos, Feature: n.Feature, Own: n.Own, Hash: n.Hash, Iface: n.Iface,
		Uses: n.Uses, UsedBy: l.Tree.UsedBy(id), Declared: n.Declared, Online: n.Online, Requires: n.Requires,
		History: changeset.History(l.Changesets, id), Current: current(l.Changesets, id, n.Hash)}
	if src := l.Schema.Nodes[id]; src != nil && src.Stmt != nil {
		c.SQL = src.Stmt.SQL
	}
	return c, nil
}

func current(all []*changeset.Changeset, id, hash string) string {
	if c := changeset.Producer(all, id, hash); c != nil {
		return c.Slug
	}
	return "uncommitted"
}

// LogResult is rizome log <node>.
type LogResult struct {
	Node    string            `json:"node"`
	Hash    string            `json:"hash"`
	History []changeset.Entry `json:"history"`
	Current string            `json:"current_changeset"`
}

// Log lists a node's history from changesets (CS-7).
func (p *Project) Log(ctx context.Context, id string) (*LogResult, model.Errors) {
	l, errs := p.Load(ctx, p.WorkingTree())
	if len(errs) > 0 {
		return nil, errs
	}
	full, errs := p.resolveNode(l, id)
	if len(errs) > 0 {
		// A removed node still has history.
		if len(changeset.History(l.Changesets, id)) == 0 {
			return nil, errs
		}
		return &LogResult{Node: id, Hash: "-", History: changeset.History(l.Changesets, id), Current: "removed"}, nil
	}
	h := l.Tree.Nodes[full].Hash
	return &LogResult{Node: full, Hash: h, History: changeset.History(l.Changesets, full), Current: current(l.Changesets, full, h)}, nil
}

// BlameRow is one node of a table and who produced it.
type BlameRow struct {
	Node      string `json:"node"`
	Hash      string `json:"hash"`
	Changeset string `json:"changeset"`
	Feature   string `json:"feature,omitempty"`
}

// Blame lists a table and its parts with the changeset and feature of each.
func (p *Project) Blame(ctx context.Context, table string) ([]BlameRow, model.Errors) {
	l, errs := p.Load(ctx, p.WorkingTree())
	if len(errs) > 0 {
		return nil, errs
	}
	if !strings.HasPrefix(table, "table:") {
		if strings.Contains(table, ".") {
			table = "table:" + table
		} else {
			table = "table:public." + table
		}
	}
	if l.Tree.Nodes[table] == nil {
		return nil, Fail(UnknownNode, "no table "+table, "use rizome blame <table>, e.g. rizome blame account")
	}
	var out []BlameRow
	add := func(id string, n *graph.TreeNode) {
		out = append(out, BlameRow{Node: id, Hash: n.Hash, Changeset: current(l.Changesets, id, n.Hash), Feature: n.Feature})
	}
	add(table, l.Tree.Nodes[table])
	for _, id := range l.Tree.Order {
		if n := l.Tree.Nodes[id]; n.Parent == table {
			add(id, n)
		}
	}
	return out, nil
}
