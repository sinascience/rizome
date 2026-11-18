package model

import (
	"regexp"
	"strings"
)

// Comment is one line comment from a state file, without the leading "--".
type Comment struct {
	Text string
	Pos  Pos
}

// Annotation is one parsed @rizome:/@engine: annotation.
type Annotation struct {
	Name  string
	Value string
	Pos   Pos
}

// Target says what an annotation is attached to.
type Target int

// Annotation targets.
const (
	TargetStatement Target = iota // a top-level statement
	TargetElement                 // a column or constraint inside CREATE TABLE
)

var (
	annotRe   = regexp.MustCompile(`^@(engine|rizome):([a-z-]+)\s*(.*)$`)
	featureRe = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9_.-]*$`)
)

// P0 annotations, and the ones the PRD defines for later releases.
var (
	knownAnnotations = map[string]bool{"feature": true, "uses": true, "online": true, "requires": true}
	laterAnnotations = map[string]bool{"assert": true, "renamed-from": true}
)

// ParseAnnotations turns a run of comments into annotations. Plain comments
// are ignored. A comment starting with "|" right after an annotation
// continues it (used by requires: "<sql>" then "| <message>").
func ParseAnnotations(comments []Comment) ([]Annotation, Errors) {
	var out []Annotation
	var errs Errors
	last := -1 // index in out of the annotation a "|" line may continue
	for _, c := range comments {
		t := strings.TrimSpace(c.Text)
		if strings.HasPrefix(t, "|") && last >= 0 {
			out[last].Value = strings.TrimSpace(out[last].Value + " " + t)
			continue
		}
		m := annotRe.FindStringSubmatch(t)
		if m == nil {
			last = -1
			if strings.HasPrefix(t, "@engine:") || strings.HasPrefix(t, "@rizome:") {
				errs = append(errs, &Error{Code: CodeBadAnnotation, Pos: c.Pos,
					Msg: "cannot read annotation " + quote(t), Fix: "write it as -- @rizome:<name> <value>"})
			}
			continue
		}
		name, value := m[2], strings.TrimSpace(m[3])
		switch {
		case laterAnnotations[name]:
			errs = append(errs, &Error{Code: CodeUnsupportedAnnot, Pos: c.Pos,
				Msg: "annotation @rizome:" + name + " is not supported in this release", Fix: "remove it"})
			last = -1
			continue
		case !knownAnnotations[name]:
			errs = append(errs, &Error{Code: CodeUnknownAnnotation, Pos: c.Pos,
				Msg: "unknown annotation @" + m[1] + ":" + name, Fix: "use one of feature, uses, online, requires"})
			last = -1
			continue
		}
		out = append(out, Annotation{Name: name, Value: value, Pos: c.Pos})
		last = len(out) - 1
	}
	return out, errs
}

// Apply validates annotations for a node and sets its fields.
func Apply(n *Node, anns []Annotation, t Target) Errors {
	var errs Errors
	bad := func(a Annotation, code, msg, fix string) {
		errs = append(errs, &Error{Code: code, Node: n.ID, Pos: a.Pos, Msg: msg, Fix: fix})
	}
	for _, a := range anns {
		if t == TargetElement && a.Name != "feature" {
			bad(a, CodeMisplacedAnnotation, "@rizome:"+a.Name+" cannot be set on a column or constraint",
				"move it above the CREATE statement")
			continue
		}
		switch a.Name {
		case "feature":
			switch {
			case n.Feature != "":
				bad(a, CodeBadAnnotation, "node already has feature "+quote(n.Feature), "keep one @rizome:feature per node")
			case !featureRe.MatchString(a.Value):
				bad(a, CodeBadAnnotation, "feature label "+quote(a.Value)+" is not a single word",
					"use letters, digits, '-', '_' or '.', e.g. -- @rizome:feature billing")
			default:
				n.Feature = a.Value
			}
		case "uses":
			for _, id := range splitTop(a.Value) {
				id = strings.TrimSpace(id)
				if _, ok := ParseID(id); !ok {
					bad(a, CodeBadAnnotation, "uses "+quote(id)+" is not a node ID",
						"write node IDs like column:public.account.email, separated by commas")
					continue
				}
				n.Uses = append(n.Uses, id)
			}
		case "online":
			switch {
			case n.Kind != KindIndex:
				bad(a, CodeMisplacedAnnotation, "@rizome:online applies to indexes only", "remove it")
			case a.Value != "":
				bad(a, CodeBadAnnotation, "@rizome:online takes no value", "write -- @rizome:online")
			default:
				n.Online = true
			}
		case "requires":
			r, ok := splitRequirement(a.Value)
			if !ok {
				bad(a, CodeBadAnnotation, "@rizome:requires needs a query and a message",
					"write -- @rizome:requires <sql> | <message>")
				continue
			}
			n.Requires = append(n.Requires, r)
		}
	}
	return errs
}

// splitRequirement splits "<sql> | <message>" on the last single "|"
// ("||" is SQL string concatenation, not a separator).
func splitRequirement(v string) (Requirement, bool) {
	for i := len(v) - 1; i >= 0; i-- {
		if v[i] != '|' || (i > 0 && v[i-1] == '|') || (i+1 < len(v) && v[i+1] == '|') {
			continue
		}
		sql, msg := strings.TrimSpace(v[:i]), strings.TrimSpace(v[i+1:])
		return Requirement{SQL: sql, Message: msg}, sql != "" && msg != ""
	}
	return Requirement{}, false
}

// splitTop splits on commas outside parentheses, so function IDs like
// function:public.f(integer,text) stay whole.
func splitTop(v string) []string {
	var out []string
	depth, start := 0, 0
	for i, c := range v {
		switch c {
		case '(':
			depth++
		case ')':
			depth--
		case ',':
			if depth == 0 {
				out = append(out, v[start:i])
				start = i + 1
			}
		}
	}
	return append(out, v[start:])
}

func quote(s string) string { return "\"" + s + "\"" }
