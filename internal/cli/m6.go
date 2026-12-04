package cli

import (
	"io"
	"os"
	"strings"

	"github.com/sinascience/rizome/internal/app"
	"github.com/spf13/cobra"
)

func initCmd(g *globals) *cobra.Command {
	var o app.InitOptions
	var agents string
	c := &cobra.Command{
		Use:   "init [<dir>]",
		Short: "Create rizome.hcl, folders, .gitignore, CI, hook and agent skill",
		Args:  cobra.MaximumNArgs(1),
		RunE: func(_ *cobra.Command, args []string) error {
			out := g.out("init")
			o.Dir = g.project
			if len(args) == 1 {
				o.Dir = args[0]
			}
			if agents != "" {
				o.Agents = strings.Split(agents, ",")
			}
			r, errs := app.Init(o)
			if len(errs) > 0 {
				return fail(out, errs)
			}
			return out.done(r, nil, false, func(w io.Writer) {
				for _, f := range r.Written {
					fprintf(w, "wrote %s\n", f)
				}
				for _, f := range r.Skipped {
					fprintf(w, "kept  %s (exists)\n", f)
				}
			}, "add CREATE statements under schema/, then rizome check")
		},
	}
	c.Flags().StringVar(&o.Name, "name", "", "project name (default: the directory name)")
	c.Flags().StringVar(&o.CI, "ci", "none", "CI template: github, gitlab or none")
	c.Flags().StringVar(&o.Hooks, "hooks", "none", "pre-push hook: git, lefthook or none")
	c.Flags().StringVar(&agents, "agents", "none", "agent rules: claude,cursor,codex or none")
	return c
}

func hooksCmd(g *globals) *cobra.Command {
	h := &cobra.Command{Use: "hooks", Short: "Pre-push hook"}
	var kind string
	install := &cobra.Command{
		Use:   "install",
		Short: "(Re)install the pre-push hook after a clone",
		RunE: func(_ *cobra.Command, _ []string) error {
			o := g.out("hooks install")
			p, err := g.open(o)
			if p == nil {
				return err
			}
			files, errs := p.InstallHooks(kind)
			if len(errs) > 0 {
				return fail(o, errs)
			}
			return o.done(files, nil, false, func(w io.Writer) {
				for _, f := range files {
					fprintf(w, "wrote %s\n", f)
				}
			}, "")
		},
	}
	install.Flags().StringVar(&kind, "kind", "git", "git or lefthook")
	h.AddCommand(install)
	return h
}

func ciCmd(g *globals) *cobra.Command {
	c := &cobra.Command{Use: "ci", Short: "CI templates"}
	c.AddCommand(&cobra.Command{
		Use:   "init <github|gitlab>",
		Short: "Add or regenerate the CI template",
		Args:  cobra.ExactArgs(1),
		RunE: func(_ *cobra.Command, args []string) error {
			o := g.out("ci init")
			p, err := g.open(o)
			if p == nil {
				return err
			}
			path, errs := p.InstallCI(args[0])
			if len(errs) > 0 {
				return fail(o, errs)
			}
			return o.done(map[string]string{"file": path}, nil, false, func(w io.Writer) { fprintf(w, "wrote %s\n", path) }, "")
		},
	})
	return c
}

func renderCmd(g *globals) *cobra.Command {
	var format, prof, file string
	c := &cobra.Command{
		Use:   "render --format sql|hcl|mermaid-erd|mermaid-graph",
		Short: "Other views of the model",
		RunE: func(cmd *cobra.Command, _ []string) error {
			o := g.out("render")
			p, err := g.open(o)
			if p == nil {
				return err
			}
			text, errs := p.Render(cmd.Context(), format, prof)
			if len(errs) > 0 {
				return fail(o, errs)
			}
			if file != "" {
				if err := os.WriteFile(file, []byte(text), 0o644); err != nil {
					return fail(o, app.Fail(app.CodeFiles, err.Error(), ""))
				}
			}
			return o.done(map[string]string{"format": format, "text": text}, nil, false, func(w io.Writer) {
				if file == "" {
					fprintf(w, "%s", text)
				} else {
					fprintf(w, "wrote %s\n", file)
				}
			}, "")
		},
	}
	c.Flags().StringVar(&format, "format", "sql", "sql, hcl, mermaid-erd or mermaid-graph")
	c.Flags().StringVar(&prof, "profile", "", "limit to a profile")
	c.Flags().StringVarP(&file, "out", "o", "", "write to a file")
	return c
}
