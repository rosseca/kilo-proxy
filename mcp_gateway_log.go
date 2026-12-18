package main

import (
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"time"
)

// The MCP gateway keeps a small local log so users can confirm that agents
// reach their MCP servers through Kilo Proxy. Each line names the server, the
// JSON-RPC method and tool, the upstream status and timing. It never records
// arguments, results, tokens or session IDs.

const (
	mcpGatewayLogName  = "mcp-gateway.log"
	mcpGatewayLogLimit = 1 << 20 // Rotated to mcp-gateway.log.1 beyond 1 MiB.
)

var mcpGatewayLogMu sync.Mutex

// mcpRPCSummary describes a request body without its parameters.
type mcpRPCSummary struct {
	Methods []string
	Tools   []string
}

func (s mcpRPCSummary) label() string {
	if len(s.Methods) == 0 {
		return ""
	}
	label := strings.Join(s.Methods, ",")
	if len(s.Tools) > 0 {
		label += " " + strings.Join(s.Tools, ",")
	}
	return label
}

// summarizeMCPRequest reads the JSON-RPC method names, and tool names for
// tools/call, from a single message or a batch.
func summarizeMCPRequest(body []byte) mcpRPCSummary {
	type message struct {
		Method string `json:"method"`
		Params struct {
			Name string `json:"name"`
		} `json:"params"`
	}
	var batch []message
	trimmed := strings.TrimSpace(string(body))
	if strings.HasPrefix(trimmed, "[") {
		if json.Unmarshal(body, &batch) != nil {
			return mcpRPCSummary{}
		}
	} else {
		var single message
		if json.Unmarshal(body, &single) != nil {
			return mcpRPCSummary{}
		}
		batch = []message{single}
	}
	var summary mcpRPCSummary
	for _, m := range batch {
		if m.Method == "" {
			continue
		}
		summary.Methods = append(summary.Methods, mcpLogToken(m.Method))
		if m.Method == "tools/call" && m.Params.Name != "" {
			summary.Tools = append(summary.Tools, mcpLogToken(m.Params.Name))
		}
	}
	return summary
}

// mcpLogToken keeps a log field to one short printable word.
func mcpLogToken(value string) string {
	value = strings.Map(func(r rune) rune {
		if r < 0x21 || r == 0x7f || r == '"' || r == '\\' {
			return '_'
		}
		return r
	}, value)
	if len(value) > 200 {
		value = value[:200]
	}
	return value
}

// mcpGatewayEntryLog is one gateway request, written when it finishes.
type mcpGatewayEntryLog struct {
	Server    string
	Method    string // HTTP method.
	RPC       mcpRPCSummary
	Status    int // Status returned to the agent.
	Upstream  int // Upstream status, 0 when it was not reached.
	Refreshed bool
	Bytes     int64
	Duration  time.Duration
	Error     string
}

func (e mcpGatewayEntryLog) line(now time.Time) string {
	var b strings.Builder
	fmt.Fprintf(&b, "%s server=%s http=%s", now.UTC().Format(time.RFC3339), e.Server, e.Method)
	if len(e.RPC.Methods) > 0 {
		fmt.Fprintf(&b, " rpc=%s", mcpLogToken(strings.Join(e.RPC.Methods, ",")))
	}
	if len(e.RPC.Tools) > 0 {
		fmt.Fprintf(&b, " tool=%s", mcpLogToken(strings.Join(e.RPC.Tools, ",")))
	}
	fmt.Fprintf(&b, " status=%d upstream=%d refreshed=%t bytes=%d duration=%dms", e.Status, e.Upstream, e.Refreshed, e.Bytes, e.Duration.Milliseconds())
	if e.Error != "" {
		fmt.Fprintf(&b, " error=%q", e.Error)
	}
	return b.String()
}

// logMCPGateway appends the entry to the gateway log in the settings
// directory and echoes it to standard error.
func (a *app) logMCPGateway(entry mcpGatewayEntryLog) {
	line := entry.line(time.Now()) + "\n"
	fmt.Fprint(os.Stderr, "mcp gateway: "+line)
	if a.dir == "" {
		return
	}
	mcpGatewayLogMu.Lock()
	defer mcpGatewayLogMu.Unlock()
	path := filepath.Join(a.dir, mcpGatewayLogName)
	if info, err := os.Lstat(path); err == nil {
		if !info.Mode().IsRegular() {
			return
		}
		if info.Size() > mcpGatewayLogLimit {
			_ = os.Rename(path, path+".1")
		}
	}
	file, err := os.OpenFile(path, os.O_APPEND|os.O_CREATE|os.O_WRONLY, 0o600)
	if err != nil {
		return
	}
	defer file.Close()
	_, _ = file.WriteString(line)
}

// recordMCPActivity adds the request to the Activity list, as the image MCP
// server does, naming the JSON-RPC method and tool in place of a body.
func (a *app) recordMCPActivity(entry mcpGatewayEntryLog, path string) {
	if label := entry.RPC.label(); label != "" {
		path += " · " + label
	}
	a.mu.Lock()
	defer a.mu.Unlock()
	a.requests++
	if entry.Status >= 400 {
		a.failures++
	}
	if !a.captureEnabled {
		return
	}
	a.nextEventID++
	a.events = append([]event{{ID: strconv.FormatUint(a.nextEventID, 10), At: time.Now().UTC().Format(time.RFC3339), Method: entry.Method, Path: path, Status: entry.Status, Duration: entry.Duration.Milliseconds()}}, a.events...)
	for _, old := range a.events[min(len(a.events), traceCountLimit):] {
		delete(a.traces, old.ID)
	}
	a.events = a.events[:min(len(a.events), traceCountLimit)]
}
