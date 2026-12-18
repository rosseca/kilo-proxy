# Shared MCP servers

Kilo Proxy can hold the connection to your remote MCP servers (Atlassian, GitHub, internal servers…) and share it with every agent it prepares. You sign in once in Kilo Proxy; the agents never run their own OAuth flow.

## Why

Each agent normally stores its own MCP session. When the same server is configured in more than one place (the regular Codex home and the Kilo Codex profile, Codex CLI, T3 Code…), each one refreshes the same OAuth session on its own. Servers that rotate refresh tokens, such as Atlassian, accept each refresh token only once, so one agent invalidates the other and the MCP connection drops with `refresh_token … invalid` until you sign in again.

With the gateway, Kilo Proxy is the only process that refreshes a server's session, one refresh at a time per server.

## Add a server

![MCP servers in Settings with synthetic test data](images/mcp-settings.png)

**Suggested servers** lists official hosted servers that are not configured yet: Atlassian, Linear, Notion and Sentry sign in with OAuth, so **Connect** adds the server and opens the sign-in page in one click. GitHub's authorization server does not support dynamic client registration, so **Connect** asks for a personal access token instead (**Create a token** opens GitHub). The address of a suggested server is fixed by Kilo Proxy.

![Suggested servers, with the GitHub token field open](images/mcp-suggested-servers.png)

To add any other server:

1. Open **Settings → MCP servers**.
2. Choose **Add server**, enter a name and the server URL (HTTPS, or HTTP on this computer), then choose how it authenticates:
   - **Sign in with OAuth**: for servers that follow the MCP authorization specification. Leave the client ID empty when the server supports dynamic registration; otherwise enter the pre-registered client ID, its secret if any, and the scopes it needs.
   - **Access token**: a fixed bearer token, for example a GitHub personal access token.
   - **No authentication**.
3. For OAuth servers choose **Sign in** and finish in the browser.
4. Open or prepare your agents from Kilo Proxy. Agents that are already prepared are updated immediately; restart a running agent so it reloads its MCP configuration.

**Import from Codex** copies the remote servers of `~/.codex/config.toml` (URL, scopes, OAuth client and bearer tokens). Local (`command`) servers are not imported: they already run on this computer. Sign in to each imported OAuth server afterwards.

Turn off **Share with agents** to remove a server from every agent without deleting it.

## What is configured

Each server is served by the local proxy at `http://127.0.0.1:<port>/mcp/servers/<id>` and requires the Kilo Proxy local key. Agents get one entry named `kilo_<id>`:

| Agent | File | Entry |
| --- | --- | --- |
| Codex Desktop and Codex CLI | `config.toml` of the Kilo profile | `[mcp_servers.kilo_<id>]` with `bearer_token_env_var = "KILO_LOCAL_API_KEY"` |
| T3 Code and Synara | their private Codex home | same as Codex, written on the next preparation |
| Claude Code | `~/.claude-kilo/.claude.json` | `mcpServers.kilo_<id>` (`type: http`) |
| OpenCode | `~/.opencode-kilo/opencode.json` | `mcp.kilo_<id>` (`type: remote`) |
| Oh My Pi | `mcp.json` of the Kilo profile | `mcpServers.kilo_<id>` (`type: http`) |

Kilo Proxy only changes entries whose name starts with `kilo_` and whose URL points at the gateway. Your own servers are never replaced or removed; if one of them already uses a `kilo_<id>` name, preparation reports a conflict instead.

Not covered: Zed (Kilo Proxy edits your own Zed settings and never writes the local key into them), OpenCode 2, Claude Desktop (its configuration accepts only local servers) and Open Design. Use **Copy local URL** with the local key from **Settings → Connection** to configure them by hand.

## Check that it works

Every request through the gateway is written to `mcp-gateway.log` in the Kilo Proxy settings directory (`~/Library/Application Support/kilo-proxy` on macOS), rotated at 1 MiB, and shown in **Activity** when activity capture is on:

```text
2026-12-18T10:01:46Z server=atlassian http=POST rpc=tools/call tool=getJiraIssue status=200 upstream=200 refreshed=false bytes=4120 duration=812ms
```

Each line records the server, the JSON-RPC method and tool name, the status returned to the agent and the upstream status, whether the token was refreshed, and timing. Arguments, results, tokens and session IDs are never logged. `upstream=0` means the request did not reach the server; `error=` explains why.

The OAuth sign-in ends on a Kilo Proxy page that confirms the connection or shows why it failed.

![Sign-in confirmation page](images/mcp-sign-in-success.png)

## Security

- Tokens, client secrets and access tokens are stored only in the system credential store, never in `settings.json` or agent files. Agents receive the local key, not the server credentials.
- The gateway forwards only the MCP transport headers (`Content-Type`, `Accept`, `Mcp-Session-Id`, `Mcp-Protocol-Version`, `Last-Event-ID`); cookies and other headers stay local. It never follows redirects.
- When a session can no longer be refreshed, agents get an error asking you to reconnect the server in Kilo Proxy, and the server shows **Needs attention** in Settings.

## Related fix

Kilo Codex profiles now set `mcp_oauth_credentials_store = "file"`. MCP servers configured directly in a Kilo Codex profile keep their tokens in that profile instead of sharing the system keyring entry with the regular Codex home. This alone stops the two Codex installations from invalidating each other; sign in to those servers once more after updating.
