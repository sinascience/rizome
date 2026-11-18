package version

import (
	"os"
	"slices"
	"testing"
)

func TestSampleVersions(t *testing.T) {
	all, err := Load(os.DirFS("../../../testdata/acme-db"), "versions")
	if err != nil {
		t.Fatal(err)
	}
	var names []string
	for _, v := range all {
		names = append(names, v.Name)
		again, err := Parse(v.File, []byte(Format(v, "x")))
		if err != nil || Format(again, "x") != Format(v, "x") {
			t.Errorf("%s does not round-trip: %v", v.Name, err)
		}
	}
	if !slices.Equal(names, []string{"clinic-basic/2.3.0", "clinic-basic/2.4.0", "clinic-pro/1.2.0"}) {
		t.Fatalf("versions %v", names)
	}
	d := Diff(Find(all, "clinic-basic/2.3.0"), Find(all, "clinic-basic/2.4.0"))
	if !slices.Equal(d.Added, []string{"column:public.account.org"}) || len(d.Changed) != 0 || len(d.Removed) != 0 {
		t.Errorf("diff %+v", d)
	}
}

func TestCompare(t *testing.T) {
	if Compare("p/2.10.0", "p/2.9.1") <= 0 || Compare("p/1.0", "p/1.0.1") >= 0 || Compare("a/9", "b/1") >= 0 {
		t.Error("version order")
	}
}
