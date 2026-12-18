package main

import (
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"net"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/pelletier/go-toml/v2"
)

// The MCP gateway lets Kilo Proxy own the connection to remote MCP servers
// (Atlassian, GitHub, internal servers...). Kilo signs in once, keeps the
// tokens in its credential store and is the only process that refreshes them.
// Every prepared harness reaches the server through the local proxy at
// /mcp/servers/<id>, authenticated with the local key, so harnesses never run
// their own OAuth flow and can no longer invalidate each other's refresh
// tokens.

const (
	mcpServersEndpoint      = "/api/mcp/servers"
	mcpServerSaveEndpoint   = "/api/mcp/servers/save"
	mcpServerDeleteEndpoint = "/api/mcp/servers/delete"
	mcpLoginEndpoint        = "/api/mcp/login"
	mcpLoginCancelEndpoint  = "/api/mcp/login/cancel"
	mcpLogoutEndpoint       = "/api/mcp/logout"
	mcpImportEndpoint       = "/api/mcp/import"
	mcpGatewayPathPrefix    = "/mcp/servers/"
	mcpGatewayMaxServers    = 32

	mcpAuthNone  = "none"
	mcpAuthOAuth = "oauth"
	mcpAuthToken = "token"
)

var mcpServerIDPattern = regexp.MustCompile(`^[a-z0-9][a-z0-9_-]{0,39}$`)

// mcpServerSettings is persisted in settings.json. Secrets (static tokens,
// OAuth client secrets and OAuth tokens) live only in the credential store.
type mcpServerSettings struct {
	ID       string   `json:"id"`
	Name     string   `json:"name,omitempty"`
	URL      string   `json:"url"`
	Enabled  bool     `json:"enabled"`
	Auth     string   `json:"auth"`
	Scopes   []string `json:"scopes,omitempty"`
	ClientID string   `json:"clientId,omitempty"`
	VaultRef string   `json:"vaultRef"`
}

// mcpServerSecret is the credential-store record of one server.
type mcpServerSecret struct {
	Token        string              `json:"token,omitempty"`
	ClientSecret string              `json:"clientSecret,omitempty"`
	OAuth        *mcpOAuthCredential `json:"oauth,omitempty"`
}

// mcpGatewayEntry is what a harness configuration needs to reach one server.
type mcpGatewayEntry struct {
	ID   string
	Name string
	URL  string
}

type mcpGatewayState struct {
	transportOnce sync.Once
	transport     http.RoundTripper
	mu            sync.Mutex
	// credentialMu protects the cache and a whole vault manifest transaction.
	credentialMu sync.Mutex
	secrets      map[string]mcpServerSecret
	refreshes    map[string]*mcpRefreshFlight
	errors       map[string]string
	login        *mcpLoginAttempt
	loginView    mcpLoginView
}

func validMCPServerID(id string) bool {
	// "images" would collide with the dedicated kilo_images server.
	return mcpServerIDPattern.MatchString(id) && id != "images"
}

// normalizeMCPServerURL accepts HTTPS servers and plain HTTP only on loopback.
func normalizeMCPServerURL(raw string) (*url.URL, error) {
	raw = strings.TrimSpace(raw)
	invalid := errors.New("Enter the MCP server URL, for example https://mcp.example.com/mcp.")
	if raw == "" || len(raw) > 2048 || strings.ContainsAny(raw, " \t\r\n#") {
		return nil, invalid
	}
	u, err := url.Parse(raw)
	if err != nil || u.Opaque != "" || u.User != nil || u.Hostname() == "" || u.Fragment != "" || strings.HasSuffix(u.Host, ":") {
		return nil, invalid
	}
	// Server URLs are displayed in Settings and saved outside the vault.
	query, err := url.ParseQuery(u.RawQuery)
	if err != nil {
		return nil, invalid
	}
	for key := range query {
		switch strings.ToLower(strings.ReplaceAll(key, "-", "_")) {
		case "key", "api_key", "apikey", "access_token", "auth", "authorization", "token", "client_secret", "refresh_token", "password", "signature", "sig":
			return nil, errors.New("Keep credentials out of the MCP URL. Use the access token or OAuth fields.")
		}
	}
	u.Scheme = strings.ToLower(u.Scheme)
	u.Host = strings.ToLower(u.Host)
	switch u.Scheme {
	case "https":
	case "http":
		if !mcpLoopbackHost(u.Hostname()) {
			return nil, errors.New("MCP servers must use HTTPS, except on this computer.")
		}
	default:
		return nil, invalid
	}
	return u, nil
}

func mcpLoopbackHost(host string) bool {
	if host == "localhost" {
		return true
	}
	ip := net.ParseIP(host)
	return ip != nil && ip.IsLoopback()
}

func validateMCPServerSettings(s mcpServerSettings) error {
	if !validMCPServerID(s.ID) {
		return errors.New("MCP server IDs use 1-40 lowercase letters, digits, - or _.")
	}
	if len(s.Name) > 80 || strings.ContainsAny(s.Name, "\x00\r\n") {
		return errors.New("The MCP server name is too long.")
	}
	if _, err := normalizeMCPServerURL(s.URL); err != nil {
		return err
	}
	switch s.Auth {
	case mcpAuthNone, mcpAuthOAuth, mcpAuthToken:
	default:
		return errors.New("Unknown MCP authentication mode.")
	}
	if len(s.Scopes) > 32 {
		return errors.New("Too many OAuth scopes.")
	}
	for _, scope := range s.Scopes {
		if scope == "" || len(scope) > 200 || strings.ContainsAny(scope, " \t\r\n\"\\") {
			return errors.New("Invalid OAuth scope.")
		}
	}
	if len(s.ClientID) > 512 || strings.ContainsAny(s.ClientID, " \t\r\n") {
		return errors.New("Invalid OAuth client ID.")
	}
	if len(s.VaultRef) != 64 {
		return errors.New("Invalid MCP credential reference.")
	}
	if _, err := hex.DecodeString(s.VaultRef); err != nil {
		return errors.New("Invalid MCP credential reference.")
	}
	return nil
}

func validateMCPServerList(list []mcpServerSettings) error {
	if len(list) > mcpGatewayMaxServers {
		return errors.New("Too many MCP servers.")
	}
	seen := map[string]bool{}
	for _, s := range list {
		if err := validateMCPServerSettings(s); err != nil {
			return err
		}
		name := mcpGatewayEntryName(s.ID)
		if seen[name] {
			return errors.New("Duplicate MCP server ID.")
		}
		seen[name] = true
	}
	return nil
}

func mcpGatewayURL(port int, id string) string {
	return "http://127.0.0.1:" + strconv.Itoa(port) + mcpGatewayPathPrefix + id
}

// managedMCPGatewayURL reports whether a harness entry points at this gateway,
// returning the server ID. Only such entries are ever replaced or removed.
func managedMCPGatewayURL(raw any) (string, bool) {
	value, ok := raw.(string)
	if !ok {
		return "", false
	}
	u, err := url.Parse(value)
	if err != nil || u.Scheme != "http" || u.Hostname() != "127.0.0.1" || u.RawPath != "" || u.RawQuery != "" || u.Fragment != "" || u.User != nil || !strings.HasPrefix(u.Path, mcpGatewayPathPrefix) {
		return "", false
	}
	if port, err := strconv.Atoi(u.Port()); err != nil || port < 1024 || port > 65535 {
		return "", false
	}
	id := strings.TrimPrefix(u.Path, mcpGatewayPathPrefix)
	return id, validMCPServerID(id)
}

// mcpGatewayEntriesLocked lists the enabled servers. Caller holds a.mu.
func (a *app) mcpGatewayEntriesLocked() []mcpGatewayEntry {
	var entries []mcpGatewayEntry
	for _, s := range a.config.MCPServers {
		if s.Enabled {
			entries = append(entries, mcpGatewayEntry{ID: s.ID, Name: s.Name, URL: mcpGatewayURL(a.config.Port, s.ID)})
		}
	}
	return entries
}

func (a *app) mcpServerLocked(id string) (mcpServerSettings, bool) {
	for _, s := range a.config.MCPServers {
		if s.ID == id {
			return s, true
		}
	}
	return mcpServerSettings{}, false
}

// ---- Credential store -------------------------------------------------------

func mcpVaultSlot(profile string, s mcpServerSettings) string {
	digest := sha256.Sum256([]byte(profile + "\x00mcp\x00" + s.ID + "\x00" + s.VaultRef + "\x00" + s.URL + "\x00" + s.Auth + "\x00" + s.ClientID))
	return "mcp_" + hex.EncodeToString(digest[:])
}

func (a *app) loadMCPSecret(profile string, s mcpServerSettings) *mcpServerSecret {
	if a.vault == nil || s.Auth == mcpAuthNone {
		return nil
	}
	slot := mcpVaultSlot(profile, s)
	a.mcp.credentialMu.Lock()
	defer a.mcp.credentialMu.Unlock()
	if cached, ok := a.mcp.secrets[slot]; ok {
		return &cached
	}
	manifest := readLiteLLMBrowserManifest(a.vault, slot)
	if manifest.Chunks == 0 {
		return nil
	}
	var encoded strings.Builder
	limit := credentialVaultLimit(a.vault)
	for i := range manifest.Chunks {
		chunk, err := a.vault.Get(manifest.chunk(slot, i))
		if err != nil || len(chunk) == 0 || len(chunk) > limit {
			return nil
		}
		encoded.WriteString(chunk)
	}
	raw, err := base64.RawStdEncoding.DecodeString(encoded.String())
	var secret mcpServerSecret
	if err != nil || json.Unmarshal(raw, &secret) != nil {
		return nil
	}
	if a.mcp.secrets == nil {
		a.mcp.secrets = map[string]mcpServerSecret{}
	}
	a.mcp.secrets[slot] = secret
	return &secret
}

// saveMCPSecret writes a new generation of chunks and publishes its manifest
// last, so an interrupted write never pairs an access token with the wrong
// refresh token. The same layout as the LiteLLM browser credential is used.
func (a *app) saveMCPSecret(profile string, s mcpServerSettings, secret mcpServerSecret) error {
	failure := errors.New("Could not save the MCP credentials in the credential store.")
	if a.vault == nil {
		return failure
	}
	raw, err := json.Marshal(secret)
	limit := credentialVaultLimit(a.vault)
	ascii := base64.RawStdEncoding.EncodeToString(raw)
	if err != nil || len(ascii) > min(64<<10, 32*limit) {
		return failure
	}
	slot := mcpVaultSlot(profile, s)
	a.mcp.credentialMu.Lock()
	defer a.mcp.credentialMu.Unlock()
	old := readLiteLLMBrowserManifest(a.vault, slot)
	next := liteLLMBrowserVaultManifest{Generation: randomKey("")}
	for start := 0; start < len(ascii); start += limit {
		next.Chunks++
		if err := a.vault.Set(next.chunk(slot, next.Chunks-1), ascii[start:min(start+limit, len(ascii))]); err != nil {
			_ = removeLiteLLMBrowserChunks(a.vault, slot, next)
			return failure
		}
	}
	manifest, _ := json.Marshal(next)
	if err := a.vault.Set(slot, string(manifest)); err != nil {
		_ = removeLiteLLMBrowserChunks(a.vault, slot, next)
		return failure
	}
	_ = removeLiteLLMBrowserChunks(a.vault, slot, old)
	if a.mcp.secrets == nil {
		a.mcp.secrets = map[string]mcpServerSecret{}
	}
	a.mcp.secrets[slot] = secret
	return nil
}

func (a *app) deleteMCPSecret(profile string, s mcpServerSettings) error {
	if a.vault == nil || s.Auth == mcpAuthNone {
		return nil
	}
	slot := mcpVaultSlot(profile, s)
	a.mcp.credentialMu.Lock()
	defer a.mcp.credentialMu.Unlock()
	delete(a.mcp.secrets, slot)
	manifest := readLiteLLMBrowserManifest(a.vault, slot)
	return errors.Join(removeLiteLLMBrowserChunks(a.vault, slot, manifest), a.vault.Delete(slot))
}

func (a *app) setCurrentMCPError(profile string, s mcpServerSettings, message string) {
	a.mu.Lock()
	defer a.mu.Unlock()
	if a.matchesMCPServerLocked(profile, s) {
		a.setMCPError(s.ID, message)
	}
}

func (a *app) setMCPError(id, message string) {
	a.mcp.mu.Lock()
	defer a.mcp.mu.Unlock()
	if a.mcp.errors == nil {
		a.mcp.errors = map[string]string{}
	}
	if message == "" {
		delete(a.mcp.errors, id)
	} else {
		a.mcp.errors[id] = message
	}
}

// ---- Admin API ----------------------------------------------------------------

type mcpServerView struct {
	ID         string    `json:"id"`
	Name       string    `json:"name"`
	URL        string    `json:"url"`
	Enabled    bool      `json:"enabled"`
	Auth       string    `json:"auth"`
	Scopes     []string  `json:"scopes,omitempty"`
	ClientID   string    `json:"clientId,omitempty"`
	GatewayURL string    `json:"gatewayURL"`
	Connected  bool      `json:"connected"`
	HasSecret  bool      `json:"hasSecret"`
	ExpiresAt  time.Time `json:"expiresAt,omitzero"`
	Error      string    `json:"error,omitempty"`
}

func (a *app) mcpServersView() map[string]any {
	a.mu.Lock()
	list := slices.Clone(a.config.MCPServers)
	profile, port := a.config.VaultID, a.config.Port
	a.mu.Unlock()
	views := []mcpServerView{}
	for _, s := range list {
		view := mcpServerView{ID: s.ID, Name: s.Name, URL: s.URL, Enabled: s.Enabled, Auth: s.Auth, Scopes: s.Scopes, ClientID: s.ClientID, GatewayURL: mcpGatewayURL(port, s.ID)}
		secret := a.loadMCPSecret(profile, s)
		switch s.Auth {
		case mcpAuthNone:
			view.Connected = true
		case mcpAuthToken:
			view.HasSecret = secret != nil && secret.Token != ""
			view.Connected = view.HasSecret
		case mcpAuthOAuth:
			view.HasSecret = secret != nil && secret.ClientSecret != ""
			if secret != nil && secret.OAuth != nil {
				view.Connected = secret.OAuth.Access != ""
				view.ExpiresAt = secret.OAuth.ExpiresAt
			}
		}
		a.mcp.mu.Lock()
		view.Error = a.mcp.errors[s.ID]
		a.mcp.mu.Unlock()
		views = append(views, view)
	}
	return map[string]any{"servers": views, "presets": availableMCPPresets(list), "login": a.mcpLoginViewSnapshot()}
}

func (a *app) mcpAPI(w http.ResponseWriter, r *http.Request) {
	if r.URL.Path == mcpServersEndpoint && r.Method == http.MethodGet {
		jsonResponse(w, http.StatusOK, a.mcpServersView())
		return
	}
	if r.Method != http.MethodPost {
		jsonError(w, http.StatusMethodNotAllowed, "Method not allowed.")
		return
	}
	switch r.URL.Path {
	case mcpServerSaveEndpoint:
		a.saveMCPServerHTTP(w, r)
	case mcpServerDeleteEndpoint:
		a.deleteMCPServerHTTP(w, r)
	case mcpLoginEndpoint:
		a.startMCPLogin(w, r)
	case mcpLoginCancelEndpoint:
		a.cancelMCPLoginHTTP(w, r)
	case mcpLogoutEndpoint:
		a.logoutMCPHTTP(w, r)
	case mcpImportEndpoint:
		a.importMCPServersHTTP(w, r)
	default:
		http.NotFound(w, r)
	}
}

type mcpServerInput struct {
	ID           string   `json:"id"`
	Name         string   `json:"name"`
	URL          string   `json:"url"`
	Enabled      *bool    `json:"enabled,omitempty"`
	Auth         string   `json:"auth"`
	Scopes       []string `json:"scopes,omitempty"`
	ClientID     string   `json:"clientId,omitempty"`
	ClientSecret string   `json:"clientSecret,omitempty"`
	Token        string   `json:"token,omitempty"`
	// Preset adds a well-known server from mcpPresets; see applyMCPPreset.
	Preset string `json:"preset,omitempty"`
}

// mcpServerIDFrom derives a stable ID from a name or host, e.g. "Atlassian" or
// mcp.atlassian.com -> "atlassian".
func mcpServerIDFrom(name string, u *url.URL, taken func(string) bool) string {
	source := strings.ToLower(strings.TrimSpace(name))
	if source == "" && u != nil {
		parts := strings.Split(u.Hostname(), ".")
		source = parts[0]
		if (source == "mcp" || source == "api" || source == "www") && len(parts) > 2 {
			source = parts[1]
		}
	}
	var b strings.Builder
	for _, r := range source {
		switch {
		case r >= 'a' && r <= 'z', r >= '0' && r <= '9':
			b.WriteRune(r)
		case r == '-' || r == '_' || r == ' ' || r == '.':
			if b.Len() > 0 && !strings.HasSuffix(b.String(), "-") {
				b.WriteByte('-')
			}
		}
	}
	base := strings.Trim(b.String(), "-")
	if len(base) > 32 {
		base = strings.Trim(base[:32], "-")
	}
	if base == "" || base == "images" {
		base = "server"
	}
	id := base
	for i := 2; taken(id); i++ {
		id = base + "-" + strconv.Itoa(i)
	}
	return id
}

func (a *app) saveMCPServerHTTP(w http.ResponseWriter, r *http.Request) {
	var input mcpServerInput
	if !decodeBody(w, r, &input) {
		return
	}
	saved, err := a.saveMCPServer(input)
	if err != nil && saved == "" {
		jsonError(w, http.StatusBadRequest, err.Error())
		return
	}
	view := a.mcpServersView()
	view["saved"] = saved
	if err != nil {
		view["warning"] = err.Error()
	}
	jsonResponse(w, http.StatusOK, view)
}

// A nonempty ID means the settings were committed, even if a later profile sync produced a warning.
func (a *app) saveMCPServer(input mcpServerInput) (string, error) {
	if err := applyMCPPreset(&input); err != nil {
		return "", err
	}
	u, err := normalizeMCPServerURL(input.URL)
	if err != nil {
		return "", err
	}
	if input.Auth == "" {
		input.Auth = mcpAuthOAuth
	}
	if input.Auth != mcpAuthOAuth {
		input.Scopes, input.ClientID, input.ClientSecret = nil, "", ""
	}
	if strings.ContainsAny(input.Token, "\x00\r\n") || len(input.Token) > 8192 || strings.ContainsAny(input.ClientSecret, "\x00\r\n") || len(input.ClientSecret) > 2048 {
		return "", errors.New("Invalid MCP secret.")
	}
	a.mu.Lock()
	defer a.mu.Unlock()
	if a.config.LocalKey != "" && (secureEqual(input.Token, a.config.LocalKey) || secureEqual(input.ClientSecret, a.config.LocalKey)) {
		return "", errors.New("Use the remote server's credential. The Kilo Proxy local key cannot be shared with a remote server.")
	}
	if mcpLoopbackHost(u.Hostname()) && u.Port() == strconv.Itoa(a.config.Port) {
		return "", errors.New("Choose a remote MCP server or a different local port.")
	}
	list := slices.Clone(a.config.MCPServers)
	index := -1
	if input.ID != "" {
		index = slices.IndexFunc(list, func(s mcpServerSettings) bool { return s.ID == input.ID })
		if index < 0 {
			return "", errors.New("Unknown MCP server.")
		}
	}
	var server mcpServerSettings
	if index >= 0 {
		server = list[index]
	} else {
		if len(list) >= mcpGatewayMaxServers {
			return "", errors.New("Too many MCP servers.")
		}
		if input.Preset != "" && !slices.ContainsFunc(availableMCPPresets(list), func(p mcpPreset) bool { return p.ID == input.Preset }) {
			return "", errors.New(input.Name + " is already in your MCP servers.")
		}
		server = mcpServerSettings{
			ID: mcpServerIDFrom(input.Name, u, func(id string) bool {
				return slices.ContainsFunc(list, func(s mcpServerSettings) bool { return mcpGatewayEntryName(s.ID) == mcpGatewayEntryName(id) })
			}),
			Enabled:  true,
			VaultRef: randomKey(""),
		}
	}
	previous := server
	server.Name = strings.TrimSpace(input.Name)
	server.URL, server.Auth, server.Scopes, server.ClientID = u.String(), input.Auth, input.Scopes, strings.TrimSpace(input.ClientID)
	if input.Enabled != nil {
		server.Enabled = *input.Enabled
	}
	if err := validateMCPServerSettings(server); err != nil {
		return "", err
	}
	profile := a.config.VaultID
	sameClient := previous.URL == server.URL && previous.Auth == server.Auth && previous.ClientID == server.ClientID
	replace := !sameClient || !slices.Equal(previous.Scopes, server.Scopes) ||
		server.Auth == mcpAuthToken && input.Token != "" ||
		server.Auth == mcpAuthOAuth && input.ClientSecret != ""
	// Stage edits under a fresh reference. Never put a new server's token
	// at the old address, even briefly or if writing settings fails.
	var staged bool
	if replace {
		if index >= 0 {
			server.VaultRef = randomKey("")
		}
		var secret mcpServerSecret
		switch server.Auth {
		case mcpAuthToken:
			secret.Token = input.Token
		case mcpAuthOAuth:
			secret.ClientSecret = input.ClientSecret
			if sameClient && secret.ClientSecret == "" {
				if old := a.loadMCPSecret(profile, previous); old != nil {
					secret.ClientSecret = old.ClientSecret
				}
			}
		}
		if secret != (mcpServerSecret{}) {
			if err := a.saveMCPSecret(profile, server, secret); err != nil {
				return "", err
			}
			staged = true
		}
	}
	if index >= 0 {
		list[index] = server
	} else {
		list = append(list, server)
	}
	persisted, err := a.commitMCPServersLocked(list)
	if !persisted {
		if staged {
			if cleanup := a.deleteMCPSecret(profile, server); cleanup != nil {
				err = errors.Join(err, errors.New("Could not remove the unused credential from the credential store."))
			}
		}
		return "", err
	}
	if index >= 0 && replace {
		a.cancelMCPLoginLocked(previous.ID)
		if cleanup := a.deleteMCPSecret(profile, previous); cleanup != nil {
			err = errors.Join(err, errors.New("The old MCP credential could not be removed from the credential store."))
		}
	}
	if err != nil {
		a.setMCPError(server.ID, err.Error())
	} else {
		a.setMCPError(server.ID, "")
	}
	return server.ID, err
}

// commitMCPServersLocked persists the list and rewrites the gateway entries of
// harness profiles that already exist. Caller holds a.mu.
// The returned flag reports whether settings.json was written: a later error
// only means that some prepared profile still needs to be prepared again.
func (a *app) commitMCPServersLocked(list []mcpServerSettings) (bool, error) {
	if err := validateMCPServerList(list); err != nil {
		return false, err
	}
	next := a.config
	next.MCPServers = list
	if err := writeSettings(a.dir, next); err != nil {
		return false, errors.New("Could not save the MCP settings.")
	}
	a.config = next
	if err := a.syncMCPGatewayProfilesLocked(); err != nil {
		return true, errors.New("MCP settings were saved, but some prepared agents could not be updated: " + err.Error() + " Prepare those agents again.")
	}
	return true, nil
}

func (a *app) deleteMCPServerHTTP(w http.ResponseWriter, r *http.Request) {
	var input struct {
		ID string `json:"id"`
	}
	if !decodeBody(w, r, &input) {
		return
	}
	a.mu.Lock()
	list := slices.Clone(a.config.MCPServers)
	index := slices.IndexFunc(list, func(s mcpServerSettings) bool { return s.ID == input.ID })
	if index < 0 {
		a.mu.Unlock()
		jsonError(w, http.StatusNotFound, "Unknown MCP server.")
		return
	}
	removed, profile := list[index], a.config.VaultID
	list = slices.Delete(list, index, index+1)
	persisted, err := a.commitMCPServersLocked(list)
	if persisted {
		a.cancelMCPLoginLocked(removed.ID)
		a.setMCPError(removed.ID, "")
	}
	a.mu.Unlock()
	if !persisted {
		jsonError(w, http.StatusInternalServerError, err.Error())
		return
	}
	if cleanup := a.deleteMCPSecret(profile, removed); cleanup != nil {
		err = errors.Join(err, errors.New("Server removed. Its credential could not be deleted from the credential store."))
	}
	view := a.mcpServersView()
	if err != nil {
		view["warning"] = err.Error()
	}
	jsonResponse(w, http.StatusOK, view)
}

func (a *app) logoutMCPHTTP(w http.ResponseWriter, r *http.Request) {
	var input struct {
		ID string `json:"id"`
	}
	if !decodeBody(w, r, &input) {
		return
	}
	a.mu.Lock()
	server, ok := a.mcpServerLocked(input.ID)
	if !ok {
		a.mu.Unlock()
		jsonError(w, http.StatusNotFound, "Unknown MCP server.")
		return
	}
	if server.Auth != mcpAuthOAuth {
		a.mu.Unlock()
		jsonError(w, http.StatusBadRequest, "This server does not use OAuth.")
		return
	}
	a.cancelMCPLoginLocked(server.ID)
	profile := a.config.VaultID
	var err error
	if current := a.loadMCPSecret(profile, server); current != nil && current.ClientSecret != "" {
		err = a.saveMCPSecret(profile, server, mcpServerSecret{ClientSecret: current.ClientSecret})
	} else {
		err = a.deleteMCPSecret(profile, server)
	}
	if err == nil {
		a.setMCPError(server.ID, "")
	}
	a.mu.Unlock()
	if err != nil {
		jsonError(w, http.StatusInternalServerError, "Could not remove the MCP session from the credential store.")
		return
	}
	jsonResponse(w, http.StatusOK, a.mcpServersView())
}

// importMCPServersHTTP copies the remote servers of the regular Codex home
// (~/.codex/config.toml) into the gateway. Local (stdio) servers stay where
// they are: they run on this computer and need no shared credentials.
func (a *app) importMCPServersHTTP(w http.ResponseWriter, r *http.Request) {
	var input struct{}
	if !decodeBody(w, r, &input) {
		return
	}
	home, err := os.UserHomeDir()
	if err != nil {
		jsonError(w, http.StatusInternalServerError, "Cannot locate the home directory.")
		return
	}
	path := filepath.Join(home, ".codex", "config.toml")
	if codexHome := os.Getenv("CODEX_HOME"); filepath.IsAbs(codexHome) {
		path = filepath.Join(codexHome, "config.toml")
	}
	data, err := readCatalogFile(path)
	if err != nil {
		jsonError(w, http.StatusNotFound, "No Codex configuration was found to import.")
		return
	}
	inputs, err := mcpImportCodexServers(data, os.Getenv)
	if err != nil {
		jsonError(w, http.StatusBadRequest, err.Error())
		return
	}
	imported := []string{}
	var warning error
	for _, candidate := range inputs {
		a.mu.Lock()
		exists := slices.ContainsFunc(a.config.MCPServers, func(s mcpServerSettings) bool { return mcpSameServerURL(s.URL, candidate.URL) })
		a.mu.Unlock()
		if exists {
			continue
		}
		id, err := a.saveMCPServer(candidate)
		if err != nil && id == "" {
			jsonError(w, http.StatusBadRequest, candidate.Name+": "+err.Error())
			return
		}
		warning = errors.Join(warning, err)
		imported = append(imported, id)
	}
	view := a.mcpServersView()
	view["imported"] = imported
	if warning != nil {
		view["warning"] = warning.Error()
	}
	jsonResponse(w, http.StatusOK, view)
}

// mcpImportCodexServers lists the remote servers of a Codex config.toml.
func mcpImportCodexServers(data []byte, getenv func(string) string) ([]mcpServerInput, error) {
	var config struct {
		Servers map[string]map[string]any `toml:"mcp_servers"`
	}
	if err := toml.Unmarshal(data, &config); err != nil {
		return nil, errors.New("The Codex configuration is not valid TOML.")
	}
	names := make([]string, 0, len(config.Servers))
	for name := range config.Servers {
		names = append(names, name)
	}
	slices.Sort(names)
	var result []mcpServerInput
	for _, name := range names {
		server := config.Servers[name]
		address, _ := server["url"].(string)
		if address == "" || strings.HasPrefix(name, mcpGatewayEntryPrefix) || server["command"] != nil {
			continue
		}
		normalized, err := normalizeMCPServerURL(address)
		if err != nil {
			continue
		}
		if _, managed := managedMCPGatewayURL(normalized.String()); managed {
			continue
		}
		candidate := mcpServerInput{Name: name, URL: normalized.String(), Auth: mcpAuthOAuth}
		if enabled, ok := server["enabled"].(bool); ok {
			candidate.Enabled = &enabled
		}
		if token, _ := server["bearer_token"].(string); token != "" {
			candidate.Auth, candidate.Token = mcpAuthToken, token
		} else if variable, _ := server["bearer_token_env_var"].(string); variable != "" {
			if strings.EqualFold(variable, "KILO_LOCAL_API_KEY") {
				continue
			}
			candidate.Auth, candidate.Token = mcpAuthToken, getenv(variable)
		}
		if scopes, ok := server["scopes"].([]any); ok {
			for _, scope := range scopes {
				if value, ok := scope.(string); ok {
					candidate.Scopes = append(candidate.Scopes, value)
				}
			}
		}
		if oauth, ok := server["oauth"].(map[string]any); ok {
			candidate.ClientID, _ = oauth["client_id"].(string)
			candidate.ClientSecret, _ = oauth["client_secret"].(string)
		}
		result = append(result, candidate)
	}
	return result, nil
}
