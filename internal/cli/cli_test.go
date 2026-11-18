package cli

import (
	"bytes"
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"testing"
)

// Every command speaks the same JSON envelope with stable codes (AG-6, AG-7).
func TestJSONErrors(t *testing.T) {
	var out bytes.Buffer
	code := Run(context.Background(), []string{"--json", "-C", t.TempDir(), "check"}, &out, &out)
	if code != ExitFailed {
		t.Fatalf("exit %d", code)
	}
	var e envelope
	if err := json.Unmarshal(out.Bytes(), &e); err != nil {
		t.Fatalf("%v\n%s", err, out.String())
	}
	if e.OK || len(e.Errors) != 1 || e.Errors[0].Code != "NO_PROJECT" || e.Next == "" {
		t.Errorf("%+v", e)
	}
}

func TestInitAndParseErrors(t *testing.T) {
	dir := t.TempDir()
	var out bytes.Buffer
	if code := Run(context.Background(), []string{"init", dir, "--agents", "claude,codex"}, &out, &out); code != 0 {
		t.Fatalf("init: %d\n%s", code, out.String())
	}
	for _, f := range []string{"rizome.hcl", ".gitignore", ".claude/skills/rizome/SKILL.md", "AGENTS.md"} {
		if _, err := os.Stat(filepath.Join(dir, f)); err != nil {
			t.Errorf("missing %s", f)
		}
	}
	bad := "-- @rizome:colour red\nCREATE TABLE t (a int);\nALTER TABLE t ADD b int;\n"
	if err := os.WriteFile(filepath.Join(dir, "schema", "t.sql"), []byte(bad), 0o644); err != nil {
		t.Fatal(err)
	}
	out.Reset()
	code := Run(context.Background(), []string{"--json", "-C", dir, "check", "--no-plan"}, &out, &out)
	var e envelope
	_ = json.Unmarshal(out.Bytes(), &e)
	if code != ExitFailed || len(e.Errors) != 2 || e.Errors[0].Code != "UNKNOWN_ANNOTATION" || e.Errors[1].Code != "FORBIDDEN_STATEMENT" || e.Errors[1].Pos.Line != 3 {
		t.Errorf("exit %d: %s", code, out.String())
	}
}
