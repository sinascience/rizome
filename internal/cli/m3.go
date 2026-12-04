package cli

import (
	"fmt"
	"io"

	"github.com/sinascience/rizome/internal/app"
	"github.com/spf13/cobra"
)

func refFlags(c *cobra.Command, ref *string, upstream *bool) {
	c.Flags().StringVar(ref, "against", "", "target ref for base hashes (default: project.base, usually main)")
	if upstream != nil {
		c.Flags().BoolVar(upstream, "upstream", false, "use the current branch's upstream as the target ref")
	}
}

func pickRef(p *app.Project, ref string, upstream bool) string {
	if upstream && p.Repo != nil {
		if u := p.Repo.Upstream(); u != "" {
			return u
		}
	}
	return ref
}

func checkCmd(g *globals) *cobra.Command {
	var ref string
	var upstream, strict, noPlan bool
	c := &cobra.Command{
		Use:   "check",
		Short: "Dependents to fix, cost, hazards, gates, conflicts",
		RunE: func(cmd *cobra.Command, _ []string) error {
			o := g.out("check")
			o.strict = strict
			p, err := g.open(o)
			if p == nil {
				return err
			}
			r, errs := p.Check(cmd.Context(), app.CheckOptions{Ref: pickRef(p, ref, upstream), NoPlan: noPlan})
			if len(errs) > 0 {
				return fail(o, errs)
			}
			o.warnings = r.Warnings
			next := "rizome apply --db local"
			if len(r.Changes) == 0 {
				next = ""
			}
			return o.done(r, r.Errors, false, func(w io.Writer) { printCheck(w, r) }, next)
		},
	}
	refFlags(c, &ref, &upstream)
	c.Flags().BoolVar(&strict, "strict", false, "treat warnings as errors (pre-push hook)")
	c.Flags().BoolVar(&noPlan, "no-plan", false, "skip the scratch-database plan")
	return c
}

func printCheck(w io.Writer, r *app.CheckResult) {
	fprintf(w, "check against %s (%s)\n", r.Ref, r.Base)
	if len(r.Changes) == 0 {
		fprintf(w, "no node changes\n")
		return
	}
	fprintf(w, "\nchanges (%d):\n", len(r.Changes))
	var rows [][]string
	for _, ch := range r.Changes {
		rows = append(rows, []string{opSymbol[ch.Op], ch.ID, ch.Base + " -> " + ch.New, ch.Change})
	}
	table(w, rows)
	if len(r.Dependents) > 0 {
		fprintf(w, "\ndependents recreated with the change:\n")
		rows = nil
		for _, d := range r.Dependents {
			rows = append(rows, []string{d.Node, pos(d.Pos), d.Change})
		}
		table(w, rows)
	}
	if r.Plan != nil {
		fprintf(w, "\ncost: %s\n", r.Plan.Cost)
		if len(r.Plan.Hazards) > 0 {
			fprintf(w, "hazards (need --allow-hazards on apply):\n")
			for _, h := range r.Plan.Hazards {
				fprintf(w, "  ! %s: %s\n", h.Type, h.Message)
			}
		}
		fprintf(w, "gates: none\n")
	}
	if len(r.Profiles) > 0 {
		fprintf(w, "\nprofiles:\n")
		for _, pi := range r.Profiles {
			if len(pi.Nodes) == 0 {
				fprintf(w, "  %s: unaffected\n", pi.Profile)
			} else {
				fprintf(w, "  %s: ships %d of %d changed nodes -> next version gets them\n", pi.Profile, len(pi.Nodes), pi.Total)
			}
		}
	}
}

func changeCmd(g *globals) *cobra.Command {
	var o app.ChangeOptions
	c := &cobra.Command{
		Use:   `change "<intent>"`,
		Short: "Write or refresh this branch's changeset",
		Args:  cobra.MaximumNArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			out := g.out("change")
			p, err := g.open(out)
			if p == nil {
				return err
			}
			if len(args) == 1 {
				o.Intent = args[0]
			}
			r, errs := p.Change(cmd.Context(), o)
			if len(errs) > 0 {
				return fail(out, errs)
			}
			next := "git add " + joinOr(r.Written, "changes/") + " && git commit"
			if o.Verify {
				next = ""
			}
			return out.done(r, r.Errors, false, func(w io.Writer) {
				if o.Verify && len(r.Errors) == 0 {
					fprintf(w, "every changeset matches schema/\n")
				}
				for _, f := range r.Written {
					fprintf(w, "wrote %s\n", f)
				}
			}, next)
		},
	}
	c.Flags().StringVar(&o.Feature, "feature", "", "feature label of the change")
	c.Flags().BoolVar(&o.Update, "update", false, "regenerate this branch's changesets")
	c.Flags().BoolVar(&o.Verify, "verify", false, "only check that every changeset matches schema/")
	c.Flags().StringVar(&o.Ref, "against", "", "target ref for base hashes")
	return c
}

func verifyCmd(g *globals) *cobra.Command {
	var ref string
	c := &cobra.Command{
		Use:   "verify",
		Short: "CI: changesets match, bases match, plan validates, plpgsql_check, profiles resolve",
		RunE: func(cmd *cobra.Command, _ []string) error {
			o := g.out("verify")
			p, err := g.open(o)
			if p == nil {
				return err
			}
			r, errs := p.Verify(cmd.Context(), ref)
			if len(errs) > 0 {
				return fail(o, errs)
			}
			o.warnings = r.Check.Warnings
			return o.done(r, r.Errors, false, func(w io.Writer) {
				printCheck(w, r.Check)
				fprintf(w, "\nplpgsql_check: %d issue(s)\n", len(r.Functions))
				for _, is := range r.Functions {
					fprintf(w, "  %s %s line %d: %s\n", is.Level, is.Node, is.Line, is.Message)
				}
				for _, pr := range r.Profiles {
					fprintf(w, "profile %s: %d shipped, %d left out\n", pr.Profile, len(pr.Shipped), len(pr.LeftOut))
				}
				if len(r.Errors) == 0 {
					fprintf(w, "\nverify: OK\n")
				}
			}, "")
		},
	}
	refFlags(c, &ref, nil)
	return c
}

func showCmd(g *globals) *cobra.Command {
	return &cobra.Command{
		Use:   "show <node>",
		Short: "Node card: definition, hashes, edges, history",
		Args:  cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			o := g.out("show")
			p, err := g.open(o)
			if p == nil {
				return err
			}
			c, errs := p.Show(cmd.Context(), args[0])
			if len(errs) > 0 {
				return fail(o, errs)
			}
			return o.done(c, nil, false, func(w io.Writer) {
				fprintf(w, "%s  (%s)\n", c.ID, pos(c.Pos))
				fprintf(w, "  hash       %s   interface %s\n", c.Hash, c.Iface)
				fprintf(w, "  feature    %s\n", joinOr(nonEmpty(c.Feature), "-"))
				fprintf(w, "  uses       %s\n", joinOr(c.Uses, "-"))
				fprintf(w, "  used by    %s\n", joinOr(c.UsedBy, "-"))
				if len(c.Declared) > 0 {
					fprintf(w, "  declared   %s\n", joinOr(c.Declared, "-"))
				}
				fprintf(w, "  changeset  %s\n", c.Current)
				for _, h := range c.History {
					fprintf(w, "    %s -> %s  %s  (%s)\n", h.Base, h.New, h.Change, h.Changeset)
				}
				fprintf(w, "\n%s\n", c.SQL)
			}, "")
		},
	}
}

func nonEmpty(s string) []string {
	if s == "" {
		return nil
	}
	return []string{s}
}

func logCmd(g *globals) *cobra.Command {
	return &cobra.Command{
		Use:   "log <node>",
		Short: "Per-node history from changesets",
		Args:  cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			o := g.out("log")
			p, err := g.open(o)
			if p == nil {
				return err
			}
			r, errs := p.Log(cmd.Context(), args[0])
			if len(errs) > 0 {
				return fail(o, errs)
			}
			return o.done(r, nil, false, func(w io.Writer) {
				fprintf(w, "%s @ %s (%s)\n", r.Node, r.Hash, r.Current)
				var rows [][]string
				for _, h := range r.History {
					rows = append(rows, []string{h.Changeset, h.Base + " -> " + h.New, h.Change, h.Feature})
				}
				table(w, rows)
			}, "")
		},
	}
}

func blameCmd(g *globals) *cobra.Command {
	return &cobra.Command{
		Use:   "blame <table>",
		Short: "Which changeset and feature produced each part of a table",
		Args:  cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			o := g.out("blame")
			p, err := g.open(o)
			if p == nil {
				return err
			}
			rows, errs := p.Blame(cmd.Context(), args[0])
			if len(errs) > 0 {
				return fail(o, errs)
			}
			return o.done(rows, nil, false, func(w io.Writer) {
				var t [][]string
				for _, r := range rows {
					t = append(t, []string{r.Node, r.Hash, r.Changeset, r.Feature})
				}
				table(w, t)
			}, "")
		},
	}
}

var _ = fmt.Sprint
