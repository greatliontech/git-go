package repo

import (
	"fmt"
	"strings"
	"time"

	"github.com/greatliontech/git-go/config"
	"github.com/greatliontech/git-go/host"
	"github.com/greatliontech/git-go/lib/opt"
	"github.com/greatliontech/git-go/object"
	"github.com/greatliontech/git-go/syntax/gitdate"
)

// IdentityRole identifies which actor an [object.Identity] represents.
type IdentityRole string

const (
	// RoleAuthor is the commit author identity (GIT_AUTHOR_*, author.*, user.*).
	RoleAuthor IdentityRole = "author"
	// RoleCommitter is the commit committer identity (GIT_COMMITTER_*, committer.*, user.*).
	RoleCommitter IdentityRole = "committer"
	// RoleTagger is the annotated tagger identity (GIT_COMMITTER_*, committer.*, user.*).
	RoleTagger IdentityRole = "tagger"
	// RoleReflog is the reflog entry identity (GIT_COMMITTER_*, committer.*, user.*).
	RoleReflog IdentityRole = "reflog"
)

// IdentityResolveRequest supplies inputs for resolving an [object.Identity].
type IdentityResolveRequest struct {
	Operation string
	Role      IdentityRole
	Explicit  opt.Val[object.Identity]
	When      time.Time
}

// IdentityResolver resolves an [object.Identity] for an operation.
type IdentityResolver interface {
	ResolveIdentity(req IdentityResolveRequest) (object.Identity, error)
}

// IdentityResolverFunc adapts a function to [IdentityResolver].
type IdentityResolverFunc func(req IdentityResolveRequest) (object.Identity, error)

// ResolveIdentity implements [IdentityResolver].
func (f IdentityResolverFunc) ResolveIdentity(req IdentityResolveRequest) (object.Identity, error) {
	if f == nil {
		return object.Identity{}, &NoIdentityError{
			Operation: req.Operation,
			Role:      req.Role,
		}
	}
	return f(req)
}

// StaticIdentityResolver returns an [IdentityResolver] that uses defaultIdent when
// no explicit identity is supplied, or fails with [*NoIdentityError] when
// defaultIdent is unset or missing a name or email.
func StaticIdentityResolver(defaultIdent opt.Val[object.Identity], clock host.Clock) IdentityResolver {
	return IdentityResolverFunc(func(req IdentityResolveRequest) (object.Identity, error) {
		if explicit, ok := req.Explicit.Get(); ok {
			return fillIdentityTime(explicit, req.When, clock), nil
		}
		def, hasDef := defaultIdent.Get()
		if !hasDef || strings.TrimSpace(def.Name) == "" || strings.TrimSpace(def.Email) == "" {
			return object.Identity{}, &NoIdentityError{
				Operation: req.Operation,
				Role:      req.Role,
				Detail:    "no explicit or default identity configured",
			}
		}
		return fillIdentityTime(def, req.When, clock), nil
	})
}

// LikeGitIdentityOptions configures [LikeGitIdentityResolver].
type LikeGitIdentityOptions struct {
	Environment     host.Environment
	ConfigView      *config.View
	DefaultIdentity opt.Val[object.Identity]
}

// DefaultLikeGitIdentityOptions returns baseline zero-value [LikeGitIdentityOptions].
func DefaultLikeGitIdentityOptions() LikeGitIdentityOptions {
	return LikeGitIdentityOptions{}
}

// LikeGitIdentityResolver resolves author, committer, tagger, and reflog
// identities using Git's precedence rules:
//  1. Explicit caller [object.Identity] override
//  2. Role environment variables (GIT_AUTHOR_NAME/EMAIL/DATE or GIT_COMMITTER_NAME/EMAIL/DATE)
//  3. Role configuration keys (author.name/email or committer.name/email)
//  4. Shared configuration keys (user.name/email)
//  5. Explicit DefaultIdentity or Environment.FallbackIdentity (unless user.useConfigOnly is true)
func LikeGitIdentityResolver(opts LikeGitIdentityOptions) IdentityResolver {
	defIdent := opts.DefaultIdentity
	return IdentityResolverFunc(func(req IdentityResolveRequest) (object.Identity, error) {
		if explicit, ok := req.Explicit.Get(); ok {
			return fillIdentityTime(explicit, req.When, opts.Environment.Clock()), nil
		}

		useConfigOnly := false
		if opts.ConfigView != nil {
			if entry, ok, _, err := config.LookupEffective(*opts.ConfigView, config.MustNewKey("user", "", "useConfigOnly"), config.SelectAllValues()); err != nil {
				return object.Identity{}, err
			} else if ok {
				b, bErr := entry.Bool()
				if bErr != nil {
					return object.Identity{}, bErr
				}
				useConfigOnly = b
			}
		}

		var envNameKey, envEmailKey, envDateKey string
		var cfgSection string
		if req.Role == RoleAuthor {
			envNameKey = "GIT_AUTHOR_NAME"
			envEmailKey = "GIT_AUTHOR_EMAIL"
			envDateKey = "GIT_AUTHOR_DATE"
			cfgSection = "author"
		} else {
			envNameKey = "GIT_COMMITTER_NAME"
			envEmailKey = "GIT_COMMITTER_EMAIL"
			envDateKey = "GIT_COMMITTER_DATE"
			cfgSection = "committer"
		}

		name, nameGiven, err := resolveIdentComponent(opts.Environment, opts.ConfigView, envNameKey, cfgSection, "name")
		if err != nil {
			return object.Identity{}, err
		}
		email, emailGiven, err := resolveIdentComponent(opts.Environment, opts.ConfigView, envEmailKey, cfgSection, "email")
		if err != nil {
			return object.Identity{}, err
		}

		def, hasDef := defIdent.Get()
		if !nameGiven {
			if useConfigOnly {
				return object.Identity{}, &NoIdentityError{
					Operation: req.Operation,
					Role:      req.Role,
					Detail:    "no name was given and user.useConfigOnly is enabled",
				}
			}
			if hasDef && def.Name != "" {
				name = def.Name
				nameGiven = true
			} else if fbName, _ := opts.Environment.FallbackIdentity(); fbName != "" {
				name = fbName
				nameGiven = true
			}
		}

		if !emailGiven {
			if useConfigOnly {
				return object.Identity{}, &NoIdentityError{
					Operation: req.Operation,
					Role:      req.Role,
					Detail:    "no email was given and user.useConfigOnly is enabled",
				}
			}
			if hasDef && def.Email != "" {
				email = def.Email
				emailGiven = true
			} else if _, fbEmail := opts.Environment.FallbackIdentity(); fbEmail != "" {
				email = fbEmail
				emailGiven = true
			}
		}

		cleanName := SanitizeIdentityField(name)
		cleanEmail := SanitizeIdentityField(email)
		if !nameGiven || cleanName == "" {
			return object.Identity{}, &NoIdentityError{
				Operation: req.Operation,
				Role:      req.Role,
				Detail:    "unable to determine identity name",
			}
		}
		if !emailGiven || cleanEmail == "" {
			return object.Identity{}, &NoIdentityError{
				Operation: req.Operation,
				Role:      req.Role,
				Detail:    "unable to determine identity email",
			}
		}

		sigTime, err := resolveIdentTimestamp(req.When, opts.Environment, envDateKey)
		if err != nil {
			return object.Identity{}, err
		}
		return object.Identity{
			Name:  cleanName,
			Email: cleanEmail,
			When:  sigTime,
		}, nil
	})
}

func resolveIdentComponent(
	e host.Environment,
	view *config.View,
	envKey string,
	roleSection string,
	varName string,
) (string, bool, error) {
	if v, ok := e.LookupEnv(envKey); ok {
		return v, true, nil
	}
	if view != nil {
		roleKey := config.MustNewKey(roleSection, "", varName)
		if entry, ok, _, err := config.LookupEffective(*view, roleKey, config.SelectAllValues()); err != nil {
			return "", false, err
		} else if ok {
			s, sErr := entry.StringValue()
			if sErr != nil {
				return "", false, sErr
			}
			return s, true, nil
		}
		userKey := config.MustNewKey("user", "", varName)
		if entry, ok, _, err := config.LookupEffective(*view, userKey, config.SelectAllValues()); err != nil {
			return "", false, err
		} else if ok {
			s, sErr := entry.StringValue()
			if sErr != nil {
				return "", false, sErr
			}
			return s, true, nil
		}
	}
	return "", false, nil
}

func resolveIdentTimestamp(explicit time.Time, e host.Environment, envDateKey string) (object.RecordedTime, error) {
	if !explicit.IsZero() {
		return recordedTimeFromGoTime(explicit), nil
	}
	now := e.Now()
	if now.IsZero() {
		now = time.Unix(0, 0).UTC()
	}
	if rawDate, ok := e.LookupEnv(envDateKey); ok && rawDate != "" {
		rt, err := gitdate.ParseDate(rawDate, now)
		if err != nil {
			return object.RecordedTime{}, &config.ConversionError{
				Key:    config.MustNewKey("env", "", "date"),
				Type:   "date",
				Value:  rawDate,
				Origin: config.Origin{Kind: config.OriginKindValue, Name: envDateKey},
				Detail: fmt.Sprintf("invalid %s value %q", envDateKey, rawDate),
				Err:    err,
			}
		}
		return rt, nil
	}
	return recordedTimeFromGoTime(now), nil
}

func fillIdentityTime(id object.Identity, explicit time.Time, clock host.Clock) object.Identity {
	if id.When.Seconds != 0 || id.When.OffsetMinutes != 0 {
		return id
	}
	t := host.ResolveTimestamp(explicit, clock)
	id.When = recordedTimeFromGoTime(t)
	return id
}

func recordedTimeFromGoTime(t time.Time) object.RecordedTime {
	_, offsetSec := t.Zone()
	return object.RecordedTime{
		Seconds:       t.Unix(),
		OffsetMinutes: int16(offsetSec / 60),
	}
}
