// Package app runs Rizome's commands: it wires the database-neutral core
// to the Postgres adapter, Git and the local store.
package app

import (
	"context"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"time"

	"github.com/sinascience/rizome/adapters/postgres"
	"github.com/sinascience/rizome/internal/config"
	"github.com/sinascience/rizome/internal/core/changeset"
	"github.com/sinascience/rizome/internal/core/graph"
	"github.com/sinascience/rizome/internal/core/model"
	"github.com/sinascience/rizome/internal/core/profile"
	"github.com/sinascience/rizome/internal/core/state"
	"github.com/sinascience/rizome/internal/core/version"
	"github.com/sinascience/rizome/internal/gitfs"
)

// Error codes of the app layer.
const (
	CodeNoProject   = "NO_PROJECT"
	CodeConfig      = "CONFIG_INVALID"
	CodeGit         = "GIT_UNAVAILABLE"
	CodeFiles       = "FILE_INVALID"
	CodeNoTarget    = "UNKNOWN_TARGET"
	CodeNotAllowed  = "NOT_ALLOWED"
	CodeNoChangeset = "CHANGESET_MISSING"
	CodeStale       = "CHANGESET_STALE"
	CodeConflict    = "BASE_CONFLICT"
	CodeExists      = "ALREADY_EXISTS"
	CodeBadInput    = "BAD_INPUT"
	CodeSequence    = "SEQUENCE_NOT_SERIAL"
)

// Fail wraps a single error into Errors.
func Fail(code, msg, fix string) model.Errors {
	return model.Errors{{Code: code, Msg: msg, Fix: fix}}
}

// Project is one schema project (the folder holding rizome.hcl).
type Project struct {
	Dir      string
	Cfg      *config.Config
	Repo     *gitfs.Repo // nil outside Git
	Store    *state.Store
	Progress io.Writer // progress messages (stderr)
	Now      func() time.Time

	scratches map[int]*postgres.Scratch
}

// Find locates rizome.hcl in dir, dir/db or a parent of dir.
func Find(dir string) (string, error) {
	abs, err := filepath.Abs(dir)
	if err != nil {
		return "", err
	}
	for d := abs; ; d = filepath.Dir(d) {
		for _, cand := range []string{d, filepath.Join(d, "db")} {
			if _, err := os.Stat(filepath.Join(cand, config.FileName)); err == nil {
				return cand, nil
			}
		}
		if filepath.Dir(d) == d {
			return "", fmt.Errorf("no %s in %s or its parents", config.FileName, abs)
		}
	}
}

// Open loads the project around dir.
func Open(dir string, log io.Writer) (*Project, model.Errors) {
	root, err := Find(dir)
	if err != nil {
		return nil, Fail(CodeNoProject, err.Error(), "run rizome init, or pass --project <dir>")
	}
	cfg, err := config.Load(root)
	if err != nil {
		return nil, Fail(CodeConfig, err.Error(), "fix "+config.FileName)
	}
	repo, err := gitfs.Open(root)
	if err != nil {
		return nil, Fail(CodeGit, err.Error(), "")
	}
	return &Project{Dir: root, Cfg: cfg, Repo: repo, Store: state.Open(root), Progress: log, Now: time.Now,
		scratches: map[int]*postgres.Scratch{}}, nil
}

func (p *Project) logf(format string, args ...any) {
	if p.Progress != nil {
		fmt.Fprintf(p.Progress, format+"\n", args...)
	}
}

// UseCache moves the local store (used for bundles: the cache must never
// live inside, or be trusted from, a signed bundle).
func (p *Project) UseCache(dir string) { p.Store = state.Open(dir) }

// UseScratch makes the project use s for its major (tests, embedding).
func (p *Project) UseScratch(s *postgres.Scratch) { p.scratches[s.Major] = s }

// Scratch returns the scratch server for a Postgres major.
func (p *Project) Scratch(ctx context.Context, major int) (*postgres.Scratch, error) {
	if s := p.scratches[major]; s != nil {
		return s, nil
	}
	var s *postgres.Scratch
	var err error
	if p.Cfg.Scratch != nil && p.Cfg.Scratch.URL != "" {
		s, err = postgres.OpenScratch(ctx, p.Cfg.Scratch.URL)
		if err == nil && s.Major != major {
			err = fmt.Errorf("scratch server is Postgres %d, but %d is needed; unset scratch.url to use docker", s.Major, major)
		}
	} else {
		image := ""
		if p.Cfg.Scratch != nil && major == p.Cfg.Major() {
			image = p.Cfg.Scratch.Image
		}
		p.logf("scratch: Postgres %d in docker container rizome-scratch-%d", major, major)
		s, err = postgres.StartScratch(ctx, image, major)
	}
	if err != nil {
		return nil, err
	}
	p.scratches[major] = s
	return s, nil
}

func scratchErr(err error) model.Errors {
	return Fail(postgres.CodeScratch, err.Error(), "start Docker (rizome runs a local scratch container), or set scratch.url to a local Postgres")
}

// Source is the project's files at one point: the working tree or a commit.
type Source struct {
	Name   string `json:"name"`
	Commit string `json:"commit,omitempty"`
	FS     fs.FS  `json:"-"`
}

// WorkingTree is the files on disk.
func (p *Project) WorkingTree() Source { return Source{Name: "working tree", FS: os.DirFS(p.Dir)} }

// At returns the project at a Git ref.
func (p *Project) At(ref string) (Source, model.Errors) {
	if p.Repo == nil {
		return Source{}, Fail(CodeGit, "the project is not in a Git repository", "git init, or run without a ref")
	}
	h, err := p.Repo.Resolve(ref)
	if err != nil {
		return Source{}, Fail(CodeGit, err.Error(), "fetch the ref (git fetch origin "+ref+")")
	}
	f, err := p.Repo.FS(h)
	if err != nil {
		return Source{}, Fail(CodeGit, err.Error(), "")
	}
	return Source{Name: ref + "@" + h.String()[:7], Commit: h.String(), FS: f}, nil
}

// MergeBase returns the project at the merge base of HEAD and ref.
func (p *Project) MergeBase(ref string) (Source, model.Errors) {
	if p.Repo == nil || !p.Repo.HasHead() {
		return Source{}, Fail(CodeGit, "no Git history to take base hashes from", "commit first (git commit)")
	}
	head, _ := p.Repo.Head()
	other, err := p.Repo.Resolve(ref)
	if err != nil {
		return Source{}, Fail(CodeGit, err.Error(), "fetch the ref, or set project.base in rizome.hcl")
	}
	mb, err := p.Repo.MergeBase(head, other)
	if err != nil {
		return Source{}, Fail(CodeGit, err.Error(), "")
	}
	src, errs := p.At(mb.String())
	src.Name = "merge base with " + ref + "@" + mb.String()[:7]
	return src, errs
}

// Loaded is everything read from one Source.
type Loaded struct {
	Source     Source                      `json:"source"`
	Schema     *model.Schema               `json:"-"`
	Tree       *graph.Tree                 `json:"-"`
	Changesets []*changeset.Changeset      `json:"-"`
	Profiles   map[string]*profile.Profile `json:"-"`
	Versions   []*version.Version          `json:"-"`
}

// Load parses a source, computes its tree (cached in .rizome/objects, or
// built on the scratch database) and reads its changesets, profiles and versions.
func (p *Project) Load(ctx context.Context, src Source) (*Loaded, model.Errors) {
	pr := p.Cfg.Project
	l := &Loaded{Source: src}
	var err error
	if l.Changesets, err = changeset.Load(src.FS, pr.ChangesDir); err != nil {
		return nil, Fail(CodeFiles, err.Error(), "fix the changeset file, or regenerate it with rizome change --update")
	}
	if l.Profiles, err = profile.Load(src.FS, pr.ProfilesDir); err != nil {
		return nil, Fail(CodeFiles, err.Error(), "fix the profile file")
	}
	if l.Versions, err = version.Load(src.FS, pr.VersionsDir); err != nil {
		return nil, Fail(CodeFiles, err.Error(), "version files are generated; restore it from Git")
	}
	sch, perr := postgres.ParseDir(src.FS, pr.SchemaDir)
	if perr != nil {
		var me model.Errors
		if errors.As(perr, &me) {
			return nil, me
		}
		if errors.Is(perr, fs.ErrNotExist) {
			sch = model.NewSchema()
		} else {
			return nil, Fail(CodeFiles, perr.Error(), "")
		}
	}
	l.Schema = sch
	files, err := state.ReadDir(src.FS, pr.SchemaDir)
	if err != nil {
		return nil, Fail(CodeFiles, err.Error(), "")
	}
	key := state.Key(fmt.Sprintf("tree/v1/pg%d", p.Cfg.Major()), files)
	var t graph.Tree
	if p.Store.Get(key, &t) {
		l.Tree = &t
		return l, nil
	}
	s, err := p.Scratch(ctx, p.Cfg.Major())
	if err != nil {
		return nil, scratchErr(err)
	}
	db, err := s.Create(ctx)
	if err != nil {
		return nil, scratchErr(err)
	}
	defer db.Drop()
	a, errs := postgres.Analyze(ctx, db, sch)
	if len(errs) > 0 {
		return nil, errs
	}
	l.Tree = graph.NewTree(a.Catalog.Graph, a.Order, a.Verified, a.Warnings)
	p.Store.Put(key, l.Tree)
	return l, nil
}

// Build builds a schema on a scratch database of the given major, then
// prunes the nodes keep rejects (profiles). The caller drops the database.
func (p *Project) Build(ctx context.Context, major int, sch *model.Schema, keep func(string) bool) (*postgres.TempDB, model.Errors) {
	s, err := p.Scratch(ctx, major)
	if err != nil {
		return nil, scratchErr(err)
	}
	db, err := s.Create(ctx)
	if err != nil {
		return nil, scratchErr(err)
	}
	if errs := postgres.Build(ctx, db.DB, sch); len(errs) > 0 {
		db.Drop()
		return nil, errs
	}
	if keep != nil {
		if err := postgres.Prune(ctx, db.DB, func(id string) bool { return sch.Nodes[id] != nil }, keep); err != nil {
			db.Drop()
			return nil, Fail(postgres.CodePlanFailed, err.Error(), "")
		}
	}
	return db, nil
}

// Declared is the folding rule for a schema (see postgres.ReadCatalog).
func Declared(schemas ...*model.Schema) postgres.Declared {
	return func(id string) bool {
		for _, s := range schemas {
			if s != nil && s.Nodes[id] != nil {
				return true
			}
		}
		return false
	}
}

// Online lists the @rizome:online index nodes of a schema.
func Online(s *model.Schema) map[string]bool {
	out := map[string]bool{}
	for id, n := range s.Nodes {
		if n.Online {
			out[id] = true
		}
	}
	return out
}

// author is the git user, else the OS user.
func (p *Project) author() string {
	if p.Repo != nil {
		if u := p.Repo.User(); u != "" {
			return u
		}
	}
	for _, k := range []string{"USER", "USERNAME"} {
		if u := os.Getenv(k); u != "" {
			return u
		}
	}
	return "unknown"
}

func (p *Project) today() string { return p.Now().Format("2006-01-02") }
