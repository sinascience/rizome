// Package hclfile reads and writes the HCL files rizome generates
// (changesets, profiles, versions) deterministically.
package hclfile

import (
	"fmt"
	"slices"
	"strings"

	"github.com/hashicorp/hcl/v2"
	"github.com/hashicorp/hcl/v2/gohcl"
	"github.com/hashicorp/hcl/v2/hclsyntax"
)

// Decode parses src into v (a gohcl-tagged struct).
func Decode(name string, src []byte, v any) error {
	f, diags := hclsyntax.ParseConfig(src, name, hcl.Pos{Line: 1, Column: 1})
	if diags.HasErrors() {
		return fmt.Errorf("%s", diags.Error())
	}
	if diags := gohcl.DecodeBody(f.Body, nil, v); diags.HasErrors() {
		return fmt.Errorf("%s", diags.Error())
	}
	return nil
}

func escape(s string) string {
	s = strings.ReplaceAll(s, "${", "$${")
	return strings.ReplaceAll(s, "%{", "%%{")
}

// Quote renders an HCL string literal.
func Quote(s string) string {
	r := strings.NewReplacer(`\`, `\\`, `"`, `\"`, "\n", `\n`, "\r", `\r`, "\t", `\t`)
	return `"` + escape(r.Replace(s)) + `"`
}

// List renders a list of strings.
func List(xs []string) string {
	q := make([]string, len(xs))
	for i, x := range xs {
		q[i] = Quote(x)
	}
	return "[" + strings.Join(q, ", ") + "]"
}

// Heredoc renders multi-line text with the given marker.
func Heredoc(marker, text string) string {
	return "<<" + marker + "\n" + escape(strings.TrimRight(text, "\n")) + "\n" + marker
}

// Writer builds HCL text with aligned attributes.
type Writer struct {
	b      strings.Builder
	indent string
}

// Attrs writes "name = value" lines aligned on "=". Empty values are skipped.
func (w *Writer) Attrs(kv ...[2]string) {
	width := 0
	for _, p := range kv {
		if p[1] != "" && len(p[0]) > width {
			width = len(p[0])
		}
	}
	for _, p := range kv {
		if p[1] == "" {
			continue
		}
		fmt.Fprintf(&w.b, "%s%-*s = %s\n", w.indent, width, p[0], p[1])
	}
}

// Line writes a raw line at the current indent ("" writes a blank line).
func (w *Writer) Line(s string) {
	if s == "" {
		w.b.WriteString("\n")
		return
	}
	w.b.WriteString(w.indent + s + "\n")
}

// Open starts a block.
func (w *Writer) Open(header string) { w.Line(header + " {"); w.indent += "  " }

// Close ends a block.
func (w *Writer) Close() { w.indent = w.indent[:len(w.indent)-2]; w.Line("}") }

// Map writes a map attribute with sorted keys.
func (w *Writer) Map(name string, m map[string]string) {
	keys := make([]string, 0, len(m))
	width := 0
	for k := range m {
		keys = append(keys, k)
		if len(k)+2 > width {
			width = len(k) + 2
		}
	}
	slices.Sort(keys)
	w.Line(name + " = {")
	for _, k := range keys {
		fmt.Fprintf(&w.b, "%s  %-*s = %s\n", w.indent, width, Quote(k), Quote(m[k]))
	}
	w.Line("}")
}

func (w *Writer) String() string { return w.b.String() }
