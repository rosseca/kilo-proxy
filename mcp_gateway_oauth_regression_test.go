package main

import (
	"context"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

// Keep all discovery and token exchanges in memory.
type mcpOAuthTestTransport func(*http.Request) (*http.Response, error)

func (f mcpOAuthTestTransport) RoundTrip(r *http.Request) (*http.Response, error) {
	return f(r)
}

func TestMCPOAuthDiscoveryRootAndOIDCFallback(t *testing.T) {
	a := mcpTestApp(t)
	a.transport = mcpOAuthTestTransport(func(r *http.Request) (*http.Response, error) {
		switch r.URL.String() {
		case "https://service.test/.well-known/oauth-protected-resource/v2/mcp":
			return mcpOAuthReply(`{"resource":"https://service.test/v2/mcp","scopes_supported":["ignored"]}`)
		case "https://service.test/.well-known/oauth-protected-resource":
			return mcpOAuthReply(`{"resource":"https://service.test","authorization_servers":["https://login.test/tenant"]}`)
		case "https://login.test/tenant/.well-known/openid-configuration":
			return mcpOAuthReply(`{"issuer":"https://login.test/tenant","authorization_endpoint":"https://login.test/authorize","token_endpoint":"https://login.test/token","code_challenge_methods_supported":["S256"]}`)
		}
		return nil, errors.New("no metadata")
	})
	got, err := a.discoverMCPOAuth(t.Context(), mcpServerSettings{URL: "https://service.test/v2/mcp"})
	if err != nil || got.Resource != "https://service.test" || got.Issuer != "https://login.test/tenant" || len(got.Scopes) > 0 {
		t.Fatalf("got %+v, %v", got, err)
	}
}

func mcpOAuthReply(body string) (*http.Response, error) {
	return &http.Response{StatusCode: http.StatusOK, Header: http.Header{"Content-Type": {"application/json"}}, Body: io.NopCloser(strings.NewReader(body))}, nil
}

func TestMCPOAuthDiscoveryValidatesMetadata(t *testing.T) {
	for _, tc := range []struct {
		name, resource, issuer, pkce string
		ok                           bool
	}{
		{"valid, separate issuer with path", "https://service.test/v2/mcp", "https://login.test/tenant", `, "code_challenge_methods_supported":["S256"]`, true},
		{"mismatched resource", "https://service.test/other", "https://login.test/tenant", `, "code_challenge_methods_supported":["S256"]`, false},
		{"mismatched issuer", "https://service.test/v2/mcp", "https://login.test/other", `, "code_challenge_methods_supported":["S256"]`, false},
		{"unadvertised PKCE", "https://service.test/v2/mcp", "https://login.test/tenant", "", false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			a := mcpTestApp(t)
			a.transport = mcpOAuthTestTransport(func(r *http.Request) (*http.Response, error) {
				switch r.URL.String() {
				case "https://service.test/.well-known/oauth-protected-resource/v2/mcp":
					return mcpOAuthReply(`{"resource":"` + tc.resource + `","authorization_servers":["https://login.test/tenant"]}`)
				case "https://login.test/.well-known/oauth-authorization-server/tenant":
					return mcpOAuthReply(`{"issuer":"` + tc.issuer + `","authorization_endpoint":"https://login.test/authorize","token_endpoint":"https://login.test/token"` + tc.pkce + `}`)
				}
				return nil, errors.New("no metadata")
			})
			got, err := a.discoverMCPOAuth(t.Context(), mcpServerSettings{URL: "https://service.test/v2/mcp"})
			if (err == nil) != tc.ok || tc.ok && (got.Resource != tc.resource || got.Issuer != tc.issuer) {
				t.Fatalf("got %+v, %v", got, err)
			}
		})
	}
}

func mcpExpiredTestSession(t *testing.T, tr mcpOAuthTestTransport) (*app, mcpServerSettings, string) {
	t.Helper()
	a := mcpTestApp(t)
	a.transport = tr
	server := mcpServerSettings{ID: "test", URL: "https://service.test/mcp", Enabled: true, Auth: mcpAuthOAuth, VaultRef: strings.Repeat("c", 64)}
	a.config.MCPServers = []mcpServerSettings{server}
	old := mcpServerSecret{OAuth: &mcpOAuthCredential{TokenURL: "https://login.test/token", ClientID: "app", Access: "old", Refresh: "one-time", ExpiresAt: time.Now().Add(-time.Hour)}}
	if err := a.saveMCPSecret(a.config.VaultID, server, old); err != nil {
		t.Fatal(err)
	}
	return a, server, a.config.VaultID
}

func TestMCPOAuthRefreshCannotRestoreSignedOutSession(t *testing.T) {
	started, finish := make(chan struct{}), make(chan struct{})
	a, server, profile := mcpExpiredTestSession(t, func(r *http.Request) (*http.Response, error) {
		close(started)
		select {
		case <-finish:
			return mcpOAuthReply(`{"access_token":"rotated","refresh_token":"next","expires_in":3600}`)
		case <-r.Context().Done():
			return nil, r.Context().Err()
		}
	})
	result := make(chan error, 1)
	go func() {
		_, _, err := a.mcpUpstreamToken(t.Context(), server, profile, false, "")
		result <- err
	}()
	select {
	case <-started:
	case err := <-result:
		t.Fatalf("unexpected result before refresh: %v", err)
	}
	loggedOut := adminRequest(a, "mcp/logout", `{"id":"test"}`)
	close(finish)
	if err := <-result; err == nil || loggedOut.Code != http.StatusOK {
		t.Fatalf("refresh completed after logout: err=%v logout=%d", err, loggedOut.Code)
	}
	if got := a.loadMCPSecret(profile, server); got != nil && got.OAuth != nil {
		t.Fatal("credentials were restored after logout")
	}
}

func TestMCPOAuthShortLivedRefreshDoesNotLoop(t *testing.T) {
	var calls atomic.Int32
	a, server, profile := mcpExpiredTestSession(t, func(r *http.Request) (*http.Response, error) {
		if calls.Add(1) > 1 {
			return nil, errors.New("unexpected repeated refresh")
		}
		return mcpOAuthReply(`{"access_token":"rotated","refresh_token":"next","expires_in":30}`)
	})
	for i := range 2 {
		if token, refreshed, err := a.mcpUpstreamToken(t.Context(), server, profile, false, ""); err != nil || token != "rotated" || calls.Load() != 1 || refreshed != (i == 0) {
			t.Fatalf("refresh count=%d, err=%v", calls.Load(), err)
		}
	}
}

func TestMCPGatewayRecordsRotationAndLastUpstreamStatus(t *testing.T) {
	var rotated, rejected bool
	a, server, _ := mcpExpiredTestSession(t, func(r *http.Request) (*http.Response, error) {
		switch r.URL.Path {
		case "/token":
			if rotated {
				return nil, errors.New("refresh failed")
			}
			rotated = true
			return mcpOAuthReply(`{"access_token":"rotated","refresh_token":"next","expires_in":3600}`)
		case "/mcp":
			reply, _ := mcpOAuthReply(`{}`)
			if rejected {
				reply.StatusCode = http.StatusUnauthorized
			}
			return reply, nil
		default:
			return nil, errors.New("unexpected request")
		}
	})
	if w := mcpGatewayCall(a, server.ID, a.config.LocalKey, `{}`); w.Code != http.StatusOK {
		t.Fatal(w.Code)
	}
	rejected = true
	if w := mcpGatewayCall(a, server.ID, a.config.LocalKey, `{}`); w.Code != http.StatusBadGateway {
		t.Fatal(w.Code)
	}
	raw, err := os.ReadFile(filepath.Join(a.dir, mcpGatewayLogName))
	lines := strings.Split(strings.TrimSpace(string(raw)), "\n")
	if err != nil || len(lines) != 2 || !strings.Contains(lines[0], "upstream=200 refreshed=true") || !strings.Contains(lines[1], "upstream=401 refreshed=false") {
		t.Fatalf("unexpected rotation trace: %v %q", err, lines)
	}
}

func TestMCPOAuthLateCallbackCannotOverwriteReplacedLogin(t *testing.T) {
	a, server, profile := mcpExpiredTestSession(t, func(r *http.Request) (*http.Response, error) {
		return mcpOAuthReply(`{"access_token":"late","refresh_token":"late-refresh","expires_in":3600}`)
	})
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	stale := &mcpLoginAttempt{server: server, profile: profile, ctx: ctx, cancel: cancel, metadata: mcpOAuthMetadata{TokenURL: "https://login.test/token"}}
	// A browser flow was replaced after the authorization request but
	// before the token endpoint responded.
	a.mcp.login = &mcpLoginAttempt{server: server, profile: profile, ctx: ctx, cancel: cancel}
	if err := a.completeMCPLogin(stale, "code"); err == nil {
		t.Fatal("late callback succeeded")
	}
	if got := a.loadMCPSecret(profile, server); got == nil || got.OAuth == nil || got.OAuth.Access != "old" {
		t.Fatal("stale login replaced the active session")
	}
}

func TestMCPGatewayFlushesIdleSSEAndHandlesAuthErrors(t *testing.T) {
	for _, code := range []int{http.StatusOK, http.StatusUnauthorized, http.StatusForbidden} {
		a := mcpTestApp(t)
		a.config.MCPServers = []mcpServerSettings{{ID: "test", URL: "https://service.test/mcp", Auth: mcpAuthNone, Enabled: true, VaultRef: strings.Repeat("c", 64)}}
		a.transport = mcpOAuthTestTransport(func(r *http.Request) (*http.Response, error) {
			reply, _ := mcpOAuthReply("")
			reply.StatusCode = code
			reply.Header.Set("Content-Type", "text/event-stream; charset=utf-8")
			reply.Header.Set("WWW-Authenticate", "Bearer")
			return reply, nil
		})
		w := httptest.NewRecorder()
		r := httptest.NewRequest(http.MethodGet, "http://127.0.0.1:8877/mcp/servers/test", nil)
		a.mcpGatewayHandler(w, r)
		if w.Header().Get("WWW-Authenticate") != "" {
			t.Fatal("passed through upstream challenge")
		}
		if code == http.StatusOK && (!w.Flushed || w.Code != http.StatusOK) {
			t.Fatal("idle SSE response headers were not flushed")
		}
		if code != http.StatusOK && (w.Code != http.StatusBadGateway || !strings.Contains(w.Body.String(), "authentication mode")) {
			t.Fatalf("upstream=%d, gateway status=%d body=%s", code, w.Code, w.Body)
		}
	}
}
