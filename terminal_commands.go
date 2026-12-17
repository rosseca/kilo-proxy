package main

import (
	"encoding/json"
	"errors"
	"net/http"
	"os"
	"path/filepath"
	"reflect"
	"strings"
)

const terminalAgentFlag = "--terminal-agent"

func terminalClientSupported(client string) bool {
	return client == "codex-cli" || client == "claude" || client == "omp" || client == "opencode" || client == "opencode2" || client == "muse"
}

func terminalPlatformSupported(platform string) bool {
	return platform == "darwin" || platform == "macos" || platform == "linux" || platform == "windows"
}

func (a *app) terminalCommandsAPI(w http.ResponseWriter, r *http.Request) {
	if r.Method != "GET" && r.Method != "POST" {
		jsonError(w, 405, "Method not allowed.")
		return
	}
	rt := a.launchRuntime()
	if !terminalPlatformSupported(rt.platform) {
		if r.Method == "POST" {
			jsonError(w, 409, "Terminal commands are available on macOS, Linux and Windows.")
			return
		}
		jsonResponse(w, 200, map[string]any{"supported": false, "installed": false})
		return
	}
	binary, shell := a.terminalCommandsBinary, a.terminalCommandsShell
	if binary == "" {
		binary, _ = os.Executable()
	}
	if shell == "" {
		shell = os.Getenv("SHELL")
	}
	var result terminalCommandsInstallResult
	var err error
	if r.Method == "POST" {
		if !a.launchMu.TryLock() {
			jsonError(w, 409, "Another launch or installation is being prepared.")
			return
		}
		defer a.launchMu.Unlock()
		result, err = installTerminalCommands(rt.home, a.dir, binary, shell, rt.platform, a.terminalCommandsProfiles)
	} else {
		result, err = terminalCommandsStatus(rt.home, a.dir, binary, shell, rt.platform, a.terminalCommandsProfiles)
	}
	if err != nil {
		jsonError(w, 409, err.Error())
		return
	}
	jsonResponse(w, 200, struct {
		terminalCommandsInstallResult
		Supported bool `json:"supported"`
	}{result, true})
}

type terminalPrepareRequest struct {
	Client         string `json:"client"`
	Directory      string `json:"directory"`
	ClaudeVersion  string `json:"claudeVersion,omitempty"`
	MuseExecutable string `json:"museExecutable,omitempty"`
	MuseConnection string `json:"museConnection,omitempty"`
}

func (a *app) terminalPrepareAPI(w http.ResponseWriter, r *http.Request) {
	if r.Method != "POST" {
		jsonError(w, 405, "Method not allowed.")
		return
	}
	var input terminalPrepareRequest
	if !decodeBody(w, r, &input) {
		return
	}
	if !terminalClientSupported(input.Client) || len(input.ClaudeVersion) > 64 || strings.ContainsAny(input.ClaudeVersion, "\r\n\x00") {
		jsonError(w, 400, "Choose kilo-codex, kilo-claude, kilo-omp, kilo-opencode or kilo-muse.")
		return
	}
	if !a.launchMu.TryLock() {
		jsonError(w, 409, "Another agent is being prepared. Try again.")
		return
	}
	defer a.launchMu.Unlock()
	// Saving the OpenCode version also holds launchMu, so the selection cannot
	// change between this check and preparation.
	if input.Client == "opencode" || input.Client == "opencode2" {
		a.mu.Lock()
		expected := "opencode"
		if a.config.OpenCodeMajor == 2 {
			expected = "opencode2"
		}
		a.mu.Unlock()
		if input.Client != expected {
			jsonError(w, 409, "The OpenCode version changed in Kilo settings. Try again.")
			return
		}
	}
	rt := a.launchRuntime()
	if !terminalPlatformSupported(rt.platform) {
		jsonError(w, 409, "Terminal commands are available on macOS, Linux and Windows.")
		return
	}
	directory, err := launchPath(input.Directory, rt.home)
	if err != nil {
		jsonError(w, 400, err.Error())
		return
	}
	if input.Client == "muse" {
		a.mu.Lock()
		prefs := normalizeMusePreferences(a.config.MuseCode)
		a.mu.Unlock()
		binary, resolveErr := rt.resolve("muse", "")
		if input.MuseConnection != prefs.Connection || input.MuseExecutable == "" || resolveErr != nil || input.MuseExecutable != binary {
			jsonError(w, 409, "The Muse Code connection or executable changed. Open its settings and try again.")
			return
		}
		plan := clientLaunchPlan{Client: "muse", Name: "Muse Code", Kind: "terminal", Directory: directory, Env: map[string]string{}}
		if prefs.Connection == "native" {
			applyMuseNativeLaunch(&plan)
			jsonResponse(w, 200, plan)
			return
		}
		state := a.modelLibrary.snapshot()
		if state.RecoveryRequired || state.Warning != "" || len(state.Library.Models) == 0 {
			jsonError(w, 409, "Open Models in Kilo Proxy and save a valid model selection first.")
			return
		}
		release, probeErr := a.checkMuseKiloVersion(binary)
		if probeErr != nil {
			jsonError(w, 409, probeErr.Error())
			return
		}
		a.mu.Lock()
		a.modelLibrary.mu.Lock()
		current := a.modelLibrary.snapshotLocked()
		if current.RecoveryRequired || current.Warning != "" || !reflect.DeepEqual(current.Library, state.Library) {
			err = errModelLibraryConflict
		} else if !a.connectionReadyLocked() {
			err = errors.New("Connect the selected provider in Kilo Proxy first.")
		} else {
			err = a.prepareMuseTerminalProfile(binary, release, state.Library)
		}
		if err == nil {
			err = a.startLocked()
		}
		a.modelLibrary.mu.Unlock()
		a.mu.Unlock()
		if err != nil {
			jsonError(w, 409, err.Error())
			return
		}
		applyMuseKiloLaunch(&plan, museTerminalHome(a.dir))
		jsonResponse(w, 200, plan)
		return
	}
	state := a.modelLibrary.snapshot()
	if state.RecoveryRequired || state.Warning != "" {
		jsonError(w, 409, "Open Models in Kilo Proxy and save a valid shared model selection first.")
		return
	}
	a.mu.Lock()
	if !a.connectionReadyLocked() {
		a.mu.Unlock()
		jsonError(w, 409, "Connect the selected provider in Kilo Proxy first.")
		return
	}
	library, err := a.terminalModelLibrary(input.Client, state.Library)
	if err != nil {
		a.mu.Unlock()
		jsonError(w, 409, err.Error())
		return
	}
	if len(library.Models) == 0 {
		a.mu.Unlock()
		jsonError(w, 409, "Open Models in Kilo Proxy and save a model selection or assign a model pack first.")
		return
	}
	name, _ := launchClientIdentity(input.Client)
	plan := clientLaunchPlan{Client: input.Client, Name: name, Kind: "terminal", Directory: directory, Env: map[string]string{}}
	err = a.prepareTerminalProfile(input.Client, rt.home, library, claudeCaps(input.ClaudeVersion))
	if err == nil {
		err = a.launchProfile(&plan, rt.home)
		if input.Client == "opencode" || input.Client == "opencode2" {
			// The profile already names the default model. Unlike the GUI's TUI
			// launch, terminal commands also support subcommands such as models,
			// which reject --model. Forward only the user's OpenCode arguments.
			plan.Args = nil
		}
	}
	if err != nil {
		a.mu.Unlock()
		jsonError(w, 409, err.Error())
		return
	}
	if err = a.startLocked(); err != nil {
		a.mu.Unlock()
		a.writeProxyStartError(w, err)
		return
	}
	a.mu.Unlock()
	// Only fixed managed arguments/environment leave the app. Client executable
	// discovery, caller arguments, cwd and exec happen in the invoking terminal.
	jsonResponse(w, 200, plan)
}

func terminalLibraryChoices(library modelLibrary, catalog []modelInfo) []nativeModelChoice {
	metadata := map[string]modelInfo{}
	for _, model := range catalog {
		metadata[model.ID] = model
	}
	choices := make([]nativeModelChoice, 0, len(library.Models))
	for _, item := range library.Models {
		choices = append(choices, contextChoiceFromLibrary(item, metadata[item.ID]))
	}
	return choices
}

// Caller holds a.mu, the same lock used by GUI profile preparation.
func (a *app) prepareTerminalProfile(client, home string, library modelLibrary, caps claudeCapabilities) error {
	if err := validateModelLibrary(library); err != nil {
		return err
	}
	if client == "opencode" {
		return a.prepareTerminalOpenCodeProfile(library)
	}
	if client == "opencode2" {
		return a.prepareOpenCode2Profile(library)
	}
	if client == "omp" {
		selection, err := ompSelectionFromChoices(terminalLibraryChoices(library, readNativeCatalogCache(a.dir, a.catalogScopeLocked())), library.DefaultModel)
		if err != nil {
			return err
		}
		_, err = a.saveOMPProfile(selection)
		return err
	}
	if client == "codex-cli" {
		dir := a.codexCLIProfileDir
		if dir == "" {
			dir = filepath.Join(home, ".codex-kilo-cli")
		}
		catalog, err := buildCodexCatalog(terminalLibraryChoices(library, readNativeCatalogCache(a.dir, a.catalogScopeLocked())), library.DefaultModel, false)
		if err != nil {
			return err
		}
		_, _, err = a.saveCodexImageProfile(dir, catalog, nil)
		return err
	}
	if client != "claude" {
		return errors.New("Unsupported terminal agent.")
	}
	dir := a.claudeProfileDir
	if dir == "" {
		dir = filepath.Join(home, ".claude-kilo")
	}
	selection := claudeSelection{Initial: library.DefaultModel, Mode: "installed", Aliases: map[string]string{}}
	ids := map[string]bool{}
	choices := terminalLibraryChoices(library, readNativeCatalogCache(a.dir, a.catalogScopeLocked()))
	for i, model := range library.Models {
		context, err := contextPolicyForChoice(choices[i])
		if err != nil {
			return err
		}
		effort := model.ReasoningEffort
		if !validClaudeEffort(model.ID, effort) || !caps.PerModelEffort && (model.ID != library.DefaultModel || effort == "xhigh") {
			effort = ""
		}
		selection.Models = append(selection.Models, claudeModel{ID: model.ID, DisplayName: model.DisplayName, Effort: effort, Context: context.ContextWindow, Output: context.MaxOutputTokens, Maximum: choices[i].Model.ContextWindow})
		ids[model.ID] = true
	}
	if old, err := readCatalogFile(filepath.Join(dir, "kilo-models.json")); err == nil {
		var previous claudeSelection
		if json.Unmarshal(old, &previous) == nil && validateClaudeSelection(previous) == nil {
			for alias, id := range previous.Aliases {
				if ids[id] {
					selection.Aliases[alias] = id
				}
			}
		}
	}
	if _, err := saveClaudeProfile(dir, selection, caps, a.config.Port, a.config.LocalKey); err != nil {
		return err
	}
	return a.saveClaudeMCPGatewayLocked(dir)
}
