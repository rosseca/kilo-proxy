package main

import (
	"bytes"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func mcpProfileServer() []mcpServerSettings {
	return []mcpServerSettings{{ID: "jira", URL: "https://jira.example.test/mcp", Enabled: true, Auth: mcpAuthNone, VaultRef: strings.Repeat("a", 64)}}
}

func TestMCPProfileSyncRejectsLinkedDirectory(t *testing.T) {
	a := mcpTestApp(t)
	a.config.MCPServers = mcpProfileServer()
	outside := t.TempDir()
	if err := os.Symlink(outside, a.claudeProfileDir); err != nil {
		t.Skip(err)
	}
	if err := os.WriteFile(filepath.Join(outside, "settings.json"), []byte("{}"), 0600); err != nil {
		t.Fatal(err)
	}
	if err := a.syncMCPGatewayProfilesLocked(); err == nil {
		t.Error("accepted a linked profile")
	}
	if _, err := os.Stat(claudeMCPGatewayPath(outside)); !os.IsNotExist(err) {
		t.Fatal("wrote gateway key outside profile")
	}
}

func TestMCPProfileHeadlessLeavesDesktopAlone(t *testing.T) {
	a := mcpTestApp(t)
	a.config.MCPServers = mcpProfileServer()
	desktop := filepath.Join(a.codexProfileDir, "config.toml")
	if err := os.MkdirAll(a.codexProfileDir, 0700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(desktop, []byte("# untouched"), 0600); err != nil {
		t.Fatal(err)
	}
	a.headless = true
	a.codexProfileDir = ""
	// Mirror the paths without invoking the platform-specific vault setup.
	root := filepath.Join(a.dir, "profiles")
	if err := os.MkdirAll(root, 0700); err != nil {
		t.Fatal(err)
	}
	a.codexCLIProfileDir = filepath.Join(root, "codex")
	a.claudeProfileDir = filepath.Join(root, "claude")
	a.ompProfileDir = filepath.Join(root, "omp")
	a.openCodeProfileDir = filepath.Join(root, "opencode")
	if err := a.syncMCPGatewayProfilesLocked(); err != nil {
		t.Fatal(err)
	}
	if b, err := os.ReadFile(desktop); err != nil || string(b) != "# untouched" {
		t.Fatal("headless changed the desktop profile", err)
	}
}

func TestMCPProfileSyncRejectsConcurrentWrite(t *testing.T) {
	a := mcpTestApp(t)
	path := filepath.Join(t.TempDir(), ".claude.json")
	if err := os.WriteFile(path, []byte("{}"), 0600); err != nil {
		t.Fatal(err)
	}
	current := []byte(`{"numStartups":21}`)
	err := a.syncMCPGatewayFile(path, func(old []byte) ([]byte, error) {
		return []byte(`{"mcpServers":{}}`), os.WriteFile(path, current, 0600)
	}, true)
	if err == nil {
		t.Error("accepted a stale snapshot")
	}
	if b, err := os.ReadFile(path); err != nil || !bytes.Equal(b, current) {
		t.Fatal("overwrote a newer profile", err)
	}
}

func TestMCPProfilePreservesUserEntriesAndRestrictions(t *testing.T) {
	codex := []byte("[mcp_servers.kilo_personal]\nurl = 'http://127.0.0.1:8877/mcp/servers/jira'\nbearer_token_env_var = 'KILO_LOCAL_API_KEY'\n")
	if b, err := mergeCodexMCPGateway(codex, nil); err != nil || !bytes.Equal(b, codex) {
		t.Error("removed a user alias", err)
	}
	user := []byte(`{"mcp":{"kilo_personal":{"url":"http://127.0.0.1:8877/mcp/servers/jira","type":"remote","headers":{"Authorization":"Bearer kl_local_user"}}}}`)
	if b, err := mergeJSONMCPGateway(user, mcpOpenCodeFormat, nil, ""); err != nil || !bytes.Equal(b, user) {
		t.Error("removed an OpenCode user alias", err)
	}
	profile := []byte(`{"mcp":{"kilo_jira":{"type":"remote","url":"http://127.0.0.1:8877/mcp/servers/jira","oauth":false,"enabled":false,"timeout":80000,"headers":{"Authorization":"Bearer kl_local_old","Other":"preserve"}}}}`)
	entries := []mcpGatewayEntry{{ID: "jira", URL: mcpGatewayURL(9988, "jira")}}
	got, err := mergeJSONMCPGateway(profile, mcpOpenCodeFormat, entries, "kl_local_new")
	if err != nil || !launchEqualJSON(got, bytes.ReplaceAll(bytes.ReplaceAll(profile, []byte("8877"), []byte("9988")), []byte("kl_local_old"), []byte("kl_local_new"))) {
		t.Error("port/key rotation changed user settings", err)
	}
}

func TestMCPProfileClaudeConflictIsAtomic(t *testing.T) {
	a := mcpTestApp(t)
	a.config.MCPServers = mcpProfileServer()
	if err := os.MkdirAll(a.claudeProfileDir, 0700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(claudeMCPGatewayPath(a.claudeProfileDir), []byte(`{"mcpServers":{"kilo_jira":{"command":"local"}}}`), 0600); err != nil {
		t.Fatal(err)
	}
	body, _ := json.Marshal(claudeFixture())
	if response := adminRequest(a, "claude/profile", string(body)); response.Code != 409 {
		t.Fatal(response.Code)
	}
	for _, name := range []string{"settings.json", "kilo-models.json"} {
		if _, err := os.Stat(filepath.Join(a.claudeProfileDir, name)); !os.IsNotExist(err) {
			t.Error("partial Claude save", name)
		}
	}
}

func TestMCPProfileLaunchDetectsStaleGateway(t *testing.T) {
	for _, client := range []string{"claude", "opencode", "codex", "codex-cli", "omp"} {
		t.Run(client, func(t *testing.T) {
			a := launchTestApp(t)
			a.config.Port = 8877
			launchPrepareFixture(t, a, client)
			request := clientLaunchRequest{Client: client}
			a.config.MCPServers = mcpProfileServer()
			if _, err := a.planClientLaunch(request, a.launchRuntime()); err == nil {
				t.Error("missing MCP accepted")
			}
			launchPrepareFixture(t, a, client)
			if _, err := a.planClientLaunch(request, a.launchRuntime()); err != nil {
				t.Fatal(err)
			}
			a.config.MCPServers = nil
			if _, err := a.planClientLaunch(request, a.launchRuntime()); err == nil {
				t.Error("stale MCP accepted")
			}
		})
	}
}

func TestMCPProfileSynaraFingerprint(t *testing.T) {
	for _, prefs := range []synaraPreferences{{}, synaraExplicitPreferencesFixture()} {
		a := synaraTestApp(t, "macos")
		a.config.Synara = prefs
		prepareSynaraFixture(t, a)
		binary := mustSynaraFixtureBinary(t, a)
		saved, err := a.readSynaraPrepared()
		if err != nil || !a.synaraReady(saved, binary, a.launchRuntime()) {
			t.Fatal("initial profile", err)
		}
		a.config.MCPServers = mcpProfileServer()
		if a.synaraReady(saved, binary, a.launchRuntime()) {
			t.Errorf("Synara settings version %d did not detect a new MCP server", prefs.Version)
		}
		prepareSynaraFixture(t, a)
		config, err := os.ReadFile(filepath.Join(synaraPaths(a.dir).Root, "profiles", "codex-kilo", "config.toml"))
		if err != nil || !bytes.Contains(config, []byte("/mcp/servers/jira")) {
			t.Fatal("missing MCP server", err)
		}
	}
}

func TestMCPProfileT3CodeSharedCodexOnly(t *testing.T) {
	a := t3CodeTestApp(t, "linux")
	prepareT3CodeFixture(t, a)
	saved, err := a.readT3CodePrepared()
	if err != nil {
		t.Fatal(err)
	}
	binary := mustResolveT3CodeTest(t, a)
	a.config.MCPServers = mcpProfileServer()
	if a.t3CodeReady(saved, binary, a.launchRuntime()) {
		t.Fatal("T3 ignored new MCP server")
	}
	prepareT3CodeFixture(t, a)
	path := filepath.Join(t3CodePaths(a.dir).Root, "profiles", "codex-kilo", "config.toml")
	config, err := os.ReadFile(path)
	if err != nil || !bytes.Contains(config, []byte("/mcp/servers/jira")) || bytes.Contains(config, []byte(a.config.LocalKey)) {
		t.Fatal("wrong T3 MCP server configuration", err)
	}
	a.config.MCPServers = nil
	prepareT3CodeFixture(t, a)
	config, err = os.ReadFile(path)
	if err != nil || bytes.Contains(config, []byte("/mcp/servers/jira")) {
		t.Fatal("T3 did not remove the shared MCP server", err)
	}
}
