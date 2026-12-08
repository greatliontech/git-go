package lfs

import (
	"strings"

	"github.com/greatliontech/git-go/config"
	"github.com/greatliontech/git-go/credential"
	"github.com/greatliontech/git-go/lfs"
	"github.com/greatliontech/git-go/lib/quote"
)

// TranslateCustomAgents discovers custom transfer agents from trusted
// `lfs.customtransfer.<name>.path` configuration (never from `.lfsconfig`) only
// for non-empty `<name>` without dots, preserving `<name>`'s case, splitting
// `.args` via shell word quoting while keeping `.path` as a single executable,
// defaulting `Concurrent` to `true` and `Direction` to `both`, and mapping
// unrecognized `.direction` strings to [lfs.AgentDirectionNone].
func TranslateCustomAgents(mc MergedConfig) ([]lfs.CustomAgent, error) {
	type rawAgent struct {
		name       string
		path       string
		hasPath    bool
		rawArgs    string
		hasArgs    bool
		concurrent bool
		direction  lfs.AgentDirection
	}
	var order []string
	byName := make(map[string]*rawAgent)
	getOrCreate := func(name string) *rawAgent {
		if a, ok := byName[name]; ok {
			return a
		}
		a := &rawAgent{
			name:       name,
			concurrent: true,
			direction:  lfs.AgentDirectionBoth,
		}
		byName[name] = a
		order = append(order, name)
		return a
	}

	// Only trusted `.gitconfig` entries (`mc.TrustedEntries()`) may define agent programs!
	for _, entry := range mc.TrustedEntries() {
		canon := CanonicalDotKey(entry.Key)
		parts := strings.Split(canon, ".")
		// `lfs.customtransfer.<name>.<prop>` -> must have 4 dot-parts (`<name>` non-empty and without dots!).
		if len(parts) != 4 || parts[0] != "lfs" || parts[1] != "customtransfer" || parts[2] == "" {
			continue
		}
		name := parts[2]
		prop := parts[3]
		ag := getOrCreate(name)
		switch prop {
		case "path":
			if !entry.Valueless && entry.Value != "" {
				ag.path = entry.Value
				ag.hasPath = true
			} else {
				ag.path = ""
				ag.hasPath = false
			}
		case "args":
			if !entry.Valueless {
				ag.rawArgs = entry.Value
				ag.hasArgs = true
			} else {
				ag.rawArgs = ""
				ag.hasArgs = false
			}
		case "concurrent":
			if b, ok := config.ParseBool(entry.Value, entry.Valueless); ok {
				ag.concurrent = b
			} else {
				ag.concurrent = true
			}
		case "direction":
			if entry.Valueless {
				ag.direction = lfs.AgentDirectionNone
				continue
			}
			switch strings.ToLower(strings.TrimSpace(entry.Value)) {
			case "", "both":
				ag.direction = lfs.AgentDirectionBoth
			case "download":
				ag.direction = lfs.AgentDirectionDownload
			case "upload":
				ag.direction = lfs.AgentDirectionUpload
			default:
				ag.direction = lfs.AgentDirectionNone
			}
		}
	}

	var out []lfs.CustomAgent
	for _, name := range order {
		ag := byName[name]
		if !ag.hasPath || ag.path == "" {
			continue
		}
		var parsedArgs []string
		if ag.hasArgs && strings.TrimSpace(ag.rawArgs) != "" {
			words, qErr := splitShellArgs(ag.rawArgs)
			if qErr != nil {
				return nil, &InvalidConfigError{
					Key:    "lfs.customtransfer." + name + ".args",
					Value:  lfs.RedactDiagnostic(ag.rawArgs),
					Reason: "malformed shell quoting in customtransfer args",
					Cause:  credential.RedactError(qErr),
				}
			}
			parsedArgs = words
		}
		out = append(out, lfs.CustomAgent{
			Name:       ag.name,
			Program:    ag.path,
			Args:       parsedArgs,
			Concurrent: ag.concurrent,
			Direction:  ag.direction,
		})
	}
	return out, nil
}

func splitShellArgs(s string) ([]string, error) {
	return quote.SplitShellArgs(s)
}

// ResolveStandaloneAgent resolves `lfs.<url>.standalonetransferagent` via URL
// matching with unscoped `lfs.standalonetransferagent` as fallback, otherwise
// selecting [lfs.StandaloneFileAdapterName] when `ep.IsFileEndpoint` is true.
func ResolveStandaloneAgent(mc MergedConfig, ep lfs.Endpoint) (string, error) {
	trusted := mc.TrustedEntries()
	if ep.Endpoint != "" {
		key := config.MustNewKey("lfs", "", "standalonetransferagent")
		if matched, found, err := config.LookupURL(trusted, key, ep.Endpoint); err == nil && found && !matched.Valueless && matched.Value != "" {
			return matched.Value, nil
		}
	}
	if e, ok := mc.lookupLast("lfs", "", "standalonetransferagent", true); ok && !e.Valueless && e.Value != "" {
		return e.Value, nil
	}
	if ep.IsFileEndpoint {
		return lfs.StandaloneFileAdapterName, nil
	}
	return "", nil
}
