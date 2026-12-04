package profile

import (
	"os"
	"slices"
	"testing"

	"github.com/sinascience/rizome/internal/core/graph"
	"github.com/sinascience/rizome/internal/core/model"
)

func tree() *graph.Tree {
	n := func(k model.Kind, feature string, uses ...string) *graph.TreeNode {
		return &graph.TreeNode{Kind: k, Feature: feature, Uses: uses}
	}
	t := &graph.Tree{Nodes: map[string]*graph.TreeNode{
		"table:public.account":          n(model.KindTable, "core"),
		"column:public.account.id":      n(model.KindColumn, "core", "table:public.account"),
		"column:public.account.email":   n(model.KindColumn, "onboarding", "table:public.account"),
		"column:public.account.phone":   n(model.KindColumn, "profile", "table:public.account"),
		"view:public.account_view":      n(model.KindView, "", "column:public.account.id", "column:public.account.email", "column:public.account.phone"),
		"trigger:public.account.audit":  n(model.KindTrigger, "audit", "column:public.account.email"),
		"index:public.account_email_ix": n(model.KindIndex, "onboarding", "column:public.account.email"),
	}}
	t.Order = []string{"table:public.account", "column:public.account.id", "column:public.account.email", "column:public.account.phone",
		"index:public.account_email_ix", "trigger:public.account.audit", "view:public.account_view"}
	return t
}

func TestResolve(t *testing.T) {
	all := map[string]*Profile{
		"basic": {Name: "basic", Revision: 2, Features: []string{"core"}},
		"pro":   {Name: "pro", Revision: 4, Extends: "basic", Features: []string{"onboarding", "audit"}, Nodes: []string{"view:public.account_view"}},
	}
	r, errs := Resolve("basic", all, tree())
	if len(errs) > 0 || !slices.Equal(r.Shipped, []string{"table:public.account", "column:public.account.id"}) {
		t.Fatalf("basic: %v %v", r.Shipped, errs)
	}
	if len(r.Behavioural) != 1 {
		t.Errorf("trigger left out must be reported: %v", r.Behavioural)
	}
	// The view is selected explicitly but needs phone (feature profile): refused.
	r, errs = Resolve("pro", all, tree())
	if len(errs) != 1 || errs[0].Code != CodeRefused || r.Ships("view:public.account_view") {
		t.Fatalf("pro: %v %v", r.Shipped, errs)
	}
	if !r.Ships("index:public.account_email_ix") || !r.Ships("trigger:public.account.audit") || r.Revision != 4 {
		t.Errorf("pro shipped %v", r.Shipped)
	}
	// Excluding a column cascades to what uses it.
	all["pro"].Exclude = []string{"column:public.account.email"}
	all["pro"].Nodes = nil
	r, _ = Resolve("pro", all, tree())
	if r.Ships("index:public.account_email_ix") || r.Ships("trigger:public.account.audit") {
		t.Errorf("exclusion did not cascade: %v", r.Shipped)
	}
	if b, _ := Resolve(Base, all, tree()); len(b.Shipped) != 7 {
		t.Errorf("base ships everything: %v", b.Shipped)
	}
}

func TestLoadSample(t *testing.T) {
	all, err := Load(os.DirFS("../../../testdata/acme-db"), "profiles")
	if err != nil || all["clinic-pro"].Extends != "clinic-basic" || all["clinic-basic"].Revision != 3 {
		t.Fatalf("%v %+v", err, all)
	}
}
