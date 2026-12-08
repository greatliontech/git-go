package statefiles_test

import (
	"context"
	"fmt"
	"slices"
	"strings"

	"github.com/greatliontech/git-go/merge/statefiles"
	"github.com/greatliontech/git-go/object"
	"github.com/greatliontech/git-go/reference"
)

type exampleStateNode struct {
	kind    statefiles.EntryKind
	content []byte
}

type exampleStateTree struct {
	nodes map[string]exampleStateNode
}

func newExampleStateTree() *exampleStateTree {
	return &exampleStateTree{
		nodes: map[string]exampleStateNode{
			".": {kind: statefiles.EntryDir},
		},
	}
}

func exampleCleanPath(p string) string {
	p = strings.TrimSuffix(strings.TrimPrefix(p, "./"), "/")
	if p == "" {
		return "."
	}
	return p
}

func (t *exampleStateTree) putFile(path, content string) {
	p := exampleCleanPath(path)
	for cur := p; ; {
		idx := strings.LastIndexByte(cur, '/')
		if idx <= 0 {
			break
		}
		cur = cur[:idx]
		if _, ok := t.nodes[cur]; !ok {
			t.nodes[cur] = exampleStateNode{kind: statefiles.EntryDir}
		}
	}
	t.nodes[p] = exampleStateNode{kind: statefiles.EntryRegular, content: []byte(content)}
}

func (t *exampleStateTree) Lstat(_ context.Context, path string) (statefiles.EntryInfo, error) {
	p := exampleCleanPath(path)
	n, ok := t.nodes[p]
	if !ok {
		return statefiles.EntryInfo{}, fmt.Errorf("%s: %w", path, statefiles.ErrNoEntry)
	}
	name := p
	if idx := strings.LastIndexByte(p, '/'); idx >= 0 {
		name = p[idx+1:]
	}
	return statefiles.EntryInfo{Name: name, Kind: n.kind, Size: int64(len(n.content))}, nil
}

func (t *exampleStateTree) ReadFile(_ context.Context, path string) ([]byte, error) {
	n, ok := t.nodes[exampleCleanPath(path)]
	if !ok {
		return nil, fmt.Errorf("%s: %w", path, statefiles.ErrNoEntry)
	}
	return n.content, nil
}

func (t *exampleStateTree) ReadDir(_ context.Context, path string) ([]statefiles.EntryInfo, error) {
	p := exampleCleanPath(path)
	n, ok := t.nodes[p]
	if !ok || n.kind != statefiles.EntryDir {
		return nil, fmt.Errorf("%s: %w", path, statefiles.ErrNoEntry)
	}
	prefix := p + "/"
	if p == "." {
		prefix = ""
	}
	var out []statefiles.EntryInfo
	for k, child := range t.nodes {
		if k == "." || !strings.HasPrefix(k, prefix) {
			continue
		}
		rem := strings.TrimPrefix(k, prefix)
		if rem == "" || strings.IndexByte(rem, '/') >= 0 {
			continue
		}
		out = append(out, statefiles.EntryInfo{Name: rem, Kind: child.kind, Size: int64(len(child.content))})
	}
	slices.SortFunc(out, func(a, b statefiles.EntryInfo) int { return strings.Compare(a.Name, b.Name) })
	return out, nil
}

type exampleRefReader struct {
	format object.Format
	refs   map[string]reference.Value
}

func (r *exampleRefReader) Format() object.Format { return r.format }

func (r *exampleRefReader) Lookup(_ context.Context, name reference.Name) (reference.Value, error) {
	v, ok := r.refs[name.String()]
	if !ok {
		return reference.Value{}, &reference.NotExistError{Name: name}
	}
	return v, nil
}

func ExampleReadNative() {
	ctx := context.Background()
	tree := newExampleStateTree()

	onto, _ := object.ParseID(object.SHA1, "1010101010101010101010101010101010101010")
	orig, _ := object.ParseID(object.SHA1, "2020202020202020202020202020202020202020")
	stopped, _ := object.ParseID(object.SHA1, "3030303030303030303030303030303030303030")

	tree.putFile("rebase-merge/interactive", "")
	tree.putFile("rebase-merge/head-name", "refs/heads/feature\n")
	tree.putFile("rebase-merge/onto", onto.String()+"\n")
	tree.putFile("rebase-merge/orig-head", orig.String()+"\n")
	tree.putFile("rebase-merge/stopped-sha", stopped.String()+"\n")
	refs := &exampleRefReader{
		format: object.SHA1,
		refs: map[string]reference.Value{
			"REBASE_HEAD": reference.MustDirect(stopped),
		},
	}

	st, err := statefiles.ReadNative(ctx, tree, refs, statefiles.DefaultReadOptions())
	if err != nil {
		panic(err)
	}
	fmt.Printf("display=%s interactive=%v blocksCheckout=%v protected=%v roots=%d\n",
		st.DisplayKind,
		st.Rebase.Interactive,
		st.BlocksCheckout(),
		st.ProtectedRefs(),
		len(st.ReachabilityRoots()),
	)
	// Output:
	// display=rebase interactive=true blocksCheckout=true protected=[refs/heads/feature] roots=3
}
