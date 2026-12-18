package main

import (
	"bytes"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"testing/iotest"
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

func TestToolSearchBridgeCollisionsAndChoices(t *testing.T) {
	for _, stream := range []bool{false, true} {
		t.Run(fmt.Sprintf("stream=%t", stream), func(t *testing.T) {
			searchRef := map[string]any{"type": "tool_search"}
			choice := map[string]any{"type": "allowed_tools", "mode": "required", "tools": []any{searchRef, map[string]any{"type": "function", "name": "tool_search"}}}
			req := namespaceTestDoc(dynamicTestSearchTool(), namespaceTestFunction("kilo_tool_search_1"))
			req["tool_choice"], req["stream"] = choice, stream
			req["input"] = []any{
				map[string]any{"type": "function_call", "call_id": "old", "name": "kilo_tool_search_2", "arguments": "{}"},
				map[string]any{"type": "function_call_output", "call_id": "old", "output": "ok"},
				map[string]any{"type": "tool_search_call", "call_id": "s", "execution": "client", "arguments": map[string]any{"query": "fixture"}},
				dynamicTestOutput("s", namespaceTestFunction("tool_search")),
			}
			const flatArgs = `{"marker":"plain"}`
			result := ngProxy(t, "/v1/responses", ngJSON(t, req), func(wire map[string]any) ([]byte, string) {
				name := object(wire["tools"].([]any)[0])["name"]
				resp := map[string]any{"id": "resp", "tools": wire["tools"], "tool_choice": wire["tool_choice"], "output": []any{
					map[string]any{"type": "function_call", "id": "search", "name": name, "call_id": "s2", "arguments": `{"query":"more","limit":9007199254740993}`},
					map[string]any{"type": "function_call", "id": "flat", "name": "tool_search", "call_id": "f", "arguments": flatArgs},
				}}
				if stream {
					return ngSSE(t, resp), "text/event-stream"
				}
				return ngJSON(t, resp), "application/json"
			})
			if result.status != 200 {
				t.Fatalf("status=%d body=%s", result.status, result.body)
			}
			wire := result.upstream
			alias := namespaceTestTool(t, wire, 0)["name"]
			if alias == "tool_search" || alias == "kilo_tool_search_1" || alias == "kilo_tool_search_2" || alias == "" {
				t.Errorf("colliding search alias %q", alias)
			}
			ngEqual(t, "history alias", object(wire["input"].([]any)[2])["name"], alias)
			ngEqual(t, "wire choice", object(wire["tool_choice"])["tools"], []any{map[string]any{"type": "function", "name": alias}, map[string]any{"type": "function", "name": "tool_search"}})
			var client map[string]any
			if stream {
				var deltas map[string]string
				var done map[string]map[string]any
				client, _, deltas, done = ngReadSSE(t, result.body)
				if len(deltas) != 1 || deltas["flat"] != flatArgs || len(done) != 1 || done["flat"]["name"] != "tool_search" {
					t.Errorf("wrong SSE events: deltas=%v done=%v", deltas, done)
				}
			} else {
				client = ngDoc(t, result.body)
			}
			ngEqual(t, "client tools", client["tools"], req["tools"])
			ngEqual(t, "client choice", client["tool_choice"], req["tool_choice"])
			got := client["output"].([]any)
			ngEqual(t, "real search", got[0], map[string]any{"type": "tool_search_call", "execution": "client", "id": "search", "call_id": "s2", "arguments": map[string]any{"query": "more", "limit": int64(9007199254740993)}})
			ngEqual(t, "flat tool", got[1], map[string]any{"type": "function_call", "id": "flat", "name": "tool_search", "call_id": "f", "arguments": flatArgs})
		})
	}
}

func TestToolSearchBridgeMultilineEvents(t *testing.T) {
	const event = ": comment\nid: 7\nevent: response.output_text.delta\ndata: {\"type\":\"response.output_text.delta\",\ndata: \"delta\":\"visible\"}\n\ndata: [DONE]\n\n"
	var dest bytes.Buffer
	b := &toolSearchBridge{name: "tool_search"}
	if err := b.transformSSE(iotest.OneByteReader(strings.NewReader(event)), &dest); err != nil {
		t.Fatal(err)
	}
	if dest.String() != event {
		t.Fatalf("multiline frame changed: %q", dest.String())
	}
}

func TestToolSearchBridgePreservesNativeSearch(t *testing.T) {
	for _, doc := range []map[string]any{
		{"model": "chatgpt/test", "tools": []any{dynamicTestSearchTool()}},
		{"model": liteLLMModelPrefix + "account/model", "tools": []any{dynamicTestSearchTool()}},
		{"model": "openai/test", "tools": []any{map[string]any{"type": "tool_search", "execution": "server"}}},
		{"model": "openai/test", "tools": []any{namespaceTestFunction("tool_search")}},
	} {
		raw := ngJSON(t, doc)
		r := httptest.NewRequest(http.MethodPost, "/v1/responses", bytes.NewReader(raw))
		b, err := prepareToolSearchBridge(r)
		if err != nil || b != nil {
			t.Fatalf("unexpected bridge %v, %v", b, err)
		}
		got, err := io.ReadAll(r.Body)
		if err != nil || !bytes.Equal(got, raw) {
			t.Fatalf("unrelated request changed: %s (%v)", got, err)
		}
	}
}

func TestToolSearchBridgeOnlyReplaysClientHistory(t *testing.T) {
	const raw = `{"model":"openai/test","tools":[{"type":"tool_\u0073earch","execution":"client"}],
		"tool_choice":{"type":"tool_search"},
		"input":[{"type":"tool_search_call","execution":"server","id":"hosted","arguments":{"query":"test"}},
			{"type":"tool_search_output","execution":"server","tools":[{"type":"function","name":"hosted_only"}]}]}`
	r := httptest.NewRequest(http.MethodPost, "/v1/responses", strings.NewReader(raw))
	bridge, err := prepareToolSearchBridge(r)
	if err != nil || bridge == nil {
		t.Fatalf("escaped declaration missed: %v", err)
	}
	data, err := io.ReadAll(r.Body)
	if err != nil {
		t.Fatal(err)
	}
	wire, client := ngDoc(t, data), ngDoc(t, []byte(raw))
	ngEqual(t, "hosted history", wire["input"], client["input"])
	if len(wire["tools"].([]any)) != 1 {
		t.Fatal("hosted search results promoted to client tools")
	}
	ngEqual(t, "forced search", wire["tool_choice"], map[string]any{"type": "function", "name": bridge.name})
	other := map[string]any{"type": "function_call", "namespace": "unrelated", "name": bridge.name}
	resp := map[string]any{"tool_choice": wire["tool_choice"], "output": []any{ngClone(t, other)}}
	bridge.restoreResponse(resp)
	ngEqual(t, "forced choice restored", resp["tool_choice"], client["tool_choice"])
	ngEqual(t, "unrelated qualified tool", resp["output"], []any{other})
}

func TestToolSearchBridgeDeferredLargeCatalog(t *testing.T) {
	// Simulate the client choosing two matches from a large local MCP catalog.
	catalog := make([]any, 402)
	for i := range catalog {
		f := namespaceTestFunction(fmt.Sprintf("lookup_%03d", i))
		f["description"] = strings.Repeat("description ", 128)
		catalog[i] = f
	}
	measure := func(req map[string]any) map[string]any {
		t.Helper()
		out := ngProxy(t, "/v1/responses", ngJSON(t, req), func(wire map[string]any) ([]byte, string) {
			return []byte(`{"id":"r","output":[]}`), "application/json"
		})
		if out.status != 200 {
			t.Fatalf("status=%d body=%s", out.status, out.body)
		}
		return out.upstream
	}
	inline := measure(namespaceTestDoc(namespaceTestGroup("fixture", catalog...)))
	if len(inline["tools"].([]any)) != len(catalog) {
		t.Fatal("missing inline definitions")
	}
	deferred := measure(dynamicTestDoc(
		map[string]any{"type": "tool_search_call", "execution": "client", "call_id": "s", "arguments": map[string]any{"query": "lookup"}},
		dynamicTestOutput("s", namespaceTestGroup("fixture", catalog[2], catalog[400])),
	))
	tools := deferred["tools"].([]any)
	if len(tools) != 3 || object(tools[0])["name"] != "tool_search" {
		t.Fatalf("expected search and two tools, got %d", len(tools))
	}
	replay := stringValue(object(deferred["input"].([]any)[2])["output"])
	for _, name := range []string{"fixture.lookup_002", "fixture.lookup_400"} {
		if !strings.Contains(replay, dynamicTestAlias(t, tools, name)) {
			t.Errorf("discovery missing %s", name)
		}
	}
	full, subset := len(ngJSON(t, inline)), len(ngJSON(t, deferred))
	t.Logf("synthetic 402-tool catalog: inline=%d deferred=%d bytes", full, subset)
	if subset >= full/10 {
		t.Fatal("discovery unexpectedly expanded the request")
	}
}
