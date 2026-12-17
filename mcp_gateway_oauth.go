package main

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"slices"
	"strings"
	"sync/atomic"
	"time"
)

// OAuth for remote MCP servers, following the MCP authorization spec:
// protected resource metadata (RFC 9728), authorization server metadata
// (RFC 8414 / OpenID discovery), dynamic client registration (RFC 7591),
// PKCE (RFC 7636) and resource indicators (RFC 8707).

const (
	mcpOAuthRequestTimeout = 20 * time.Second
	mcpLoginLifetime       = 5 * time.Minute
	mcpResponseLimit       = 256 << 10
)

var (
	errMCPOAuthDiscover = errors.New("Could not discover how to sign in to this MCP server. Check its URL.")
	errMCPOAuthRegister = errors.New("The MCP server did not register Kilo Proxy. Enter a pre-registered OAuth client ID.")
	errMCPOAuthExchange = errors.New("Could not finish signing in to the MCP server. Try again.")
	errMCPOAuthExpired  = errors.New("The MCP session expired. Reconnect it in Kilo Proxy settings.")
)

type mcpOAuthCredential struct {
	ClientID     string    `json:"clientId"`
	ClientSecret string    `json:"clientSecret,omitempty"`
	AuthMethod   string    `json:"authMethod,omitempty"`
	TokenURL     string    `json:"tokenURL"`
	Resource     string    `json:"resource,omitempty"`
	Access       string    `json:"access"`
	Refresh      string    `json:"refresh,omitempty"`
	ExpiresAt    time.Time `json:"expiresAt,omitzero"`
}

type mcpOAuthMetadata struct {
	Issuer           string   `json:"issuer"`
	AuthorizationURL string   `json:"authorization_endpoint"`
	TokenURL         string   `json:"token_endpoint"`
	RegistrationURL  string   `json:"registration_endpoint"`
	ChallengeMethods []string `json:"code_challenge_methods_supported"`
	TokenAuthMethods []string `json:"token_endpoint_auth_methods_supported"`
	ScopesSupported  []string `json:"scopes_supported"`
	// Not part of the server document: the resource and scopes to request.
	Resource string   `json:"-"`
	Scopes   []string `json:"-"`
}

type mcpLoginView struct {
	ServerID string `json:"serverId,omitempty"`
	Status   string `json:"status"`
	Error    string `json:"error,omitempty"`
}

type mcpLoginAttempt struct {
	ctx             context.Context
	cancel          context.CancelFunc
	server          mcpServerSettings
	profile         string
	listener        net.Listener
	callback        string
	state, verifier string
	metadata        mcpOAuthMetadata
	clientID        string
	clientSecret    string
	authMethod      string
	handled         atomic.Bool
}

type mcpRefreshFlight struct {
	done chan struct{}
	err  error
}

// validMCPOAuthEndpoint accepts HTTPS endpoints, or HTTP on loopback when the
// MCP server itself is local (development servers).
func validMCPOAuthEndpoint(raw string, allowLoopbackHTTP bool) (*url.URL, error) {
	if raw == "" || len(raw) > 2048 || strings.Contains(raw, "#") {
		return nil, errMCPOAuthDiscover
	}
	u, err := url.Parse(raw)
	if err != nil || u.Opaque != "" || u.User != nil || u.Host == "" {
		return nil, errMCPOAuthDiscover
	}
	if u.Scheme == "https" || u.Scheme == "http" && allowLoopbackHTTP && mcpLoopbackHost(u.Hostname()) {
		return u, nil
	}
	return nil, errMCPOAuthDiscover
}

// mcpHTTPClient never follows redirects, so credentials only reach the
// configured server. Tool calls may legitimately take minutes before the
// server answers, so the shared response-header timeout does not apply.
func (a *app) mcpHTTPClient() *http.Client {
	a.mcp.transportOnce.Do(func() {
		a.mcp.transport = a.transport
		if base, ok := a.transport.(*http.Transport); ok {
			clone := base.Clone()
			clone.ResponseHeaderTimeout = 0
			a.mcp.transport = clone
		}
	})
	return &http.Client{Transport: a.mcp.transport, CheckRedirect: func(*http.Request, []*http.Request) error {
		return http.ErrUseLastResponse
	}}
}

// mcpOAuthJSON performs one bounded OAuth/discovery request.
func (a *app) mcpOAuthJSON(ctx context.Context, method, target string, header http.Header, payload []byte, into any) (int, error) {
	ctx, cancel := context.WithTimeout(ctx, mcpOAuthRequestTimeout)
	defer cancel()
	request, err := http.NewRequestWithContext(ctx, method, target, bytes.NewReader(payload))
	if err != nil {
		return 0, err
	}
	for name, values := range header {
		request.Header[name] = values
	}
	request.Header.Set("Accept", "application/json")
	request.Header.Set("User-Agent", "Kilo-Local/"+version)
	response, err := a.mcpHTTPClient().Do(request)
	if err != nil {
		return 0, err
	}
	defer response.Body.Close()
	data, err := io.ReadAll(io.LimitReader(response.Body, mcpResponseLimit+1))
	if err != nil || len(data) > mcpResponseLimit {
		return response.StatusCode, errors.New("Invalid OAuth response")
	}
	if response.StatusCode < 200 || response.StatusCode >= 300 {
		return response.StatusCode, fmt.Errorf("OAuth HTTP %d", response.StatusCode)
	}
	if into == nil {
		return response.StatusCode, nil
	}
	return response.StatusCode, json.Unmarshal(data, into)
}

// parseMCPAuthenticateParam extracts one auth-param from a WWW-Authenticate value.
func parseMCPAuthenticateParam(header, name string) string {
	lower := strings.ToLower(header)
	key := strings.ToLower(name) + "="
	for start := 0; ; {
		i := strings.Index(lower[start:], key)
		if i < 0 {
			return ""
		}
		i += start
		if i > 0 && lower[i-1] != ' ' && lower[i-1] != ',' {
			start = i + len(key)
			continue
		}
		value := header[i+len(key):]
		if strings.HasPrefix(value, `"`) {
			if end := strings.Index(value[1:], `"`); end >= 0 {
				return value[1 : 1+end]
			}
			return ""
		}
		if end := strings.IndexAny(value, ", "); end >= 0 {
			return value[:end]
		}
		return value
	}
}

func mcpWellKnown(base *url.URL, suffix string) string {
	u := url.URL{Scheme: base.Scheme, Host: base.Host, Path: "/.well-known/" + suffix + strings.TrimRight(base.Path, "/")}
	return u.String()
}

// discoverMCPOAuth finds the authorization server and endpoints for a server.
func (a *app) discoverMCPOAuth(ctx context.Context, server mcpServerSettings) (mcpOAuthMetadata, error) {
	resource, err := normalizeMCPServerURL(server.URL)
	if err != nil {
		return mcpOAuthMetadata{}, err
	}
	local := resource.Scheme == "http"
	// An unauthenticated initialize returns 401 with the metadata location.
	probe, _ := json.Marshal(map[string]any{"jsonrpc": "2.0", "id": 0, "method": "initialize", "params": map[string]any{
		"protocolVersion": "2025-06-18", "capabilities": map[string]any{}, "clientInfo": map[string]string{"name": "Kilo Proxy", "version": version},
	}})
	var challenge string
	if request, err := http.NewRequestWithContext(ctx, http.MethodPost, resource.String(), bytes.NewReader(probe)); err == nil {
		request.Header.Set("Content-Type", "application/json")
		request.Header.Set("Accept", "application/json, text/event-stream")
		request.Header.Set("User-Agent", "Kilo-Local/"+version)
		probeCtx, cancel := context.WithTimeout(ctx, mcpOAuthRequestTimeout)
		if response, err := a.mcpHTTPClient().Do(request.WithContext(probeCtx)); err == nil {
			challenge = response.Header.Get("WWW-Authenticate")
			_ = response.Body.Close()
		}
		cancel()
	}
	var protected struct {
		Resource             string   `json:"resource"`
		AuthorizationServers []string `json:"authorization_servers"`
		ScopesSupported      []string `json:"scopes_supported"`
	}
	candidates := []string{}
	if location := parseMCPAuthenticateParam(challenge, "resource_metadata"); location != "" {
		if u, err := validMCPOAuthEndpoint(location, local); err == nil {
			candidates = append(candidates, u.String())
		}
	}
	candidates = append(candidates, mcpWellKnown(resource, "oauth-protected-resource"))
	if strings.Trim(resource.Path, "/") != "" {
		root := *resource
		root.Path = ""
		candidates = append(candidates, mcpWellKnown(&root, "oauth-protected-resource"))
	}
	for _, candidate := range candidates {
		if _, err := a.mcpOAuthJSON(ctx, http.MethodGet, candidate, nil, nil, &protected); err == nil && len(protected.AuthorizationServers) > 0 {
			break
		}
		protected.AuthorizationServers = nil
	}
	issuer := &url.URL{Scheme: resource.Scheme, Host: resource.Host}
	metadata := mcpOAuthMetadata{Resource: resource.String()}
	if len(protected.AuthorizationServers) > 0 {
		if issuer, err = validMCPOAuthEndpoint(protected.AuthorizationServers[0], local); err != nil {
			return mcpOAuthMetadata{}, err
		}
		if protected.Resource != "" {
			if u, err := validMCPOAuthEndpoint(protected.Resource, local); err == nil && u.Host == resource.Host {
				metadata.Resource = u.String()
			}
		}
	}
	documents := []string{mcpWellKnown(issuer, "oauth-authorization-server"), mcpWellKnown(issuer, "openid-configuration")}
	if path := strings.TrimRight(issuer.Path, "/"); path != "" {
		documents = append(documents, issuer.Scheme+"://"+issuer.Host+path+"/.well-known/openid-configuration")
	}
	found := false
	for _, document := range documents {
		var candidate mcpOAuthMetadata
		if _, err := a.mcpOAuthJSON(ctx, http.MethodGet, document, nil, nil, &candidate); err == nil && candidate.AuthorizationURL != "" && candidate.TokenURL != "" {
			candidate.Resource = metadata.Resource
			metadata, found = candidate, true
			break
		}
	}
	if !found {
		// Servers predating the 2025-06-18 revision use default endpoints on the
		// server origin.
		base := issuer.Scheme + "://" + issuer.Host
		metadata.AuthorizationURL, metadata.TokenURL, metadata.RegistrationURL = base+"/authorize", base+"/token", base+"/register"
	}
	if len(metadata.ChallengeMethods) > 0 && !slices.Contains(metadata.ChallengeMethods, "S256") {
		return mcpOAuthMetadata{}, errors.New("This MCP server does not support PKCE (S256); Kilo Proxy cannot sign in safely.")
	}
	for _, endpoint := range []string{metadata.AuthorizationURL, metadata.TokenURL} {
		if _, err := validMCPOAuthEndpoint(endpoint, local); err != nil {
			return mcpOAuthMetadata{}, err
		}
	}
	if metadata.RegistrationURL != "" {
		if _, err := validMCPOAuthEndpoint(metadata.RegistrationURL, local); err != nil {
			metadata.RegistrationURL = ""
		}
	}
	switch {
	case len(server.Scopes) > 0:
		metadata.Scopes = server.Scopes
	case parseMCPAuthenticateParam(challenge, "scope") != "":
		metadata.Scopes = strings.Fields(parseMCPAuthenticateParam(challenge, "scope"))
	case len(protected.ScopesSupported) > 0:
		metadata.Scopes = protected.ScopesSupported
	}
	return metadata, nil
}

func (a *app) registerMCPOAuth(ctx context.Context, metadata mcpOAuthMetadata, callback string) (id, secret, method string, err error) {
	if metadata.RegistrationURL == "" {
		return "", "", "", errMCPOAuthRegister
	}
	method = "none"
	if len(metadata.TokenAuthMethods) > 0 && !slices.Contains(metadata.TokenAuthMethods, "none") {
		method = "client_secret_post"
		if !slices.Contains(metadata.TokenAuthMethods, method) {
			method = "client_secret_basic"
		}
	}
	request := map[string]any{
		"client_name": "Kilo Proxy", "redirect_uris": []string{callback}, "token_endpoint_auth_method": method,
		"grant_types": []string{"authorization_code", "refresh_token"}, "response_types": []string{"code"},
	}
	if len(metadata.Scopes) > 0 {
		request["scope"] = strings.Join(metadata.Scopes, " ")
	}
	body, _ := json.Marshal(request)
	var result struct {
		ClientID     string `json:"client_id"`
		ClientSecret string `json:"client_secret"`
		AuthMethod   string `json:"token_endpoint_auth_method"`
	}
	header := http.Header{"Content-Type": {"application/json"}}
	if _, err := a.mcpOAuthJSON(ctx, http.MethodPost, metadata.RegistrationURL, header, body, &result); err != nil || result.ClientID == "" || len(result.ClientID) > 1024 {
		return "", "", "", errMCPOAuthRegister
	}
	if result.AuthMethod != "" {
		method = result.AuthMethod
	}
	if result.ClientSecret == "" {
		method = "none"
	}
	return result.ClientID, result.ClientSecret, method, nil
}

// exchangeMCPOAuth calls the token endpoint and returns the updated credential.
func (a *app) exchangeMCPOAuth(ctx context.Context, credential mcpOAuthCredential, fields url.Values) (mcpOAuthCredential, error) {
	header := http.Header{"Content-Type": {"application/x-www-form-urlencoded"}}
	if credential.ClientSecret != "" && credential.AuthMethod == "client_secret_basic" {
		header.Set("Authorization", "Basic "+base64.StdEncoding.EncodeToString([]byte(url.QueryEscape(credential.ClientID)+":"+url.QueryEscape(credential.ClientSecret))))
	} else {
		fields.Set("client_id", credential.ClientID)
		if credential.ClientSecret != "" {
			fields.Set("client_secret", credential.ClientSecret)
		}
	}
	if credential.Resource != "" {
		fields.Set("resource", credential.Resource)
	}
	var tokens struct {
		Access    string `json:"access_token"`
		Refresh   string `json:"refresh_token"`
		Type      string `json:"token_type"`
		ExpiresIn int64  `json:"expires_in"`
	}
	if _, err := a.mcpOAuthJSON(ctx, http.MethodPost, credential.TokenURL, header, []byte(fields.Encode()), &tokens); err != nil {
		return mcpOAuthCredential{}, err
	}
	if tokens.Access == "" || len(tokens.Access) > 16<<10 || len(tokens.Refresh) > 16<<10 || strings.ContainsAny(tokens.Access+tokens.Refresh, "\x00\r\n ") ||
		tokens.Type != "" && !strings.EqualFold(tokens.Type, "Bearer") || tokens.ExpiresIn < 0 || tokens.ExpiresIn > int64((10*365*24*time.Hour)/time.Second) {
		return mcpOAuthCredential{}, errors.New("Invalid MCP token response")
	}
	credential.Access = tokens.Access
	// Servers may keep the refresh token unchanged and omit it on refresh.
	if tokens.Refresh != "" {
		credential.Refresh = tokens.Refresh
	}
	credential.ExpiresAt = time.Time{}
	if tokens.ExpiresIn > 0 {
		credential.ExpiresAt = time.Now().UTC().Add(time.Duration(tokens.ExpiresIn) * time.Second)
	}
	return credential, nil
}

// ---- Browser sign-in ----------------------------------------------------------

func (a *app) mcpLoginViewSnapshot() mcpLoginView {
	a.mcp.mu.Lock()
	defer a.mcp.mu.Unlock()
	if a.mcp.loginView.Status == "" {
		return mcpLoginView{Status: "idle"}
	}
	return a.mcp.loginView
}

func (a *app) finishMCPLogin(flow *mcpLoginAttempt, status, message string) {
	a.mcp.mu.Lock()
	if a.mcp.login == flow {
		a.mcp.login = nil
		a.mcp.loginView = mcpLoginView{ServerID: flow.server.ID, Status: status, Error: message}
	}
	a.mcp.mu.Unlock()
	flow.cancel()
}

func (a *app) startMCPLogin(w http.ResponseWriter, r *http.Request) {
	var input struct {
		ID string `json:"id"`
	}
	if !decodeBody(w, r, &input) {
		return
	}
	a.mu.Lock()
	server, ok := a.mcpServerLocked(input.ID)
	profile := a.config.VaultID
	a.mu.Unlock()
	if !ok {
		jsonError(w, http.StatusNotFound, "Unknown MCP server.")
		return
	}
	if server.Auth != mcpAuthOAuth {
		jsonError(w, http.StatusBadRequest, "This MCP server does not use OAuth sign-in.")
		return
	}
	if a.vault == nil {
		jsonError(w, http.StatusNotImplemented, "MCP sign-in needs a credential store.")
		return
	}
	state, stateErr := liteLLMRandomOAuthValue()
	verifier, verifierErr := liteLLMRandomOAuthValue()
	if stateErr != nil || verifierErr != nil {
		jsonError(w, http.StatusInternalServerError, "Could not prepare MCP sign-in.")
		return
	}
	listener, err := net.Listen("tcp4", "127.0.0.1:0")
	if err != nil {
		jsonError(w, http.StatusInternalServerError, "Could not open the local MCP sign-in callback.")
		return
	}
	ctx, cancel := context.WithTimeout(context.Background(), mcpLoginLifetime)
	flow := &mcpLoginAttempt{
		ctx: ctx, cancel: cancel, server: server, profile: profile, listener: listener,
		callback: "http://" + listener.Addr().String() + "/callback", state: state, verifier: verifier,
	}
	a.mcp.mu.Lock()
	if previous := a.mcp.login; previous != nil {
		// A newer request replaces an abandoned sign-in.
		previous.cancel()
	}
	a.mcp.login = flow
	a.mcp.loginView = mcpLoginView{ServerID: server.ID, Status: "pending"}
	a.mcp.mu.Unlock()

	server2 := &http.Server{
		ReadHeaderTimeout: 5 * time.Second, ReadTimeout: 8 * time.Second, IdleTimeout: 5 * time.Second, MaxHeaderBytes: 8 << 10,
		Handler: http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { a.mcpOAuthCallback(flow, w, r) }),
	}
	go func() {
		select {
		case <-a.quit:
			a.finishMCPLogin(flow, "idle", "")
		case <-ctx.Done():
			a.finishMCPLogin(flow, "error", "MCP sign-in expired. Try again.")
		}
		_ = listener.Close()
		closeCtx, closeCancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer closeCancel()
		if err := server2.Shutdown(closeCtx); err != nil {
			_ = server2.Close()
		}
	}()

	preparing, stopPreparing := context.WithCancel(ctx)
	defer stopPreparing()
	stopOnRequest := context.AfterFunc(r.Context(), stopPreparing)
	defer stopOnRequest()
	flow.metadata, err = a.discoverMCPOAuth(preparing, server)
	if err == nil {
		if server.ClientID != "" {
			flow.clientID, flow.authMethod = server.ClientID, "none"
			if secret := a.loadMCPSecret(profile, server); secret != nil && secret.ClientSecret != "" {
				flow.clientSecret, flow.authMethod = secret.ClientSecret, "client_secret_post"
				if len(flow.metadata.TokenAuthMethods) > 0 && !slices.Contains(flow.metadata.TokenAuthMethods, "client_secret_post") && slices.Contains(flow.metadata.TokenAuthMethods, "client_secret_basic") {
					flow.authMethod = "client_secret_basic"
				}
			}
		} else {
			flow.clientID, flow.clientSecret, flow.authMethod, err = a.registerMCPOAuth(preparing, flow.metadata, flow.callback)
		}
	}
	if err == nil && preparing.Err() != nil {
		err = errMCPOAuthDiscover
	}
	if err != nil {
		a.finishMCPLogin(flow, "error", err.Error())
		jsonError(w, http.StatusUnprocessableEntity, err.Error())
		return
	}
	authorization, _ := url.Parse(flow.metadata.AuthorizationURL)
	challenge := sha256.Sum256([]byte(flow.verifier))
	query := authorization.Query()
	for name, value := range map[string]string{
		"response_type": "code", "client_id": flow.clientID, "redirect_uri": flow.callback, "state": flow.state,
		"code_challenge": base64.RawURLEncoding.EncodeToString(challenge[:]), "code_challenge_method": "S256",
	} {
		query.Set(name, value)
	}
	if flow.metadata.Resource != "" {
		query.Set("resource", flow.metadata.Resource)
	}
	if len(flow.metadata.Scopes) > 0 {
		query.Set("scope", strings.Join(flow.metadata.Scopes, " "))
	}
	authorization.RawQuery = query.Encode()

	a.mcp.mu.Lock()
	if a.mcp.login != flow || ctx.Err() != nil {
		a.mcp.mu.Unlock()
		jsonError(w, http.StatusConflict, "MCP sign-in is no longer pending.")
		return
	}
	go func() { _ = server2.Serve(listener) }()
	a.mcp.mu.Unlock()
	view := a.mcpServersView()
	view["authorizationURL"] = authorization.String()
	jsonResponse(w, http.StatusOK, view)
}

func (a *app) mcpOAuthCallback(flow *mcpLoginAttempt, w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Cache-Control", "no-store")
	w.Header().Set("Referrer-Policy", "no-referrer")
	w.Header().Set("X-Content-Type-Options", "nosniff")
	w.Header().Set("Content-Security-Policy", "default-src 'none'; frame-ancestors 'none'")
	if r.Method != http.MethodGet || r.URL.Path != "/callback" || r.URL.RawPath != "" || r.Host != flow.listener.Addr().String() {
		http.NotFound(w, r)
		return
	}
	query, err := url.ParseQuery(r.URL.RawQuery)
	state, code, denied := query["state"], query["code"], query["error"]
	if err != nil || len(state) != 1 || !secureEqual(state[0], flow.state) ||
		!(len(code) == 1 && code[0] != "" && len(code[0]) <= 4096 && len(denied) == 0 ||
			len(code) == 0 && len(denied) == 1 && denied[0] != "") {
		http.Error(w, "Invalid MCP sign-in callback.", http.StatusBadRequest)
		return
	}
	if !flow.handled.CompareAndSwap(false, true) || flow.ctx.Err() != nil {
		http.Error(w, "This MCP sign-in is no longer pending.", http.StatusConflict)
		return
	}
	if len(denied) == 1 {
		const message = "MCP sign-in was denied or cancelled."
		a.finishMCPLogin(flow, "error", message)
		http.Error(w, message, http.StatusBadRequest)
		return
	}
	if err := a.completeMCPLogin(flow, code[0]); err != nil {
		a.finishMCPLogin(flow, "error", err.Error())
		http.Error(w, err.Error(), http.StatusBadRequest)
		return
	}
	a.finishMCPLogin(flow, "success", "")
	w.Header().Set("Content-Type", "text/plain; charset=utf-8")
	_, _ = w.Write([]byte("Signed in to the MCP server. You can close this window and return to Kilo Proxy."))
}

func (a *app) completeMCPLogin(flow *mcpLoginAttempt, code string) error {
	credential, err := a.exchangeMCPOAuth(flow.ctx, mcpOAuthCredential{
		ClientID: flow.clientID, ClientSecret: flow.clientSecret, AuthMethod: flow.authMethod,
		TokenURL: flow.metadata.TokenURL, Resource: flow.metadata.Resource,
	}, url.Values{"grant_type": {"authorization_code"}, "code": {code}, "redirect_uri": {flow.callback}, "code_verifier": {flow.verifier}})
	if err != nil {
		return errMCPOAuthExchange
	}
	a.mu.Lock()
	current, ok := a.mcpServerLocked(flow.server.ID)
	profile := a.config.VaultID
	a.mu.Unlock()
	// The server must not have been replaced while the browser was open.
	if !ok || current.VaultRef != flow.server.VaultRef || current.URL != flow.server.URL || profile != flow.profile {
		return errMCPOAuthExchange
	}
	secret := mcpServerSecret{}
	if stored := a.loadMCPSecret(profile, current); stored != nil {
		secret = *stored
	}
	secret.OAuth = &credential
	if err := a.saveMCPSecret(profile, current, secret); err != nil {
		return err
	}
	a.setMCPError(current.ID, "")
	return nil
}

func (a *app) cancelMCPLoginHTTP(w http.ResponseWriter, r *http.Request) {
	var input struct{}
	if !decodeBody(w, r, &input) {
		return
	}
	a.mcp.mu.Lock()
	if flow := a.mcp.login; flow != nil {
		a.mcp.login = nil
		a.mcp.loginView = mcpLoginView{Status: "idle"}
		flow.cancel()
	}
	a.mcp.mu.Unlock()
	jsonResponse(w, http.StatusOK, a.mcpServersView())
}

// ---- Token access -------------------------------------------------------------

// mcpUpstreamToken returns the bearer token for a server, refreshing an OAuth
// session at most once at a time per server. With force, a token equal to
// stale is treated as rejected and refreshed even if it has not expired.
func (a *app) mcpUpstreamToken(ctx context.Context, server mcpServerSettings, profile string, force bool, stale string) (string, error) {
	switch server.Auth {
	case mcpAuthNone:
		return "", nil
	case mcpAuthToken:
		secret := a.loadMCPSecret(profile, server)
		if secret == nil || secret.Token == "" {
			return "", errors.New("Add the access token for this MCP server in Kilo Proxy settings.")
		}
		return secret.Token, nil
	}
	for {
		secret := a.loadMCPSecret(profile, server)
		if secret == nil || secret.OAuth == nil || secret.OAuth.Access == "" {
			return "", errors.New("Sign in to this MCP server in Kilo Proxy settings.")
		}
		credential := secret.OAuth
		fresh := credential.ExpiresAt.IsZero() || time.Now().Add(time.Minute).Before(credential.ExpiresAt)
		if fresh && !(force && credential.Access == stale) {
			return credential.Access, nil
		}
		if credential.Refresh == "" {
			return "", errMCPOAuthExpired
		}
		a.mcp.mu.Lock()
		if a.mcp.refreshes == nil {
			a.mcp.refreshes = map[string]*mcpRefreshFlight{}
		}
		flight, running := a.mcp.refreshes[server.VaultRef]
		if !running {
			flight = &mcpRefreshFlight{done: make(chan struct{})}
			a.mcp.refreshes[server.VaultRef] = flight
			go a.runMCPRefresh(server, profile, *secret, flight)
		}
		a.mcp.mu.Unlock()
		select {
		case <-ctx.Done():
			return "", ctx.Err()
		case <-flight.done:
		}
		if flight.err != nil {
			return "", flight.err
		}
		// Use the refreshed credential without forcing another refresh.
		force = false
	}
}

func (a *app) runMCPRefresh(server mcpServerSettings, profile string, secret mcpServerSecret, flight *mcpRefreshFlight) {
	ctx, cancel := context.WithTimeout(context.Background(), 2*mcpOAuthRequestTimeout)
	defer cancel()
	credential, err := a.exchangeMCPOAuth(ctx, *secret.OAuth, url.Values{"grant_type": {"refresh_token"}, "refresh_token": {secret.OAuth.Refresh}})
	if err == nil {
		secret.OAuth = &credential
		err = a.saveMCPSecret(profile, server, secret)
	} else {
		err = errMCPOAuthExpired
	}
	if err != nil {
		a.setMCPError(server.ID, err.Error())
	} else {
		a.setMCPError(server.ID, "")
	}
	a.mcp.mu.Lock()
	flight.err = err
	delete(a.mcp.refreshes, server.VaultRef)
	close(flight.done)
	a.mcp.mu.Unlock()
}
