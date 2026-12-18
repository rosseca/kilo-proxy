package main

import (
	"bytes"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"strconv"
	"strings"
)

// Codex hides MCP tools behind a client-executed `tool_search` tool when the
// model catalog sets supports_search_tool. Kilo Gateway forwards that tool to
// some providers (DeepSeek) but silently drops it for others (OpenAI and
// Anthropic models): the model then never sees the tool, cannot discover any
// MCP tool, and falls back to list_mcp_resources.
//
// The bridge sends tool_search upstream as an ordinary function, replays the
// discovery history as function calls and outputs, and turns the model's call
// back into the tool_search_call item Codex executes. Discovered tools are
// already declared at the top level by the namespace bridge (or here, for flat
// tools), so the model can call them directly on the next turn.
type toolSearchBridge struct {
	name     string         // Function name used upstream.
	original map[string]any // The client's tool_search declaration.
	choice   map[string]any // Original reference in a forced or allowed tool choice.
	hoisted  map[string]bool
	items    map[string]bool
}

var toolSearchDefaultParameters = map[string]any{
	"type": "object",
	"properties": map[string]any{
		"query": map[string]any{"type": "string", "description": "Search query for deferred tools."},
		"limit": map[string]any{"type": "number", "description": "Maximum number of tools to return."},
	},
	"required":             []any{"query"},
	"additionalProperties": false,
}

func isClientToolSearch(tool map[string]any) bool {
	return stringValue(tool["type"]) == "tool_search" && stringValue(tool["execution"]) == "client"
}

func prepareToolSearchBridge(r *http.Request) (*toolSearchBridge, error) {
	if r.Method != http.MethodPost || r.URL.Path != "/v1/responses" || r.Header.Get("Content-Encoding") != "" && !strings.EqualFold(strings.TrimSpace(r.Header.Get("Content-Encoding")), "identity") {
		return nil, nil
	}
	data, err := io.ReadAll(io.LimitReader(r.Body, bridgeLimit+1))
	if err != nil {
		return nil, err
	}
	_ = r.Body.Close()
	r.Body = io.NopCloser(bytes.NewReader(data))
	if len(data) > bridgeLimit {
		return nil, &http.MaxBytesError{Limit: bridgeLimit}
	}
	// Most requests have no client-side search. Avoid decoding the entire
	// conversation again unless a declaration (possibly escaped) is present.
	if !bytes.Contains(data, []byte(`"tool_search"`)) && !bytes.Contains(data, []byte(`\u`)) {
		return nil, nil
	}
	doc, err := decodeObject(data)
	if err != nil {
		return nil, nil
	}
	// Only adapt Kilo Gateway. Subscription and LiteLLM routes handle their own tools.
	model := stringValue(doc["model"])
	if strings.HasPrefix(model, "chatgpt/") || strings.HasPrefix(model, liteLLMModelPrefix) {
		return nil, nil
	}
	tools, _ := doc["tools"].([]any)
	index := -1
	declared := make(map[string]bool)
	for i, value := range tools {
		tool := object(value)
		if isClientToolSearch(tool) && index < 0 {
			index = i
			continue
		}
		if name := stringValue(tool["name"]); name != "" {
			declared[name] = true
		}
	}
	if index < 0 {
		return nil, nil
	}
	b := &toolSearchBridge{original: object(tools[index]), items: make(map[string]bool), hoisted: make(map[string]bool)}
	// Reserve historical call names as well as declarations. Without any
	// namespaces, the namespace bridge leaves flat discoveries in history.
	// Hoist them before assigning the search alias so a real tool named
	// tool_search can still be called, including on subsequent turns.
	input, _ := doc["input"].([]any)
	rewritten := append([]any{}, tools...)
	retired := make(map[string]bool)
	for _, value := range input {
		item := object(value)
		if namespaceCallKind(item) != "" && stringValue(item["namespace"]) == "" {
			retired[stringValue(item["name"])] = true
		}
		if stringValue(item["execution"]) == "server" {
			continue
		}
		for _, raw := range responsesToolSearchOutputTools(item) {
			tool := object(raw)
			kind, name := stringValue(tool["type"]), stringValue(tool["name"])
			if (kind == "function" || kind == "custom") && name != "" && !declared[name] {
				declared[name], b.hoisted[name] = true, true
				rewritten = append(rewritten, tool)
			}
		}
	}
	for i := 0; ; i++ {
		name := "tool_search"
		if i > 0 {
			name = "kilo_tool_search_" + strconv.Itoa(i)
		}
		if !declared[name] && !retired[name] {
			b.name = name
			break
		}
	}
	parameters := object(b.original["parameters"])
	if parameters == nil {
		parameters = toolSearchDefaultParameters
	}
	description := stringValue(b.original["description"])
	if description == "" {
		description = "Search for deferred tools, including MCP tools, by keyword. Call the tools it returns directly afterwards."
	}
	rewritten[index] = map[string]any{"type": "function", "name": b.name, "description": description, "parameters": parameters}

	for i, value := range input {
		item := object(value)
		if stringValue(item["execution"]) == "server" {
			continue
		}
		switch stringValue(item["type"]) {
		case "tool_search_call":
			arguments := item["arguments"]
			text, ok := arguments.(string)
			if !ok {
				encoded, err := json.Marshal(arguments)
				if err != nil {
					return nil, err
				}
				text = string(encoded)
			}
			input[i] = map[string]any{"type": "function_call", "call_id": stringValue(item["call_id"]), "name": b.name, "arguments": text}
		case "tool_search_output":
			delivered, _ := item["tools"].([]any)
			names := []string{}
			for _, value := range delivered {
				tool := object(value)
				name := stringValue(tool["name"])
				if name == "" {
					continue
				}
				names = append(names, name)
			}
			output := "No matching tools were found."
			if len(names) > 0 {
				output = "These tools are now available; call them directly: " + strings.Join(names, ", ")
			}
			input[i] = map[string]any{"type": "function_call_output", "call_id": stringValue(item["call_id"]), "output": output}
		}
	}
	doc["tools"] = rewritten
	b.rewriteChoice(object(doc["tool_choice"]), false)
	changed, err := json.Marshal(doc)
	if err != nil {
		return nil, err
	}
	if len(changed) > bridgeLimit {
		return nil, &http.MaxBytesError{Limit: bridgeLimit}
	}
	r.Body = io.NopCloser(bytes.NewReader(changed))
	r.ContentLength = int64(len(changed))
	r.Header.Del("Content-Length")
	return b, nil
}

func (b *toolSearchBridge) rewriteChoice(choice map[string]any, restore bool) {
	switch stringValue(choice["type"]) {
	case "allowed_tools":
		refs, _ := choice["tools"].([]any)
		for _, ref := range refs {
			b.rewriteChoice(object(ref), restore)
		}
	case "tool_search":
		if !restore && stringValue(choice["execution"]) != "server" {
			b.choice = namespaceCopyObject(choice)
			clear(choice)
			choice["type"], choice["name"] = "function", b.name
		}
	case "function":
		if restore && choice["name"] == b.name && b.choice != nil && stringValue(choice["namespace"]) == "" {
			clear(choice)
			for key, value := range b.choice {
				choice[key] = value
			}
		}
	}
}

// restoreItem turns the upstream function call back into tool_search_call.
// It reports whether the item belonged to the bridge.
func (b *toolSearchBridge) restoreItem(item map[string]any) bool {
	if item == nil || stringValue(item["type"]) != "function_call" || stringValue(item["name"]) != b.name || stringValue(item["namespace"]) != "" {
		return false
	}
	arguments := map[string]any{}
	if raw := stringValue(item["arguments"]); strings.TrimSpace(raw) != "" {
		if parsed, err := decodeObject([]byte(raw)); err == nil {
			arguments = parsed
		} else {
			arguments = map[string]any{"query": raw}
		}
	}
	if id := stringValue(item["id"]); id != "" {
		b.items[id] = true
	}
	status := stringValue(item["status"])
	for key := range item {
		if key != "id" && key != "call_id" {
			delete(item, key)
		}
	}
	item["type"], item["execution"], item["arguments"] = "tool_search_call", "client", arguments
	if status != "" {
		item["status"] = status
	}
	return true
}

func (b *toolSearchBridge) restoreResponse(response map[string]any) {
	b.rewriteChoice(object(response["tool_choice"]), true)
	output, _ := response["output"].([]any)
	for _, value := range output {
		b.restoreItem(object(value))
	}
	if tools, ok := response["tools"].([]any); ok {
		restored := tools[:0]
		for _, value := range tools {
			tool := object(value)
			kind, name := stringValue(tool["type"]), stringValue(tool["name"])
			if (kind == "function" || kind == "custom") && b.hoisted[name] {
				continue
			}
			if kind == "function" && name == b.name {
				value = b.original
			}
			restored = append(restored, value)
		}
		response["tools"] = restored
	}
}

// transformEvent rewrites one SSE payload. It returns nil to drop argument
// streaming events of the search call: tool_search_call has no deltas.
func (b *toolSearchBridge) transformEvent(data []byte) ([]byte, error) {
	if bytes.Equal(bytes.TrimSpace(data), []byte("[DONE]")) {
		return data, nil
	}
	event, err := decodeObject(data)
	if err != nil {
		return nil, errors.New("invalid Responses tool search event")
	}
	kind := stringValue(event["type"])
	if strings.HasPrefix(kind, "response.function_call_arguments.") {
		if b.items[stringValue(event["item_id"])] || stringValue(event["name"]) == b.name && stringValue(event["namespace"]) == "" {
			return nil, nil
		}
		return data, nil
	}
	changed := b.restoreItem(object(event["item"]))
	if response := object(event["response"]); response != nil {
		b.restoreResponse(response)
		changed = true
	}
	if !changed {
		return data, nil
	}
	return json.Marshal(event)
}

func (b *toolSearchBridge) transformSSE(source io.Reader, destination io.Writer) error {
	return transformResponsesSSE(source, destination, b.transformEvent)
}

func (b *toolSearchBridge) adaptResponse(r *http.Response) error {
	if r.StatusCode < 200 || r.StatusCode >= 300 {
		return nil
	}
	if encoding := strings.TrimSpace(r.Header.Get("Content-Encoding")); encoding != "" && !strings.EqualFold(encoding, "identity") {
		_ = r.Body.Close()
		return errors.New("encoded response cannot restore tool search calls")
	}
	original := r.Body
	r.Header.Del("Content-Length")
	r.Header.Del("ETag")
	r.Header.Del("Content-MD5")
	r.Header.Del("Digest")
	r.ContentLength = -1
	if strings.Contains(r.Header.Get("Content-Type"), "text/event-stream") {
		reader, writer := io.Pipe()
		r.Body = &bridgeReadCloser{Reader: reader, close: func() error { _ = reader.Close(); return original.Close() }}
		go func() {
			defer original.Close()
			_ = writer.CloseWithError(b.transformSSE(original, writer))
		}()
		return nil
	}
	defer original.Close()
	raw, err := io.ReadAll(io.LimitReader(original, bridgeLimit+1))
	if err != nil {
		return err
	}
	if len(raw) > bridgeLimit {
		return errors.New("response exceeds tool search bridge limit")
	}
	doc, err := decodeObject(raw)
	if err != nil {
		return err
	}
	b.restoreResponse(doc)
	raw, err = json.Marshal(doc)
	if err != nil {
		return err
	}
	if len(raw) > bridgeLimit {
		return errors.New("adapted response exceeds tool search bridge limit")
	}
	r.Body = io.NopCloser(bytes.NewReader(raw))
	r.ContentLength = int64(len(raw))
	return nil
}
