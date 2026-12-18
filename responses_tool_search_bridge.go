package main

import (
	"bufio"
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
	doc, err := decodeObject(data)
	if err != nil {
		return nil, nil
	}
	// The ChatGPT backend runs tool_search natively.
	if strings.HasPrefix(stringValue(doc["model"]), "chatgpt/") {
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
	b := &toolSearchBridge{original: object(tools[index]), items: make(map[string]bool)}
	for i := 0; ; i++ {
		name := "tool_search"
		if i > 0 {
			name = "kilo_tool_search_" + strconv.Itoa(i)
		}
		if !declared[name] {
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
	rewritten := append([]any{}, tools...)
	rewritten[index] = map[string]any{"type": "function", "name": b.name, "description": description, "parameters": parameters}

	input, _ := doc["input"].([]any)
	for i, value := range input {
		item := object(value)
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
				// Declare flat discoveries the namespace bridge did not hoist.
				if kind := stringValue(tool["type"]); (kind == "function" || kind == "custom") && !declared[name] {
					declared[name] = true
					rewritten = append(rewritten, tool)
				}
			}
			output := "No matching tools were found."
			if len(names) > 0 {
				output = "These tools are now available; call them directly: " + strings.Join(names, ", ")
			}
			input[i] = map[string]any{"type": "function_call_output", "call_id": stringValue(item["call_id"]), "output": output}
		}
	}
	doc["tools"] = rewritten
	if choice := object(doc["tool_choice"]); choice != nil && stringValue(choice["type"]) == "tool_search" {
		doc["tool_choice"] = map[string]any{"type": "function", "name": b.name}
	}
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

// restoreItem turns the upstream function call back into tool_search_call.
// It reports whether the item belonged to the bridge.
func (b *toolSearchBridge) restoreItem(item map[string]any) bool {
	if item == nil || stringValue(item["type"]) != "function_call" || stringValue(item["name"]) != b.name {
		return false
	}
	var arguments any = map[string]any{}
	if raw := stringValue(item["arguments"]); strings.TrimSpace(raw) != "" {
		if json.Unmarshal([]byte(raw), &arguments) != nil {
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
	output, _ := response["output"].([]any)
	for _, value := range output {
		b.restoreItem(object(value))
	}
	if tools, ok := response["tools"].([]any); ok {
		for i, value := range tools {
			tool := object(value)
			if stringValue(tool["type"]) == "function" && stringValue(tool["name"]) == b.name {
				tools[i] = b.original
			}
		}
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
		if b.items[stringValue(event["item_id"])] || stringValue(event["name"]) == b.name {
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
	scanner := bufio.NewScanner(source)
	scanner.Buffer(make([]byte, 4096), bridgeLimit)
	var lines []string
	flush := func() error {
		if len(lines) == 0 {
			return nil
		}
		var payload []string
		for _, line := range lines {
			if strings.HasPrefix(line, "data:") {
				payload = append(payload, strings.TrimPrefix(strings.TrimPrefix(line, "data:"), " "))
			}
		}
		if len(payload) == 0 {
			_, err := io.WriteString(destination, strings.Join(lines, "\n")+"\n\n")
			return err
		}
		changed, err := b.transformEvent([]byte(strings.Join(payload, "\n")))
		if err != nil {
			return err
		}
		if changed == nil {
			return nil
		}
		wroteData := false
		for _, line := range lines {
			if strings.HasPrefix(line, "data:") {
				if !wroteData {
					if _, err := io.WriteString(destination, "data: "+string(changed)+"\n"); err != nil {
						return err
					}
					wroteData = true
				}
				continue
			}
			if _, err := io.WriteString(destination, line+"\n"); err != nil {
				return err
			}
		}
		_, err = io.WriteString(destination, "\n")
		return err
	}
	for scanner.Scan() {
		line := scanner.Text()
		if line == "" {
			if err := flush(); err != nil {
				return err
			}
			lines = nil
		} else {
			lines = append(lines, line)
		}
	}
	if err := scanner.Err(); err != nil {
		return err
	}
	return flush()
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
	r.Body = io.NopCloser(bytes.NewReader(raw))
	r.ContentLength = int64(len(raw))
	return nil
}
