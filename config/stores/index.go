package stores

import (
	"fmt"
	"strconv"
	"strings"

	"github.com/greatliontech/git-go/config"
	cfgrepo "github.com/greatliontech/git-go/config/repo"
	"github.com/greatliontech/git-go/host"
	"github.com/greatliontech/git-go/index"
	idxfile "github.com/greatliontech/git-go/stores/index/file"
)

// TranslateIndexOptions translates `GIT_INDEX_VERSION`, `index.version`,
// `feature.manyFiles`, `index.skipHash`, `core.splitIndex`,
// `splitIndex.maxPercentChange`, `core.checkStat`, `core.trustctime`,
// `core.fileMode`, and `core.symlinks` from view and e into pure typed
// [idxfile.Options].
//
// Version precedence:
//  1. explicitVersion when non-zero (must be 2, 3, or 4)
//  2. GIT_INDEX_VERSION from e when present and non-empty
//  3. index.version from view when present
//  4. 4 when feature.manyFiles is true
//  5. 0 (lowest version able to represent the entries: 2 or 3)
func TranslateIndexOptions(view *config.View, e host.Environment, explicitVersion uint32) (idxfile.Options, error) {
	opts := idxfile.DefaultOptions()

	var manyFiles bool
	if view != nil {
		if entry, ok, _, err := config.LookupEffective(*view, config.MustNewKey("feature", "", "manyFiles"), config.SelectAllValues()); err != nil {
			return idxfile.Options{}, err
		} else if ok {
			b, convErr := entry.Bool()
			if convErr != nil {
				return idxfile.Options{}, convErr
			}
			manyFiles = b
		}
	}

	// Resolve target index version.
	switch {
	case explicitVersion != 0:
		if explicitVersion < 2 || explicitVersion > 4 {
			return idxfile.Options{}, &index.InvalidOptionError{
				Field:  "Version",
				Reason: fmt.Sprintf("unsupported explicit index version %d (must be 2, 3, or 4)", explicitVersion),
			}
		}
		opts.Version = explicitVersion

	default:
		if envVer, ok := e.LookupEnv("GIT_INDEX_VERSION"); ok && envVer != "" {
			parsed, pErr := strconv.ParseUint(strings.TrimSpace(envVer), 10, 32)
			if pErr != nil || parsed < 2 || parsed > 4 {
				return idxfile.Options{}, &index.InvalidOptionError{
					Field:  "GIT_INDEX_VERSION",
					Reason: fmt.Sprintf("invalid GIT_INDEX_VERSION %q (must be 2, 3, or 4)", envVer),
				}
			}
			opts.Version = uint32(parsed)
		} else if view != nil {
			if entry, ok, _, err := config.LookupEffective(*view, config.MustNewKey("index", "", "version"), config.SelectAllValues()); err != nil {
				return idxfile.Options{}, err
			} else if ok {
				if !entry.Valueless {
					if b, bOK := config.ParseBool(entry.Value, false); bOK && !b {
						// index.version=false leaves version at default.
					} else {
						v, convErr := entry.Int64()
						if convErr != nil {
							return idxfile.Options{}, convErr
						}
						if v < 2 || v > 4 {
							return idxfile.Options{}, &index.InvalidOptionError{
								Field:  "index.version",
								Reason: fmt.Sprintf("unsupported index.version %d (must be 2, 3, or 4)", v),
							}
						}
						opts.Version = uint32(v)
					}
				} else {
					_, convErr := entry.Int64()
					return idxfile.Options{}, convErr
				}
			}
		}
		if opts.Version == 0 && manyFiles {
			opts.Version = 4
		}
	}

	// Resolve index.skipHash (defaulting to false).
	if view != nil {
		if entry, ok, _, err := config.LookupEffective(*view, config.MustNewKey("index", "", "skipHash"), config.SelectAllValues()); err != nil {
			return idxfile.Options{}, err
		} else if ok {
			b, convErr := entry.Bool()
			if convErr != nil {
				return idxfile.Options{}, convErr
			}
			opts.SkipHash = b
		}

		// Resolve core.splitIndex.
		if entry, ok, _, err := config.LookupEffective(*view, config.MustNewKey("core", "", "splitIndex"), config.SelectAllValues()); err != nil {
			return idxfile.Options{}, err
		} else if ok {
			b, convErr := entry.Bool()
			if convErr != nil {
				return idxfile.Options{}, convErr
			}
			opts.SplitIndex = b
		}

		// Resolve splitIndex.maxPercentChange (0..100).
		if entry, ok, _, err := config.LookupEffective(*view, config.MustNewKey("splitIndex", "", "maxPercentChange"), config.SelectAllValues()); err != nil {
			return idxfile.Options{}, err
		} else if ok {
			v, convErr := entry.Int64()
			if convErr != nil {
				return idxfile.Options{}, convErr
			}
			if v < 0 || v > 100 {
				return idxfile.Options{}, &index.InvalidOptionError{
					Field:  "splitIndex.maxPercentChange",
					Reason: fmt.Sprintf("splitIndex.maxPercentChange value %d should be between 0 and 100", v),
				}
			}
			opts.MaxSplitPercent = int(v)
		}

		// Resolve core.checkStat ("default" or "minimal").
		if entry, ok, _, err := config.LookupEffective(*view, config.MustNewKey("core", "", "checkStat"), config.SelectAllValues()); err != nil {
			return idxfile.Options{}, err
		} else if ok {
			val, convErr := entry.StringValue()
			if convErr != nil {
				return idxfile.Options{}, convErr
			}
			switch strings.ToLower(strings.TrimSpace(val)) {
			case "default":
				opts.StatOptions.CheckStat = index.CheckStatFull
			case "minimal":
				opts.StatOptions.CheckStat = index.CheckStatMinimal
			default:
				return idxfile.Options{}, &index.InvalidOptionError{
					Field:  "core.checkStat",
					Reason: fmt.Sprintf("unknown core.checkStat value %q (want \"default\" or \"minimal\")", val),
				}
			}
		}

		// Resolve core.trustctime.
		if entry, ok, _, err := config.LookupEffective(*view, config.MustNewKey("core", "", "trustctime"), config.SelectAllValues()); err != nil {
			return idxfile.Options{}, err
		} else if ok {
			b, convErr := entry.Bool()
			if convErr != nil {
				return idxfile.Options{}, convErr
			}
			opts.StatOptions.TrustCTime = b
		}

		// Resolve core.fileMode.
		if entry, ok, _, err := config.LookupEffective(*view, config.MustNewKey("core", "", "fileMode"), config.SelectAllValues()); err != nil {
			return idxfile.Options{}, err
		} else if ok {
			b, convErr := entry.Bool()
			if convErr != nil {
				return idxfile.Options{}, convErr
			}
			opts.StatOptions.CheckExecutable = b
		}

		// Resolve core.symlinks.
		if entry, ok, _, err := config.LookupEffective(*view, config.MustNewKey("core", "", "symlinks"), config.SelectAllValues()); err != nil {
			return idxfile.Options{}, err
		} else if ok {
			b, convErr := entry.Bool()
			if convErr != nil {
				return idxfile.Options{}, convErr
			}
			opts.StatOptions.SupportSymlinks = b
		}

		// Resolve core.sharedRepository.
		perm, _, err := cfgrepo.TranslateSharedRepository(view)
		if err != nil {
			return idxfile.Options{}, err
		}
		opts.Perm = perm

		// Resolve core.lockfilePid.
		lockPID, _, err := TranslateLockfilePID(view)
		if err != nil {
			return idxfile.Options{}, err
		}
		if lockPID && e.PID() > 0 {
			opts.CompanionPID = e.PID()
		}
	}

	return opts, nil
}
