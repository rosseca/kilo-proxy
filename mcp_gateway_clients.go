package main

import (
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

func managedCodexMCPGateway(raw any) bool {
	table, ok := raw.(map[string]any)
	if !ok || table["bearer_token_env_var"] != "KILO_LOCAL_API_KEY" {
		return false
	}
	for _, field := range []string{"command", "args", "env"} {
		if _, exists := table[field]; exists {
			return false
		}
	}
	_, ok = managedMCPGatewayURL(table["url"])
	return ok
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
		if _, keep := wanted[name]; !keep && strings.HasPrefix(name, mcpGatewayEntryPrefix) && name != codexImagesServer && managedCodexMCPGateway(raw) {
			delete(servers, name)
		}
	}
	for name, entry := range wanted {
		raw, exists := servers[name]
		if exists && !managedCodexMCPGateway(raw) {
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
	section string // JSON pointer of the servers object.
	build   func(entry mcpGatewayEntry, key string) map[string]any
}

var (
	// OpenCode: "mcp": {"name": {"type": "remote", "url", "headers"}}.
	mcpOpenCodeFormat = mcpJSONFormat{"/mcp", func(e mcpGatewayEntry, key string) map[string]any {
		return map[string]any{"type": "remote", "url": e.URL, "headers": map[string]string{"Authorization": "Bearer " + key}, "oauth": false, "enabled": true}
	}}
	// Claude Code (.claude.json) and Oh My Pi (mcp.json): "mcpServers".
	mcpClaudeFormat = mcpJSONFormat{"/mcpServers", func(e mcpGatewayEntry, key string) map[string]any {
		return map[string]any{"type": "http", "url": e.URL, "headers": map[string]string{"Authorization": "Bearer " + key}}
	}}
	mcpOMPFormat = mcpJSONFormat{"/mcpServers", func(e mcpGatewayEntry, key string) map[string]any {
		return map[string]any{"type": "http", "url": e.URL, "headers": map[string]string{"Authorization": "Bearer " + key}, "timeout": 360000}
	}}
)

func managedJSONMCPGateway(value hujson.Value) bool {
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
	_, ok := managedMCPGatewayURL(server["url"])
	return ok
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
			if _, keep := wanted[name]; keep || !strings.HasPrefix(name, mcpGatewayEntryPrefix) || name == "kilo_images" || !managedJSONMCPGateway(member.Value) {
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
		desired := format.build(wanted[name], key)
		if current := tree.Find(path); current != nil {
			if !managedJSONMCPGateway(*current) {
				return nil, mcpGatewayConflict(name)
			}
			copy := current.Clone()
			copy.Standardize()
			encoded, _ := json.Marshal(desired)
			if launchEqualJSON(copy.Pack(), encoded) {
				continue
			}
		}
		operations = append(operations, map[string]any{"op": "add", "path": path, "value": desired})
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

// saveClaudeMCPGatewayLocked keeps the gateway entries of a Claude Code
// profile current. Claude Code also stores its own state in this file, so
// only the Kilo-owned server entries are edited. Caller holds a.mu.
func (a *app) saveClaudeMCPGatewayLocked(profile string) error {
	return a.syncMCPGatewayFile(claudeMCPGatewayPath(profile), func(old []byte) ([]byte, error) {
		return mergeJSONMCPGateway(old, mcpClaudeFormat, a.mcpGatewayEntriesLocked(), a.config.LocalKey)
	}, true)
}

// syncMCPGatewayFile rewrites one profile file when the merge changes it. A
// missing file is only created when create is set and there is something to
// write; otherwise the harness has not been prepared and is skipped.
func (a *app) syncMCPGatewayFile(path string, merge func([]byte) ([]byte, error), create bool) error {
	old, err := readCatalogFile(path)
	if errors.Is(err, os.ErrNotExist) {
		if !create {
			return nil
		}
		old = nil
	} else if err != nil {
		return errors.New("Cannot safely read " + filepath.Base(path) + ".")
	}
	updated, err := merge(old)
	if err != nil {
		return err
	}
	if len(updated) == 0 && len(old) == 0 {
		return nil
	}
	file, err := prepareProfileFile(path, updated)
	if err != nil {
		return err
	}
	_, err = saveEditorFiles([]profileFile{file})
	return err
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
	for _, dir := range codexDirs {
		result = errors.Join(result, a.syncMCPGatewayFile(filepath.Join(dir, "config.toml"), func(old []byte) ([]byte, error) {
			return mergeCodexMCPGateway(old, entries)
		}, false))
	}
	claude := a.claudeProfileDir
	if claude == "" {
		claude = filepath.Join(home, ".claude-kilo")
	}
	if _, err := os.Stat(filepath.Join(claude, "settings.json")); err == nil {
		result = errors.Join(result, a.saveClaudeMCPGatewayLocked(claude))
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
