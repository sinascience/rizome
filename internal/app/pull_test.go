package app

import "testing"

func TestRemoveStatement(t *testing.T) {
	text := "-- keep me\nCREATE TABLE a (x int);\n\n-- @rizome:feature f\n-- @rizome:online\nCREATE INDEX i ON a (x);\n\nCREATE VIEW v AS SELECT 1;\n"
	got := removeStatement(text, "CREATE INDEX i ON a (x)")
	want := "-- keep me\nCREATE TABLE a (x int);\n\nCREATE VIEW v AS SELECT 1;\n"
	if got != want {
		t.Errorf("got %q\nwant %q", got, want)
	}
	if stripHead("-- @rizome:feature x\n-- @rizome:requires s\n--   | m\nCREATE X") != "CREATE X" {
		t.Error("stripHead")
	}
}
