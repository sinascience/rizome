package app

import (
	"os"
	"testing"
)

// The sample project's CI file is the github template for a project at the
// repository root.
func TestSampleCI(t *testing.T) {
	f, errs := CITemplate("github", "")
	if len(errs) > 0 {
		t.Fatal(errs)
	}
	path := "../../testdata/acme-db/" + f.Path
	if os.Getenv("RIZOME_UPDATE_SAMPLE") != "" {
		if err := os.WriteFile(path, []byte(f.Content), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	b, err := os.ReadFile(path)
	if err != nil || string(b) != f.Content {
		t.Errorf("%s is not the current template (RIZOME_UPDATE_SAMPLE=1 go test ./internal/app -run TestSampleCI)", path)
	}
}
