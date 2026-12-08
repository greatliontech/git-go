package repo

import (
	"context"

	"github.com/greatliontech/git-go/config"
	"github.com/greatliontech/git-go/reference/reflog"
)

// TagConfigBundle holds resolved tag-creation configuration settings translated
// from `tag.gpgSign`, `tag.forceSignAnnotated`, `user.signingKey`,
// `gpg.format`, `gpg.program`, `gpg.<format>.program`, `core.commentChar`,
// `core.commentString`, and `core.logAllRefUpdates`.
type TagConfigBundle struct {
	GPGSign            bool
	ForceSignAnnotated bool
	SigningKey         string
	GPGFormat          string
	SigningProgram     string
	CommentPrefix      string
	CommentAuto        bool
	HistoryMode        reflog.HistoryMode
}

// DefaultTagConfigBundle returns standard tag configuration defaults
// (`GPGFormat: "openpgp"`, `SigningProgram: "gpg"`, `CommentPrefix: "#"`,
// `HistoryMode: reflog.HistoryIfExists`).
func DefaultTagConfigBundle() TagConfigBundle {
	return TagConfigBundle{
		GPGFormat:      "openpgp",
		SigningProgram: "gpg",
		CommentPrefix:  "#",
		HistoryMode:    reflog.HistoryIfExists,
	}
}

// TranslateTagConfig translates `tag.gpgSign`, `tag.forceSignAnnotated`,
// `user.signingKey`, `gpg.format`, the selected signing program (`gpg.program`
// / `gpg.openpgp.program`, `gpg.x509.program`, or `gpg.ssh.program`),
// `core.commentChar`, `core.commentString`, and `core.logAllRefUpdates` from
// view.
func TranslateTagConfig(
	ctx context.Context,
	view *config.View,
	pctx config.PathContext,
	bare bool,
	createReflog bool,
) (TagConfigBundle, error) {
	if ctx == nil {
		panic("config/repo: nil context.Context in TranslateTagConfig is misuse")
	}
	if err := ctx.Err(); err != nil {
		return TagConfigBundle{}, err
	}

	histMode, _, err := TranslateTagHistoryMode(view, bare, createReflog)
	if err != nil {
		return TagConfigBundle{}, err
	}

	out := DefaultTagConfigBundle()
	out.HistoryMode = histMode
	if view == nil {
		return out, nil
	}

	if entry, ok, _, err := config.LookupEffective(*view, config.MustNewKey("tag", "", "gpgSign"), config.SelectAllValues()); err != nil {
		return TagConfigBundle{}, err
	} else if ok {
		b, bErr := entry.Bool()
		if bErr != nil {
			return TagConfigBundle{}, bErr
		}
		out.GPGSign = b
	}

	if entry, ok, _, err := config.LookupEffective(*view, config.MustNewKey("tag", "", "forceSignAnnotated"), config.SelectAllValues()); err != nil {
		return TagConfigBundle{}, err
	} else if ok {
		b, bErr := entry.Bool()
		if bErr != nil {
			return TagConfigBundle{}, bErr
		}
		out.ForceSignAnnotated = b
	}

	signingKey, gpgFormat, commentPrefix, commentAuto, err := translateSigningAndCommentConfig(view)
	if err != nil {
		return TagConfigBundle{}, err
	}
	out.SigningKey = signingKey
	out.GPGFormat = gpgFormat
	out.CommentPrefix = commentPrefix
	out.CommentAuto = commentAuto

	openpgpProg := "gpg"
	x509Prog := "gpgsm"
	sshProg := "ssh-keygen"

	entries, _ := view.Entries()
	for _, entry := range entries {
		if entry.Key.Section() != "gpg" || entry.Key.Name() != "program" {
			continue
		}
		if !entry.Key.HasSubsection() {
			p, present, pErr := entry.Path(ctx, pctx)
			if pErr != nil {
				return TagConfigBundle{}, pErr
			}
			if present && p != "" {
				openpgpProg = p
			}
			continue
		}
		switch entry.Key.Subsection() {
		case "openpgp":
			p, present, pErr := entry.Path(ctx, pctx)
			if pErr != nil {
				return TagConfigBundle{}, pErr
			}
			if present && p != "" {
				openpgpProg = p
			}
		case "x509":
			p, present, pErr := entry.Path(ctx, pctx)
			if pErr != nil {
				return TagConfigBundle{}, pErr
			}
			if present && p != "" {
				x509Prog = p
			}
		case "ssh":
			p, present, pErr := entry.Path(ctx, pctx)
			if pErr != nil {
				return TagConfigBundle{}, pErr
			}
			if present && p != "" {
				sshProg = p
			}
		}
	}

	switch out.GPGFormat {
	case "x509":
		out.SigningProgram = x509Prog
	case "ssh":
		out.SigningProgram = sshProg
	default:
		out.SigningProgram = openpgpProg
	}
	return out, nil
}

// ResolveTagCommentPrefix resolves the effective tag message comment prefix
// from bundle, explicitPrefix, and message.
func ResolveTagCommentPrefix(bundle TagConfigBundle, explicitPrefix string, message []byte) (string, error) {
	return ResolveCommentPrefix(CommitConfigBundle{
		CommentPrefix: bundle.CommentPrefix,
		CommentAuto:   bundle.CommentAuto,
	}, explicitPrefix, message)
}
