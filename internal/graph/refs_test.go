package graph

import (
	"strings"
	"testing"
)

func refsFixture(t *testing.T) (*SymGraph, string) {
	t.Helper()
	root, files := writeTree(t, map[string]string{
		"go.mod":         "module example.com/go-shop/v2\n\ngo 1.22\n",
		"models.go":      "package shop\n\ntype Order struct{}\n",
		"store/store.go": "package store\n\nfunc Open() int { return 1 }\n\ntype Mem struct{}\n\nfunc (Mem) Get() int { return Open() }\n",
		"cache/cache.go": "package cache\n\nfunc Open() int { return 2 }\n\ntype LRU struct{}\n\nfunc (LRU) Get() int { return 0 }\n",
		"app/main.go":    "package main\n\nimport (\n\t\"example.com/go-shop/v2\"\n\tst \"example.com/go-shop/v2/store\"\n)\n\n// st.Open in a comment\nvar _ = `st.Open \\`\nvar a = st.Open()\nvar b shop.Order\n\nfunc use(m st.Mem) int { return m.Get() }\n",
		"app/alias.go":   "package main\n\nimport \"example.com/go-shop/v2/store\"\n\ntype Mem = store.Mem\n",
		"other/other.go": "package other\n\nfunc Open() {}\n\nfunc x() { Open() }\n",
	})
	return BuildSymbols(root, files, ExtractOptions{}), root
}

func TestRefsAttributesAndMarksAmbiguity(t *testing.T) {
	g, root := refsFixture(t)
	refs := func(target string, o RefsOptions) string {
		out, err := g.Refs(root, target, o)
		if err != nil {
			t.Fatal(err)
		}
		return out
	}
	has := func(out string, want []string, not []string) {
		t.Helper()
		for _, w := range want {
			if !strings.Contains(out, w) {
				t.Errorf("missing %q in\n%s", w, out)
			}
		}
		for _, n := range not {
			if strings.Contains(out, n) {
				t.Errorf("unexpected %q in\n%s", n, out)
			}
		}
	}

	// Comments, raw strings and namesakes in other packages are not references.
	has(refs("store/store.go::Open", RefsOptions{}),
		[]string{"app/main.go:10  var a = st.Open()", "store/store.go:7", "2 other definitions are also named Open"},
		[]string{"main.go:8", "main.go:9", "other/other.go:5"})
	has(refs("Open", RefsOptions{}),
		[]string{"AMBIGUOUS: 3 definitions", "other/other.go:5 ["}, nil)
	// A package named unlike its path, and a use on a definition line.
	has(refs("Order", RefsOptions{}), []string{"app/main.go:11  var b shop.Order"}, nil)
	has(refs("store/store.go::Mem", RefsOptions{}), []string{"app/alias.go:5  type Mem = store.Mem"}, nil)
	has(refs("Mem.Get", RefsOptions{}), []string{"app/main.go:13"}, nil)
	has(refs("store", RefsOptions{}), []string{"2 files use package store", "app/main.go:5"}, []string{"other/"})
	has(refs("store/store.go::Open", RefsOptions{Limit: 1}), []string{"showing 1-1 of 2", "--offset 1"}, nil)

	if _, err := g.Refs(root, "Ope", RefsOptions{}); err == nil {
		t.Error("a partial name must not be guessed")
	}
}
