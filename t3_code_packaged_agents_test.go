package main

import (
	"bytes"
	"encoding/json"
	"errors"
	"net/http"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"testing"
)

// Exercise the installed registry, private UI and settings together. Only read
// the explicit package. The two CLI probes and all account data are synthetic.
func TestT3CodePackagedSharedAgents(t *testing.T) {
	binary := os.Getenv("KILO_TEST_T3_PACKAGE")
	if binary == "" {
		t.Skip("set KILO_TEST_T3_PACKAGE to an official T3 desktop package")
	}
	if !filepath.IsAbs(binary) {
		t.Fatal("official T3 desktop path must be absolute")
	}
	home := t.TempDir()
	for _, name := range []string{
		"HOME", "USERPROFILE", "APPDATA", "LOCALAPPDATA", "XDG_CONFIG_HOME", "XDG_DATA_HOME",
		"XDG_STATE_HOME", "XDG_CACHE_HOME", "XDG_RUNTIME_DIR", "MUSE_HOME", "MUSE_AUTH_PATH",
		"OPENCODE_CONFIG", "OPENCODE_CONFIG_DIR",
	} {
		t.Setenv(name, filepath.Join(home, name))
	}
	for _, version := range []string{"opencode", "opencode2"} {
		t.Run(version, func(t *testing.T) {
			second := version == "opencode2"
			a, _, _ := t3CodeOpenCodeTestApp(t, second)
			a.transport = usageMemoryTransport(func(*http.Request) (*http.Response, error) {
				t.Error("shared models must not require network discovery")
				return nil, errors.New("unexpected network request")
			})
			muse := filepath.Join(a.launcher.home, "muse")
			if runtime.GOOS == "windows" {
				muse += ".exe"
			}
			if err := os.WriteFile(muse, []byte("synthetic Muse executable"), 0700); err != nil {
				t.Fatal(err)
			}
			resolve := a.launcher.resolve
			a.launcher.resolve = func(id, custom string) (string, error) {
				switch id {
				case "t3-code":
					return binary, nil
				case "muse":
					return muse, nil
				}
				return resolve(id, custom)
			}
			a.museVersionProbe = func(path string) (string, error) {
				if path != muse {
					t.Fatal("unexpected Muse probe")
				}
				return "1.4.6-R6000.1", nil
			}

			prefs := a.config.T3Code
			prefs.Providers = []string{"opencode", "muse", "antigravity"}
			prefs.MuseConnection, prefs.MuseModels = "kilo", "shared"
			input, err := json.Marshal(prefs)
			if err != nil {
				t.Fatal(err)
			}
			if response := adminRequest(a, "clients/t3-code/preferences", string(input)); response.Code != http.StatusOK {
				t.Fatalf("provider selection rejected: %d %s", response.Code, response.Body.String())
			}
			prepareT3CodeFixture(t, a)
			saved := mustReadT3CodePrepared(t, a)
			if !a.t3CodeReady(saved, binary, a.launchRuntime()) || !t3CodeRuntimeReady(saved.Runtime, binary, runtime.GOOS) {
				t.Fatal("prepared package is not ready")
			}
			paths := t3CodePaths(a.dir)
			data, err := os.ReadFile(paths.Settings)
			if err != nil {
				t.Fatal(err)
			}
			if runtime.GOOS == "darwin" && !t3CodeProviderHomesExplicit(paths.Settings) {
				t.Error("shared agent setup must allow private Connect storage")
			}
			if bytes.Contains(data, []byte(a.config.LocalKey)) || bytes.Contains(data, []byte(museProxyToken(a.config.LocalKey, "t3"))) {
				t.Fatal("private credentials exposed in provider settings")
			}
			var settings struct {
				ProviderInstances map[string]struct {
					Driver      string
					Enabled     *bool
					Environment []struct{ Name, Value string }
				}
				DefaultModelSelection struct{ InstanceID, Model string }
			}
			if err := json.Unmarshal(data, &settings); err != nil {
				t.Fatal(err)
			}
			openHome, _ := t3CodeOpenCodePaths(paths.Root, second)
			museHome, _, _ := t3CodeMusePaths(paths.Root)
			for _, want := range []struct {
				id, driver, home string
				enabled          bool
			}{
				{"opencode", "opencode", "", false}, {"muse", "muse", "", false},
				{t3CodeOpenCodeProxyID, "opencode", openHome, true},
				{t3CodeMuseProxyID, "muse", museHome, true},
				{"antigravity", "antigravity", a.launcher.home, true},
			} {
				instance := settings.ProviderInstances[want.id]
				if instance.Driver != want.driver || instance.Enabled == nil || *instance.Enabled != want.enabled {
					t.Errorf("incorrect driver or activation for %s", want.id)
				}
				if want.enabled {
					var home string
					for _, variable := range instance.Environment {
						if variable.Name == "HOME" {
							home = variable.Value
						}
					}
					if home != want.home {
						t.Errorf("wrong account home for %s", want.id)
					}
				}
			}
			choice := settings.DefaultModelSelection
			if choice.InstanceID != t3CodeOpenCodeProxyID || choice.Model != "kilo-local/vendor/one" ||
				!slices.Equal(saved.Runtime.ModelAllowlist[t3CodeOpenCodeProxyID], []string{"kilo-local/vendor/one", "kilo-local/vendor/two"}) ||
				!slices.Equal(saved.Runtime.ModelAllowlist[t3CodeMuseProxyID], []string{"vendor/one", "vendor/two"}) {
				t.Fatal("prepared picker lost the selected shared models or default")
			}
		})
	}
}
