// Package cli is the rizome command line.
package cli

import (
	"encoding/json"
	"fmt"
	"io"
	"strings"

	"github.com/sinascience/rizome/internal/core/model"
)

// Exit codes.
const (
	ExitOK      = 0
	ExitBlocked = 1 // the command ran and found blocking problems
	ExitFailed  = 2 // the command could not run
)

// ExitError carries an exit code to main.
type ExitError struct{ Code int }

func (e *ExitError) Error() string { return fmt.Sprintf("exit %d", e.Code) }

type envelope struct {
	Command  string       `json:"command"`
	OK       bool         `json:"ok"`
	Result   any          `json:"result,omitempty"`
	Errors   model.Errors `json:"errors"`
	Warnings model.Errors `json:"warnings"`
	Next     string       `json:"next,omitempty"`
}

// out renders one command's result as text or JSON (AG-6, AG-7).
type out struct {
	w        io.Writer
	json     bool
	strict   bool
	command  string
	warnings model.Errors
}

// done prints the result and returns the exit status. failed means the
// command could not run at all (errs explain why); otherwise errs block.
func (o *out) done(result any, errs model.Errors, failed bool, text func(w io.Writer), next string) error {
	blocking := errs
	if o.strict {
		blocking = append(blocking, o.warnings...)
	}
	if len(errs) > 0 {
		next = errs[0].Fix
	}
	if o.json {
		e := envelope{Command: o.command, OK: len(blocking) == 0, Result: result, Errors: nonNil(errs), Warnings: nonNil(o.warnings), Next: next}
		if failed {
			e.Result = nil
		}
		b, _ := json.MarshalIndent(e, "", "  ")
		fmt.Fprintln(o.w, string(b))
	} else {
		if !failed && text != nil {
			text(o.w)
		}
		if len(o.warnings) > 0 {
			fmt.Fprintln(o.w, "\nwarnings:")
			for _, e := range o.warnings {
				fmt.Fprintln(o.w, "  "+e.Error())
			}
		}
		if len(errs) > 0 {
			fmt.Fprintln(o.w, "\nerrors:")
			for _, e := range errs {
				fmt.Fprintln(o.w, "  "+e.Error())
			}
		}
		if next != "" {
			fmt.Fprintln(o.w, "\nnext: "+next)
		}
	}
	switch {
	case failed:
		return &ExitError{ExitFailed}
	case len(blocking) > 0:
		return &ExitError{ExitBlocked}
	}
	return nil
}

func nonNil(e model.Errors) model.Errors {
	if e == nil {
		return model.Errors{}
	}
	return e
}

// table prints aligned columns.
func table(w io.Writer, rows [][]string) {
	widths := map[int]int{}
	for _, r := range rows {
		for i, c := range r {
			if len([]rune(c)) > widths[i] {
				widths[i] = len([]rune(c))
			}
		}
	}
	for _, r := range rows {
		var b strings.Builder
		for i, c := range r {
			if i == len(r)-1 {
				b.WriteString(c)
				break
			}
			b.WriteString(c + strings.Repeat(" ", widths[i]-len([]rune(c))+2))
		}
		fmt.Fprintln(w, "  "+strings.TrimRight(b.String(), " "))
	}
}

var opSymbol = map[string]string{"created": "+", "changed": "~", "recreated": "*", "removed": "-"}
