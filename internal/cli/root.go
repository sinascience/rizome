package cli

import (
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"strings"

	"github.com/sinascience/rizome/internal/app"
	"github.com/sinascience/rizome/internal/core/model"
	"github.com/spf13/cobra"
)

// Version is the rizome version, set at build time.
var Version = "0.1.0-dev"

type globals struct {
	json    bool
	project string
	stdout  io.Writer
	stderr  io.Writer
}

// Run executes rizome with args and returns the exit code.
func Run(ctx context.Context, args []string, stdout, stderr io.Writer) int {
	g := &globals{stdout: stdout, stderr: stderr}
	root := &cobra.Command{
		Use:           "rizome",
		Short:         "Version control for database schemas, per node",
		SilenceUsage:  true,
		SilenceErrors: true,
		Version:       Version,
	}
	root.PersistentFlags().BoolVar(&g.json, "json", false, "print the result as JSON (stable error codes)")
	root.PersistentFlags().StringVarP(&g.project, "project", "C", ".", "project directory (holds rizome.hcl)")
	root.SetArgs(args)
	root.SetOut(stdout)
	root.SetErr(stderr)
	for _, c := range []*cobra.Command{
		checkCmd(g), changeCmd(g), verifyCmd(g), showCmd(g), logCmd(g), blameCmd(g),
		planCmd(g), applyCmd(g), statusCmd(g), pullCmd(g), forceCmd(g), hashesCmd(g),
		resolveCmd(g), versionCmd(g), diffCmd(g), bundleCmd(g), keygenCmd(g),
		initCmd(g), hooksCmd(g), ciCmd(g), renderCmd(g), prCommentCmd(g), scratchCmd(g),
	} {
		root.AddCommand(c)
	}
	err := root.ExecuteContext(ctx)
	if err == nil {
		return ExitOK
	}
	var ee *ExitError
	if errors.As(err, &ee) {
		return ee.Code
	}
	// cobra usage errors (unknown flag, missing argument)
	o := &out{w: stdout, json: g.json, command: "rizome"}
	_ = o.done(nil, app.Fail(app.CodeBadInput, err.Error(), "rizome --help"), true, nil, "")
	return ExitFailed
}

func (g *globals) out(cmd string) *out { return &out{w: g.stdout, json: g.json, command: cmd} }

// open loads the project or prints why it cannot.
func (g *globals) open(o *out) (*app.Project, error) {
	progress := g.stderr
	if g.json {
		progress = io.Discard
	}
	p, errs := app.Open(g.project, progress)
	if len(errs) > 0 {
		return nil, o.done(nil, errs, true, nil, "")
	}
	return p, nil
}

func fail(o *out, errs model.Errors) error { return o.done(nil, errs, true, nil, "") }

func pos(p model.Pos) string {
	if p.File == "" {
		return ""
	}
	return p.String()
}

func fprintf(w io.Writer, format string, a ...any) { fmt.Fprintf(w, format, a...) }

func joinOr(xs []string, empty string) string {
	if len(xs) == 0 {
		return empty
	}
	return strings.Join(xs, ", ")
}

// Main is the entry point used by cmd/rizome.
func Main() {
	os.Exit(Run(context.Background(), os.Args[1:], os.Stdout, os.Stderr))
}
