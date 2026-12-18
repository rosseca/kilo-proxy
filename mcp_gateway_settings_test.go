package main

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestMCPFailedEditKeepsOriginalCredentials(t *testing.T) {
	a := mcpTestApp(t)
	input := mcpServerInput{Name: "Example", URL: "https://first.example/mcp", Auth: mcpAuthToken, Token: "original"}
	id, err := a.saveMCPServer(input)
	if err != nil {
		t.Fatal(err)
	}
	old := a.config.MCPServers[0]
	input.ID = id
	input.URL = "https://second.example/mcp"
	input.Token = "replacement"
	// A path that cannot become a settings directory, even when running as root.
	dir := a.dir
	a.dir = filepath.Join(dir, "settings.json")
	_, err = a.saveMCPServer(input)
	a.dir = dir
	if err == nil {
		t.Fatal("unexpected success writing the settings")
	}
	if a.config.MCPServers[0].VaultRef != old.VaultRef || a.config.MCPServers[0].URL != old.URL {
		t.Fatal("failed edit changed server")
	}
	restarted := &app{vault: a.vault}
	if got := restarted.loadMCPSecret(a.config.VaultID, old); got == nil || got.Token != "original" {
		t.Fatal("failed edit replaced the previous server's credential")
	}
	for slot := range a.vault.(*syncVault).values {
		if strings.HasPrefix(slot, "mcp_") && !strings.HasPrefix(slot, mcpVaultSlot(a.config.VaultID, old)) {
			t.Fatal("failed edit left a new credential behind")
		}
	}
}

func TestMCPAuthorizationChangesInvalidateOldSession(t *testing.T) {
	a := mcpTestApp(t)
	input := mcpServerInput{Name: "Example", URL: "https://first.example/mcp", Auth: mcpAuthOAuth, ClientID: "example", ClientSecret: "first", Scopes: []string{"read", "write"}}
	id, err := a.saveMCPServer(input)
	if err != nil {
		t.Fatal(err)
	}
	input.ID = id
	profile := a.config.VaultID
	for _, change := range []string{"scopes", "client secret", "url"} {
		old := a.config.MCPServers[0]
		if err := a.saveMCPSecret(profile, old, mcpServerSecret{ClientSecret: "first", OAuth: &mcpOAuthCredential{Access: "old-grant"}}); err != nil {
			t.Fatal(err)
		}
		input.ClientSecret = ""
		expected := "first"
		switch change {
		case "scopes":
			input.Scopes = []string{"read"}
		case "client secret":
			input.ClientSecret = "second"
			expected = "second"
		case "url":
			input.URL = "https://second.example/mcp"
			expected = ""
		}
		if _, err := a.saveMCPServer(input); err != nil {
			t.Fatal(err)
		}
		current := a.config.MCPServers[0]
		if current.VaultRef == old.VaultRef || a.loadMCPSecret(profile, old) != nil {
			t.Fatalf("%s edit retained superseded grant", change)
		}
		got := a.loadMCPSecret(profile, current)
		if (got != nil && (got.OAuth != nil || got.ClientSecret != expected)) || (got == nil && expected != "") {
			t.Fatalf("incorrect credential after %s change", change)
		}
	}
}

func TestMCPSettingsRejectConflictingAgentNames(t *testing.T) {
	first := mcpServerSettings{ID: "my-jira", URL: "https://jira.example/mcp", Auth: mcpAuthNone, VaultRef: randomKey("")}
	second := first
	second.ID = "my_jira"
	second.VaultRef = randomKey("")
	if validateMCPServerList([]mcpServerSettings{first, second}) == nil {
		t.Fatal("two server IDs mapped to the same agent entry")
	}
}

func TestMCPServerSaveReportsPartialProfileSync(t *testing.T) {
	a := mcpTestApp(t)
	if err := os.MkdirAll(a.codexProfileDir, 0700); err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(a.codexProfileDir, "config.toml")
	const original = "[mcp_servers.kilo_demo]\ncommand='mine'\n"
	if err := os.WriteFile(path, []byte(original), 0600); err != nil {
		t.Fatal(err)
	}
	response := adminRequest(a, "mcp/servers/save", `{"name":"demo","url":"https://demo.example/mcp","auth":"none"}`)
	if response.Code != 200 || !strings.Contains(response.Body.String(), `"warning":`) {
		t.Fatal("admin response omitted the profile warning", response.Code)
	}
	if b, err := os.ReadFile(path); err != nil || string(b) != original {
		t.Fatal("user entry modified", err)
	}
}

func TestMCPRenameImportedStaticServerKeepsToken(t *testing.T) {
	a := mcpTestApp(t)
	in := mcpServerInput{Name: "Demo", URL: "https://service.test/mcp", Auth: mcpAuthToken, Token: "saved", ClientID: "unused", Scopes: []string{"read"}}
	id, err := a.saveMCPServer(in)
	if err != nil {
		t.Fatal(err)
	}
	original := a.config.MCPServers[0]
	if _, err := a.saveMCPServer(mcpServerInput{ID: id, Name: "Renamed", URL: in.URL, Auth: mcpAuthToken}); err != nil {
		t.Fatal(err)
	}
	current := a.config.MCPServers[0]
	got := a.loadMCPSecret(a.config.VaultID, current)
	if original.VaultRef != current.VaultRef || got == nil || got.Token != "saved" {
		t.Fatal("rename lost the static token")
	}
}

func TestMCPGatewayLocalCredentialsStayLocal(t *testing.T) {
	a := mcpTestApp(t)
	for _, input := range []mcpServerInput{
		{URL: "https://service.test/mcp?api_key=fixture", Auth: mcpAuthNone},
		{URL: "https://service.test/mcp?access_token=fixture", Auth: mcpAuthNone},
		{URL: "https://service.test/mcp", Auth: mcpAuthToken, Token: a.config.LocalKey},
		{URL: "https://service.test/mcp", Auth: mcpAuthOAuth, ClientID: "app", ClientSecret: a.config.LocalKey},
		{URL: mcpGatewayURL(a.config.Port, "loop"), Auth: mcpAuthNone},
	} {
		if _, err := a.saveMCPServer(input); err == nil {
			t.Fatal("accepted a credential in the URL, the local key or a loop")
		}
	}
	if len(a.config.MCPServers) != 0 {
		t.Fatal("invalid input saved")
	}
	servers, err := mcpImportCodexServers([]byte(`
 [mcp_servers.loop]
 url = "http://127.0.0.1:8877/mcp/servers/another"
 [mcp_servers.local]
 url = "https://service.test/mcp"
 bearer_token_env_var = "KILO_LOCAL_API_KEY"
 [mcp_servers.remote]
 url = "https://service.test/mcp?region=eu"
 `), func(string) string { t.Fatal("attempt to import the local proxy key"); return "" })
	if err != nil || len(servers) != 1 || servers[0].Name != "remote" {
		t.Fatal("wrong remote import", err)
	}
}
