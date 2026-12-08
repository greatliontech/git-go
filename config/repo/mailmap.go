package repo

import (
	"context"
	"fmt"

	"github.com/greatliontech/git-go/config"
	"github.com/greatliontech/git-go/lib/opt"
	"github.com/greatliontech/git-go/rules/mailmap"
)

// MailmapConfig holds the resolved `mailmap.file` and `mailmap.blob` settings
// and their configuration origins.
type MailmapConfig struct {
	File       string
	HasFile    bool
	FileOrigin config.Origin
	Blob       string
	HasBlob    bool
	BlobOrigin config.Origin
}

// TranslateMailmapConfig translates `mailmap.file` (via configuration pathname
// conversion) and `mailmap.blob` from view, retaining each setting's
// [config.Origin].
func TranslateMailmapConfig(ctx context.Context, view *config.View, pctx config.PathContext) (MailmapConfig, error) {
	if ctx == nil {
		panic("config/repo: nil context.Context in TranslateMailmapConfig is misuse")
	}
	if err := ctx.Err(); err != nil {
		return MailmapConfig{}, err
	}
	if view == nil {
		return MailmapConfig{}, nil
	}

	var out MailmapConfig

	if entry, ok, _, err := config.LookupEffectiveContext(ctx, *view, config.MustNewKey("mailmap", "", "file"), config.SelectAllValues()); err != nil {
		return MailmapConfig{}, err
	} else if ok {
		resolved, present, pErr := entry.Path(ctx, pctx)
		if pErr != nil {
			return MailmapConfig{}, pErr
		}
		if present {
			out.File = resolved
			out.HasFile = true
			out.FileOrigin = entry.Origin
		}
	}

	if entry, ok, _, err := config.LookupEffectiveContext(ctx, *view, config.MustNewKey("mailmap", "", "blob"), config.SelectAllValues()); err != nil {
		return MailmapConfig{}, err
	} else if ok {
		val, sErr := entry.StringValue()
		if sErr != nil {
			return MailmapConfig{}, sErr
		}
		out.Blob = val
		out.HasBlob = true
		out.BlobOrigin = entry.Origin
	}

	return out, nil
}

func formatConfigOrigin(orig config.Origin) string {
	switch {
	case orig.Name != "" && orig.Line > 0:
		return fmt.Sprintf("%s:%s:%d", orig.Scope, orig.Name, orig.Line)
	case orig.Name != "":
		return fmt.Sprintf("%s:%s", orig.Scope, orig.Name)
	case orig.Scope != config.ScopeUnknown:
		return orig.Scope.String()
	default:
		return ""
	}
}

// ApplyToCompatibility returns a copy of opts wired with c's external mailmap
// file and blob settings, preserving standard mailmap precedence and retaining
// configuration source origins.
func (c MailmapConfig) ApplyToCompatibility(
	opts mailmap.CompatibilityOptions,
	openFile func(path string) mailmap.FileOpener,
	blobResolver mailmap.BlobResolver,
) mailmap.CompatibilityOptions {
	if blobResolver != nil {
		opts.BlobResolver = blobResolver
	}
	if c.HasBlob {
		opts.BlobSpec = opt.Of(c.Blob)
		if c.Blob == "" {
			opts.BlobOrigin = mailmap.SourceOrigin{}
		} else {
			opts.BlobOrigin = mailmap.SourceOrigin{
				Kind:   mailmap.SourceBlob,
				Name:   c.Blob,
				Detail: formatConfigOrigin(c.BlobOrigin),
			}
		}
	}
	if c.HasFile {
		if c.File == "" {
			opts.File = nil
			opts.FileOrigin = mailmap.SourceOrigin{}
		} else {
			opts.FileOrigin = mailmap.SourceOrigin{
				Kind:   mailmap.SourceFile,
				Name:   c.File,
				Detail: formatConfigOrigin(c.FileOrigin),
			}
			if openFile != nil {
				opener := openFile(c.File)
				if opener == nil {
					opener = mailmap.FileOpenerFunc(nil)
				}
				opts.File = opener
			} else if opts.File == nil {
				opts.File = mailmap.FileOpenerFunc(nil)
			}
		}
	}
	return opts
}
