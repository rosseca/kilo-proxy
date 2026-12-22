package main

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestManagedT3StagedUpdateChecksPrivateAssets(t *testing.T) {
	prefs := normalizeT3CodePreferences(t3CodePreferences{})
	for _, platform := range []string{"darwin", "linux"} {
		t.Run(platform, func(t *testing.T) {
			root := t.TempDir()
			entry := syntheticT3CodeExecutable(t, root, platform, "0.99.0")
			if err := checkT3CodeUpdate(entry, platform, prefs); err != nil {
				t.Fatal(err)
			}
			if entries, err := os.ReadDir(root); err != nil || len(entries) != 1 {
				t.Fatalf("preflight wrote outside the package: %v %v", entries, err)
			}
			archive, err := t3CodeOpenPackage(entry, platform)
			if err != nil {
				t.Fatal(err)
			}
			path := archive.file.Name()
			archive.file.Close()
			files := t3CodeCacheFixtureFiles(t, path)
			delete(files, "apps/server/dist/client/assets/utils-Fixture.js")
			writeT3CodeFixtureASAR(t, path, files)
			if err := checkT3CodeUpdate(entry, platform, prefs); err == nil || !strings.Contains(err.Error(), "model projection") {
				t.Fatalf("accepted a missing model projection or failed for another reason: %v", err)
			}
			conflict := t3CodeRuntimeSyntheticPackage(t, platform, []string{"assets/settings.providers-A.js", "assets/_chat.settings.providers-B.js"})
			if err := checkT3CodeUpdate(conflict, platform, prefs); err == nil || !strings.Contains(err.Error(), "Ambiguous") {
				t.Fatalf("expected ambiguous providers to prevent activation: %v", err)
			}
			if err := checkT3CodeUpdate(filepath.Join(root, "missing"), platform, prefs); err == nil {
				t.Fatal("accepted a missing package")
			}
		})
	}
}

func TestManagedT3StagedUpdateChecksSelectedProviders(t *testing.T) {
	prefs := normalizeT3CodePreferences(t3CodePreferences{})
	prefs.Providers = []string{"opencode", "muse", "antigravity"}
	entry := syntheticT3CodeExecutable(t, t.TempDir(), "linux")
	if err := checkT3CodeUpdate(entry, "linux", prefs); err == nil || !strings.Contains(err.Error(), "opencode") {
		t.Fatalf("expected missing provider: %v", err)
	}
	inst := t3CodeInstallation{SupportedProviders: t3CodeOptionalProviders}
	check := func(want string) {
		t.Helper()
		_, _, err := checkT3CodeProviderSelection(prefs, inst)
		if (want == "" && err != nil) || (want != "" && (err == nil || !strings.Contains(err.Error(), want))) {
			t.Fatalf("expected %q, got %v", want, err)
		}
	}
	check("")
	prefs.OpenCodeConnection = "kilo"
	check("isolate the OpenCode")
	inst.OpenCodeKiloSupported = true
	prefs.OpenCode2 = true
	check("OpenCode 2")
	inst.OpenCode2Supported = true
	prefs.MuseConnection = "kilo"
	check("isolate the Muse")
	inst.MuseKiloSupported = true
	check("")
	prefs.OpenCode2, prefs.Providers = false, nil
	inst = t3CodeInstallation{}
	check("")
}
