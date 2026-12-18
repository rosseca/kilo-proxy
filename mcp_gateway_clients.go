package main

import (
	"bytes"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"slices"
	"strings"

	"github.com/pelletier/go-toml/v2"
	"github.com/tailscale/hujson"
)

// Harness configuration for the MCP gateway. Each harness gets one entry per
// enabled server, named kilo_<id>. Kilo owns an entry only when its name has
// that prefix and its URL points at the local gateway; any other entry, even a
// same-name one, belongs to the user and is never replaced or removed.

const mcpGatewayEntryPrefix = "kilo_"

func mcpGatewayEntryName(id string) string {
	// Codex and most harnesses accept [A-Za-z0-9_-] in server names.
	return mcpGatewayEntryPrefix + strings.ReplaceAll(id, "-", "_")
}

func mcpGatewayConflict(name string) error {
	return errors.New("MCP server " + name + " is already used by another configuration. Rename that server before enabling it in Kilo Proxy; no files were changed.")
}

// ---- Codex (config.toml) --------------------------------------------------------

func managedCodexMCPGateway(name string, raw any) bool {
	table, ok := raw.(map[string]any)
	if !ok || table["bearer_token_env_var"] != "KILO_LOCAL_API_KEY" {
		return false
	}
	for _, field := range []string{"command", "args", "env"} {
		if _, exists := table[field]; exists {
			return false
		}
	}
	id, ok := managedMCPGatewayURL(table["url"])
	return ok && name == mcpGatewayEntryName(id)
}

// mergeCodexMCPGateway writes [mcp_servers.kilo_<id>] for every entry and
// removes stale Kilo-owned ones. Codex reads the local key from the
// KILO_LOCAL_API_KEY variable that every Kilo launch already provides.
func mergeCodexMCPGateway(data []byte, entries []mcpGatewayEntry) ([]byte, error) {
	var before, after map[string]any
	if toml.Unmarshal(data, &before) != nil || toml.Unmarshal(data, &after) != nil {
		return nil, errors.New("Invalid Codex TOML; MCP settings were not saved")
	}
	if after == nil {
		after = map[string]any{}
	}
	if _, exists := after["mcp_servers"]; !exists && len(entries) == 0 {
		return data, nil
	}
	servers, err := configTable(after, "mcp_servers")
	if err != nil {
		return nil, err
	}
	wanted := map[string]mcpGatewayEntry{}
	for _, entry := range entries {
		wanted[mcpGatewayEntryName(entry.ID)] = entry
	}
	for name, raw := range servers {
		if _, keep := wanted[name]; !keep && strings.HasPrefix(name, mcpGatewayEntryPrefix) && name != codexImagesServer && managedCodexMCPGateway(name, raw) {
			delete(servers, name)
		}
	}
	for name, entry := range wanted {
		raw, exists := servers[name]
		if exists && !managedCodexMCPGateway(name, raw) {
			return nil, mcpGatewayConflict(name)
		}
		managed, _ := raw.(map[string]any)
		if managed == nil {
			managed = map[string]any{}
		}
		// Keep the user's tool restrictions and approval choices.
		managed["url"] = entry.URL
		managed["bearer_token_env_var"] = "KILO_LOCAL_API_KEY"
		if _, exists := managed["startup_timeout_sec"]; !exists {
			managed["startup_timeout_sec"] = int64(30)
		}
		if _, exists := managed["enabled"]; !exists {
			managed["enabled"] = true
		}
		servers[name] = managed
	}
	if len(servers) == 0 {
		if _, existed := before["mcp_servers"]; !existed {
			delete(after, "mcp_servers")
		}
	}
	return editCodexTOML(data, before, after)
}

// ---- JSON harnesses -------------------------------------------------------------

// mcpJSONFormat describes how a JSON/JSONC harness spells a remote server.
type mcpJSONFormat struct {
	section  string // JSON pointer of the servers object.
	kind     string
	defaults map[string]any
}

func (format mcpJSONFormat) build(entry mcpGatewayEntry, key string) map[string]any {
	server := map[string]any{"type": format.kind, "url": entry.URL, "headers": map[string]string{"Authorization": "Bearer " + key}}
	for name, value := range format.defaults {
		server[name] = value
	}
	return server
}

var (
	mcpOpenCodeFormat = mcpJSONFormat{"/mcp", "remote", map[string]any{"oauth": false, "enabled": true}}
	mcpClaudeFormat   = mcpJSONFormat{"/mcpServers", "http", nil}
	mcpOMPFormat      = mcpJSONFormat{"/mcpServers", "http", map[string]any{"timeout": 360000}}
)

func managedJSONMCPGateway(name string, value hujson.Value, format mcpJSONFormat) bool {
	value = value.Clone()
	value.Standardize()
	var server map[string]any
	if json.Unmarshal(value.Pack(), &server) != nil {
		return false
	}
	for _, field := range []string{"command", "args", "env"} {
		if _, exists := server[field]; exists {
			return false
		}
	}
	id, ok := managedMCPGatewayURL(server["url"])
	headers, _ := server["headers"].(map[string]any)
	auth, _ := headers["Authorization"].(string)
	return ok && name == mcpGatewayEntryName(id) && strings.HasPrefix(auth, "Bearer ") && server["type"] == format.kind
}

func jsonPointerToken(name string) string {
	return strings.ReplaceAll(strings.ReplaceAll(name, "~", "~0"), "/", "~1")
}

// mergeJSONMCPGateway updates only Kilo-owned server entries in a JSON/JSONC
// document, preserving comments, formatting and every other value.
func mergeJSONMCPGateway(data []byte, format mcpJSONFormat, entries []mcpGatewayEntry, key string) ([]byte, error) {
	if len(entries) > 0 && (key == "" || strings.ContainsAny(key, "\x00\r\n")) {
		return nil, errors.New("Invalid local connection for MCP servers.")
	}
	source := data
	if len(strings.TrimSpace(string(source))) == 0 {
		if len(entries) == 0 {
			return data, nil
		}
		source = []byte("{}\n")
	}
	tree, err := hujson.Parse(source)
	if err != nil || tree.Value.Kind() != '{' || !uniqueEditorJSON(tree) {
		return nil, errors.New("Settings must be valid JSON/JSONC with unique keys; MCP servers were not saved.")
	}
	servers := tree.Find(format.section)
	if servers == nil && len(entries) == 0 {
		return data, nil
	}
	if servers != nil && servers.Value.Kind() != '{' {
		return nil, errors.New("MCP server settings must be an object; nothing saved.")
	}
	wanted := map[string]mcpGatewayEntry{}
	for _, entry := range entries {
		wanted[mcpGatewayEntryName(entry.ID)] = entry
	}
	var operations []map[string]any
	if servers == nil {
		operations = append(operations, map[string]any{"op": "add", "path": format.section, "value": map[string]any{}})
	} else {
		object := servers.Value.(*hujson.Object)
		for _, member := range object.Members {
			name := member.Name.Value.(hujson.Literal).String()
			if _, keep := wanted[name]; keep || !strings.HasPrefix(name, mcpGatewayEntryPrefix) || name == "kilo_images" || !managedJSONMCPGateway(name, member.Value, format) {
				continue
			}
			operations = append(operations, map[string]any{"op": "remove", "path": format.section + "/" + jsonPointerToken(name)})
		}
	}
	names := make([]string, 0, len(wanted))
	for name := range wanted {
		names = append(names, name)
	}
	slices.Sort(names)
	for _, name := range names {
		path := format.section + "/" + jsonPointerToken(name)
		if current := tree.Find(path); current != nil {
			if !managedJSONMCPGateway(name, *current, format) {
				return nil, mcpGatewayConflict(name)
			}
			// Rotate only connection fields, preserving per-agent opt-outs,
			// timeouts, comments and additional headers.
			for _, field := range []struct{ path, value string }{
				{path + "/url", wanted[name].URL}, {path + "/headers/Authorization", "Bearer " + key},
			} {
				target := tree.Find(field.path)
				if target == nil || target.Value.Kind() != '"' {
					return nil, mcpGatewayConflict(name)
				}
				if target.Value.(hujson.Literal).String() != field.value {
					operations = append(operations, map[string]any{"op": "replace", "path": field.path, "value": field.value})
				}
			}
			continue
		}
		operations = append(operations, map[string]any{"op": "add", "path": path, "value": format.build(wanted[name], key)})
	}
	if len(operations) == 0 {
		return data, nil
	}
	patch, _ := json.Marshal(operations)
	if err := tree.Patch(patch); err != nil {
		return nil, errors.New("Cannot update MCP server settings; nothing saved.")
	}
	result := tree.Pack()
	if len(result) > catalogLimit {
		return nil, errors.New("Settings exceed the size limit.")
	}
	return result, nil
}

// ---- Profile synchronization ----------------------------------------------------

// mergeEditorMCPGatewayLocked adds the gateway entries to the isolated
// OpenCode profile. Zed is left alone: Kilo edits the user's own Zed settings
// and never writes the local key into them. Caller holds a.mu.
func (a *app) mergeEditorMCPGatewayLocked(client string, data []byte) ([]byte, error) {
	if client != "opencode" {
		return data, nil
	}
	return mergeJSONMCPGateway(data, mcpOpenCodeFormat, a.mcpGatewayEntriesLocked(), a.config.LocalKey)
}

// claudeMCPGatewayPath is the user-scope MCP file of an isolated Claude Code
// profile: Claude Code reads mcpServers from $CLAUDE_CONFIG_DIR/.claude.json.
func claudeMCPGatewayPath(profile string) string {
	return filepath.Join(profile, ".claude.json")
}

func (a *app) mergeClaudeMCPGatewayLocked(old []byte) ([]byte, error) {
	return mergeJSONMCPGateway(old, mcpClaudeFormat, a.mcpGatewayEntriesLocked(), a.config.LocalKey)
}

// Validate the MCP file before changing the model selection, then save all
// three files in the same profile transaction.
func (a *app) saveClaudeGatewayProfileLocked(dir string, s claudeSelection, caps claudeCapabilities) (bool, error) {
	mcp, err := a.planMCPGatewayFile(claudeMCPGatewayPath(dir), a.mergeClaudeMCPGatewayLocked, true)
	if err != nil {
		return false, err
	}
	return saveClaudeProfile(dir, s, caps, a.config.Port, a.config.LocalKey, mcp)
}

// syncMCPGatewayFile rewrites one profile file when the merge changes it. A
// missing file is only created when create is set and there is something to
// write; otherwise the harness has not been prepared and is skipped.
func (a *app) syncMCPGatewayFile(path string, merge func([]byte) ([]byte, error), create bool) error {
	file, err := a.planMCPGatewayFile(path, merge, create)
	if err != nil || !file.changed {
		return err
	}
	_, err = saveEditorFiles([]profileFile{file})
	return err
}

func (a *app) planMCPGatewayFile(path string, merge func([]byte) ([]byte, error), create bool) (profileFile, error) {
	dir := filepath.Dir(path)
	// readCatalogFile checks the leaf. The directory must also be a real
	// isolated profile, including the parent shared by headless agents.
	if a.headless && (filepath.Dir(dir) != filepath.Join(a.dir, "profiles") || !safeLaunchDir(filepath.Dir(dir), a.dir)) {
		return profileFile{}, errors.New("Unsafe headless MCP profile directory.")
	}
	if info, err := os.Lstat(dir); !errors.Is(err, os.ErrNotExist) && (err != nil || !info.IsDir() || info.Mode()&os.ModeSymlink != 0) {
		return profileFile{}, errors.New("Unsafe MCP profile directory.")
	}
	old, err := readCatalogFile(path)
	exists := err == nil
	if errors.Is(err, os.ErrNotExist) {
		if !create {
			return profileFile{}, nil
		}
		old = nil
	} else if err != nil {
		return profileFile{}, errors.New("Cannot safely read " + filepath.Base(path) + ".")
	}
	updated, err := merge(old)
	if err != nil {
		return profileFile{}, err
	}
	if bytes.Equal(updated, old) {
		return profileFile{}, nil
	}
	file, err := prepareProfileFile(path, updated)
	// Claude can write its own state while the profile is open. Do not
	// replace a newer snapshot with edits computed from an older one.
	if err == nil && (file.exists != exists || !bytes.Equal(file.old, old)) {
		return profileFile{}, errors.New("The MCP profile changed during preparation. Please try again.")
	}
	return file, err
}

// syncMCPGatewayProfilesLocked updates every harness profile that Kilo has
// already prepared, so a changed server list applies without preparing each
// agent again. T3 Code and Synara pick up the list on their next preparation.
// Caller holds a.mu.
func (a *app) syncMCPGatewayProfilesLocked() error {
	home, err := os.UserHomeDir()
	if err != nil {
		return err
	}
	entries := a.mcpGatewayEntriesLocked()
	var result error
	codexDirs := []string{a.codexProfileDir, a.codexCLIProfileDir}
	if codexDirs[0] == "" {
		codexDirs[0] = filepath.Join(home, ".codex-kilo-desktop")
	}
	if codexDirs[1] == "" {
		codexDirs[1] = filepath.Join(home, ".codex-kilo-cli")
	}
	if a.headless {
		// Headless has its own CLI home and never owns Codex Desktop.
		codexDirs = codexDirs[1:]
	}
	for _, dir := range codexDirs {
		result = errors.Join(result, a.syncMCPGatewayFile(filepath.Join(dir, "config.toml"), func(old []byte) ([]byte, error) {
			return mergeCodexMCPGateway(old, entries)
		}, false))
	}
	claude := a.claudeProfileDir
	if claude == "" {
		claude = filepath.Join(home, ".claude-kilo")
	}
	if info, err := os.Lstat(filepath.Join(claude, "settings.json")); err == nil && info.Mode().IsRegular() {
		result = errors.Join(result, a.syncMCPGatewayFile(claudeMCPGatewayPath(claude), a.mergeClaudeMCPGatewayLocked, true))
	}
	if _, dir, err := a.ompPaths(); err == nil {
		result = errors.Join(result, a.syncMCPGatewayFile(filepath.Join(dir, "mcp.json"), func(old []byte) ([]byte, error) {
			return mergeJSONMCPGateway(old, mcpOMPFormat, entries, a.config.LocalKey)
		}, false))
	}
	if _, path, _, err := a.editorPaths("opencode"); err == nil {
		result = errors.Join(result, a.syncMCPGatewayFile(path, func(old []byte) ([]byte, error) {
			return a.mergeEditorMCPGatewayLocked("opencode", old)
		}, false))
	}
	return result
}
