package app

import (
	"context"
	"os"
	"path"
	"path/filepath"
	"slices"
	"strings"
	"testing/fstest"

	"github.com/sinascience/rizome/adapters/postgres"
	"github.com/sinascience/rizome/internal/core/changeset"
	"github.com/sinascience/rizome/internal/core/graph"
	"github.com/sinascience/rizome/internal/core/model"
	"github.com/sinascience/rizome/internal/core/state"
)

func (p *Project) openTarget(ctx context.Context, db string) (*postgres.Target, model.Errors) {
	url, _, errs := p.TargetURL(db)
	if len(errs) > 0 {
		return nil, errs
	}
	t, err := postgres.OpenTarget(ctx, url)
	if err != nil {
		return nil, Fail(CodeTargetDown, err.Error(), "check the target URL and that the database is up")
	}
	return t, nil
}

// HashRow is one node's applied migration hash (data app contract, PRD 11).
type HashRow struct {
	Node    string `json:"node"`
	Hash    string `json:"hash"`
	Version string `json:"version,omitempty"`
}

// Hashes lists the migration hashes recorded on a target.
func (p *Project) Hashes(ctx context.Context, db string) ([]HashRow, model.Errors) {
	t, errs := p.openTarget(ctx, db)
	if len(errs) > 0 {
		return nil, errs
	}
	defer t.Close()
	stored, _, err := t.Read(ctx)
	if err != nil {
		return nil, Fail(CodeTargetDown, err.Error(), "")
	}
	out := []HashRow{}
	for _, id := range slices.Sorted(mapKeys(stored)) {
		out = append(out, HashRow{Node: id, Hash: stored[id].Hash, Version: stored[id].Version})
	}
	return out, nil
}

// StatusResult is rizome status.
type StatusResult struct {
	Target    string            `json:"target"`
	Current   state.TargetState `json:"current"`
	Nodes     int               `json:"nodes_recorded"`
	Drift     []state.DriftItem `json:"drift"`
	Pending   []graph.Change    `json:"pending"` // working tree (target's profile) vs recorded
	Changeset *ChangesetStatus  `json:"changeset,omitempty"`
}

// ChangesetStatus says where a changeset is applied (CS-6).
type ChangesetStatus struct {
	Slug    string            `json:"slug"`
	Applied bool              `json:"applied"`
	Nodes   map[string]string `json:"nodes"` // node -> applied | not applied | moved on
}

// Status reports a target's version, drift, pending nodes and, optionally,
// whether a changeset is applied there.
func (p *Project) Status(ctx context.Context, db, slug string) (*StatusResult, model.Errors) {
	_, tcfg, errs := p.TargetURL(db)
	if len(errs) > 0 {
		return nil, errs
	}
	t, errs := p.openTarget(ctx, db)
	if len(errs) > 0 {
		return nil, errs
	}
	defer t.Close()
	stored, ts, err := t.Read(ctx)
	if err != nil {
		return nil, Fail(CodeTargetDown, err.Error(), "")
	}
	o := DesiredOptions{}
	if tcfg != nil {
		o.Profile = tcfg.Profile
	}
	d, errs := p.ResolveDesired(ctx, o)
	if len(errs) > 0 {
		return nil, errs
	}
	declared := func(id string) bool { _, ok := stored[id]; return ok || d.Loaded.Schema.Nodes[id] != nil }
	live, err := postgres.ReadCatalog(ctx, t.DB, declared)
	if err != nil {
		return nil, Fail(CodeTargetDown, err.Error(), "")
	}
	var ignore []string
	if p.Cfg.Drift != nil {
		ignore = p.Cfg.Drift.Ignore
	}
	r := &StatusResult{Target: db, Current: ts, Nodes: len(stored), Drift: state.Drift(stored, postgres.LiveHashes(live), postgres.Parents(live), ignore)}
	for _, id := range d.Loaded.Tree.Order {
		h, ok := d.Hashes[id]
		if !ok || stored[id].Hash == h {
			continue
		}
		r.Pending = append(r.Pending, graph.Change{ID: id, Base: orDash(stored[id].Hash), New: h, Op: "pending"})
	}
	for _, id := range slices.Sorted(mapKeys(stored)) {
		if _, ok := d.Hashes[id]; !ok {
			r.Pending = append(r.Pending, graph.Change{ID: id, Base: stored[id].Hash, New: "-", Op: "removed"})
		}
	}
	if slug != "" {
		var c *changeset.Changeset
		for _, x := range d.Loaded.Changesets {
			if x.Slug == slug {
				c = x
			}
		}
		if c == nil {
			return nil, Fail(CodeNoChangeset, "no changeset "+slug, "ls changes/")
		}
		cs := &ChangesetStatus{Slug: slug, Applied: true, Nodes: map[string]string{}}
		for _, n := range c.Nodes {
			got, ok := stored[n.ID]
			at := "-"
			if ok {
				at = got.Hash
			}
			switch at {
			case n.New:
				cs.Nodes[n.ID] = "applied"
			case n.Base:
				cs.Nodes[n.ID], cs.Applied = "not applied", false
			default:
				cs.Nodes[n.ID] = "moved on (" + at + ")"
			}
		}
		r.Changeset = cs
	}
	return r, nil
}

// PullResult is rizome pull.
type PullResult struct {
	Written  []string     `json:"written"`
	Changed  []string     `json:"changed_nodes"`
	Baseline string       `json:"baseline,omitempty"`
	Warnings model.Errors `json:"warnings,omitempty"`
}

// Pull imports a database into state files (SM-5), or rewrites the
// statements whose nodes drifted, so the drift becomes a reviewable change
// (AP-10, mode A). The target is only read.
func (p *Project) Pull(ctx context.Context, db string, dryRun bool) (*PullResult, model.Errors) {
	_, tcfg, errs := p.TargetURL(db)
	if len(errs) > 0 {
		return nil, errs
	}
	if tcfg != nil && !tcfg.Trusted {
		return nil, Fail(CodeNotAllowed, "target "+db+" is not trusted for pull", "set trusted = true on the target in rizome.hcl, or pass a URL")
	}
	wt, errs := p.Load(ctx, p.WorkingTree())
	if len(errs) > 0 {
		return nil, errs
	}
	t, errs := p.openTarget(ctx, db)
	if len(errs) > 0 {
		return nil, errs
	}
	defer t.Close()
	stored, _, err := t.Read(ctx)
	if err != nil {
		return nil, Fail(CodeTargetDown, err.Error(), "")
	}
	var declared postgres.Declared
	if len(wt.Schema.Nodes) > 0 || len(stored) > 0 {
		declared = func(id string) bool { _, ok := stored[id]; return ok || wt.Schema.Nodes[id] != nil }
	}
	live, err := postgres.ReadCatalog(ctx, t.DB, declared)
	if err != nil {
		return nil, Fail(CodeTargetDown, err.Error(), "")
	}
	order, err := live.Graph.Order()
	if err != nil {
		return nil, Fail(CodeCloneFailed, err.Error(), "")
	}
	var ignore []string
	if p.Cfg.Drift != nil {
		ignore = p.Cfg.Drift.Ignore
	}
	keep := func(id string) bool { return !state.Ignored(id, ignore) }
	var seqErrs, seqWarns model.Errors
	for _, n := range live.Sequences() {
		if !keep(n.Column) {
			continue
		}
		if n.Renamed {
			seqErrs = append(seqErrs, &model.Error{Code: CodeSequence, Node: n.Column,
				Msg: "its sequence " + n.Sequence + " is not named like serial's, and state files have no CREATE SEQUENCE",
				Fix: "rename it on " + db + ": ALTER SEQUENCE " + n.Sequence + " RENAME TO " + postgres.QuoteIdent(n.Want) + ", then pull again"})
			continue
		}
		seqWarns = append(seqWarns, &model.Error{Code: CodeSequence, Node: n.Column,
			Msg: "its sequence " + n.Sequence + " has its own settings (start, increment, min, max, cache or cycle); the schema file says serial, so a database built from files gets the defaults",
			Fix: "nothing changes on " + db + "; set them by hand where it matters, or reset them to the defaults"})
	}
	if len(seqErrs) > 0 {
		return nil, seqErrs
	}
	rendered := live.Render(order, keep, func(id string) *model.Node { return wt.Schema.Nodes[id] })
	sdir := p.Cfg.Project.SchemaDir
	res := &PullResult{Warnings: seqWarns}
	files := map[string]string{}

	if len(wt.Schema.Statements) == 0 {
		for _, st := range rendered {
			f := path.Join(sdir, st.File)
			if files[f] != "" {
				files[f] += "\n"
			}
			files[f] += st.SQL + ";\n"
		}
	} else {
		// Compare canonically: render the live schema into files and hash it.
		mem := fstest.MapFS{}
		for _, st := range rendered {
			f := path.Join(sdir, st.File)
			mem[f] = &fstest.MapFile{Data: append(dataOf(mem[f]), []byte(st.SQL+";\n")...)}
		}
		liveL, errs := p.Load(ctx, Source{Name: "target " + db, FS: mem})
		if len(errs) > 0 {
			return nil, prefix(errs, "rendering the target: ")
		}
		byMain := map[string]postgres.Stmt{}
		for _, st := range rendered {
			byMain[st.Main] = st
		}
		changed := map[string]bool{}
		for _, ch := range graph.Diff(wt.Tree, liveL.Tree) {
			changed[ch.ID] = true
			res.Changed = append(res.Changed, ch.ID)
		}
		placed := map[string]bool{}
		for _, st := range wt.Schema.Statements {
			for _, n := range st.Nodes {
				placed[n.ID] = true
			}
			dirty := false
			for _, n := range st.Nodes {
				dirty = dirty || changed[n.ID]
			}
			main := st.Nodes[0].ID
			for _, id := range byMain[main].Nodes {
				dirty = dirty || changed[id]
			}
			if !dirty {
				continue
			}
			text, ok := files[st.Pos.File]
			if !ok {
				b, err := os.ReadFile(filepath.Join(p.Dir, filepath.FromSlash(st.Pos.File)))
				if err != nil {
					return nil, Fail(CodeFiles, err.Error(), "")
				}
				text = string(b)
			}
			if r, ok := byMain[main]; ok {
				text = strings.Replace(text, st.SQL, stripHead(r.SQL), 1)
			} else {
				text = removeStatement(text, st.SQL)
			}
			files[st.Pos.File] = text
		}
		// A changed function's privileges come from the target: drop its
		// GRANT/REVOKE statements and write the target's after it. A statement
		// that names several functions takes all of them along.
		regrant := map[string]bool{}
		for id := range changed {
			regrant[id] = placed[id] && strings.HasPrefix(id, "function:")
		}
		for grew := true; grew; {
			grew = false
			for _, g := range wt.Schema.Grants {
				if slices.ContainsFunc(g.Grant.Targets, func(id string) bool { return regrant[id] }) {
					for _, id := range g.Grant.Targets {
						grew = grew || !regrant[id]
						regrant[id] = true
					}
				}
			}
		}
		home := map[string]string{} // function -> the file that declares it
		for _, st := range wt.Schema.Statements {
			if regrant[st.Nodes[0].ID] {
				home[st.Nodes[0].ID] = st.Pos.File
			}
		}
		for _, g := range wt.Schema.Grants {
			if !regrant[g.Grant.Targets[0]] {
				continue
			}
			text, ok := files[g.Pos.File]
			if !ok {
				b, err := os.ReadFile(filepath.Join(p.Dir, filepath.FromSlash(g.Pos.File)))
				if err != nil {
					return nil, Fail(CodeFiles, err.Error(), "")
				}
				text = string(b)
			}
			files[g.Pos.File] = removeStatement(text, g.SQL)
		}
		for _, st := range rendered {
			f := path.Join(sdir, st.File)
			switch {
			case st.Target != "" && regrant[st.Target]:
				f = home[st.Target]
			case placed[st.Main] || (st.Target != "" && placed[st.Target]):
				continue
			}
			text, ok := files[f]
			if !ok {
				b, _ := os.ReadFile(filepath.Join(p.Dir, filepath.FromSlash(f)))
				text = string(b)
			}
			if text != "" && !strings.HasSuffix(text, "\n\n") {
				text = strings.TrimRight(text, "\n") + "\n\n"
			}
			files[f] = text + st.SQL + ";\n"
		}
	}
	for _, f := range slices.Sorted(mapKeys(files)) {
		res.Written = append(res.Written, f)
		if dryRun {
			continue
		}
		fp := filepath.Join(p.Dir, filepath.FromSlash(f))
		if err := os.MkdirAll(filepath.Dir(fp), 0o755); err != nil {
			return nil, Fail(CodeFiles, err.Error(), "")
		}
		if err := os.WriteFile(fp, []byte(files[f]), 0o644); err != nil {
			return nil, Fail(CodeFiles, err.Error(), "")
		}
	}
	if len(wt.Schema.Statements) == 0 && !dryRun {
		l, errs := p.Load(ctx, p.WorkingTree())
		if len(errs) > 0 {
			return nil, errs
		}
		c := &changeset.Changeset{Slug: "init-baseline", Kind: "baseline", Author: p.author(), Created: p.today(),
			Intent: "Adopt the existing schema of " + db + ".", Cost: "baseline · nothing executed on " + db,
			File: p.Cfg.Project.ChangesDir + "/init-baseline.change"}
		for _, id := range l.Tree.Order {
			c.Nodes = append(c.Nodes, changeset.NodeChange{ID: id, Base: "-", New: l.Tree.Nodes[id].Hash, Change: "adopted"})
		}
		c.Plan = postgres.Script(live.RenderScript(order, keep, func(id string) *model.Node { return wt.Schema.Nodes[id] }))
		fp := filepath.Join(p.Dir, filepath.FromSlash(c.File))
		if _, err := os.Stat(fp); err == nil {
			return nil, Fail(CodeExists, c.File+" exists", "remove it, or pull into an empty project")
		}
		_ = os.MkdirAll(filepath.Dir(fp), 0o755)
		if err := os.WriteFile(fp, []byte(changeset.Format(c, "rizome pull --db "+db+"   (one-time bootstrap)")), 0o644); err != nil {
			return nil, Fail(CodeFiles, err.Error(), "")
		}
		res.Baseline = c.File
		res.Changed = append(res.Changed, l.Tree.Order...)
	}
	return res, nil
}

func stripHead(sql string) string {
	lines := strings.Split(sql, "\n")
	i := 0
	for i < len(lines) && (strings.HasPrefix(lines[i], "-- @rizome:") || strings.HasPrefix(lines[i], "--   |")) {
		i++
	}
	return strings.Join(lines[i:], "\n")
}

// removeStatement deletes a statement, its semicolon and the annotation
// lines right above it.
func removeStatement(text, sql string) string {
	i := strings.Index(text, sql)
	if i < 0 {
		return text
	}
	end := i + len(sql)
	if rest := text[end:]; strings.HasPrefix(strings.TrimLeft(rest, " \t"), ";") {
		end += strings.Index(rest, ";") + 1
	}
	start := i
	for {
		prev := strings.LastIndex(text[:start], "\n")
		lineStart := strings.LastIndex(text[:max(prev, 0)], "\n") + 1
		if prev < 0 {
			break
		}
		line := strings.TrimSpace(text[lineStart:prev])
		if !strings.HasPrefix(line, "-- @rizome:") && !strings.HasPrefix(line, "-- @engine:") && !strings.HasPrefix(line, "--   |") {
			break
		}
		start = lineStart
	}
	return text[:start] + strings.TrimLeft(text[end:], "\n")
}

func dataOf(f *fstest.MapFile) []byte {
	if f == nil {
		return nil
	}
	return f.Data
}
