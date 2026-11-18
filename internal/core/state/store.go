// Package state holds where hashes live outside schema files: the local
// object store (.rizome/, gitignored, like .git) and the engine state
// recorded in each target database.
package state

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"slices"
	"time"
)

// Dir is the local store directory name, next to rizome.hcl.
const Dir = ".rizome"

// Store is a content-addressed cache under .rizome/objects. Safe to delete.
type Store struct{ root string }

// Open returns the store of a project directory.
func Open(projectDir string) *Store { return &Store{root: filepath.Join(projectDir, Dir)} }

// Key hashes a list of named contents into an object key.
func Key(kind string, parts map[string][]byte) string {
	h := sha256.New()
	fmt.Fprintf(h, "%s\n", kind)
	names := make([]string, 0, len(parts))
	for n := range parts {
		names = append(names, n)
	}
	slices.Sort(names)
	for _, n := range names {
		fmt.Fprintf(h, "%s\n%d\n", n, len(parts[n]))
		h.Write(parts[n])
	}
	return hex.EncodeToString(h.Sum(nil))
}

func (s *Store) path(key string) string {
	return filepath.Join(s.root, "objects", key[:2], key[2:]+".json")
}

// Get loads an object; it reports false when it is missing or unreadable.
func (s *Store) Get(key string, v any) bool {
	b, err := os.ReadFile(s.path(key))
	return err == nil && json.Unmarshal(b, v) == nil
}

// Put stores an object (best effort: the cache is an optimisation).
func (s *Store) Put(key string, v any) {
	b, err := json.Marshal(v)
	if err != nil {
		return
	}
	p := s.path(key)
	if os.MkdirAll(filepath.Dir(p), 0o755) != nil {
		return
	}
	tmp := fmt.Sprintf("%s.%d.tmp", p, time.Now().UnixNano())
	if os.WriteFile(tmp, b, 0o644) == nil {
		_ = os.Rename(tmp, p)
	}
}

// WriteFile writes a generated output under .rizome/ (renders, plans, comments).
func (s *Store) WriteFile(name string, data []byte) (string, error) {
	p := filepath.Join(s.root, filepath.FromSlash(name))
	if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
		return "", err
	}
	return p, os.WriteFile(p, data, 0o644)
}

// ReadDir reads every file under dir of fsys into a map (for cache keys).
func ReadDir(fsys fs.FS, dir string) (map[string][]byte, error) {
	out := map[string][]byte{}
	err := fs.WalkDir(fsys, dir, func(p string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if d.IsDir() {
			return nil
		}
		b, err := fs.ReadFile(fsys, p)
		out[p] = b
		return err
	})
	if err != nil && os.IsNotExist(err) {
		return out, nil
	}
	return out, err
}
