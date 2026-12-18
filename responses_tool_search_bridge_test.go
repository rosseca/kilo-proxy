package main

import (
	"fmt"
	"strings"
	"testing"
)

// The first Codex turn with deferred MCP tools declares only tool_search. The
// model must see it as a function and its call must reach Codex as a
// tool_search_call.
func TestToolSearchBridgeFirstTurn(t *testing.T) {
	search := map[string]any{"type": "tool_search", "execution": "client", "description": "Search deferred tools.", "parameters": map[string]any{"type": "object", "properties": map[string]any{"query": map[string]any{"type": "string"}}, "required": []any{"query"}}}
	shell := map[string]any{"type": "function", "name": "exec_command", "parameters": map[string]any{"type": "object"}}
	for _, stream := range []bool{false, true} {
		t.Run(fmt.Sprintf("stream=%t", stream), func(t *testing.T) {
			req := map[string]any{"model": "openai/gpt-test", "stream": stream, "tools": []any{shell, search}, "input": []any{map[string]any{"role": "user", "content": "Read FXSS-1908"}}}
			result := ngProxy(t, "/v1/responses", ngJSON(t, req), func(wire map[string]any) ([]byte, string) {
				tools := wire["tools"].([]any)
				if len(tools) != 2 || object(tools[1])["type"] != "function" || object(tools[1])["name"] != "tool_search" {
					t.Fatalf("tool_search not sent as a function: %s", ngJSON(t, tools))
				}
				response := map[string]any{"id": "resp_ts", "object": "response", "status": "completed", "tools": tools, "output": []any{
					map[string]any{"type": "function_call", "id": "fc_ts", "call_id": "call_ts", "name": "tool_search", "arguments": `{"query":"jira issue"}`, "status": "completed"},
				}}
				if stream {
					return ngSSE(t, response), "text/event-stream"
				}
				return ngJSON(t, response), "application/json"
			})
			if result.status != 200 {
				t.Fatalf("status=%d body=%s", result.status, result.body)
			}
			if stream && strings.Contains(string(result.body), "function_call_arguments") {
				t.Errorf("argument deltas of the search call leaked: %s", result.body)
			}
			var client map[string]any
			if stream {
				client, _, _, _ = ngReadSSE(t, result.body)
			} else {
				client = ngDoc(t, result.body)
			}
			call := object(client["output"].([]any)[0])
			ngEqual(t, "restored search call", call, map[string]any{"type": "tool_search_call", "id": "fc_ts", "call_id": "call_ts", "status": "completed", "execution": "client", "arguments": map[string]any{"query": "jira issue"}})
			ngEqual(t, "echoed tools match the client's", object(client["tools"].([]any)[1]), search)
		})
	}
}

// Flat tools delivered by tool_search_output are declared upstream even when
// no namespace is involved.
func TestToolSearchBridgeDeclaresFlatDiscoveries(t *testing.T) {
	search := map[string]any{"type": "tool_search", "execution": "client"}
	found := map[string]any{"type": "function", "name": "getJiraIssue", "parameters": map[string]any{"type": "object"}}
	req := map[string]any{"model": "anthropic/test", "tools": []any{search}, "input": []any{
		map[string]any{"type": "tool_search_call", "call_id": "ts_1", "execution": "client", "arguments": map[string]any{"query": "jira"}},
		map[string]any{"type": "tool_search_output", "call_id": "ts_1", "execution": "client", "tools": []any{found}},
	}}
	result := ngProxy(t, "/v1/responses", ngJSON(t, req), func(wire map[string]any) ([]byte, string) {
		return []byte(`{"id":"r","output":[]}`), "application/json"
	})
	tools := result.upstream["tools"].([]any)
	if len(tools) != 2 || object(tools[1])["name"] != "getJiraIssue" {
		t.Fatalf("discovered tool not declared: %s", ngJSON(t, tools))
	}
	output := object(result.upstream["input"].([]any)[1])
	if output["type"] != "function_call_output" || output["call_id"] != "ts_1" || !strings.Contains(stringValue(output["output"]), "getJiraIssue") {
		t.Fatalf("search output not replayed: %s", ngJSON(t, output))
	}
}
