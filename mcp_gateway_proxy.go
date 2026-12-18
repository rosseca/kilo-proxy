package main

import (
	"bytes"
	"context"
	"errors"
	"io"
	"net/http"
	"strings"
	"time"
)

const mcpGatewayBodyLimit = 8 << 20

// Request and response headers that belong to the MCP Streamable HTTP
// transport. Everything else, including the caller's local credential and any
// cookies, stays on this side of the gateway.
var (
	mcpForwardRequestHeaders  = []string{"Content-Type", "Accept", "Mcp-Session-Id", "Mcp-Protocol-Version", "Last-Event-Id"}
	mcpForwardResponseHeaders = []string{"Content-Type", "Mcp-Session-Id", "Mcp-Protocol-Version", "Cache-Control"}
)

// mcpGatewayHandler forwards one MCP request to its upstream server with the
// credential Kilo Proxy holds. The caller has already presented the local key.
func (a *app) mcpGatewayHandler(w http.ResponseWriter, r *http.Request) {
	id := strings.TrimPrefix(r.URL.Path, mcpGatewayPathPrefix)
	if r.URL.RawPath != "" || r.URL.RawQuery != "" || !validMCPServerID(id) {
		jsonError(w, http.StatusNotFound, "Unknown MCP server.")
		return
	}
	entry := mcpGatewayEntryLog{Server: id, Method: r.Method}
	start := time.Now()
	recorder := &mcpStatusWriter{ResponseWriter: w}
	w = recorder
	defer func() {
		entry.Status, entry.Bytes, entry.Duration = recorder.code(), recorder.bytes, time.Since(start)
		a.logMCPGateway(entry)
		a.recordMCPActivity(entry, r.URL.Path)
	}()
	fail := func(message string) {
		entry.Error = message
		mcpGatewayError(w, http.StatusBadGateway, message)
	}
	switch r.Method {
	case http.MethodPost, http.MethodGet, http.MethodDelete:
	default:
		w.Header().Set("Allow", "GET, POST, DELETE")
		jsonError(w, http.StatusMethodNotAllowed, "Method not allowed.")
		return
	}
	a.mu.Lock()
	server, ok := a.mcpServerLocked(id)
	profile := a.config.VaultID
	a.mu.Unlock()
	if !ok || !server.Enabled {
		jsonError(w, http.StatusNotFound, "This MCP server is not enabled in Kilo Proxy.")
		return
	}
	var body []byte
	if r.Body != nil {
		var err error
		body, err = io.ReadAll(http.MaxBytesReader(w, r.Body, mcpGatewayBodyLimit))
		if err != nil {
			jsonError(w, http.StatusRequestEntityTooLarge, "MCP request is too large.")
			return
		}
	}
	entry.RPC = summarizeMCPRequest(body)
	name := server.Name
	if name == "" {
		name = server.ID
	}
	var response *http.Response
	token := ""
	for attempt := 0; attempt < 2; attempt++ {
		var err error
		var refreshed bool
		token, refreshed, err = a.mcpUpstreamToken(r.Context(), server, profile, attempt > 0, token)
		entry.Refreshed = entry.Refreshed || refreshed
		if err != nil {
			if !errors.Is(err, context.Canceled) && !errors.Is(err, errMCPConnectionChanged) {
				a.setCurrentMCPError(profile, server, err.Error())
			}
			fail(name + ": " + err.Error())
			return
		}
		request, err := http.NewRequestWithContext(r.Context(), r.Method, server.URL, bytes.NewReader(body))
		if err != nil {
			fail(name + ": invalid MCP server URL.")
			return
		}
		for _, header := range mcpForwardRequestHeaders {
			for _, value := range r.Header.Values(header) {
				request.Header.Add(header, value)
			}
		}
		request.Header.Set("User-Agent", "Kilo-Local/"+version)
		if token != "" {
			request.Header.Set("Authorization", "Bearer "+token)
		}
		response, err = a.mcpHTTPClient().Do(request)
		if err != nil {
			if r.Context().Err() == nil {
				a.setCurrentMCPError(profile, server, "The MCP server could not be reached.")
			}
			fail(name + ": the MCP server could not be reached.")
			return
		}
		entry.Upstream = response.StatusCode
		// A rejected OAuth token is refreshed once; a static token is not.
		if response.StatusCode != http.StatusUnauthorized || server.Auth != mcpAuthOAuth || attempt > 0 {
			break
		}
		_ = response.Body.Close()
	}
	defer response.Body.Close()
	if response.StatusCode == http.StatusUnauthorized || response.StatusCode == http.StatusForbidden {
		// Never pass WWW-Authenticate through: the harness would start its own
		// OAuth flow against the gateway.
		message := "Reconnect it in Kilo Proxy settings."
		if server.Auth == mcpAuthToken {
			message = "Check its access token in Kilo Proxy settings."
		} else if server.Auth == mcpAuthNone {
			message = "Check its authentication mode in Kilo Proxy settings."
		}
		a.setCurrentMCPError(profile, server, "The MCP server rejected the credentials. "+message)
		fail(name + ": the MCP server rejected the credentials. " + message)
		return
	}
	if response.StatusCode < 500 {
		a.setCurrentMCPError(profile, server, "")
	}
	for _, header := range mcpForwardResponseHeaders {
		for _, value := range response.Header.Values(header) {
			w.Header().Add(header, value)
		}
	}
	w.WriteHeader(response.StatusCode)
	// Server-sent events must reach the harness as they arrive.
	flusher, _ := w.(http.Flusher)
	if kind, _, _ := strings.Cut(response.Header.Get("Content-Type"), ";"); flusher != nil && strings.EqualFold(strings.TrimSpace(kind), "text/event-stream") {
		// A GET stream can stay idle until the next session notification.
		flusher.Flush()
	}
	buffer := make([]byte, 32<<10)
	for {
		n, err := response.Body.Read(buffer)
		if n > 0 {
			if _, writeErr := w.Write(buffer[:n]); writeErr != nil {
				return
			}
			if flusher != nil {
				flusher.Flush()
			}
		}
		if err != nil {
			return
		}
	}
}

// mcpGatewayError answers in a shape MCP clients surface to the user.
func mcpGatewayError(w http.ResponseWriter, status int, message string) {
	jsonResponse(w, status, map[string]any{
		"jsonrpc": "2.0", "id": nil,
		"error": map[string]any{"code": -32001, "message": message},
	})
}

// mcpStatusWriter records what the gateway sent to the agent for the log
// while keeping server-sent events flushable.
type mcpStatusWriter struct {
	http.ResponseWriter
	status int
	bytes  int64
}

func (w *mcpStatusWriter) WriteHeader(status int) {
	if w.status == 0 {
		w.status = status
	}
	w.ResponseWriter.WriteHeader(status)
}

func (w *mcpStatusWriter) Write(data []byte) (int, error) {
	if w.status == 0 {
		w.status = http.StatusOK
	}
	n, err := w.ResponseWriter.Write(data)
	w.bytes += int64(n)
	return n, err
}

func (w *mcpStatusWriter) Flush() {
	if flusher, ok := w.ResponseWriter.(http.Flusher); ok {
		flusher.Flush()
	}
}

func (w *mcpStatusWriter) code() int {
	if w.status == 0 {
		return http.StatusOK
	}
	return w.status
}
