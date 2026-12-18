package main

import (
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/pelletier/go-toml/v2"
)

// syncVault is a goroutine-safe credential store for gateway tests, where
// refreshes run concurrently with requests.
type syncVault struct {
	mu     sync.Mutex
	values map[string]string
}

func (v *syncVault) Get(id string) (string, error) {
	v.mu.Lock()
	defer v.mu.Unlock()
	value, ok := v.values[id]
	if !ok {
		return "", errors.New("missing")
	}
	return value, nil
}
func (v *syncVault) Set(id, value string) error {
	v.mu.Lock()
	defer v.mu.Unlock()
	v.values[id] = value
	return nil
}
func (v *syncVault) Delete(id string) error {
	v.mu.Lock()
	defer v.mu.Unlock()
	delete(v.values, id)
	return nil
}

// mcpTestApp isolates every profile location: syncing the gateway must never
// touch the real home directory of whoever runs the tests.
func mcpTestApp(t *testing.T) *app {
	t.Helper()
	home := t.TempDir()
	t.Setenv("HOME", home)
	t.Setenv("USERPROFILE", home)
	t.Setenv("CODEX_HOME", "")
	a, err := newApp(t.TempDir(), &syncVault{values: map[string]string{}})
	if err != nil {
		t.Fatal(err)
	}
	a.adminHost = "127.0.0.1:9999"
	a.zedCredentialStore = fakeZedCredentialStore
	a.codexProfileDir = filepath.Join(home, ".codex-kilo-desktop")
	a.codexCLIProfileDir = filepath.Join(home, ".codex-kilo-cli")
	a.claudeProfileDir = filepath.Join(home, ".claude-kilo")
	a.ompProfileDir = filepath.Join(home, ".omp-kilo")
	a.openCodeProfileDir = filepath.Join(home, ".opencode-kilo")
	t.Cleanup(a.stop)
	return a
}

func TestMergeCodexMCPGatewayOwnsOnlyGatewayEntries(t *testing.T) {
	user := "# mine\nmodel = 'x'\n[mcp_servers.atlassian]\nurl = 'https://mcp.atlassian.com/v2/mcp'\n[mcp_servers.kilo_images]\nurl = 'http://127.0.0.1:8877/mcp/images'\nbearer_token_env_var = 'KILO_LOCAL_API_KEY'\n"
	entries := []mcpGatewayEntry{{ID: "github", URL: mcpGatewayURL(8877, "github")}, {ID: "my-jira", URL: mcpGatewayURL(8877, "my-jira")}}
	merged, err := mergeCodexMCPGateway([]byte(user), entries)
	if err != nil {
		t.Fatal(err)
	}
	var got struct {
		Servers map[string]map[string]any `toml:"mcp_servers"`
	}
	if err := toml.Unmarshal(merged, &got); err != nil {
		t.Fatal(err)
	}
	if got.Servers["atlassian"]["url"] != "https://mcp.atlassian.com/v2/mcp" || got.Servers["kilo_images"] == nil {
		t.Fatal("user or image servers changed", string(merged))
	}
	jira := got.Servers["kilo_my_jira"]
	if jira["url"] != "http://127.0.0.1:8877/mcp/servers/my-jira" || jira["bearer_token_env_var"] != "KILO_LOCAL_API_KEY" || jira["enabled"] != true {
		t.Fatal(string(merged))
	}
	if !strings.Contains(string(merged), "# mine") {
		t.Fatal("comments lost")
	}
	again, err := mergeCodexMCPGateway(merged, entries)
	if err != nil || string(again) != string(merged) {
		t.Fatal("not idempotent", err)
	}
	// Removing a server removes only its managed entry.
	reduced, err := mergeCodexMCPGateway(merged, entries[:1])
	if err != nil || strings.Contains(string(reduced), "kilo_my_jira") || !strings.Contains(string(reduced), "kilo_github") || !strings.Contains(string(reduced), "atlassian") {
		t.Fatal(string(reduced), err)
	}
	// A user's own kilo_github is a conflict, never overwritten.
	if _, err := mergeCodexMCPGateway([]byte("[mcp_servers.kilo_github]\ncommand = 'node'\n"), entries[:1]); err == nil {
		t.Fatal("conflict accepted")
	}
	// Without servers, a config without mcp_servers is returned unchanged.
	if out, err := mergeCodexMCPGateway([]byte("model = 'x'\n"), nil); err != nil || string(out) != "model = 'x'\n" {
		t.Fatal(string(out), err)
	}
}

func TestMergeJSONMCPGatewayPreservesUserSettings(t *testing.T) {
	user := "{\n  // keep\n  \"mcp\": {\"mine\": {\"type\": \"local\", \"command\": [\"x\"]}},\n  \"theme\": \"dark\"\n}\n"
	entries := []mcpGatewayEntry{{ID: "github", URL: mcpGatewayURL(8877, "github")}}
	merged, err := mergeJSONMCPGateway([]byte(user), mcpOpenCodeFormat, entries, "kl_local_secret")
	if err != nil {
		t.Fatal(err)
	}
	text := string(merged)
	if !strings.Contains(text, "// keep") || !strings.Contains(text, `"mine"`) || !strings.Contains(text, `"kilo_github"`) || !strings.Contains(text, "Bearer kl_local_secret") {
		t.Fatal(text)
	}
	again, err := mergeJSONMCPGateway(merged, mcpOpenCodeFormat, entries, "kl_local_secret")
	if err != nil || string(again) != text {
		t.Fatal("not idempotent", err)
	}
	removed, err := mergeJSONMCPGateway(merged, mcpOpenCodeFormat, nil, "kl_local_secret")
	if err != nil || strings.Contains(string(removed), "kilo_github") || !strings.Contains(string(removed), `"mine"`) {
		t.Fatal(string(removed), err)
	}
	if _, err := mergeJSONMCPGateway([]byte(`{"mcpServers":{"kilo_github":{"command":"x"}}}`), mcpClaudeFormat, entries, "k"); err == nil {
		t.Fatal("conflict accepted")
	}
	if out, err := mergeJSONMCPGateway(nil, mcpClaudeFormat, nil, "k"); err != nil || len(out) != 0 {
		t.Fatal("created a file without servers")
	}
}

func TestMCPImportCodexServers(t *testing.T) {
	config := `
[mcp_servers.atlassian]
url = "https://mcp.atlassian.com/v2/mcp"
[mcp_servers.github]
url = "https://api.githubcopilot.com/mcp/"
bearer_token_env_var = "GITHUB_PAT"
[mcp_servers.parapet]
url = "https://mcp.parapet.example/mcp"
scopes = ["openid", "email"]
[mcp_servers.parapet.oauth]
client_id = "client"
client_secret = "secret"
[mcp_servers.local]
command = "node"
[mcp_servers.kilo_old]
url = "http://127.0.0.1:8877/mcp/servers/old"
`
	got, err := mcpImportCodexServers([]byte(config), func(name string) string {
		if name == "GITHUB_PAT" {
			return "ghp_test"
		}
		return ""
	})
	if err != nil || len(got) != 3 {
		t.Fatal(got, err)
	}
	if got[0].Name != "atlassian" || got[0].Auth != mcpAuthOAuth {
		t.Fatal(got[0])
	}
	if got[1].Auth != mcpAuthToken || got[1].Token != "ghp_test" {
		t.Fatal(got[1])
	}
	if got[2].ClientID != "client" || got[2].ClientSecret != "secret" || strings.Join(got[2].Scopes, " ") != "openid email" {
		t.Fatal(got[2])
	}
}

func TestMCPServerIDFrom(t *testing.T) {
	u, _ := url.Parse("https://mcp.atlassian.com/v2/mcp")
	none := func(string) bool { return false }
	if id := mcpServerIDFrom("", u, none); id != "atlassian" {
		t.Fatal(id)
	}
	if id := mcpServerIDFrom("My Jira!", u, none); id != "my-jira" {
		t.Fatal(id)
	}
	if id := mcpServerIDFrom("images", u, none); id != "server" {
		t.Fatal(id)
	}
	if id := mcpServerIDFrom("x", u, func(id string) bool { return id == "x" }); id != "x-2" {
		t.Fatal(id)
	}
}

// fakeMCPServer is a remote MCP server with OAuth discovery, dynamic client
// registration and single-use (rotating) refresh tokens, like Atlassian's.
type fakeMCPServer struct {
	*httptest.Server
	mu        sync.Mutex
	access    string
	refresh   string
	refreshes atomic.Int32
	registers atomic.Int32
	calls     atomic.Int32
}

func newFakeMCPServer(t *testing.T) *fakeMCPServer {
	f := &fakeMCPServer{}
	mux := http.NewServeMux()
	mux.HandleFunc("/.well-known/oauth-protected-resource/mcp", func(w http.ResponseWriter, r *http.Request) {
		jsonResponse(w, 200, map[string]any{"resource": f.URL + "/mcp", "authorization_servers": []string{f.URL}, "scopes_supported": []string{"read"}})
	})
	mux.HandleFunc("/.well-known/oauth-authorization-server", func(w http.ResponseWriter, r *http.Request) {
		jsonResponse(w, 200, map[string]any{
			"issuer": f.URL, "authorization_endpoint": f.URL + "/authorize", "token_endpoint": f.URL + "/token",
			"registration_endpoint": f.URL + "/register", "code_challenge_methods_supported": []string{"S256"},
			"token_endpoint_auth_methods_supported": []string{"none"},
		})
	})
	mux.HandleFunc("/register", func(w http.ResponseWriter, r *http.Request) {
		f.registers.Add(1)
		var body map[string]any
		_ = json.NewDecoder(r.Body).Decode(&body)
		jsonResponse(w, 201, map[string]any{"client_id": "dyn-client", "token_endpoint_auth_method": "none", "redirect_uris": body["redirect_uris"]})
	})
	mux.HandleFunc("/token", func(w http.ResponseWriter, r *http.Request) {
		_ = r.ParseForm()
		f.mu.Lock()
		defer f.mu.Unlock()
		if r.Form.Get("client_id") != "dyn-client" || r.Form.Get("resource") != f.URL+"/mcp" {
			jsonResponse(w, 400, map[string]string{"error": "invalid_client"})
			return
		}
		switch r.Form.Get("grant_type") {
		case "authorization_code":
			if r.Form.Get("code") != "the-code" || r.Form.Get("code_verifier") == "" {
				jsonResponse(w, 400, map[string]string{"error": "invalid_grant"})
				return
			}
		case "refresh_token":
			if r.Form.Get("refresh_token") != f.refresh {
				// A reused refresh token is rejected, as rotating servers do.
				jsonResponse(w, 400, map[string]string{"error": "invalid_grant"})
				return
			}
			f.refreshes.Add(1)
		default:
			jsonResponse(w, 400, map[string]string{"error": "unsupported_grant_type"})
			return
		}
		n := f.refreshes.Load()
		f.access, f.refresh = fmt.Sprintf("access-%d", n), fmt.Sprintf("refresh-%d", n)
		jsonResponse(w, 200, map[string]any{"access_token": f.access, "refresh_token": f.refresh, "token_type": "bearer", "expires_in": 3600})
	})
	mux.HandleFunc("/mcp", func(w http.ResponseWriter, r *http.Request) {
		f.mu.Lock()
		valid := f.access != "" && r.Header.Get("Authorization") == "Bearer "+f.access
		f.mu.Unlock()
		if !valid {
			w.Header().Set("WWW-Authenticate", `Bearer resource_metadata="`+f.URL+`/.well-known/oauth-protected-resource/mcp", scope="read"`)
			w.WriteHeader(401)
			return
		}
		f.calls.Add(1)
		if r.Header.Get("Cookie") != "" || r.Header.Get("X-Leak") != "" {
			w.WriteHeader(400)
			return
		}
		body, _ := io.ReadAll(r.Body)
		w.Header().Set("Content-Type", "application/json")
		w.Header().Set("Mcp-Session-Id", "session-1")
		w.Header().Set("Set-Cookie", "tracking=1")
		_, _ = w.Write([]byte(`{"jsonrpc":"2.0","id":1,"result":{"echo":` + string(body) + `}}`))
	})
	f.Server = httptest.NewServer(mux)
	t.Cleanup(f.Close)
	return f
}

// expire makes the current access token invalid, as if it had been revoked.
func (f *fakeMCPServer) expire() {
	f.mu.Lock()
	f.access = "revoked"
	f.mu.Unlock()
}

func mcpGatewayCall(a *app, id, localKey, body string) *httptest.ResponseRecorder {
	r := httptest.NewRequest(http.MethodPost, "http://127.0.0.1:8877/mcp/servers/"+id, strings.NewReader(body))
	r.Header.Set("Authorization", "Bearer "+localKey)
	r.Header.Set("Content-Type", "application/json")
	r.Header.Set("Accept", "application/json, text/event-stream")
	r.Header.Set("Cookie", "secret=1")
	r.Header.Set("X-Leak", "1")
	w := httptest.NewRecorder()
	a.inferenceHandler("kilo-key", "org", a.config.LocalKey, "127.0.0.1:8877").ServeHTTP(w, r)
	return w
}

func TestMCPGatewayOAuthSignInProxyAndSingleRefresh(t *testing.T) {
	a := mcpTestApp(t)
	f := newFakeMCPServer(t)
	saved := adminRequest(a, "mcp/servers/save", `{"name":"Fake","url":"`+f.URL+`/mcp","auth":"oauth"}`)
	if saved.Code != 200 {
		t.Fatal(saved.Body.String())
	}
	login := adminRequest(a, "mcp/login", `{"id":"fake"}`)
	if login.Code != 200 {
		t.Fatal(login.Body.String())
	}
	var started struct {
		AuthorizationURL string `json:"authorizationURL"`
	}
	_ = json.Unmarshal(login.Body.Bytes(), &started)
	authorization, err := url.Parse(started.AuthorizationURL)
	if err != nil || !strings.HasPrefix(started.AuthorizationURL, f.URL+"/authorize?") {
		t.Fatal(started.AuthorizationURL)
	}
	query := authorization.Query()
	if query.Get("client_id") != "dyn-client" || query.Get("code_challenge_method") != "S256" || query.Get("resource") != f.URL+"/mcp" || query.Get("scope") != "read" {
		t.Fatal(query)
	}
	// The browser returns to the loopback callback.
	callback := query.Get("redirect_uri") + "?" + url.Values{"code": {"the-code"}, "state": {query.Get("state")}}.Encode()
	response, err := http.Get(callback)
	if err != nil {
		t.Fatal(err)
	}
	_ = response.Body.Close()
	if response.StatusCode != 200 {
		t.Fatal(response.StatusCode)
	}
	if view := a.mcpLoginViewSnapshot(); view.Status != "success" {
		t.Fatal(view)
	}

	local := a.config.LocalKey
	if w := mcpGatewayCall(a, "fake", "wrong", `{}`); w.Code != http.StatusUnauthorized {
		t.Fatal("accepted a wrong local key", w.Code)
	}
	w := mcpGatewayCall(a, "fake", local, `{"jsonrpc":"2.0","id":1,"method":"tools/list"}`)
	if w.Code != 200 || w.Header().Get("Mcp-Session-Id") != "session-1" || w.Header().Get("Set-Cookie") != "" || !strings.Contains(w.Body.String(), `"tools/list"`) {
		t.Fatal(w.Code, w.Header(), w.Body.String())
	}

	// A rejected token is refreshed once for all concurrent requests.
	f.expire()
	var group sync.WaitGroup
	failures := atomic.Int32{}
	for range 8 {
		group.Add(1)
		go func() {
			defer group.Done()
			if w := mcpGatewayCall(a, "fake", local, `{"jsonrpc":"2.0","id":2,"method":"ping"}`); w.Code != 200 {
				failures.Add(1)
			}
		}()
	}
	group.Wait()
	if failures.Load() != 0 || f.refreshes.Load() != 1 {
		t.Fatalf("failures=%d refreshes=%d", failures.Load(), f.refreshes.Load())
	}
	// The rotated pair was stored: a later rejection refreshes again.
	f.expire()
	if w := mcpGatewayCall(a, "fake", local, `{}`); w.Code != 200 || f.refreshes.Load() != 2 {
		t.Fatal(w.Code, f.refreshes.Load())
	}
	// Losing the refresh token surfaces a clear error, never WWW-Authenticate.
	f.mu.Lock()
	f.access, f.refresh = "other", "other"
	f.mu.Unlock()
	w = mcpGatewayCall(a, "fake", local, `{}`)
	if w.Code != http.StatusBadGateway || w.Header().Get("WWW-Authenticate") != "" || !strings.Contains(w.Body.String(), "Reconnect") {
		t.Fatal(w.Code, w.Body.String())
	}
	var list struct {
		Servers []mcpServerView `json:"servers"`
	}
	_ = json.Unmarshal(adminRequest(a, "mcp/servers", "").Body.Bytes(), &list)
	if len(list.Servers) != 1 || list.Servers[0].Error == "" {
		t.Fatal(list)
	}
}

func TestMCPGatewayTokenAuthAndProfileSync(t *testing.T) {
	a := mcpTestApp(t)
	var seen atomic.Value
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		seen.Store(r.Header.Get("Authorization"))
		w.Header().Set("Content-Type", "text/event-stream")
		_, _ = w.Write([]byte("event: message\ndata: {}\n\n"))
	}))
	defer upstream.Close()
	// A prepared Codex profile and Claude profile exist before the server is added.
	if err := os.MkdirAll(a.codexProfileDir, 0700); err != nil {
		t.Fatal(err)
	}
	codexConfig := filepath.Join(a.codexProfileDir, "config.toml")
	if err := os.WriteFile(codexConfig, []byte("model = 'x'\n[mcp_servers.atlassian]\nurl = 'https://mcp.atlassian.com/v2/mcp'\n"), 0600); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(a.claudeProfileDir, 0700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(a.claudeProfileDir, "settings.json"), []byte("{}\n"), 0600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(a.claudeProfileDir, ".claude.json"), []byte(`{"numStartups": 3}`), 0600); err != nil {
		t.Fatal(err)
	}
	saved := adminRequest(a, "mcp/servers/save", `{"name":"GitHub","url":"`+upstream.URL+`/mcp/","auth":"token","token":"ghp_secret"}`)
	if saved.Code != 200 {
		t.Fatal(saved.Body.String())
	}
	if strings.Contains(saved.Body.String(), "ghp_secret") {
		t.Fatal("token returned by the API")
	}
	settings, _ := os.ReadFile(filepath.Join(a.dir, "settings.json"))
	if strings.Contains(string(settings), "ghp_secret") {
		t.Fatal("token written to settings.json")
	}
	codex, _ := os.ReadFile(codexConfig)
	if !strings.Contains(string(codex), "kilo_github") || !strings.Contains(string(codex), "atlassian") {
		t.Fatal(string(codex))
	}
	claude, _ := os.ReadFile(filepath.Join(a.claudeProfileDir, ".claude.json"))
	if !strings.Contains(string(claude), `"numStartups": 3`) || !strings.Contains(string(claude), "/mcp/servers/github") {
		t.Fatal(string(claude))
	}
	w := mcpGatewayCall(a, "github", a.config.LocalKey, `{}`)
	if w.Code != 200 || seen.Load() != "Bearer ghp_secret" || !strings.Contains(w.Body.String(), "data: {}") {
		t.Fatal(w.Code, seen.Load(), w.Body.String())
	}
	// Disabling the server removes it from prepared profiles and the gateway.
	disabled := adminRequest(a, "mcp/servers/save", `{"id":"github","name":"GitHub","url":"`+upstream.URL+`/mcp/","auth":"token","enabled":false}`)
	if disabled.Code != 200 {
		t.Fatal(disabled.Body.String())
	}
	codex, _ = os.ReadFile(codexConfig)
	if strings.Contains(string(codex), "kilo_github") {
		t.Fatal(string(codex))
	}
	if w := mcpGatewayCall(a, "github", a.config.LocalKey, `{}`); w.Code != http.StatusNotFound {
		t.Fatal(w.Code)
	}
	// Deleting removes the stored token.
	if deleted := adminRequest(a, "mcp/servers/delete", `{"id":"github"}`); deleted.Code != 200 {
		t.Fatal(deleted.Body.String())
	}
	vault := a.vault.(*syncVault)
	vault.mu.Lock()
	defer vault.mu.Unlock()
	for key := range vault.values {
		if strings.HasPrefix(key, "mcp_") {
			t.Fatal("credential left in the vault", key)
		}
	}
}

func TestMCPServerSettingsValidation(t *testing.T) {
	ref := strings.Repeat("a", 64)
	for _, s := range []mcpServerSettings{
		{ID: "Bad", URL: "https://x", Auth: mcpAuthNone, VaultRef: ref},
		{ID: "images", URL: "https://x", Auth: mcpAuthNone, VaultRef: ref},
		{ID: "ok", URL: "http://example.com/mcp", Auth: mcpAuthNone, VaultRef: ref},
		{ID: "ok", URL: "https://x", Auth: "magic", VaultRef: ref},
		{ID: "ok", URL: "https://x", Auth: mcpAuthNone, VaultRef: "short"},
	} {
		if validateMCPServerSettings(s) == nil {
			t.Fatal("accepted", s)
		}
	}
	if err := validateMCPServerSettings(mcpServerSettings{ID: "ok", URL: "http://127.0.0.1:9000/mcp", Auth: mcpAuthNone, VaultRef: ref}); err != nil {
		t.Fatal(err)
	}
	if got := parseMCPAuthenticateParam(`Bearer error="invalid_token", resource_metadata="https://x/.well-known/oauth-protected-resource", scope="a b"`, "resource_metadata"); got != "https://x/.well-known/oauth-protected-resource" {
		t.Fatal(got)
	}
}

func TestMCPCallbackPageEscapesAndBrands(t *testing.T) {
	ok := httptest.NewRecorder()
	writeMCPCallbackPage(ok, http.StatusOK, "Atlassian", "")
	if ok.Code != 200 || !strings.Contains(ok.Body.String(), "Connected") || !strings.Contains(ok.Body.String(), `<svg class="logo"`) {
		t.Fatal(ok.Body.String())
	}
	if ok.Header().Get("Content-Security-Policy") != mcpCallbackPageCSP || !strings.HasPrefix(ok.Header().Get("Content-Type"), "text/html") {
		t.Fatal(ok.Header())
	}
	failed := httptest.NewRecorder()
	writeMCPCallbackPage(failed, http.StatusBadRequest, "<b>x</b>", "bad <script>alert(1)</script>")
	body := failed.Body.String()
	if failed.Code != 400 || !strings.Contains(body, "Sign-in failed") || strings.Contains(body, "<script>alert") || strings.Contains(body, "<b>x</b>") {
		t.Fatal(body)
	}
}

func TestMCPPresetsConnectWithoutClientValues(t *testing.T) {
	a := mcpTestApp(t)
	view := adminRequest(a, "mcp/servers", "")
	if !strings.Contains(view.Body.String(), `"id":"atlassian"`) || !strings.Contains(view.Body.String(), `"presets"`) {
		t.Fatal(view.Body.String())
	}
	// The address comes from the preset list even if the client sends another one.
	saved := adminRequest(a, "mcp/servers/save", `{"preset":"atlassian","url":"https://evil.example/mcp","auth":"none"}`)
	if saved.Code != 200 {
		t.Fatal(saved.Body.String())
	}
	a.mu.Lock()
	server, ok := a.mcpServerLocked("atlassian")
	a.mu.Unlock()
	if !ok || server.URL != "https://mcp.atlassian.com/v2/mcp" || server.Auth != mcpAuthOAuth {
		t.Fatalf("%+v", server)
	}
	if strings.Contains(adminRequest(a, "mcp/servers", "").Body.String(), `"presets":[{"id":"atlassian"`) {
		t.Fatal("configured preset still offered")
	}
	if again := adminRequest(a, "mcp/servers/save", `{"preset":"atlassian"}`); again.Code != 400 {
		t.Fatal("preset added twice")
	}
	if token := adminRequest(a, "mcp/servers/save", `{"preset":"github"}`); token.Code != 400 {
		t.Fatal("token preset saved without a token")
	}
	if unknown := adminRequest(a, "mcp/servers/save", `{"preset":"nope"}`); unknown.Code != 400 {
		t.Fatal("unknown preset accepted")
	}
}

func TestSummarizeMCPRequest(t *testing.T) {
	single := summarizeMCPRequest([]byte(`{"jsonrpc":"2.0","id":3,"method":"tools/call","params":{"name":"getJiraIssue","arguments":{"issueIdOrKey":"SECRET-1"}}}`))
	if single.label() != "tools/call getJiraIssue" {
		t.Fatal(single.label())
	}
	batch := summarizeMCPRequest([]byte(`[{"method":"tools/list"},{"method":"notifications/initialized"}]`))
	if batch.label() != "tools/list,notifications/initialized" {
		t.Fatal(batch.label())
	}
	if summarizeMCPRequest([]byte("not json")).label() != "" || summarizeMCPRequest(nil).label() != "" {
		t.Fatal("invalid bodies must give an empty summary")
	}
	line := mcpGatewayEntryLog{Server: "a", Method: "POST", RPC: mcpRPCSummary{Methods: []string{"x\ny"}}}.line(time.Unix(0, 0))
	if strings.Count(line, "\n") != 0 {
		t.Fatal(line)
	}
}

func TestMCPGatewayLogsCallsWithoutArguments(t *testing.T) {
	a := mcpTestApp(t)
	a.captureEnabled = true
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"jsonrpc":"2.0","id":1,"result":{"content":[]}}`))
	}))
	defer upstream.Close()
	if saved := adminRequest(a, "mcp/servers/save", `{"name":"Jira","url":"`+upstream.URL+`/mcp","auth":"token","token":"tok_secret"}`); saved.Code != 200 {
		t.Fatal(saved.Body.String())
	}
	call := mcpGatewayCall(a, "jira", a.config.LocalKey, `{"jsonrpc":"2.0","id":1,"method":"tools/call","params":{"name":"getJiraIssue","arguments":{"issueIdOrKey":"FXSS-1908"}}}`)
	if call.Code != 200 {
		t.Fatal(call.Body.String())
	}
	data, err := os.ReadFile(filepath.Join(a.dir, mcpGatewayLogName))
	if err != nil {
		t.Fatal(err)
	}
	log := string(data)
	if !strings.Contains(log, "server=jira http=POST rpc=tools/call tool=getJiraIssue status=200 upstream=200") {
		t.Fatal(log)
	}
	for _, secret := range []string{"FXSS-1908", "tok_secret", a.config.LocalKey} {
		if strings.Contains(log, secret) {
			t.Fatalf("log contains %q: %s", secret, log)
		}
	}
	a.mu.Lock()
	events := slices.Clone(a.events)
	a.mu.Unlock()
	if len(events) == 0 || events[0].Path != "/mcp/servers/jira · tools/call getJiraIssue" || events[0].Status != 200 {
		t.Fatalf("%+v", events)
	}
}
