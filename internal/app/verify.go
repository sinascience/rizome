package app

import (
	"context"
	"fmt"

	"github.com/sinascience/rizome/adapters/postgres"
	"github.com/sinascience/rizome/internal/core/model"
	"github.com/sinascience/rizome/internal/core/profile"
)

// Codes for verify.
const (
	CodeFunctionError     = "FUNCTION_ERROR"
	CodeRevisionNotBumped = "PROFILE_REVISION_NOT_BUMPED"
	CodeRevisionConflict  = "PROFILE_REVISION_CONFLICT"
)

// VerifyResult is rizome verify (CI).
type VerifyResult struct {
	Check     *CheckResult             `json:"check"`
	Functions []postgres.FunctionIssue `json:"function_issues,omitempty"`
	Profiles  []*profile.Resolution    `json:"profiles,omitempty"`
	Errors    model.Errors             `json:"errors,omitempty"`
}

// Verify runs everything CI needs: changesets match schema/, bases match
// the ref, the plan validates on scratch, plpgsql_check passes, every
// profile resolves and profile revisions were bumped.
func (p *Project) Verify(ctx context.Context, ref string) (*VerifyResult, model.Errors) {
	chk, errs := p.Check(ctx, CheckOptions{Ref: ref})
	if len(errs) > 0 {
		return nil, errs
	}
	r := &VerifyResult{Check: chk, Errors: chk.Errors}
	b, errs := p.LoadBranch(ctx, ref)
	if len(errs) > 0 {
		return nil, errs
	}
	issues, errs := p.CheckFunctions(ctx, b.Cur)
	if len(errs) > 0 {
		return nil, errs
	}
	r.Functions = issues
	for _, is := range issues {
		if is.Level == "error" {
			r.Errors = append(r.Errors, &model.Error{Code: CodeFunctionError, Node: is.Node, Pos: b.pos(is.Node),
				Msg: fmt.Sprintf("plpgsql_check line %d: %s", is.Line, is.Message), Fix: "fix the function body in " + b.pos(is.Node).String()})
		}
	}
	for _, name := range profile.Names(b.Cur.Profiles) {
		res, perrs := profile.Resolve(name, b.Cur.Profiles, b.Cur.Tree)
		r.Errors = append(r.Errors, perrs...)
		if res != nil {
			r.Profiles = append(r.Profiles, res)
		}
	}
	r.Errors = append(r.Errors, revisionErrors(b)...)
	return r, nil
}

// CheckFunctions builds the tree on scratch and runs plpgsql_check (FN-4).
func (p *Project) CheckFunctions(ctx context.Context, l *Loaded) ([]postgres.FunctionIssue, model.Errors) {
	db, errs := p.Build(ctx, p.Cfg.Major(), l.Schema, nil)
	if len(errs) > 0 {
		return nil, errs
	}
	defer db.Drop()
	if !postgres.EnsurePlpgsqlCheck(ctx, db.DB) {
		return nil, nil
	}
	cat, err := postgres.ReadCatalog(ctx, db.DB, Declared(l.Schema))
	if err != nil {
		return nil, scratchErr(err)
	}
	issues, err := cat.CheckFunctions(ctx, db.DB)
	if err != nil {
		return nil, scratchErr(err)
	}
	return issues, nil
}

// revisionErrors enforces PF-3: an edited profile bumps its revision, and
// an edit based on an older revision than the ref's is blocked.
func revisionErrors(b *Branch) model.Errors {
	var errs model.Errors
	for _, name := range profile.Names(b.Cur.Profiles) {
		cur, base := b.Cur.Profiles[name], b.Base.Profiles[name]
		if base == nil || sameSelection(cur, base) {
			continue
		}
		if cur.Revision <= base.Revision {
			errs = append(errs, &model.Error{Code: CodeRevisionNotBumped, Pos: model.Pos{File: cur.File},
				Msg: fmt.Sprintf("profile %s changed but its revision is still %d", name, cur.Revision),
				Fix: fmt.Sprintf("set revision = %d in %s", base.Revision+1, cur.File)})
		}
		if th := b.Theirs.Profiles[name]; th != nil && th.Revision != base.Revision && !sameSelection(th, cur) {
			errs = append(errs, &model.Error{Code: CodeRevisionConflict, Pos: model.Pos{File: cur.File},
				Msg: fmt.Sprintf("profile %s was saved at revision %d on %s while this branch edits revision %d", name, th.Revision, b.Ref, base.Revision),
				Fix: "git rebase " + b.Ref + ", merge the selections, set revision = " + fmt.Sprint(th.Revision+1)})
		}
	}
	return errs
}

func sameSelection(a, b *profile.Profile) bool {
	return fmt.Sprint(a.Extends, a.Features, a.Nodes, a.Exclude, a.Description) == fmt.Sprint(b.Extends, b.Features, b.Nodes, b.Exclude, b.Description)
}
