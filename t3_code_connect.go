package main

import (
	"bytes"
	"encoding/json"
	"errors"
	"io"
	"os"
	"path/filepath"
	"regexp"
	"strings"
)

// In T3 Desktop the Vite frontend selects the development Electron profile.
// Only use the macOS login HOME when the installed desktop still separates it
// from the regular T3 profile and stores the encrypted catalog in T3CODE_HOME.
var t3CodeMacProfileNames = regexp.MustCompile(`\.\s*isDevelopment\s*\?\s*\{\s*current\s*:\s*["']t3code-dev["']\s*,\s*legacy\s*:\s*["']T3 Code \(Dev\)["']\s*,?\s*\}\s*:\s*\{\s*current\s*:\s*["']t3code-v2["']\s*,\s*legacy\s*:\s*["']T3 Code \(Alpha\)["']\s*,?\s*\}`)

var t3CodeMacProfilePaths = []*regexp.Regexp{
	regexp.MustCompile(`isDevelopment\s*=\s*(?:\w+\s*\.\s*)?isSome\s*\(\s*devServerUrl\s*\)`),
	regexp.MustCompile(`join\s*\(\s*homeDirectory\s*,\s*["']Library["']\s*,\s*["']Application Support["']\s*\)`),
	regexp.MustCompile(`appDataDirectory\s*,\s*\w+\s*\.\s*current\s*\)`),
	regexp.MustCompile(`appDataDirectory\s*,\s*\w+\s*\.\s*legacy\s*\)`),
	regexp.MustCompile(`setPath\s*\(\s*["']userData["']\s*,\s*userDataPath\s*\)`),
	regexp.MustCompile(`\.\s*stateDir\s*,\s*["']connection-catalog\.json["']\s*\)`),
	regexp.MustCompile(`\.\s*stateDir\s*,\s*["']cli-command-first-launch["']\s*\)`),
}

func t3CodeMacConnectProfileSupported(desktop []byte) bool {
	for _, token := range []string{"VITE_DEV_SERVER_URL", "T3CODE_HOME", "safeStorage", "isEncryptionAvailable", "connection-catalog.json"} {
		if !bytes.Contains(desktop, []byte(token)) {
			return false
		}
	}
	for _, required := range t3CodeMacProfilePaths {
		if !required.Match(desktop) {
			return false
		}
	}
	return len(t3CodeMacProfileNames.FindAllIndex(desktop, 2)) == 1
}

func (installation t3CodeInstallation) macConnect(platform string) bool {
	return (platform == "macos" || platform == "darwin") && installation.MacConnectProfile
}

func t3CodeACPHasHome(instance map[string]any) bool {
	env, _ := instance["environment"].([]any)
	for _, entry := range env {
		v, _ := entry.(map[string]any)
		name, _ := v["name"].(string)
		if strings.TrimSpace(name) == "HOME" {
			return true
		}
	}
	return false
}

// The ACP registry account formerly inherited ui-home. Keep that identity
// explicit without replacing an account's own settings or copying secrets.
func t3CodePinACPHome(instance map[string]any, home string) {
	env, ok := instance["environment"].([]any)
	if (!ok && instance["environment"] != nil) || t3CodeACPHasHome(instance) {
		return
	}
	instance["environment"] = append(env, map[string]any{"name": "HOME", "value": home, "sensitive": false})
}

// Unmanaged accounts may have relied on inheriting the old private HOME.
// Leave the launcher in its previous mode rather than changing those logins.
func t3CodeProviderHomesExplicit(settings string) bool {
	type switchState struct{ Enabled *bool }
	data, err := readCatalogFile(settings)
	var cfg struct {
		Providers map[string]struct {
			Enabled     *bool
			Environment []struct {
				Name, Value              string
				Sensitive, ValueRedacted bool
				Secret                   json.RawMessage
			}
		} `json:"providerInstances"`
		Legacy   map[string]switchState `json:"providers"`
		Projects map[string]struct {
			Providers map[string]switchState `json:"providerInstances"`
		} `json:"projectSettingsOverrides"`
	}
	if err != nil || json.Unmarshal(data, &cfg) != nil || len(cfg.Providers) == 0 {
		return false
	}
	// A new Kilo workspace disables T3's implicit Codex and Claude slots
	// via the legacy settings. T3 migrates those to instances on first use.
	for _, id := range []string{"codex", "claudeAgent"} {
		if _, ok := cfg.Providers[id]; !ok {
			if enabled := cfg.Legacy[id].Enabled; enabled == nil || *enabled {
				return false
			}
		}
	}
	for id, legacy := range cfg.Legacy {
		if _, ok := cfg.Providers[id]; !ok && legacy.Enabled != nil && *legacy.Enabled {
			return false
		}
	}
	// T3 also probes a machine-disabled or implicit account when enabled
	// in any project, including the otherwise dormant fx and kiro drivers.
	projectEnabled := map[string]bool{}
	for _, project := range cfg.Projects {
		for id, override := range project.Providers {
			if override.Enabled != nil && *override.Enabled {
				if _, ok := cfg.Providers[id]; !ok {
					return false
				}
				projectEnabled[id] = true
			}
		}
	}
	for id, provider := range cfg.Providers {
		if provider.Enabled != nil && !*provider.Enabled && !projectEnabled[id] {
			continue
		}
		explicit := false
		for _, variable := range provider.Environment {
			if strings.TrimSpace(variable.Name) == "HOME" {
				if explicit || variable.Sensitive || variable.ValueRedacted || variable.Secret != nil || !packageUpdateAbsolute(variable.Value) {
					return false
				}
				explicit = true
			}
		}
		if !explicit {
			return false
		}
	}
	return true
}

// On a fresh packaged launch T3 otherwise installs a link into ~/bin or
// ~/.local/bin. Its opt-out is the same empty state marker used by Uninstall.
// Never touch the login shell, existing launcher or desktop settings.
func t3CodeKeepMacCLIPrivate(paths t3CodeManagedPaths) bool {
	state := filepath.Dir(paths.Settings)
	if !safeLaunchDir(state, paths.Root) {
		return false
	}
	root, err := os.OpenRoot(state)
	if err != nil {
		return false
	}
	defer root.Close()
	const marker = "cli-command-first-launch"
	f, err := root.OpenFile(marker, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0600)
	if err == nil {
		if f.Close() != nil {
			return false
		}
	} else if !errors.Is(err, os.ErrExist) {
		return false
	}
	info, err := root.Lstat(marker)
	return err == nil && info.Mode().IsRegular() && headlessFileOwned(info)
}

func t3CodeMacLoginHomeAllowed(home string, paths t3CodeManagedPaths) bool {
	return t3CodeProviderHomesExplicit(paths.Settings) && t3CodeKeepMacCLIPrivate(paths) && t3CodeOwnMacConnectProfile(home, paths.Root)
}

// Electron's macOS safeStorage needs the user's login HOME. T3 calls
// app.setPath itself, so --user-data-dir cannot isolate a pre-existing Dev
// profile. Only use a fresh directory or one created for this Kilo workspace.
// Never migrate a profile, touch a Keychain or weaken Electron encryption.
func t3CodeOwnMacConnectProfile(home, workspace string) bool {
	base := filepath.Join(home, "Library", "Application Support")
	if !packageUpdateAbsolute(home) || !packageUpdateAbsolute(workspace) || !safeLaunchDir(base, home) {
		return false
	}
	if info, err := os.Lstat(home); err != nil || !info.IsDir() || !headlessFileOwned(info) {
		return false
	}
	root, err := os.OpenRoot(base)
	if err != nil {
		return false
	}
	defer root.Close()
	if _, err := root.Lstat("T3 Code (Dev)"); !errors.Is(err, os.ErrNotExist) {
		return false
	}
	const name = "t3code-dev"
	const marker = ".kilo-proxy-workspace"
	want := openDesignHash([]byte(workspace)) + "\n"
	created := root.Mkdir(name, 0700)
	if created != nil && !errors.Is(created, os.ErrExist) {
		return false
	}
	info, err := root.Lstat(name)
	if err != nil || !info.IsDir() || info.Mode().Perm()&0077 != 0 || !headlessFileOwned(info) {
		return false
	}
	profile, err := root.OpenRoot(name)
	if err != nil {
		return false
	}
	defer profile.Close()
	if opened, err := profile.Stat("."); err != nil || !os.SameFile(info, opened) {
		return false
	}
	if created == nil {
		f, err := profile.OpenFile(marker, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0600)
		if err != nil {
			return false
		}
		_, err = f.WriteString(want)
		if f.Close() != nil || err != nil {
			return false
		}
	}
	check, err := profile.Lstat(marker)
	if err != nil || !check.Mode().IsRegular() || !headlessFileOwned(check) || check.Mode().Perm()&0077 != 0 || check.Size() != int64(len(want)) {
		return false
	}
	f, err := profile.Open(marker)
	if err != nil {
		return false
	}
	defer f.Close()
	if opened, err := f.Stat(); err != nil || !os.SameFile(check, opened) {
		return false
	}
	data, err := io.ReadAll(io.LimitReader(f, int64(len(want)+1)))
	return err == nil && string(data) == want
}
