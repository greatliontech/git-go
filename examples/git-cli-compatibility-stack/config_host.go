package main

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"time"

	"github.com/greatliontech/git-go/config"
	cfgfile "github.com/greatliontech/git-go/config/file"
	cfgrepo "github.com/greatliontech/git-go/config/repo"
	cfgstores "github.com/greatliontech/git-go/config/stores"
	"github.com/greatliontech/git-go/gitdir"
	"github.com/greatliontech/git-go/host"
	"github.com/greatliontech/git-go/index"
	"github.com/greatliontech/git-go/lib/opt"
	"github.com/greatliontech/git-go/object"
	"github.com/greatliontech/git-go/policy/fsck"
	"github.com/greatliontech/git-go/repository"
)

// discoveredStack holds the explicit host environment, discovered repository
// layout, and effective configuration view loaded across protected and local files.
type discoveredStack struct {
	env            host.Environment
	profile        cfgfile.Profile
	layout         gitdir.Layout
	repoView       *config.View
	conditionalTag string
	evalNow        time.Time
	clockSec       *int64
}

func (d *discoveredStack) advanceClock(deltaSec int64) {
	*d.clockSec += deltaSec
}

type openedConfiguredRepo struct {
	repo         *repository.Repository
	fsckCfg      cfgrepo.FsckConfig
	eolCfg       cfgrepo.EOLConfig
	idxValidator index.EntryValidator
}

// loadConfigAndDiscover snapshots explicit GIT_* variables without touching
// os.Environ(), loads protected (system + global) config first to evaluate
// safe.directory trust, discovers .git upward, and loads the full repository view.
func loadConfigAndDiscover(ctx context.Context, rootDir, homeDir, subDir string) (*discoveredStack, error) {
	evalNow := time.Date(2026, time.May, 15, 12, 0, 0, 0, time.UTC)
	clockSec := evalNow.Unix()
	uid := os.Geteuid()

	// Supply explicit environment variables, home dir, UID, and clock instead of
	// reading ambient process state so behavior is deterministic and sandboxed.
	env := host.NewEnvironment(host.EnvironmentOptions{
		Env: map[string]string{
			"GIT_CEILING_DIRECTORIES": filepath.Join(rootDir, "workspace"),
			"GIT_AUTHOR_NAME":         "A. Lovelace",
			"GIT_AUTHOR_EMAIL":        "ADA@LAPTOP.LOCAL",
			"GIT_AUTHOR_DATE":         "2026-05-15T10:00:00Z",
			"GIT_COMMITTER_NAME":      "Release Bot",
			"GIT_COMMITTER_EMAIL":     "release-bot@example.com",
			"GIT_COMMITTER_DATE":      "2026-05-15T10:05:00Z",
		},
		HomeDir:      opt.Of(homeDir),
		EffectiveUID: opt.FromCond(uint32(uid), uid >= 0),
		EvalSymlinks: func(_ context.Context, p string) (string, error) {
			return filepath.EvalSymlinks(p)
		},
		Hostname: "workstation.local",
		PID:      4242,
		Clock: func() time.Time {
			return time.Unix(clockSec, 0).UTC()
		},
	})

	// DenyAllPrograms + RefuseProgramRunner guarantees untrusted repository config
	// cannot spawn external helpers (diff/filter/credential commands).
	profile := cfgfile.LikeGitProfile(cfgfile.LikeGitOptions{
		Environment:       env,
		SystemConfigPath:  os.DevNull,
		ProgramAuthorizer: host.DenyAllPrograms(),
		ProgramRunner:     host.RefuseProgramRunner(),
	})

	// Load only protected (system + global) config before trusting any .git dir
	// so safe.directory and ceiling settings cannot be spoofed by the repo itself.
	protectedView, err := cfgfile.LoadProtectedView(ctx, profile)
	if err != nil {
		return nil, err
	}
	discOpts, err := cfgstores.TranslateDiscoverOptions(ctx, env, protectedView)
	if err != nil {
		return nil, err
	}
	layout, err := gitdir.Discover(ctx, subDir, discOpts)
	if err != nil {
		return nil, err
	}

	repoView, err := cfgfile.LoadRepositoryView(ctx, profile, cfgfile.RepositorySourceOptions{
		CommonDir:    layout.CommonDir,
		GitDir:       layout.GitDir,
		WorktreeRoot: layout.WorktreeRoot,
		HeadBranch:   func() (string, bool) { return "release/v1", true },
	})
	if err != nil {
		return nil, err
	}

	chanEntry, hasChan, _, err := config.LookupEffective(*repoView, config.MustNewKey("release", "", "channel"), config.SelectAllValues())
	if err != nil {
		return nil, err
	}
	if !hasChan {
		return nil, errors.New("conditional includeIf onbranch:release/* did not activate")
	}

	return &discoveredStack{
		env:            env,
		profile:        profile,
		layout:         layout,
		repoView:       repoView,
		conditionalTag: chanEntry.Value,
		evalNow:        evalNow,
		clockSec:       &clockSec,
	}, nil
}

// openConfiguredRepo translates config keys into pure typed options for gitdir,
// policy/fsck, and EOL conversion before opening the repository on disk.
func openConfiguredRepo(ctx context.Context, ds *discoveredStack) (*openedConfiguredRepo, error) {
	openOpts, err := cfgstores.TranslateOpenOptions(ctx, ds.repoView, ds.env, ds.profile.PIDLockOptions())
	if err != nil {
		return nil, err
	}
	fsckCfg, err := cfgrepo.TranslateFsckConfig(ctx, ds.repoView, cfgrepo.FsckConfigInput{
		Format:      object.SHA256,
		HostFiles:   ds.profile.HostFileReaderForRepo(ds.layout.GitDir, ds.layout.CommonDir),
		PathContext: ds.env.PathContext(),
	})
	if err != nil {
		return nil, err
	}
	eolCfg, err := cfgrepo.TranslateEOLConfig(ds.repoView)
	if err != nil {
		return nil, err
	}

	// Enforce strict index entry path validation (blocking .git/ paths, etc.).
	idxValidator := fsck.NewIndexEntryValidator(fsck.DefaultIndexPathOptions())
	openOpts.Index.File.Validator = idxValidator

	repo, err := ds.layout.Open(ctx, openOpts)
	if err != nil {
		return nil, err
	}
	return &openedConfiguredRepo{
		repo:         repo,
		fsckCfg:      fsckCfg,
		eolCfg:       eolCfg,
		idxValidator: idxValidator,
	}, nil
}

func resolveCommitIdentities(env host.Environment, repoView *config.View) (author, committer object.Identity, err error) {
	identResolver := cfgrepo.LikeGitIdentityResolver(cfgrepo.LikeGitIdentityOptions{
		Environment: env,
		ConfigView:  repoView,
	})
	author, err = identResolver.ResolveIdentity(cfgrepo.IdentityResolveRequest{
		Operation: "commit",
		Role:      cfgrepo.RoleAuthor,
	})
	if err != nil {
		return object.Identity{}, object.Identity{}, err
	}
	committer, err = identResolver.ResolveIdentity(cfgrepo.IdentityResolveRequest{
		Operation: "commit",
		Role:      cfgrepo.RoleCommitter,
	})
	if err != nil {
		return object.Identity{}, object.Identity{}, err
	}
	return author, committer, nil
}
