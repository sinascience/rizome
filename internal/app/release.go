package app

import (
	"context"
	"crypto/ed25519"
	"crypto/rand"
	"crypto/sha256"
	"crypto/x509"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"encoding/pem"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path"
	"path/filepath"
	"strings"

	"github.com/sinascience/rizome/adapters/postgres"
	"github.com/sinascience/rizome/internal/core/changeset"
	"github.com/sinascience/rizome/internal/core/graph"
	"github.com/sinascience/rizome/internal/core/model"
	"github.com/sinascience/rizome/internal/core/profile"
	"github.com/sinascience/rizome/internal/core/version"
)

// Codes for releases.
const (
	CodeDirty      = "UNCOMMITTED_SCHEMA"
	CodeSignature  = "BAD_SIGNATURE"
	CodeNoKey      = "SIGNING_KEY_MISSING"
	CodeNoVersion  = "UNKNOWN_VERSION"
	CodeVerifyFail = "VERSION_NOT_VERIFIED"
)

// Resolve resolves one profile (or all) on the working tree (PF-4).
func (p *Project) Resolve(ctx context.Context, names []string) ([]*profile.Resolution, model.Errors, model.Errors) {
	l, errs := p.Load(ctx, p.WorkingTree())
	if len(errs) > 0 {
		return nil, nil, errs
	}
	if len(names) == 0 {
		names = profile.Names(l.Profiles)
	}
	var out []*profile.Resolution
	var problems model.Errors
	for _, n := range names {
		r, errs := profile.Resolve(n, l.Profiles, l.Tree)
		if r == nil {
			return nil, nil, errs
		}
		problems = append(problems, errs...)
		out = append(out, r)
	}
	return out, problems, nil
}

// CreateVersion tags a profile (VR-1, VR-2): resolve, build on scratch,
// plpgsql_check, then write the immutable version file.
func (p *Project) CreateVersion(ctx context.Context, prof, ver string) (*version.Version, model.Errors) {
	l, errs := p.Load(ctx, p.WorkingTree())
	if len(errs) > 0 {
		return nil, errs
	}
	name := prof + "/" + ver
	if version.Find(l.Versions, name) != nil {
		return nil, Fail(CodeExists, "version "+name+" already exists; versions are immutable", "pick the next version number")
	}
	v := &version.Version{Name: name, Created: p.Now().Format("2006-01-02T15:04:05-07:00"), CreatedBy: p.author(), Profile: prof}
	if p.Repo != nil && p.Repo.HasHead() {
		head, _ := p.Repo.Head()
		committed, errs := p.Load(ctx, Source{Name: "HEAD", Commit: head.String(), FS: mustFS(p, head.String())})
		if len(errs) > 0 {
			return nil, errs
		}
		if graph.Snapshot(hashesOf(committed.Tree)) != graph.Snapshot(hashesOf(l.Tree)) {
			return nil, Fail(CodeDirty, "schema/ has uncommitted changes; a version must be reproducible from its commit", "commit schema/ first")
		}
		v.Commit, v.Ref = head.String()[:12], p.Repo.Branch()
	}
	res, errs := profile.Resolve(prof, l.Profiles, l.Tree)
	if len(errs) > 0 {
		return nil, errs
	}
	v.ProfileRevision = res.Revision
	v.Nodes = map[string]string{}
	for _, id := range res.Shipped {
		v.Nodes[id] = l.Tree.Nodes[id].Hash
		for _, r := range l.Tree.Nodes[id].Requires {
			v.Requires = append(v.Requires, r.SQL+" | "+r.Message)
		}
	}
	if len(v.Nodes) == 0 {
		return nil, Fail(CodeBadInput, "profile "+prof+" ships no nodes", "rizome resolve "+prof)
	}
	v.Snapshot = graph.Snapshot(v.Nodes)
	issues, ferrs := p.functionIssues(ctx, l, res.Ships)
	if len(ferrs) > 0 {
		return nil, ferrs
	}
	nerr := 0
	for _, is := range issues {
		if is.Level == "error" {
			nerr++
			errs = append(errs, &model.Error{Code: CodeVerifyFail, Node: is.Node, Msg: fmt.Sprintf("plpgsql_check line %d: %s", is.Line, is.Message),
				Fix: "fix the function, then tag again"})
		}
	}
	if len(errs) > 0 {
		return nil, errs
	}
	v.Verified = fmt.Sprintf("%d nodes built on scratch DB · %d function errors", len(v.Nodes), nerr)
	if !l.Tree.Verified {
		v.Verified += " · plpgsql_check unavailable"
	}
	rel := path.Join(p.Cfg.Project.VersionsDir, prof, ver+".version")
	file := filepath.Join(p.Dir, filepath.FromSlash(rel))
	if err := os.MkdirAll(filepath.Dir(file), 0o755); err != nil {
		return nil, Fail(CodeFiles, err.Error(), "")
	}
	v.File = rel
	if err := os.WriteFile(file, []byte(version.Format(v, "rizome version create "+prof+" "+ver)), 0o644); err != nil {
		return nil, Fail(CodeFiles, err.Error(), "")
	}
	return v, nil
}

func mustFS(p *Project, commit string) fs.FS {
	src, errs := p.At(commit)
	if len(errs) > 0 {
		return os.DirFS(p.Dir)
	}
	return src.FS
}

func hashesOf(t *graph.Tree) map[string]string {
	out := map[string]string{}
	for id, n := range t.Nodes {
		out[id] = n.Hash
	}
	return out
}

func (p *Project) functionIssues(ctx context.Context, l *Loaded, keep func(string) bool) ([]postgres.FunctionIssue, model.Errors) {
	db, errs := p.Build(ctx, p.Cfg.Major(), l.Schema, keep)
	if len(errs) > 0 {
		return nil, errs
	}
	defer db.Drop()
	if !postgres.EnsurePlpgsqlCheck(ctx, db.DB) {
		return nil, nil
	}
	cat, err := postgres.ReadCatalog(ctx, db.DB, Declared(l.Schema))
	if err != nil {
		return nil, scratchErr(err)
	}
	issues, err := cat.CheckFunctions(ctx, db.DB)
	if err != nil {
		return nil, scratchErr(err)
	}
	return issues, nil
}

// DiffVersions compares a..b; b may omit the profile ("p/1.0..1.1").
func (p *Project) DiffVersions(ctx context.Context, spec string) (*version.Delta, model.Errors) {
	a, b, ok := strings.Cut(spec, "..")
	if !ok {
		return nil, Fail(CodeBadInput, "want <profile>/<a>..<b>", "rizome diff clinic-basic/2.3.0..2.4.0")
	}
	if !strings.Contains(b, "/") {
		if prof, _, ok := version.Split(a); ok {
			b = prof + "/" + b
		}
	}
	l, errs := p.Load(ctx, p.WorkingTree())
	if len(errs) > 0 {
		return nil, errs
	}
	va, vb := version.Find(l.Versions, a), version.Find(l.Versions, b)
	if va == nil || vb == nil {
		return nil, Fail(CodeNoVersion, "unknown version "+a+" or "+b, "list them in versions/")
	}
	d := version.Diff(va, vb)
	return &d, nil
}

// Manifest describes a bundle.
type Manifest struct {
	Version         string            `json:"version"`
	Snapshot        string            `json:"snapshot"`
	Profile         string            `json:"profile"`
	ProfileRevision int               `json:"profile_revision"`
	Ref             string            `json:"ref,omitempty"`
	Commit          string            `json:"commit,omitempty"`
	RizomeVersion   string            `json:"rizome_version"`
	Postgres        string            `json:"postgres"`
	UpgradesFrom    []string          `json:"upgrades_from,omitempty"`
	Files           map[string]string `json:"files"` // path -> sha256
	Usage           []string          `json:"usage"`
}

// BundleOptions configure rizome bundle.
type BundleOptions struct {
	Version       string
	Out           string // directory for <profile>-<x.y.z>.bundle
	Key           string // ed25519 private key (PEM)
	RizomeVersion string
}

// Bundle packages a version for offline install (BD-1): the selected
// schema subset rendered as state files, the changesets touching it, the
// version file, a minimal rizome.hcl, a manifest and an ed25519 signature.
func (p *Project) Bundle(ctx context.Context, o BundleOptions) (string, model.Errors) {
	key, errs := loadPrivateKey(o.Key)
	if len(errs) > 0 {
		return "", errs
	}
	l, errs := p.Load(ctx, p.WorkingTree())
	if len(errs) > 0 {
		return "", errs
	}
	v := version.Find(l.Versions, o.Version)
	if v == nil {
		return "", Fail(CodeNoVersion, "unknown version "+o.Version, "rizome version create <profile> <x.y.z> first")
	}
	d, errs := p.versionDesired(ctx, v)
	if len(errs) > 0 {
		return "", errs
	}
	db, errs := p.Build(ctx, p.Cfg.Major(), d.Loaded.Schema, d.keep)
	if len(errs) > 0 {
		return "", errs
	}
	defer db.Drop()
	cat, err := postgres.ReadCatalog(ctx, db.DB, Declared(d.Loaded.Schema))
	if err != nil {
		return "", scratchErr(err)
	}
	order, err := cat.Graph.Order()
	if err != nil {
		return "", Fail(CodeBadInput, err.Error(), "")
	}
	files := map[string][]byte{}
	for _, st := range cat.Render(order, nil, func(id string) *model.Node { return d.Loaded.Schema.Nodes[id] }) {
		files["schema/"+st.File] = append(files["schema/"+st.File], []byte(st.SQL+";\n\n")...)
	}
	for _, c := range d.Loaded.Changesets {
		for _, n := range c.Nodes {
			if _, ok := v.Nodes[n.ID]; ok {
				files["changes/"+c.Slug+".change"] = []byte(changeset.Format(c, "rizome bundle "+v.Name+" (copy)"))
				break
			}
		}
	}
	files["versions/"+v.Name+".version"] = []byte(version.Format(v, "rizome version create (copy in bundle)"))
	files["rizome.hcl"] = []byte(fmt.Sprintf("# Bundle %s. Generated by rizome bundle; do not edit (signed).\n\nproject %q {\n  postgres = %q\n}\n",
		v.Name, strings.ReplaceAll(v.Name, "/", "-"), p.Cfg.Project.Postgres))
	m := Manifest{Version: v.Name, Snapshot: v.Snapshot, Profile: v.Profile, ProfileRevision: v.ProfileRevision, Ref: v.Ref, Commit: v.Commit,
		RizomeVersion: o.RizomeVersion, Postgres: p.Cfg.Project.Postgres, Files: map[string]string{}}
	for _, other := range l.Versions {
		if other.Profile == v.Profile && version.Compare(other.Name, v.Name) < 0 {
			m.UpgradesFrom = append(m.UpgradesFrom, other.Name)
		}
	}
	name := strings.ReplaceAll(v.Name, "/", "-") + ".bundle"
	m.Usage = []string{"rizome plan  --bundle " + name + " --pubkey rizome-signing.pub --db $CUSTOMER_DB",
		"rizome apply --bundle " + name + " --pubkey rizome-signing.pub --db $CUSTOMER_DB"}
	for f, b := range files {
		s := sha256.Sum256(b)
		m.Files[f] = hex.EncodeToString(s[:])
	}
	mb, _ := json.MarshalIndent(m, "", "  ")
	sig := ed25519.Sign(key, mb)
	if o.Out == "" {
		o.Out = filepath.Join(p.Dir, "dist")
	}
	dir := filepath.Join(o.Out, name)
	if err := os.RemoveAll(dir); err != nil {
		return "", Fail(CodeFiles, err.Error(), "")
	}
	files["manifest.json"] = mb
	files["SIGNATURE"] = []byte(base64.StdEncoding.EncodeToString(sig) + "\n")
	for f, b := range files {
		fp := filepath.Join(dir, filepath.FromSlash(f))
		if err := os.MkdirAll(filepath.Dir(fp), 0o755); err != nil {
			return "", Fail(CodeFiles, err.Error(), "")
		}
		if err := os.WriteFile(fp, b, 0o644); err != nil {
			return "", Fail(CodeFiles, err.Error(), "")
		}
	}
	return dir, nil
}

// VerifyBundle checks the signature and every file hash of a bundle.
func VerifyBundle(dir, pubKey string) (*Manifest, model.Errors) {
	mb, err := os.ReadFile(filepath.Join(dir, "manifest.json"))
	if err != nil {
		return nil, Fail(CodeSignature, "bundle has no manifest.json: "+err.Error(), "")
	}
	var m Manifest
	if err := json.Unmarshal(mb, &m); err != nil {
		return nil, Fail(CodeSignature, "manifest.json: "+err.Error(), "")
	}
	if pubKey != "" {
		pub, errs := loadPublicKey(pubKey)
		if len(errs) > 0 {
			return nil, errs
		}
		sb, err := os.ReadFile(filepath.Join(dir, "SIGNATURE"))
		if err != nil {
			return nil, Fail(CodeSignature, "bundle is not signed", "ask for a signed bundle")
		}
		sig, err := base64.StdEncoding.DecodeString(strings.TrimSpace(string(sb)))
		if err != nil || !ed25519.Verify(pub, mb, sig) {
			return nil, Fail(CodeSignature, "the bundle signature does not match the public key", "do not install this bundle; ask the vendor for a new one")
		}
	}
	var seen []string
	err = filepath.WalkDir(dir, func(fp string, d fs.DirEntry, err error) error {
		if err != nil || d.IsDir() {
			return err
		}
		rel, _ := filepath.Rel(dir, fp)
		rel = filepath.ToSlash(rel)
		if rel == "manifest.json" || rel == "SIGNATURE" || strings.HasPrefix(rel, ".rizome/") {
			return nil // .rizome/ is a local cache, never trusted (see Project.UseCache)
		}
		seen = append(seen, rel)
		b, err := os.ReadFile(fp)
		if err != nil {
			return err
		}
		s := sha256.Sum256(b)
		if m.Files[rel] != hex.EncodeToString(s[:]) {
			return fmt.Errorf("%s was modified or added after signing", rel)
		}
		return nil
	})
	if err == nil && len(seen) != len(m.Files) {
		err = errors.New("files listed in the manifest are missing")
	}
	if err != nil {
		return nil, Fail(CodeSignature, err.Error(), "do not install this bundle; ask the vendor for a new one")
	}
	return &m, nil
}

// bundleDesired loads a bundle (this project is the bundle directory).
func (p *Project) bundleDesired(ctx context.Context, o DesiredOptions) (*Desired, model.Errors) {
	m, errs := VerifyBundle(o.Bundle, o.PubKey)
	if len(errs) > 0 {
		return nil, errs
	}
	l, errs := p.Load(ctx, Source{Name: "bundle " + m.Version, FS: os.DirFS(o.Bundle)})
	if len(errs) > 0 {
		return nil, errs
	}
	v := version.Find(l.Versions, m.Version)
	if v == nil {
		return nil, Fail(CodeSignature, "bundle has no version file for "+m.Version, "")
	}
	d := &Desired{Name: "bundle " + m.Version, Profile: v.Profile, Version: v.Name, Loaded: l,
		keep: func(id string) bool { _, ok := v.Nodes[id]; return ok }}
	d.fill()
	if errs := pinErrors(v, d.Hashes); len(errs) > 0 {
		return nil, errs
	}
	return d, nil
}

// Keygen writes an ed25519 key pair for signing bundles.
func Keygen(base string) (string, string, model.Errors) {
	pub, priv, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		return "", "", Fail(CodeFiles, err.Error(), "")
	}
	pk, _ := x509.MarshalPKCS8PrivateKey(priv)
	pb, _ := x509.MarshalPKIXPublicKey(pub)
	keyFile, pubFile := base+".key", base+".pub"
	if _, err := os.Stat(keyFile); err == nil {
		return "", "", Fail(CodeExists, keyFile+" exists", "remove it first or pick another name")
	}
	if err := os.WriteFile(keyFile, pem.EncodeToMemory(&pem.Block{Type: "PRIVATE KEY", Bytes: pk}), 0o600); err != nil {
		return "", "", Fail(CodeFiles, err.Error(), "")
	}
	if err := os.WriteFile(pubFile, pem.EncodeToMemory(&pem.Block{Type: "PUBLIC KEY", Bytes: pb}), 0o644); err != nil {
		return "", "", Fail(CodeFiles, err.Error(), "")
	}
	return keyFile, pubFile, nil
}

func loadPrivateKey(file string) (ed25519.PrivateKey, model.Errors) {
	if file == "" {
		file = os.Getenv("RIZOME_SIGNING_KEY")
	}
	if file == "" {
		return nil, Fail(CodeNoKey, "no signing key", "rizome keygen, then pass --key rizome-signing.key (or set RIZOME_SIGNING_KEY)")
	}
	b, err := os.ReadFile(file)
	if err != nil {
		return nil, Fail(CodeNoKey, err.Error(), "")
	}
	blk, _ := pem.Decode(b)
	if blk == nil {
		return nil, Fail(CodeNoKey, file+" is not a PEM key", "")
	}
	k, err := x509.ParsePKCS8PrivateKey(blk.Bytes)
	priv, ok := k.(ed25519.PrivateKey)
	if err != nil || !ok {
		return nil, Fail(CodeNoKey, file+" is not an ed25519 private key", "rizome keygen")
	}
	return priv, nil
}

func loadPublicKey(file string) (ed25519.PublicKey, model.Errors) {
	b, err := os.ReadFile(file)
	if err != nil {
		return nil, Fail(CodeNoKey, err.Error(), "")
	}
	blk, _ := pem.Decode(b)
	if blk == nil {
		return nil, Fail(CodeNoKey, file+" is not a PEM key", "")
	}
	k, err := x509.ParsePKIXPublicKey(blk.Bytes)
	pub, ok := k.(ed25519.PublicKey)
	if err != nil || !ok {
		return nil, Fail(CodeNoKey, file+" is not an ed25519 public key", "")
	}
	return pub, nil
}
