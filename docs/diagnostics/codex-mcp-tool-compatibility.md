# Atlassian MCP / Kilo diagnostic — 2026-12-14

## Verified
- Official app-server MCP call succeeds: Leadtech Jira and Confluence read-write.
- Original Codex request contains native `tool_search`, but does not inline deferred MCP tools. Model reports no callable Atlassian tools.
- Temporary model catalog `supports_search_tool=false` inlines MCP namespaces, including Atlassian. This alone does not make the model call them reliably.
- Temporary translation of namespace functions to flat function names makes the model call the requested function; without reverse translation Codex rejects the flat name as unsupported.
- Adding reverse translation (`namespace` + original function `name`) completes an actual `atlassian/getAccessibleAtlassianResources` call. Returned leadtech.atlassian.net with Jira read-write.

## Conclusion
This route lacks working native deferred tool discovery and namespace interoperability. Atlassian OAuth/server tools are not the current blocker. Exact upstream component dropping native tool support has not been isolated beyond the Codex→Kilo route.

## Fix in this PR

The current main branch already contains a collision-safe namespace bridge, response/SSE adaptation and history handling (`responses_namespace_bridge.go`). This PR reuses that implementation rather than adding a second adapter. It corrects both `buildCodexCatalog` and the web catalog generator: ordinary Gateway function-calling capability must not enable native Responses tool search. Generated catalogs now explicitly disable native tool search, so Codex supplies MCP schemas inline to the existing bridge. A regression test covers tool-capable, non-tool and unknown models.

Existing installed catalogs must be regenerated through the normal profile setup after installing the updated proxy; this source change does not rewrite running clients or their existing catalogs. Restart the client after regenerating its profile.

## Original proposed fix location
Kilo proxy: provide capability-appropriate Codex catalog (`native_helpers.go`) and a request/response tool compatibility adapter wired into `proxy.go`. Flatten tool namespaces using a collision-safe per-request mapping; restore namespace on streamed and non-streamed returned calls. Disable native tool search only for routes without support, or implement its full protocol instead. Preserve tool choice, input/output IDs, schemas and validation. Add regression tests for duplicate names, fragmented SSE, multiple calls, and deferred loading.

## Reproduction procedure

Use a disposable Codex context and an authenticated MCP server. Do not use write operations.

1. Record only outgoing tool names, types and namespaces at the local Responses boundary. Never record credentials, arguments, request messages or full responses.
2. Ask the model to invoke the server's read-only accessible-resources tool. With the original catalog, observe native `tool_search` and deferred MCP namespaces absent from the initial tools array.
3. Copy the model catalog to a temporary file and set `supports_search_tool` to `false`. Pass that file using a per-command `model_catalog_json` override; do not overwrite the installed catalog. Observe that MCP namespaces are now included.
4. In a disposable loopback adapter, flatten namespace functions using a per-request name map. Repeat the read-only request. Without reverse translation, Codex rejects the returned flat tool name as unsupported.
5. Restore the original function `namespace` and `name` on returned calls. Repeat the request. In the observed run, Codex invoked the MCP tool successfully and returned the accessible site and permissions.
6. Stop the adapter and remove temporary overrides. None of these steps requires changing the installed configuration.

The diagnostic adapter used a simple byte-chunk substitution and is deliberately not shipped as executable code: it is unsafe for fragmented SSE, ambiguous names and general tool history. The production adapter must parse complete SSE events, preserve multiline data and translate prior calls as well as current tool definitions.

## Scope and limitations

The experiment below predates the catalog fix in this PR. The namespace adapter already exists in current main; only the catalog correction is new. Native tool-search support was not traced inside the upstream gateway. The comparison identifies a working compatibility path, not proof that all providers or models have the same limitation. One MCP read operation succeeded; creating Jira tickets was not exercised by this experiment.

No global configuration/source modifications, Jira writes or mapping changes were made during the experiment. No credentials, customer data or full execution logs are included. The original local prototype and machine-specific paths are intentionally excluded.
