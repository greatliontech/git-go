package host_test

import (
	"errors"
	"os"
	"path/filepath"
	"slices"
	"testing"

	"github.com/greatliontech/git-go/config"
	"github.com/greatliontech/git-go/host"
	"github.com/greatliontech/git-go/lib/opt"
	"github.com/greatliontech/stipulator/stipulate"
	"pgregory.net/rapid"
)

func TestResolveSystemAndGlobalConfigPaths(t *testing.T) {
	t.Parallel()
	stipulate.Covers(t,
		"REQ-config-global-order",
		"REQ-config-system-selection",
		"REQ-host-like-git-variables",
	)

	// 1. Unset installation prefix with no SystemConfigPath, no fallbackSystemPath,
	// and no GIT_CONFIG_SYSTEM returns ("", false, nil).
	for name, e := range map[string]host.Environment{
		"zero":   {},
		"empty":  host.NewEnvironment(host.EnvironmentOptions{}),
		"marked": host.NewEnvironment(host.EnvironmentOptions{PrefixDir: opt.FromCond("/opt/git", false)}),
	} {
		gotPath, enabled, err := host.ResolveSystemConfigPath(e, "")
		if err != nil || enabled || gotPath != "" {
			t.Fatalf("%s ResolveSystemConfigPath = (%q, %v, %v), want (\"\", false, nil)", name, gotPath, enabled, err)
		}
	}

	// 2. SystemConfigPath default (as populated by SnapshotHostEnvironment) is used when
	// neither GIT_CONFIG_SYSTEM, fallbackSystemPath, nor PrefixDir is set.
	envWithSysDefault := host.NewEnvironment(host.EnvironmentOptions{
		PrefixDir:        opt.FromCond("/ignored-because-unset", false),
		SystemConfigPath: "/etc/gitconfig",
	})
	sysPath, enabled, err := host.ResolveSystemConfigPath(envWithSysDefault, "")
	if err != nil || !enabled || sysPath != filepath.Clean("/etc/gitconfig") {
		t.Fatalf("ResolveSystemConfigPath SystemConfigPath fallback = (%q, %v, %v)", sysPath, enabled, err)
	}

	// 3. Set PrefixDir overrides SystemConfigPath; "/etc" prefix avoids "/etc/etc/gitconfig".
	envUsrLocal := host.NewEnvironment(host.EnvironmentOptions{
		PrefixDir:        opt.Of("/usr/local"),
		SystemConfigPath: "/etc/gitconfig",
	})
	sysPath, enabled, err = host.ResolveSystemConfigPath(envUsrLocal, "")
	if err != nil || !enabled || sysPath != filepath.Join("/usr/local", "etc", "gitconfig") {
		t.Fatalf("ResolveSystemConfigPath /usr/local = (%q, %v, %v)", sysPath, enabled, err)
	}

	envEtcPrefix := host.NewEnvironment(host.EnvironmentOptions{
		PrefixDir: opt.Of("/etc"),
	})
	sysPath, enabled, err = host.ResolveSystemConfigPath(envEtcPrefix, "")
	if err != nil || !enabled || sysPath != filepath.Join("/etc", "gitconfig") {
		t.Fatalf("ResolveSystemConfigPath /etc = (%q, %v, %v)", sysPath, enabled, err)
	}

	// 4. fallbackSystemPath overrides PrefixDir and SystemConfigPath.
	sysPath, enabled, err = host.ResolveSystemConfigPath(envUsrLocal, "/explicit/fallback/gitconfig")
	if err != nil || !enabled || sysPath != filepath.Clean("/explicit/fallback/gitconfig") {
		t.Fatalf("ResolveSystemConfigPath fallbackSystemPath = (%q, %v, %v)", sysPath, enabled, err)
	}

	// 5. GIT_CONFIG_SYSTEM overrides fallbackSystemPath, PrefixDir, and SystemConfigPath;
	// empty or os.DevNull disables system config.
	envSysOverride := host.NewEnvironment(host.EnvironmentOptions{
		Env:              map[string]string{"GIT_CONFIG_SYSTEM": "/custom/sys.cfg"},
		PrefixDir:        opt.Of("/usr/local"),
		SystemConfigPath: "/etc/gitconfig",
	})
	sysPath, enabled, err = host.ResolveSystemConfigPath(envSysOverride, "/explicit/fallback/gitconfig")
	if err != nil || !enabled || sysPath != filepath.Clean("/custom/sys.cfg") {
		t.Fatalf("ResolveSystemConfigPath GIT_CONFIG_SYSTEM = (%q, %v, %v)", sysPath, enabled, err)
	}

	for _, disabledVal := range []string{"", os.DevNull} {
		envSysEmpty := host.NewEnvironment(host.EnvironmentOptions{
			Env:              map[string]string{"GIT_CONFIG_SYSTEM": disabledVal},
			PrefixDir:        opt.Of("/usr/local"),
			SystemConfigPath: "/etc/gitconfig",
		})
		sysPath, enabled, err = host.ResolveSystemConfigPath(envSysEmpty, "/explicit/fallback/gitconfig")
		if err != nil || enabled || sysPath != "" {
			t.Fatalf("ResolveSystemConfigPath GIT_CONFIG_SYSTEM=%q = (%q, %v, %v), want disabled", disabledVal, sysPath, enabled, err)
		}
	}

	// 6. GIT_CONFIG_NOSYSTEM=true disables all system sources; false keeps normal resolution; invalid bool fails.
	envNoSys := host.NewEnvironment(host.EnvironmentOptions{
		Env: map[string]string{
			"GIT_CONFIG_NOSYSTEM": "true",
			"GIT_CONFIG_SYSTEM":   "/custom/sys.cfg",
		},
		PrefixDir:        opt.Of("/usr/local"),
		SystemConfigPath: "/etc/gitconfig",
	})
	sysPath, enabled, err = host.ResolveSystemConfigPath(envNoSys, "/explicit/fallback/gitconfig")
	if err != nil || enabled || sysPath != "" {
		t.Fatalf("ResolveSystemConfigPath GIT_CONFIG_NOSYSTEM=true = (%q, %v, %v)", sysPath, enabled, err)
	}

	envNoSysFalse := host.NewEnvironment(host.EnvironmentOptions{
		Env: map[string]string{
			"GIT_CONFIG_NOSYSTEM": "0",
			"GIT_CONFIG_SYSTEM":   "/custom/sys.cfg",
		},
	})
	sysPath, enabled, err = host.ResolveSystemConfigPath(envNoSysFalse, "")
	if err != nil || !enabled || sysPath != filepath.Clean("/custom/sys.cfg") {
		t.Fatalf("ResolveSystemConfigPath GIT_CONFIG_NOSYSTEM=0 = (%q, %v, %v)", sysPath, enabled, err)
	}

	envBadNoSys := host.NewEnvironment(host.EnvironmentOptions{
		Env: map[string]string{"GIT_CONFIG_NOSYSTEM": "not-a-bool"},
	})
	if _, _, err := host.ResolveSystemConfigPath(envBadNoSys, ""); !errors.Is(err, config.ErrInvalidConfig) {
		t.Fatalf("ResolveSystemConfigPath invalid GIT_CONFIG_NOSYSTEM err = %v, want ErrInvalidConfig", err)
	}

	// 7. Global config path order: $XDG_CONFIG_HOME/git/config (or $HOME/.config/git/config)
	// before $HOME/.gitconfig, unless GIT_CONFIG_GLOBAL selects the single replacement source.
	if got := host.ResolveGlobalConfigPaths(host.NewEnvironment(host.EnvironmentOptions{})); len(got) != 0 {
		t.Fatalf("ResolveGlobalConfigPaths empty env = %v, want empty", got)
	}

	envDefaultGlobal := host.NewEnvironment(host.EnvironmentOptions{
		HomeDir: opt.Of("/home/alice"),
	})
	wantDefaultGlobal := []string{
		filepath.Join("/home/alice", ".config", "git", "config"),
		filepath.Join("/home/alice", ".gitconfig"),
	}
	if got := host.ResolveGlobalConfigPaths(envDefaultGlobal); !slices.Equal(got, wantDefaultGlobal) {
		t.Fatalf("ResolveGlobalConfigPaths default = %v, want %v", got, wantDefaultGlobal)
	}

	envXDGGlobal := host.NewEnvironment(host.EnvironmentOptions{
		Env:     map[string]string{"XDG_CONFIG_HOME": "/xdg/cfg"},
		HomeDir: opt.Of("/home/alice"),
	})
	wantXDGGlobal := []string{
		filepath.Join("/xdg/cfg", "git", "config"),
		filepath.Join("/home/alice", ".gitconfig"),
	}
	if got := host.ResolveGlobalConfigPaths(envXDGGlobal); !slices.Equal(got, wantXDGGlobal) {
		t.Fatalf("ResolveGlobalConfigPaths XDG = %v, want %v", got, wantXDGGlobal)
	}

	envXDGOnly := host.NewEnvironment(host.EnvironmentOptions{
		Env: map[string]string{"XDG_CONFIG_HOME": "/xdg/only"},
	})
	wantXDGOnly := []string{filepath.Join("/xdg/only", "git", "config")}
	if got := host.ResolveGlobalConfigPaths(envXDGOnly); !slices.Equal(got, wantXDGOnly) {
		t.Fatalf("ResolveGlobalConfigPaths XDG without HOME = %v, want %v", got, wantXDGOnly)
	}

	envOverrideGlobal := host.NewEnvironment(host.EnvironmentOptions{
		Env:     map[string]string{"GIT_CONFIG_GLOBAL": "/only/global.cfg"},
		HomeDir: opt.Of("/home/alice"),
	})
	wantOverride := []string{filepath.Clean("/only/global.cfg")}
	if got := host.ResolveGlobalConfigPaths(envOverrideGlobal); !slices.Equal(got, wantOverride) {
		t.Fatalf("ResolveGlobalConfigPaths GIT_CONFIG_GLOBAL = %v, want %v", got, wantOverride)
	}

	for _, disabledVal := range []string{"", os.DevNull} {
		envDisabledGlobal := host.NewEnvironment(host.EnvironmentOptions{
			Env:     map[string]string{"GIT_CONFIG_GLOBAL": disabledVal},
			HomeDir: opt.Of("/home/alice"),
		})
		if got := host.ResolveGlobalConfigPaths(envDisabledGlobal); len(got) != 0 {
			t.Fatalf("ResolveGlobalConfigPaths GIT_CONFIG_GLOBAL=%q = %v, want empty", disabledVal, got)
		}
	}
}

func TestConfigPathResolutionPrecedenceProperty(t *testing.T) {
	t.Parallel()
	stipulate.Covers(t,
		"REQ-config-global-order",
		"REQ-config-system-selection",
		"REQ-host-like-git-variables",
	)

	rapid.Check(t, func(rt *rapid.T) {
		noSysMode := rapid.IntRange(0, 3).Draw(rt, "noSysMode")         // 0=unset, 1=false, 2=true, 3=invalid
		sysEnvMode := rapid.IntRange(0, 3).Draw(rt, "sysEnvMode")       // 0=unset, 1=empty, 2=devNull, 3=path
		hasFallback := rapid.Bool().Draw(rt, "hasFallback")             // explicit fallbackSystemPath
		hasPrefix := rapid.Bool().Draw(rt, "hasPrefix")                 // HasPrefixDir
		prefixIsEtc := rapid.Bool().Draw(rt, "prefixIsEtc")             // "/opt/etc" vs "/opt/git"
		hasSysDefault := rapid.Bool().Draw(rt, "hasSysDefault")         // SystemConfigPath
		globalEnvMode := rapid.IntRange(0, 3).Draw(rt, "globalEnvMode") // 0=unset, 1=empty, 2=devNull, 3=path
		hasXDG := rapid.Bool().Draw(rt, "hasXDG")
		hasHome := rapid.Bool().Draw(rt, "hasHome")

		vars := make(map[string]string)
		switch noSysMode {
		case 1:
			vars["GIT_CONFIG_NOSYSTEM"] = "false"
		case 2:
			vars["GIT_CONFIG_NOSYSTEM"] = "1"
		case 3:
			vars["GIT_CONFIG_NOSYSTEM"] = "invalid-bool"
		}
		switch sysEnvMode {
		case 1:
			vars["GIT_CONFIG_SYSTEM"] = ""
		case 2:
			vars["GIT_CONFIG_SYSTEM"] = os.DevNull
		case 3:
			vars["GIT_CONFIG_SYSTEM"] = "/env/sys.cfg"
		}
		switch globalEnvMode {
		case 1:
			vars["GIT_CONFIG_GLOBAL"] = ""
		case 2:
			vars["GIT_CONFIG_GLOBAL"] = os.DevNull
		case 3:
			vars["GIT_CONFIG_GLOBAL"] = "/env/global.cfg"
		}
		if hasXDG {
			vars["XDG_CONFIG_HOME"] = "/xdg/home"
		}

		prefixVal := "/opt/git"
		if prefixIsEtc {
			prefixVal = "/opt/etc"
		}
		sysDefVal := ""
		if hasSysDefault {
			sysDefVal = "/sysdef/gitconfig"
		}
		fallback := ""
		if hasFallback {
			fallback = "/fallback/gitconfig"
		}

		snap := host.NewEnvironment(host.EnvironmentOptions{
			Env:              vars,
			HomeDir:          opt.FromCond("/users/tester", hasHome),
			PrefixDir:        opt.FromCond(prefixVal, hasPrefix),
			SystemConfigPath: sysDefVal,
		})

		gotSys, gotEnabled, err := host.ResolveSystemConfigPath(snap, fallback)
		switch {
		case noSysMode == 3:
			if !errors.Is(err, config.ErrInvalidConfig) {
				rt.Fatalf("expected ErrInvalidConfig, got (%q, %v, %v)", gotSys, gotEnabled, err)
			}
		case noSysMode == 2:
			if err != nil || gotEnabled || gotSys != "" {
				rt.Fatalf("GIT_CONFIG_NOSYSTEM=1: got (%q, %v, %v)", gotSys, gotEnabled, err)
			}
		case sysEnvMode == 1 || sysEnvMode == 2:
			if err != nil || gotEnabled || gotSys != "" {
				rt.Fatalf("GIT_CONFIG_SYSTEM disabled: got (%q, %v, %v)", gotSys, gotEnabled, err)
			}
		case sysEnvMode == 3:
			if err != nil || !gotEnabled || gotSys != filepath.Clean("/env/sys.cfg") {
				rt.Fatalf("GIT_CONFIG_SYSTEM path: got (%q, %v, %v)", gotSys, gotEnabled, err)
			}
		case hasFallback:
			if err != nil || !gotEnabled || gotSys != filepath.Clean(fallback) {
				rt.Fatalf("fallbackSystemPath: got (%q, %v, %v)", gotSys, gotEnabled, err)
			}
		case hasPrefix:
			want := filepath.Join(prefixVal, "etc", "gitconfig")
			if prefixIsEtc {
				want = filepath.Join(prefixVal, "gitconfig")
			}
			if err != nil || !gotEnabled || gotSys != want {
				rt.Fatalf("HasPrefixDir: got (%q, %v, %v), want %q", gotSys, gotEnabled, err, want)
			}
		case hasSysDefault:
			if err != nil || !gotEnabled || gotSys != filepath.Clean(sysDefVal) {
				rt.Fatalf("SystemConfigPath: got (%q, %v, %v)", gotSys, gotEnabled, err)
			}
		default:
			if err != nil || gotEnabled || gotSys != "" {
				rt.Fatalf("unset system inputs must disable system config, got (%q, %v, %v)", gotSys, gotEnabled, err)
			}
		}

		gotGlobal := host.ResolveGlobalConfigPaths(snap)
		switch globalEnvMode {
		case 1, 2:
			if len(gotGlobal) != 0 {
				rt.Fatalf("disabled GIT_CONFIG_GLOBAL: got %v, want empty", gotGlobal)
			}
		case 3:
			if !slices.Equal(gotGlobal, []string{filepath.Clean("/env/global.cfg")}) {
				rt.Fatalf("GIT_CONFIG_GLOBAL path: got %v", gotGlobal)
			}
		default:
			var wantGlobal []string
			if hasXDG {
				wantGlobal = append(wantGlobal, filepath.Join("/xdg/home", "git", "config"))
			} else if hasHome {
				wantGlobal = append(wantGlobal, filepath.Join("/users/tester", ".config", "git", "config"))
			}
			if hasHome {
				wantGlobal = append(wantGlobal, filepath.Join("/users/tester", ".gitconfig"))
			}
			if !slices.Equal(gotGlobal, wantGlobal) {
				rt.Fatalf("ResolveGlobalConfigPaths = %v, want %v", gotGlobal, wantGlobal)
			}
		}
	})
}
