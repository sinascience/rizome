package app

import (
	"context"
	"fmt"
	"maps"
	"os"
	"path/filepath"
	"slices"
	"strings"

	"github.com/sinascience/rizome/adapters/postgres"
	"github.com/sinascience/rizome/internal/core/changeset"
	"github.com/sinascience/rizome/internal/core/graph"
	"github.com/sinascience/rizome/internal/core/model"
	"github.com/sinascience/rizome/internal/core/profile"
	"github.com/sinascience/rizome/internal/core/state"
)

// Branch is the working tree compared with its merge base and the tip of
// the target ref.
type Branch struct {
	Ref     string                 `json:"ref"`
	Cur     *Loaded                `json:"current"`
	Base    *Loaded                `json:"merge_base"`
	Theirs  *Loaded                `json:"ref_tip"`
	Changes []graph.Change         `json:"changes"`
	Own     []*changeset.Changeset `json:"-"` // changesets added on this branch
}

func emptyLoaded(name string) *Loaded {
	return &Loaded{Source: Source{Name: name}, Schema: model.NewSchema(), Tree: &graph.Tree{Nodes: map[string]*graph.TreeNode{}}}
}

// LoadBranch loads the working tree, the merge base with ref and ref's tip.
// Without Git history the base is empty.
func (p *Project) LoadBranch(ctx context.Context, ref string) (*Branch, model.Errors) {
	if ref == "" {
		ref = p.Cfg.Project.Base
	}
	b := &Branch{Ref: ref}
	var errs model.Errors
	if b.Cur, errs = p.Load(ctx, p.WorkingTree()); len(errs) > 0 {
		return nil, errs
	}
	if p.Repo == nil || !p.Repo.HasHead() {
		b.Base, b.Theirs = emptyLoaded("empty (no Git history)"), emptyLoaded("empty (no Git history)")
	} else {
		mb, errs := p.MergeBase(ref)
		if len(errs) > 0 {
			return nil, errs
		}
		if b.Base, errs = p.Load(ctx, mb); len(errs) > 0 {
			return nil, prefix(errs, "at the merge base: ")
		}
		tip, errs := p.At(ref)
		if len(errs) > 0 {
			return nil, errs
		}
		if tip.Commit == mb.Commit {
			b.Theirs = b.Base
		} else if b.Theirs, errs = p.Load(ctx, tip); len(errs) > 0 {
			return nil, prefix(errs, "at "+ref+": ")
		}
	}
	b.Changes = graph.Diff(b.Base.Tree, b.Cur.Tree)
	known := map[string]bool{}
	for _, c := range b.Base.Changesets {
		known[c.Slug] = true
	}
	for _, c := range b.Cur.Changesets {
		if !known[c.Slug] {
			b.Own = append(b.Own, c)
		}
	}
	return b, nil
}

func prefix(errs model.Errors, s string) model.Errors {
	for _, e := range errs {
		e.Msg = s + e.Msg
	}
	return errs
}

// Conflict is a node whose base moved on the target ref (CF-3).
type Conflict struct {
	Node      string `json:"node"`
	Base      string `json:"base"`
	Theirs    string `json:"theirs"`
	Yours     string `json:"yours"`
	Changeset string `json:"changeset"`
	MovedBy   string `json:"moved_by,omitempty"`
}

// Conflicts compares each branch changeset's bases with the ref tip. An
// identical change on both sides is not a conflict (CF-4).
func (b *Branch) Conflicts() []Conflict {
	var out []Conflict
	for _, c := range b.Own {
		for _, n := range c.Nodes {
			theirs := b.Theirs.Tree.Hash(n.ID)
			if n.Base == theirs || n.New == theirs {
				continue
			}
			k := Conflict{Node: n.ID, Base: n.Base, Theirs: theirs, Yours: n.New, Changeset: c.Slug}
			if m := changeset.Producer(b.Theirs.Changesets, n.ID, theirs); m != nil {
				k.MovedBy = m.Slug
			}
			out = append(out, k)
		}
	}
	return out
}

// Coverage reports changed nodes no branch changeset records, and branch
// changesets that no longer match schema/ (CS-4).
func (b *Branch) Coverage() model.Errors {
	var errs model.Errors
	entry := map[string]*changeset.NodeChange{}
	owner := map[string]*changeset.Changeset{}
	for _, c := range b.Own {
		for i := range c.Nodes {
			entry[c.Nodes[i].ID] = &c.Nodes[i]
			owner[c.Nodes[i].ID] = c
		}
	}
	changed := map[string]bool{}
	for _, ch := range b.Changes {
		changed[ch.ID] = true
		pos := b.pos(ch.ID)
		e := entry[ch.ID]
		switch {
		case e == nil:
			errs = append(errs, &model.Error{Code: CodeNoChangeset, Node: ch.ID, Pos: pos,
				Msg: fmt.Sprintf("%s (%s → %s) is not recorded in a changeset", ch.Change, ch.Base, ch.New),
				Fix: `rizome change "<intent>"`})
		case e.New != ch.New || e.Base != ch.Base:
			errs = append(errs, &model.Error{Code: CodeStale, Node: ch.ID, Pos: model.Pos{File: owner[ch.ID].File},
				Msg: fmt.Sprintf("changeset says %s → %s, schema/ says %s → %s", e.Base, e.New, ch.Base, ch.New),
				Fix: "rizome change --update"})
		}
	}
	for id, e := range entry {
		if !changed[id] {
			errs = append(errs, &model.Error{Code: CodeStale, Node: id, Pos: model.Pos{File: owner[id].File},
				Msg: fmt.Sprintf("changeset records %s → %s but the node no longer changes", e.Base, e.New),
				Fix: "rizome change --update"})
		}
	}
	slices.SortFunc(errs, func(a, b *model.Error) int { return strings.Compare(a.Node+a.Code, b.Node+b.Code) })
	return errs
}

func (b *Branch) pos(id string) model.Pos {
	if n := b.Cur.Tree.Nodes[id]; n != nil {
		return n.Pos
	}
	if n := b.Base.Tree.Nodes[id]; n != nil {
		return n.Pos
	}
	return model.Pos{}
}

// ProfileImpact is how a change affects one profile.
type ProfileImpact struct {
	Profile string   `json:"profile"`
	Nodes   []string `json:"nodes"` // changed nodes the profile ships (now or before)
	Total   int      `json:"total"`
}

// Impact lists, per profile, the changed nodes it ships.
func (b *Branch) Impact() []ProfileImpact {
	var out []ProfileImpact
	for _, name := range profile.Names(b.Cur.Profiles) {
		cur, _ := profile.Resolve(name, b.Cur.Profiles, b.Cur.Tree)
		var base *profile.Resolution
		if b.Base.Profiles[name] != nil {
			base, _ = profile.Resolve(name, b.Base.Profiles, b.Base.Tree)
		}
		pi := ProfileImpact{Profile: name, Total: len(b.Changes)}
		for _, ch := range b.Changes {
			if (cur != nil && cur.Ships(ch.ID)) || (base != nil && base.Ships(ch.ID)) {
				pi.Nodes = append(pi.Nodes, ch.ID)
			}
		}
		out = append(out, pi)
	}
	return out
}

// CheckResult is the outcome of rizome check.
type CheckResult struct {
	Ref        string          `json:"ref"`
	Base       string          `json:"merge_base"`
	Changes    []graph.Change  `json:"changes"`
	Dependents []Dependent     `json:"dependents,omitempty"`
	Plan       *postgres.Plan  `json:"plan,omitempty"`
	PlanSQL    string          `json:"plan_sql,omitempty"`
	Conflicts  []Conflict      `json:"conflicts,omitempty"`
	Profiles   []ProfileImpact `json:"profiles,omitempty"`
	Errors     model.Errors    `json:"errors,omitempty"`
	Warnings   model.Errors    `json:"warnings,omitempty"`
}

// Dependent is a node recreated because something it uses changed.
type Dependent struct {
	Node   string    `json:"node"`
	Pos    model.Pos `json:"pos"`
	Change string    `json:"change"`
}

// CheckOptions configure rizome check.
type CheckOptions struct {
	Ref    string
	NoPlan bool // skip the scratch plan (offline hook)
}

// Check runs rizome check: dependents, cost, hazards, conflicts, coverage.
func (p *Project) Check(ctx context.Context, o CheckOptions) (*CheckResult, model.Errors) {
	b, errs := p.LoadBranch(ctx, o.Ref)
	if len(errs) > 0 {
		return nil, errs
	}
	r := &CheckResult{Ref: b.Ref, Base: b.Base.Source.Name, Changes: b.Changes, Profiles: b.Impact(), Warnings: b.Cur.Tree.Warnings}
	for _, ch := range b.Changes {
		if ch.Op == "recreated" {
			r.Dependents = append(r.Dependents, Dependent{Node: ch.ID, Pos: b.pos(ch.ID), Change: ch.Change})
		}
	}
	r.Conflicts = b.Conflicts()
	for _, k := range r.Conflicts {
		r.Errors = append(r.Errors, &model.Error{Code: CodeConflict, Node: k.Node, Pos: b.pos(k.Node),
			Msg: fmt.Sprintf("base %s, theirs %s (moved by %s), yours %s", k.Base, k.Theirs, orDash(k.MovedBy), k.Yours),
			Fix: "git rebase " + b.Ref + ", resolve " + b.pos(k.Node).String() + ", then rizome change --update"})
	}
	r.Errors = append(r.Errors, b.Coverage()...)
	if !o.NoPlan && len(b.Changes) > 0 {
		plan, errs := p.PlanTrees(ctx, b.Base.Schema, b.Cur.Schema)
		if len(errs) > 0 {
			r.Errors = append(r.Errors, errs...)
		} else {
			r.Plan, r.PlanSQL = plan, plan.SQL()
		}
	}
	return r, nil
}

func orDash(s string) string {
	if s == "" {
		return "-"
	}
	return s
}

// PlanTrees plans from one schema to another on the reference major.
// Plans are cached in .rizome/objects by the exact statements on both sides,
// so check, change, verify and pr-comment do not recompute the same plan.
func (p *Project) PlanTrees(ctx context.Context, from, to *model.Schema) (*postgres.Plan, model.Errors) {
	major := p.Cfg.Major()
	key := planKey(major, from, to)
	var cached postgres.Plan
	if p.Store.Get(key, &cached) {
		return &cached, nil
	}
	plan, errs := p.planTrees(ctx, major, from, to)
	if len(errs) == 0 {
		p.Store.Put(key, plan)
	}
	return plan, errs
}

// planKey covers everything a plan depends on: both sides' statements
// (annotations included, for @rizome:online) and the Postgres major.
func planKey(major int, from, to *model.Schema) string {
	parts := map[string][]byte{}
	add := func(side string, s *model.Schema) {
		for _, st := range append(slices.Clone(s.Statements), s.Grants...) {
			b := []byte(st.SQL)
			for _, n := range st.Nodes {
				b = fmt.Appendf(b, "\n%s online=%v", n.ID, n.Online)
			}
			parts[side+st.Pos.String()] = b
		}
	}
	add("from:", from)
	add("to:", to)
	return state.Key(fmt.Sprintf("plan/v1/pg%d", major), parts)
}

func (p *Project) planTrees(ctx context.Context, major int, from, to *model.Schema) (*postgres.Plan, model.Errors) {
	fromDB, errs := p.Build(ctx, major, from, nil)
	if len(errs) > 0 {
		return nil, prefix(errs, "base schema: ")
	}
	defer fromDB.Drop()
	toDB, errs := p.Build(ctx, major, to, nil)
	if len(errs) > 0 {
		return nil, errs
	}
	defer toDB.Drop()
	return postgres.MakePlan(ctx, fromDB, toDB, Declared(from, to), Online(to))
}

// ChangeOptions configure rizome change.
type ChangeOptions struct {
	Intent  string
	Feature string
	Update  bool
	Verify  bool
	Ref     string
}

// ChangeResult reports written changesets.
type ChangeResult struct {
	Written []string     `json:"written,omitempty"`
	Errors  model.Errors `json:"errors,omitempty"`
}

// Change writes or refreshes the branch's changeset (CS-1..CS-4).
func (p *Project) Change(ctx context.Context, o ChangeOptions) (*ChangeResult, model.Errors) {
	b, errs := p.LoadBranch(ctx, o.Ref)
	if len(errs) > 0 {
		return nil, errs
	}
	if o.Verify {
		return &ChangeResult{Errors: append(prefixConflicts(b), b.Coverage()...)}, nil
	}
	var targets []*changeset.Changeset
	covered := map[string]bool{}
	switch {
	case o.Update:
		if len(b.Own) == 0 {
			return nil, Fail(CodeNoChangeset, "this branch has no changeset to update", `rizome change "<intent>"`)
		}
		targets = b.Own
	default:
		if strings.TrimSpace(o.Intent) == "" {
			return nil, Fail(CodeBadInput, "the intent is required", `rizome change "Why this change is made"`)
		}
		for _, c := range b.Own {
			for _, n := range c.Nodes {
				covered[n.ID] = true
			}
		}
		slug := changeset.Slug(o.Intent)
		file := filepath.Join(p.Dir, filepath.FromSlash(p.Cfg.Project.ChangesDir), slug+".change")
		if _, err := os.Stat(file); err == nil {
			return nil, Fail(CodeExists, "changes/"+slug+".change already exists", "rizome change --update, or use another intent")
		}
		targets = []*changeset.Changeset{{Slug: slug, Author: p.author(), Created: p.today(), Feature: o.Feature, Intent: o.Intent,
			File: p.Cfg.Project.ChangesDir + "/" + slug + ".change"}}
	}
	// Assign changed nodes: a node stays in the changeset that already lists
	// it; new ones go to the new changeset, or to the only one being updated.
	byNode := map[string]*changeset.Changeset{}
	for _, c := range b.Own {
		for _, n := range c.Nodes {
			byNode[n.ID] = c
		}
	}
	var unassigned []string
	for _, c := range targets {
		c.Nodes = nil
	}
	for _, ch := range b.Changes {
		nc := changeset.NodeChange{ID: ch.ID, Base: ch.Base, New: ch.New, Change: ch.Change}
		switch c := byNode[ch.ID]; {
		case c != nil && slices.Contains(targets, c):
			c.Nodes = append(c.Nodes, nc)
		case c == nil && !covered[ch.ID] && (len(targets) == 1):
			targets[0].Nodes = append(targets[0].Nodes, nc)
		case c == nil:
			unassigned = append(unassigned, ch.ID)
		}
	}
	if len(unassigned) > 0 {
		return nil, Fail(CodeNoChangeset, "several changesets on this branch; cannot tell which one records "+strings.Join(unassigned, ", "),
			`rizome change "<intent>" to record them in a new changeset`)
	}
	res := &ChangeResult{}
	for _, c := range targets {
		if len(c.Nodes) == 0 && !o.Update {
			return nil, Fail(CodeBadInput, "nothing changed since "+b.Base.Source.Name, "edit schema/ first, then rizome check")
		}
		if err := p.fillChangeset(ctx, b, c); len(err) > 0 {
			return nil, err
		}
		cmd := `rizome change ` + quoteArg(c.Intent)
		if c.Feature != "" {
			cmd += " --feature " + c.Feature
		}
		path := filepath.Join(p.Dir, filepath.FromSlash(c.File))
		if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
			return nil, Fail(CodeFiles, err.Error(), "")
		}
		if err := os.WriteFile(path, []byte(changeset.Format(c, cmd)), 0o644); err != nil {
			return nil, Fail(CodeFiles, err.Error(), "")
		}
		res.Written = append(res.Written, c.File)
	}
	return res, nil
}

func prefixConflicts(b *Branch) model.Errors {
	var errs model.Errors
	for _, k := range b.Conflicts() {
		errs = append(errs, &model.Error{Code: CodeConflict, Node: k.Node, Pos: b.pos(k.Node),
			Msg: fmt.Sprintf("base %s, theirs %s, yours %s", k.Base, k.Theirs, k.Yours),
			Fix: "git rebase " + b.Ref + ", then rizome change --update"})
	}
	return errs
}

func quoteArg(s string) string { return `"` + strings.ReplaceAll(s, `"`, `\"`) + `"` }

// fillChangeset regenerates everything but the hand-written fields.
func (p *Project) fillChangeset(ctx context.Context, b *Branch, c *changeset.Changeset) model.Errors {
	ids := map[string]bool{}
	for _, n := range c.Nodes {
		ids[n.ID] = true
	}
	c.Rebased = ""
	if b.Theirs != b.Base {
		c.Rebased = "base taken from " + b.Base.Source.Name
	}
	plan, errs := p.PlanTrees(ctx, b.Base.Schema, b.Cur.Schema)
	if len(errs) > 0 {
		return errs
	}
	c.Plan, c.Cost = plan.SQL(), plan.Cost
	c.Hazards = []string{}
	for _, h := range plan.Hazards {
		c.Hazards = append(c.Hazards, h.Type+": "+h.Message)
	}
	c.Gates = []string{}
	checks := []string{"plan validated on scratch DB"}
	if b.Cur.Tree.Verified {
		checks = append(checks, "plpgsql_check available")
	} else {
		checks = append(checks, "plpgsql_check unavailable (PL/pgSQL unverified)")
	}
	c.Checks = strings.Join(checks, " · ")
	c.Requires = nil
	for _, id := range slices.Sorted(maps.Keys(ids)) {
		if n := b.Cur.Tree.Nodes[id]; n != nil {
			for _, r := range n.Requires {
				c.Requires = append(c.Requires, r.SQL+" | "+r.Message)
			}
		}
	}
	c.Diagram = Diagram(b.Base.Tree, b.Cur.Tree, c.Nodes)
	return nil
}
