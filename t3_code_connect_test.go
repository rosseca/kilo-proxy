package main

import (
	"encoding/json"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
)

const t3CodeMacConnectFixture = `
const devServerUrl = get("VITE_DEV_SERVER_URL");
const t3Home = get("T3CODE_HOME");
const isDevelopment = isSome(devServerUrl);
const appDataDirectory = path.join(homeDirectory, "Library", "Application Support");
const names = input.isDevelopment ? {
	current: "t3code-dev",
	legacy: "T3 Code (Dev)"
} : {
	current: "t3code-v2",
	legacy: "T3 Code (Alpha)"
};
const destinationPath = path.join(input.appDataDirectory, names.current);
const legacyPath = path.join(input.appDataDirectory, names.legacy);
electronApp.setPath("userData", userDataPath);
const catalogPath = path.join(environment.stateDir, "connection-catalog.json");
const firstLaunchMarker = path.join(environment.stateDir, "cli-command-first-launch");
electron.safeStorage.isEncryptionAvailable();
`

func TestT3CodeMacConnectRequiresDistinctProfiles(t *testing.T) {
	if !t3CodeMacConnectProfileSupported([]byte(t3CodeMacConnectFixture)) {
		t.Fatal("compatible T3 Connect desktop not recognized")
	}
	reformatted := strings.NewReplacer(`"`, "'", ", ", ",\n", ": ", " :", " = ", "=", "isSome(", "Option.isSome ( ", "names.", "ids . ").Replace(t3CodeMacConnectFixture)
	if !t3CodeMacConnectProfileSupported([]byte(reformatted)) {
		t.Fatal("formatting changes should not affect profile selection")
	}
	for _, old := range []string{"VITE_DEV_SERVER_URL", "T3CODE_HOME", "isSome", "t3code-dev", "t3code-v2", "T3 Code (Dev)", "names.legacy", "names.current", "environment.stateDir", "safeStorage", "cli-command-first-launch"} {
		if t3CodeMacConnectProfileSupported([]byte(strings.Replace(t3CodeMacConnectFixture, old, "changed", 1))) {
			t.Fatal("unverified profile recognized after changing", old)
		}
	}
	if t3CodeMacConnectProfileSupported([]byte(t3CodeMacConnectFixture + t3CodeMacConnectFixture)) {
		t.Fatal("ambiguous profile detection")
	}
	profile := t3CodeInstallation{MacConnectProfile: true}
	if profile.macConnect("windows") || profile.macConnect("linux") || !profile.macConnect("macos") || !profile.macConnect("darwin") {
		t.Fatal("wrong platform selected for macOS Connect")
	}
}

func TestT3CodeMacConnectKeepsUnrelatedProfiles(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("macOS file ownership checks require Unix")
	}
	for _, conflict := range []string{"none", "legacy", "current", "symlink", "foreign-marker", "marker-symlink", "same-workspace", "other-workspace"} {
		t.Run(conflict, func(t *testing.T) {
			home := t.TempDir()
			workspace := t3CodePaths(home).Root
			base := filepath.Join(home, "Library", "Application Support")
			dev := filepath.Join(base, "t3code-dev")
			regular := filepath.Join(base, "t3code-v2")
			if err := os.MkdirAll(regular, 0700); err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(filepath.Join(regular, "existing"), []byte("unchanged"), 0600); err != nil {
				t.Fatal(err)
			}
			switch conflict {
			case "legacy":
				if err := os.Mkdir(filepath.Join(base, "T3 Code (Dev)"), 0700); err != nil {
					t.Fatal(err)
				}
			case "current", "foreign-marker":
				if err := os.Mkdir(dev, 0700); err != nil {
					t.Fatal(err)
				}
				if conflict == "foreign-marker" {
					if err := os.WriteFile(filepath.Join(dev, ".kilo-proxy-workspace"), []byte("foreign"), 0600); err != nil {
						t.Fatal(err)
					}
				}
			case "symlink":
				if err := os.Symlink(regular, dev); err != nil {
					t.Fatal(err)
				}
			case "same-workspace", "other-workspace", "marker-symlink":
				if !t3CodeOwnMacConnectProfile(home, workspace) {
					t.Fatal("new profile was rejected")
				}
				if conflict == "other-workspace" {
					workspace = t.TempDir()
				}
				if conflict == "marker-symlink" {
					marker := filepath.Join(dev, ".kilo-proxy-workspace")
					if err := os.Rename(marker, marker+".original"); err != nil {
						t.Fatal(err)
					}
					if err := os.Symlink(marker+".original", marker); err != nil {
						t.Fatal(err)
					}
				}
			}
			if got, want := t3CodeOwnMacConnectProfile(home, workspace), conflict == "none" || conflict == "same-workspace"; got != want {
				t.Fatalf("profile available = %t, want %t", got, want)
			}
			if files, err := os.ReadDir(regular); err != nil || len(files) != 1 || files[0].Name() != "existing" {
				t.Fatal("regular T3 profile was modified")
			}
			if conflict == "current" {
				if files, err := os.ReadDir(dev); err != nil || len(files) != 0 {
					t.Fatal("unrelated Dev directory was claimed")
				}
			}
		})
	}
}

func TestT3CodeMacConnectLoginHome(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("macOS file ownership checks require Unix")
	}
	a := t3CodeTestApp(t, "macos", "0.1.16")
	binary := mustResolveT3CodeTest(t, a)
	if installed := os.Getenv("KILO_TEST_T3_PACKAGE"); strings.HasSuffix(installed, ".app") && filepath.IsAbs(installed) {
		resolve := a.launcher.resolve
		a.launcher.resolve = func(id, custom string) (string, error) {
			if id == "t3-code" {
				return filepath.Clean(installed), nil
			}
			return resolve(id, custom)
		}
	} else {
		archive := filepath.Join(binary, "Contents", "Resources", "app.asar")
		files := t3CodeCacheFixtureFiles(t, archive)
		desktop := "apps/desktop/dist-electron/main.cjs"
		server := "apps/server/dist/bin.mjs"
		files[desktop] = append(files[desktop], []byte(t3CodeMacConnectFixture)...)
		files[server] = append(files[server], []byte(" message.dispatch provider-session.detach\n"+t3CodeKiloACPContractFixture)...)
		writeT3CodeFixtureASAR(t, archive, files)
	}
	home := a.launcher.home
	if err := os.MkdirAll(filepath.Join(home, "Library", "Application Support"), 0700); err != nil {
		t.Fatal(err)
	}
	paths := t3CodePaths(a.dir)
	a.config.T3Code.Providers = []string{t3CodeKiloACPOption}
	prepareT3CodeFixture(t, a)
	t.Cleanup(func() {
		if a.t3CodeAssets != nil {
			a.t3CodeAssets.Close()
		}
	})
	launch := func(want string) {
		t.Helper()
		plan, err := a.planClientLaunch(clientLaunchRequest{Client: "t3-code"}, a.launchRuntime())
		if err != nil {
			t.Fatal(err)
		}
		if plan.Env["HOME"] != want || plan.Env["T3CODE_HOME"] != paths.Data || plan.Env["XDG_DATA_HOME"] != filepath.Join(paths.UIHome, ".local", "share") || !strings.HasPrefix(plan.Env["VITE_DEV_SERVER_URL"], "http://127.0.0.1:") {
			t.Fatal("T3 did not keep separate login, renderer and workspace directories")
		}
	}
	launch(home)
	if info, err := os.Lstat(filepath.Join(filepath.Dir(paths.Settings), "cli-command-first-launch")); err != nil || !info.Mode().IsRegular() || info.Size() != 0 {
		t.Fatal("automatic installation of the T3 CLI into the login home was not suppressed")
	}
	data, err := os.ReadFile(paths.Settings)
	var settings map[string]any
	if err != nil || json.Unmarshal(data, &settings) != nil {
		t.Fatal("cannot read synthetic T3 settings")
	}
	providers := settings["providerInstances"].(map[string]any)
	acp := providers[t3CodeKiloACPInstanceID].(map[string]any)
	if !t3CodeSubset([]any{map[string]any{"name": "HOME", "value": paths.UIHome}}, acp["environment"]) {
		t.Fatal("ACP should keep its old private HOME")
	}
	// Simulate a workspace prepared before the Mac Connect fix.
	acp["environment"] = []any{}
	if err := os.WriteFile(paths.Settings, mustMarshalACPTest(t, settings), 0600); err != nil {
		t.Fatal(err)
	}
	saved := mustReadT3CodePrepared(t, a)
	if a.t3CodeReady(saved, mustResolveT3CodeTest(t, a), a.launchRuntime()) {
		t.Fatal("old ACP workspace was left in private HOME mode")
	}
	prepareT3CodeFixture(t, a)
	prepareT3CodeFixture(t, a)
	updated, err := os.ReadFile(paths.Settings)
	if err != nil || json.Unmarshal(updated, &settings) != nil {
		t.Fatal("cannot read migrated T3 settings")
	}
	providers = settings["providerInstances"].(map[string]any)
	acp = providers[t3CodeKiloACPInstanceID].(map[string]any)
	if len(acp["environment"].([]any)) != 1 || !t3CodeACPHasHome(acp) {
		t.Fatal("repeated preparation failed to keep exactly one ACP HOME")
	}
	launch(home)
	providers["unmanaged"] = map[string]any{"driver": "other", "enabled": true, "environment": []any{}}
	if err := os.WriteFile(paths.Settings, mustMarshalACPTest(t, settings), 0600); err != nil {
		t.Fatal(err)
	}
	launch(paths.UIHome)
}

func TestT3CodeMacConnectRetainsManualACPHome(t *testing.T) {
	for _, value := range []string{"", t.TempDir()} {
		instance := map[string]any{
			"environment": []any{map[string]any{"name": "HOME", "value": value}, map[string]any{"name": "CUSTOM", "valueRedacted": true}},
		}
		before := string(mustMarshalACPTest(t, instance))
		t3CodePinACPHome(instance, t.TempDir())
		if string(mustMarshalACPTest(t, instance)) != before {
			t.Fatal("manual ACP environment changed")
		}
	}
}

func TestT3CodeMacConnectPreventsShellChanges(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("macOS file ownership checks require Unix")
	}
	paths := t3CodePaths(t.TempDir())
	state := filepath.Dir(paths.Settings)
	if err := os.MkdirAll(state, 0700); err != nil {
		t.Fatal(err)
	}
	marker := filepath.Join(state, "cli-command-first-launch")
	desktop := filepath.Join(state, "desktop-settings.json")
	const original = "keep"
	for _, path := range []string{marker, desktop} {
		if err := os.WriteFile(path, []byte(original), 0600); err != nil {
			t.Fatal(err)
		}
	}
	if !t3CodeKeepMacCLIPrivate(paths) {
		t.Fatal("existing first-launch marker not recognized")
	}
	for _, path := range []string{marker, desktop} {
		if data, err := os.ReadFile(path); err != nil || string(data) != original {
			t.Fatal("prior T3 Desktop files changed")
		}
	}
	if err := os.Rename(marker, marker+".original"); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(desktop, marker); err != nil {
		t.Fatal(err)
	}
	if t3CodeKeepMacCLIPrivate(paths) {
		t.Fatal("followed a first-launch marker symlink")
	}
}

func TestT3CodeMacConnectChecksImplicitAndProjectAccounts(t *testing.T) {
	home := t.TempDir()
	path := filepath.Join(home, "settings.json")
	disabled := map[string]any{"enabled": false}
	enabled := map[string]any{"enabled": true}
	instances := map[string]any{"kilo": map[string]any{"environment": []any{map[string]any{"name": "HOME", "value": home}}}}
	legacy := map[string]any{"codex": disabled, "claudeAgent": disabled}
	project := map[string]any{}
	settings := map[string]any{
		"providerInstances": instances, "providers": legacy,
		"projectSettingsOverrides": map[string]any{"project": map[string]any{"providerInstances": project}},
	}
	check := func(want bool) {
		t.Helper()
		if err := os.WriteFile(path, mustMarshalACPTest(t, settings), 0600); err != nil {
			t.Fatal(err)
		}
		if got := t3CodeProviderHomesExplicit(path); got != want {
			t.Fatalf("provider homes explicit = %t, want %t", got, want)
		}
	}
	check(true)
	legacy["codex"] = enabled
	check(false)
	delete(settings, "providers")
	check(false)
	instances["codex"], instances["claudeAgent"] = disabled, disabled
	check(true)
	project["kilo"] = enabled
	check(true)
	project["fx"] = enabled
	check(false)
	instances["fx"] = disabled
	check(false)
	project["fx"] = disabled
	check(true)
	project["kiro"] = enabled
	check(false)
	instances["kiro"] = instances["kilo"]
	check(true)
	// T3 resolves secret references before merging the environment, even
	// when an otherwise valid path and sensitive=false appear next to one.
	instances["kiro"] = map[string]any{"environment": []any{map[string]any{
		"name": "HOME", "value": home, "sensitive": false, "secret": map[string]any{"name": "synthetic"},
	}}}
	check(false)
}
