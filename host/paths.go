package host

import (
	"os"
	"path/filepath"

	"github.com/greatliontech/git-go/config"
)

// ResolveSystemConfigPath resolves the system-scope configuration file path
// using GIT_CONFIG_NOSYSTEM, GIT_CONFIG_SYSTEM, fallbackSystemPath, the
// configured installation prefix, and env's SystemConfigPath default.
// When system configuration is disabled or no system path is configured,
// enabled is false.
func ResolveSystemConfigPath(env Environment, fallbackSystemPath string) (path string, enabled bool, err error) {
	if rawNoSys, ok := env.LookupEnv("GIT_CONFIG_NOSYSTEM"); ok {
		b, bErr := parseEnvBool("GIT_CONFIG_NOSYSTEM", rawNoSys)
		if bErr != nil {
			return "", false, bErr
		}
		if b {
			return "", false, nil
		}
	}
	if sysPath, ok := env.LookupEnv("GIT_CONFIG_SYSTEM"); ok {
		if sysPath == "" || sysPath == os.DevNull {
			return "", false, nil
		}
		return filepath.Clean(sysPath), true, nil
	}
	if fallbackSystemPath != "" {
		return filepath.Clean(fallbackSystemPath), true, nil
	}
	if prefix, ok := env.PrefixDir(); ok && prefix != "" {
		if filepath.Base(prefix) == "etc" {
			return filepath.Join(prefix, "gitconfig"), true, nil
		}
		return filepath.Join(prefix, "etc", "gitconfig"), true, nil
	}
	if sysDef := env.SystemConfigPath(); sysDef != "" {
		return filepath.Clean(sysDef), true, nil
	}
	return "", false, nil
}

// ResolveGlobalConfigPaths returns the ordered global-scope configuration file
// paths to read: either the single replacement path in GIT_CONFIG_GLOBAL, or
// $XDG_CONFIG_HOME/git/config (or $HOME/.config/git/config when XDG_CONFIG_HOME
// is unset or empty) followed by $HOME/.gitconfig.
func ResolveGlobalConfigPaths(env Environment) []string {
	if globalOverride, ok := env.LookupEnv("GIT_CONFIG_GLOBAL"); ok {
		if globalOverride == "" || globalOverride == os.DevNull {
			return nil
		}
		return []string{filepath.Clean(globalOverride)}
	}
	var paths []string
	if xdg, ok := env.LookupEnv("XDG_CONFIG_HOME"); ok && xdg != "" {
		paths = append(paths, filepath.Join(xdg, "git", "config"))
	} else if home, ok := env.HomeDir(); ok && home != "" {
		paths = append(paths, filepath.Join(home, ".config", "git", "config"))
	}
	if home, ok := env.HomeDir(); ok && home != "" {
		paths = append(paths, filepath.Join(home, ".gitconfig"))
	}
	return paths
}

func parseEnvBool(envName, raw string) (bool, error) {
	if raw == "" {
		return false, nil
	}
	if b, ok := config.ParseBool(raw, false); ok {
		return b, nil
	}
	return false, &config.ConversionError{
		Key:   config.MustNewKey("env", "", "bool"),
		Type:  "bool",
		Value: raw,
		Origin: config.Origin{
			Kind: config.OriginKindValue,
			Name: envName,
		},
	}
}
