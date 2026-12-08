package main

import (
	"context"
	"strings"

	"github.com/greatliontech/git-go/object"
)

// buildReleaseCommit seeds a single-file SHA-256 commit into store for the demo.
func buildReleaseCommit(ctx context.Context, store object.Persister, parent object.Commit, versionYAML string, ts int64) (object.Commit, object.Blob, error) {
	blob, err := object.NewBlob(ctx, object.SHA256, object.NewStringContent(versionYAML))
	if err != nil {
		return nil, nil, err
	}
	entry, err := object.NewEntry("service.yaml", object.ModeRegular, blob)
	if err != nil {
		return nil, nil, err
	}
	tree, err := object.NewTree(ctx, object.SHA256, []object.Entry{entry})
	if err != nil {
		return nil, nil, err
	}
	ident := object.Identity{
		Name:  "Release Engine",
		Email: "release@platform.internal",
		When:  object.RecordedTime{Seconds: ts, OffsetMinutes: 0},
	}
	var parents []object.Commit
	if parent != nil {
		parents = []object.Commit{parent}
	}
	commit, err := object.NewCommit(ctx, object.SHA256, object.CommitSpec{
		Tree:      tree,
		Parents:   parents,
		Author:    ident,
		Committer: ident,
		Message:   object.NewStringContent("release: " + strings.TrimSpace(versionYAML) + "\n"),
	})
	if err != nil {
		return nil, nil, err
	}
	if err := store.Persist(ctx, blob, tree, commit); err != nil {
		return nil, nil, err
	}
	return commit, blob, nil
}
