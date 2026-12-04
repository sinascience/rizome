package cli

import (
	"fmt"
	"io"
	"os"
	"os/exec"

	"github.com/sinascience/rizome/adapters/postgres"
	"github.com/sinascience/rizome/internal/app"
	"github.com/sinascience/rizome/internal/core/model"
	"github.com/spf13/cobra"
)

func resolveCmd(g *globals) *cobra.Command {
	var all bool
	c := &cobra.Command{
		Use:   "resolve [<profile>] | --all-profiles",
		Short: "Shipped and left-out nodes with reasons",
		Args:  cobra.MaximumNArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			o := g.out("resolve")
			if !all && len(args) == 0 {
				return fail(o, app.Fail(app.CodeBadInput, "name a profile or pass --all-profiles", "rizome resolve clinic-basic"))
			}
			p, err := g.open(o)
			if p == nil {
				return err
			}
			rs, problems, errs := p.Resolve(cmd.Context(), args)
			if len(errs) > 0 {
				return fail(o, errs)
			}
			for _, r := range rs {
				for _, b := range r.Behavioural {
					o.warnings = append(o.warnings, &model.Error{Code: "BEHAVIOURAL_LEFT_OUT", Node: b.Node,
						Msg: "profile " + r.Profile + " leaves out a trigger: " + b.Reason, Fix: "select it, or confirm the behaviour is not needed"})
				}
			}
			return o.done(rs, problems, false, func(w io.Writer) {
				for _, r := range rs {
					fprintf(w, "profile %s (revision %d): %d shipped, %d left out\n", r.Profile, r.Revision, len(r.Shipped), len(r.LeftOut))
					for _, id := range r.Shipped {
						fprintf(w, "  + %s\n", id)
					}
					for _, lo := range r.LeftOut {
						fprintf(w, "  - %s  (%s)\n", lo.Node, lo.Reason)
					}
				}
			}, "")
		},
	}
	c.Flags().BoolVar(&all, "all-profiles", false, "resolve every profile")
	return c
}

func versionCmd(g *globals) *cobra.Command {
	v := &cobra.Command{Use: "version", Short: "Tag versions"}
	v.AddCommand(&cobra.Command{
		Use:   "create <profile> <x.y.z>",
		Short: "Pin a profile's nodes to their hashes (built and checked on scratch)",
		Args:  cobra.ExactArgs(2),
		RunE: func(cmd *cobra.Command, args []string) error {
			o := g.out("version create")
			p, err := g.open(o)
			if p == nil {
				return err
			}
			ver, errs := p.CreateVersion(cmd.Context(), args[0], args[1])
			if len(errs) > 0 {
				return fail(o, errs)
			}
			return o.done(ver, nil, false, func(w io.Writer) {
				fprintf(w, "wrote %s: %d nodes, snapshot %s (%s)\n", ver.File, len(ver.Nodes), ver.Snapshot, ver.Verified)
			}, "git add "+ver.File+" && git commit")
		},
	})
	return v
}

func diffCmd(g *globals) *cobra.Command {
	return &cobra.Command{
		Use:   "diff <profile>/<a>..<b>",
		Short: "Nodes added, changed and removed between versions",
		Args:  cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			o := g.out("diff")
			p, err := g.open(o)
			if p == nil {
				return err
			}
			d, errs := p.DiffVersions(cmd.Context(), args[0])
			if len(errs) > 0 {
				return fail(o, errs)
			}
			return o.done(d, nil, false, func(w io.Writer) {
				fprintf(w, "%s .. %s\n", d.From, d.To)
				for _, id := range d.Added {
					fprintf(w, "  + %s\n", id)
				}
				for _, id := range d.Changed {
					fprintf(w, "  ~ %s\n", id)
				}
				for _, id := range d.Removed {
					fprintf(w, "  - %s\n", id)
				}
			}, "")
		},
	}
}

func bundleCmd(g *globals) *cobra.Command {
	var o app.BundleOptions
	c := &cobra.Command{
		Use:   "bundle <profile>/<x.y.z>",
		Short: "Package a version for offline install (signed)",
		Args:  cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			out := g.out("bundle")
			p, err := g.open(out)
			if p == nil {
				return err
			}
			o.Version, o.RizomeVersion = args[0], Version
			dir, errs := p.Bundle(cmd.Context(), o)
			if len(errs) > 0 {
				return fail(out, errs)
			}
			return out.done(map[string]string{"bundle": dir}, nil, false, func(w io.Writer) {
				fprintf(w, "wrote %s\n", dir)
			}, "rizome plan --bundle "+dir+" --pubkey <key>.pub --db <customer>")
		},
	}
	c.Flags().StringVar(&o.Out, "out", "", "output directory (default: dist/)")
	c.Flags().StringVar(&o.Key, "key", "", "ed25519 private key (default: $RIZOME_SIGNING_KEY)")
	return c
}

func keygenCmd(g *globals) *cobra.Command {
	return &cobra.Command{
		Use:   "keygen [<name>]",
		Short: "Create an ed25519 key pair for signing bundles",
		Args:  cobra.MaximumNArgs(1),
		RunE: func(_ *cobra.Command, args []string) error {
			o := g.out("keygen")
			name := "rizome-signing"
			if len(args) == 1 {
				name = args[0]
			}
			k, pub, errs := app.Keygen(name)
			if len(errs) > 0 {
				return fail(o, errs)
			}
			return o.done(map[string]string{"private": k, "public": pub}, nil, false, func(w io.Writer) {
				fprintf(w, "wrote %s (keep secret, never commit) and %s (give to customers)\n", k, pub)
			}, "")
		},
	}
}

func scratchCmd(g *globals) *cobra.Command {
	s := &cobra.Command{Use: "scratch", Short: "Manage the local scratch Postgres container"}
	var major int
	stop := &cobra.Command{
		Use:   "stop",
		Short: "Remove the scratch container",
		RunE: func(cmd *cobra.Command, _ []string) error {
			o := g.out("scratch stop")
			if err := postgres.StopScratch(cmd.Context(), major); err != nil {
				return fail(o, app.Fail(postgres.CodeScratch, err.Error(), ""))
			}
			return o.done(nil, nil, false, func(w io.Writer) { fprintf(w, "removed rizome-scratch-%d\n", major) }, "")
		},
	}
	stop.Flags().IntVar(&major, "pg", 18, "Postgres major")
	s.AddCommand(stop)
	return s
}

func prCommentCmd(g *globals) *cobra.Command {
	var ref string
	var post bool
	c := &cobra.Command{
		Use:   "pr-comment",
		Short: "Markdown summary of this branch's schema change for the PR",
		RunE: func(cmd *cobra.Command, _ []string) error {
			o := g.out("pr-comment")
			p, err := g.open(o)
			if p == nil {
				return err
			}
			md, errs := p.PRComment(cmd.Context(), ref)
			if len(errs) > 0 {
				return fail(o, errs)
			}
			file, _ := p.Store.WriteFile("pr-comment.md", []byte(md))
			if post {
				if _, err := exec.LookPath("gh"); err != nil {
					return fail(o, app.Fail(app.CodeBadInput, "--post needs the GitHub CLI (gh)", "install gh, or post .rizome/pr-comment.md yourself"))
				}
				c := exec.CommandContext(cmd.Context(), "gh", "pr", "comment", "--edit-last", "--create-if-none", "--body-file", file)
				c.Stdout, c.Stderr = os.Stderr, os.Stderr
				if err := c.Run(); err != nil {
					return fail(o, app.Fail(app.CodeBadInput, "gh pr comment: "+err.Error(), ""))
				}
			}
			return o.done(map[string]string{"markdown": md, "file": file}, nil, false, func(w io.Writer) { fmt.Fprint(w, md) }, "")
		},
	}
	refFlags(c, &ref, nil)
	c.Flags().BoolVar(&post, "post", false, "post it on the current PR with gh")
	return c
}
