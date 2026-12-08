package repo_test

import (
	"context"
	"errors"
	"testing"

	"github.com/greatliontech/git-go/config"
	"github.com/greatliontech/git-go/config/repo"
	"github.com/greatliontech/git-go/lib/opt"
	"github.com/greatliontech/git-go/reference/reflog"
)

func mustParseMergeTagConfigView(t *testing.T, raw string) *config.View {
	t.Helper()
	src, err := config.Parse([]byte(raw), config.Origin{Scope: config.ScopeLocal, Name: "test"})
	if err != nil {
		t.Fatalf("ParseBytes: %v", err)
	}
	v, err := config.NewView(src)
	if err != nil {
		t.Fatalf("NewView: %v", err)
	}
	return &v
}

func TestTranslateTagConfigAndResolveCommentPrefix(t *testing.T) {
	t.Parallel()
	ctx := context.Background()

	def, err := repo.TranslateTagConfig(ctx, nil, config.PathContext{}, false, false)
	if err != nil {
		t.Fatalf("TranslateTagConfig(nil): %v", err)
	}
	if def.GPGFormat != "openpgp" || def.SigningProgram != "gpg" || def.CommentPrefix != "#" || def.HistoryMode != reflog.HistoryIfExists {
		t.Fatalf("unexpected default TagConfigBundle: %+v", def)
	}

	sshView := mustParseMergeTagConfigView(t, `
[tag]
	gpgSign = true
	forceSignAnnotated = true
[user]
	signingKey = /tmp/id_ed25519
[gpg]
	format = ssh
	program = /usr/bin/gpg2
[gpg "ssh"]
	program = ~/bin/custom-ssh-keygen
[core]
	commentString = auto
	logAllRefUpdates = always
`)
	got, err := repo.TranslateTagConfig(ctx, sshView, config.PathContext{Home: opt.Of("/home/alice")}, true, false)
	if err != nil {
		t.Fatalf("TranslateTagConfig(ssh): %v", err)
	}
	if !got.GPGSign || !got.ForceSignAnnotated || got.SigningKey != "/tmp/id_ed25519" || got.GPGFormat != "ssh" || got.SigningProgram != "/home/alice/bin/custom-ssh-keygen" || !got.CommentAuto || got.HistoryMode != reflog.HistoryAlways {
		t.Fatalf("unexpected translated ssh TagConfigBundle: %+v", got)
	}
	pfx, err := repo.ResolveTagCommentPrefix(got, "", []byte("# heading\nbody\n"))
	if err != nil || pfx != ";" {
		t.Fatalf("ResolveTagCommentPrefix(auto) = (%q, %v), want ';'", pfx, err)
	}

	// Stream order overwrite between gpg.program and gpg.openpgp.program.
	openpgpView := mustParseMergeTagConfigView(t, `
[gpg "openpgp"]
	program = /opt/gpg-first
[gpg]
	program = /opt/gpg-second
`)
	gotPGP, err := repo.TranslateTagConfig(ctx, openpgpView, config.PathContext{}, false, false)
	if err != nil || gotPGP.SigningProgram != "/opt/gpg-second" {
		t.Fatalf("stream-order openpgp program = (%+v, %v), want /opt/gpg-second", gotPGP, err)
	}

	badFmt := mustParseMergeTagConfigView(t, "[gpg]\n\tformat = unknown\n")
	if _, err := repo.TranslateTagConfig(ctx, badFmt, config.PathContext{}, false, false); !errors.Is(err, repo.ErrInvalidMergeConfig) {
		t.Fatalf("expected ErrInvalidMergeConfig for invalid gpg.format, got %v", err)
	}
}
