// Package config reads rizome.hcl, the hand-written project config.
package config

import (
	"fmt"
	"os"
	"path/filepath"
	"strconv"

	"github.com/hashicorp/hcl/v2"
	"github.com/hashicorp/hcl/v2/gohcl"
	"github.com/hashicorp/hcl/v2/hclparse"
	"github.com/zclconf/go-cty/cty"
	"github.com/zclconf/go-cty/cty/function"
)

// FileName is the config file name. Always rizome.hcl.
const FileName = "rizome.hcl"

// Config is rizome.hcl.
type Config struct {
	Project   Project    `hcl:"project,block"`
	Planner   *Planner   `hcl:"planner,block"`
	Executors []Executor `hcl:"executor,block"`
	Scratch   *Scratch   `hcl:"scratch,block"`
	Drift     *Drift     `hcl:"drift,block"`
	Targets   []Target   `hcl:"target,block"`

	Dir string // directory holding rizome.hcl
}

// Project block.
type Project struct {
	Name        string `hcl:"name,label"`
	Postgres    string `hcl:"postgres,optional"` // reference major for hashes
	SchemaDir   string `hcl:"schema_dir,optional"`
	ChangesDir  string `hcl:"changes_dir,optional"`
	ProfilesDir string `hcl:"profiles_dir,optional"`
	VersionsDir string `hcl:"versions_dir,optional"`
	Base        string `hcl:"base,optional"` // target ref for bases, default "main"
}

// Planner block (only pg-schema-diff is supported).
type Planner struct {
	Backend string `hcl:"backend,optional"`
}

// Executor block (rewrite executors are not part of this release).
type Executor struct {
	Name    string `hcl:"name,label"`
	Backend string `hcl:"backend,optional"`
}

// Scratch block: a local server (url) or a docker image.
type Scratch struct {
	Image string `hcl:"image,optional"`
	URL   string `hcl:"url,optional"`
}

// Drift block.
type Drift struct {
	Ignore []string `hcl:"ignore,optional"`
}

// Target is a database rizome plans against and applies to.
type Target struct {
	Name            string `hcl:"name,label"`
	URL             string `hcl:"url"`
	AllowForce      bool   `hcl:"allow_force,optional"`
	RequireApproval bool   `hcl:"require_approval,optional"`
	Trusted         bool   `hcl:"trusted,optional"` // may be pulled from
	Profile         string `hcl:"profile,optional"` // default selection for plan/apply
}

// envFunc implements env("NAME") in rizome.hcl; unset variables are "".
var envFunc = function.New(&function.Spec{
	Params: []function.Parameter{{Name: "name", Type: cty.String}},
	Type:   function.StaticReturnType(cty.String),
	Impl: func(args []cty.Value, _ cty.Type) (cty.Value, error) {
		return cty.StringVal(os.Getenv(args[0].AsString())), nil
	},
})

// Load reads dir/rizome.hcl.
func Load(dir string) (*Config, error) {
	path := filepath.Join(dir, FileName)
	f, diags := hclparse.NewParser().ParseHCLFile(path)
	if diags.HasErrors() {
		return nil, fmt.Errorf("%s", diags.Error())
	}
	var c Config
	ctx := &hcl.EvalContext{Functions: map[string]function.Function{"env": envFunc}}
	if diags := gohcl.DecodeBody(f.Body, ctx, &c); diags.HasErrors() {
		return nil, fmt.Errorf("%s", diags.Error())
	}
	c.Dir = dir
	p := &c.Project
	def := func(s *string, v string) {
		if *s == "" {
			*s = v
		}
	}
	def(&p.SchemaDir, "schema")
	def(&p.ChangesDir, "changes")
	def(&p.ProfilesDir, "profiles")
	def(&p.VersionsDir, "versions")
	def(&p.Base, "main")
	def(&p.Postgres, "18")
	if _, err := strconv.Atoi(p.Postgres); err != nil {
		return nil, fmt.Errorf("%s: project.postgres must be a major version like \"18\"", path)
	}
	if c.Planner != nil && c.Planner.Backend != "" && c.Planner.Backend != "pg-schema-diff" {
		return nil, fmt.Errorf("%s: planner backend %q is not supported; use \"pg-schema-diff\"", path, c.Planner.Backend)
	}
	return &c, nil
}

// Major is the reference Postgres major hashes are computed on.
func (c *Config) Major() int {
	n, _ := strconv.Atoi(c.Project.Postgres)
	return n
}

// Target finds a target by name.
func (c *Config) Target(name string) *Target {
	for i := range c.Targets {
		if c.Targets[i].Name == name {
			return &c.Targets[i]
		}
	}
	return nil
}

// Template is the rizome.hcl written by rizome init.
func Template(name string) string {
	return `# Project config. Hand-written, committed. Rarely changes.

project "` + name + `" {
  postgres     = "18"        # reference major: hashes are computed on this version
  schema_dir   = "schema"
  changes_dir  = "changes"
  profiles_dir = "profiles"
  versions_dir = "versions"
  base         = "main"      # branch changesets take their base hashes from
}

planner {
  backend = "pg-schema-diff"
}

# Throwaway Postgres for check, verify and plan (ships with plpgsql_check).
# Default: a local docker container built from the rizome scratch image.
# scratch {
#   url = env("RIZOME_SCRATCH_URL")   # or a local server you manage
# }

# Objects that exist on purpose outside the schema, so they are not drift
drift {
  ignore = []
}

target "local" {
  url         = env("LOCAL_DATABASE_URL")
  allow_force = true
  trusted     = true   # rizome pull may import from it
}
`
}
