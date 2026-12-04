// Package profile reads profiles (named node selections) and resolves them
// against a schema tree with the PRD 8.1 selection rules.
package profile

import (
	"errors"
	"fmt"
	"io/fs"
	"path"
	"slices"
	"strings"

	"github.com/sinascience/rizome/internal/core/graph"
	"github.com/sinascience/rizome/internal/core/hclfile"
	"github.com/sinascience/rizome/internal/core/model"
)

// Base is the built-in profile that selects every node (VR-3).
const Base = "base"

// Profile is profiles/<name>.profile.
type Profile struct {
	Name        string   `hcl:"name,label" json:"name"`
	Revision    int      `hcl:"revision,optional" json:"revision"`
	Description string   `hcl:"description,optional" json:"description,omitempty"`
	Extends     string   `hcl:"extends,optional" json:"extends,omitempty"`
	Features    []string `hcl:"features,optional" json:"features,omitempty"`
	Nodes       []string `hcl:"nodes,optional" json:"nodes,omitempty"`
	Exclude     []string `hcl:"exclude,optional" json:"exclude,omitempty"`

	File string `json:"file"`
}

// Load reads every profile in dir, keyed by name.
func Load(fsys fs.FS, dir string) (map[string]*Profile, error) {
	entries, err := fs.ReadDir(fsys, dir)
	if errors.Is(err, fs.ErrNotExist) {
		return map[string]*Profile{}, nil
	}
	if err != nil {
		return nil, err
	}
	out := map[string]*Profile{}
	for _, e := range entries {
		if e.IsDir() || !strings.HasSuffix(e.Name(), ".profile") {
			continue
		}
		p := path.Join(dir, e.Name())
		b, err := fs.ReadFile(fsys, p)
		if err != nil {
			return nil, err
		}
		var f struct {
			Profiles []Profile `hcl:"profile,block"`
		}
		if err := hclfile.Decode(p, b, &f); err != nil {
			return nil, err
		}
		for i := range f.Profiles {
			pr := f.Profiles[i]
			pr.File = p
			if pr.Name == Base {
				return nil, fmt.Errorf("%s: %q is reserved for the whole base schema", p, Base)
			}
			if out[pr.Name] != nil {
				return nil, fmt.Errorf("%s: profile %q is also defined in %s", p, pr.Name, out[pr.Name].File)
			}
			out[pr.Name] = &pr
		}
	}
	return out, nil
}

// Names returns profile names, sorted.
func Names(all map[string]*Profile) []string {
	out := make([]string, 0, len(all))
	for n := range all {
		out = append(out, n)
	}
	slices.Sort(out)
	return out
}

// LeftOut is a node a profile does not ship, with the reason.
type LeftOut struct {
	Node   string `json:"node"`
	Reason string `json:"reason"`
}

// Resolution is what a profile ships (PF-4).
type Resolution struct {
	Profile     string    `json:"profile"`
	Revision    int       `json:"revision"`
	Shipped     []string  `json:"shipped"`
	LeftOut     []LeftOut `json:"left_out"`
	Behavioural []LeftOut `json:"behavioural_left_out,omitempty"` // triggers (FN-7)
	Refused     []LeftOut `json:"refused,omitempty"`              // explicitly selected but cannot ship
}

// Codes for profile problems.
const (
	CodeUnknownProfile = "UNKNOWN_PROFILE"
	CodeProfileCycle   = "PROFILE_CYCLE"
	CodeUnknownNode    = "UNKNOWN_NODE"
	CodeRefused        = "SELECTION_REFUSED"
)

// Resolve applies the selection rules: nodes are opt-in (by feature or ID),
// a node ships only if everything it uses ships, and exclusion cascades.
// Nothing is ever added silently.
func Resolve(name string, all map[string]*Profile, t *graph.Tree) (*Resolution, model.Errors) {
	r := &Resolution{Profile: name}
	features, nodes, exclude := map[string]bool{}, map[string]bool{}, map[string]bool{}
	all = withBase(all)
	var errs model.Errors
	seen := map[string]bool{}
	for n := name; n != ""; {
		p := all[n]
		if p == nil {
			return nil, model.Errors{{Code: CodeUnknownProfile, Msg: "profile " + n + " does not exist", Fix: "check profiles/ or extends"}}
		}
		if seen[n] {
			return nil, model.Errors{{Code: CodeProfileCycle, Pos: model.Pos{File: p.File}, Msg: "extends loops back to " + n, Fix: "remove one extends"}}
		}
		seen[n] = true
		if n == name {
			r.Revision = p.Revision
		}
		for _, f := range p.Features {
			features[f] = true
		}
		for _, id := range p.Nodes {
			nodes[id] = true
			if id != "*" && t.Nodes[id] == nil {
				errs = append(errs, &model.Error{Code: CodeUnknownNode, Node: id, Pos: model.Pos{File: p.File},
					Msg: "profile " + p.Name + " selects a node that is not in the schema", Fix: "fix the ID in " + p.File})
			}
		}
		for _, id := range p.Exclude {
			exclude[id] = true
		}
		n = p.Extends
	}
	ship := map[string]bool{}
	reason := map[string]string{}
	for _, id := range t.Order {
		n := t.Nodes[id]
		switch {
		case exclude[id]:
			reason[id] = "excluded by the profile"
		case nodes[id] || nodes["*"] || (n.Feature != "" && features[n.Feature]):
			ship[id] = true
		case n.Feature == "":
			reason[id] = "no feature label and not selected by ID"
		default:
			reason[id] = "feature " + n.Feature + " is not selected"
		}
		if !ship[id] {
			continue
		}
		for _, u := range n.Uses {
			if t.Nodes[u] != nil && !ship[u] {
				ship[id] = false
				why := "needs " + u
				if f := t.Nodes[u].Feature; f != "" {
					why += " from feature " + f
				}
				reason[id] = why
				if nodes[id] {
					r.Refused = append(r.Refused, LeftOut{Node: id, Reason: why})
					errs = append(errs, &model.Error{Code: CodeRefused, Node: id, Pos: model.Pos{File: all[name].File},
						Msg: "selected explicitly but " + why, Fix: "select " + u + " too, or drop " + id + " from the profile"})
				}
				break
			}
		}
	}
	for _, id := range t.Order {
		if ship[id] {
			r.Shipped = append(r.Shipped, id)
			continue
		}
		lo := LeftOut{Node: id, Reason: reason[id]}
		r.LeftOut = append(r.LeftOut, lo)
		if t.Nodes[id].Kind == model.KindTrigger {
			r.Behavioural = append(r.Behavioural, lo)
		}
	}
	return r, errs
}

func withBase(all map[string]*Profile) map[string]*Profile {
	out := map[string]*Profile{Base: {Name: Base, Nodes: []string{"*"}}}
	for k, v := range all {
		out[k] = v
	}
	return out
}

// Ships reports whether the resolution ships id.
func (r *Resolution) Ships(id string) bool { return slices.Contains(r.Shipped, id) }
