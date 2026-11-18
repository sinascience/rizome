package changeset

import (
	"os"
	"strings"
	"testing"
)

// Every sample changeset parses and formats back to the same content.
func TestSampleRoundTrip(t *testing.T) {
	all, err := Load(os.DirFS("../../../testdata/acme-db"), "changes")
	if err != nil {
		t.Fatal(err)
	}
	if len(all) != 7 {
		t.Fatalf("want 7 changesets, got %d", len(all))
	}
	for _, c := range all {
		text := Format(c, "test")
		again, err := Parse(c.File, []byte(text))
		if err != nil {
			t.Fatalf("%s: %v", c.File, err)
		}
		if Format(again, "test") != text {
			t.Errorf("%s does not round-trip", c.File)
		}
	}
	h := History(all, "column:public.account.email")
	if len(h) != 2 || h[0].Changeset != "add-account-email" || h[1].Changeset != "case-insensitive-email-for-login" || h[0].New != h[1].Base {
		t.Errorf("history: %+v", h)
	}
}

func TestSlug(t *testing.T) {
	for in, want := range map[string]string{
		"Case-insensitive email for login":  "case-insensitive-email-for-login",
		"  Add org   to account!! ":         "add-org-to-account",
		"one two three four five six seven": "one-two-three-four-five-six",
		"???":                               "change",
	} {
		if got := Slug(in); got != want {
			t.Errorf("Slug(%q) = %q, want %q", in, got, want)
		}
	}
}

func TestParseErrors(t *testing.T) {
	if _, err := Parse("changes/a.change", []byte(`changeset "b" { intent = "x" }`)); err == nil || !strings.Contains(err.Error(), "must match") {
		t.Errorf("name mismatch: %v", err)
	}
	if _, err := Parse("changes/a.change", []byte(`changeset "a" { intent = "x", node "n" { base = "-" } }`)); err == nil {
		t.Error("invalid HCL accepted")
	}
}
