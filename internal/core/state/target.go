package state

import (
	"path"
	"slices"
	"time"
)

// NodeState is one row of rizome_migration.node_state on a target.
type NodeState struct {
	ID        string    `json:"node"`
	Hash      string    `json:"hash"`      // migration hash applied (canonical, reference major)
	LiveHash  string    `json:"live_hash"` // definition hash read back from this target's catalog
	Version   string    `json:"version,omitempty"`
	Changeset string    `json:"changeset,omitempty"`
	AppliedAt time.Time `json:"applied_at"`
}

// TargetState is rizome_migration.target.
type TargetState struct {
	Version  string `json:"version,omitempty"`
	Snapshot string `json:"snapshot,omitempty"`
}

// DriftItem is a node whose live definition differs from what was applied.
type DriftItem struct {
	Node   string `json:"node"`
	Stored string `json:"stored_live_hash"`
	Live   string `json:"live_hash"` // "-" when the object is gone
}

// Ignored reports whether id matches one of the drift ignore patterns.
func Ignored(id string, patterns []string) bool {
	for _, p := range patterns {
		if ok, _ := path.Match(p, id); ok {
			return true
		}
	}
	return false
}

// Drift compares stored live hashes with the live catalog. An object rizome
// never applied is someone else's, unless it was added to an object rizome
// manages (a column or index added by hand to one of its tables): parent maps
// such objects to their owner. Those come back with Stored "-".
func Drift(stored map[string]NodeState, live map[string]string, parent map[string]string, ignore []string) []DriftItem {
	var out []DriftItem
	for id, s := range stored {
		if Ignored(id, ignore) {
			continue
		}
		l, ok := live[id]
		if !ok {
			l = "-"
		}
		if l != s.LiveHash {
			out = append(out, DriftItem{Node: id, Stored: s.LiveHash, Live: l})
		}
	}
	for id, l := range live {
		if _, ok := stored[id]; ok || Ignored(id, ignore) {
			continue
		}
		if _, managed := stored[parent[id]]; managed {
			out = append(out, DriftItem{Node: id, Stored: "-", Live: l})
		}
	}
	slices.SortFunc(out, func(a, b DriftItem) int {
		if a.Node < b.Node {
			return -1
		}
		return 1
	})
	return out
}
