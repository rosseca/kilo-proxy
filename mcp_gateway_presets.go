package main

import (
	"errors"
	"strings"
)

// mcpPreset is a well-known remote MCP server the settings offer as a
// one-click connection. The server's address and auth mode come from this
// list, never from the client, so a preset cannot be pointed elsewhere.
type mcpPreset struct {
	ID          string `json:"id"`
	Name        string `json:"name"`
	URL         string `json:"url"`
	Auth        string `json:"auth"`
	Description string `json:"description"`
	// TokenURL is where the user creates an access token for token presets.
	TokenURL string `json:"tokenURL,omitempty"`
}

// mcpPresets lists official hosted MCP servers. OAuth presets support
// dynamic client registration, so signing in needs no client setup. GitHub's
// authorization server does not, so it uses a personal access token.
var mcpPresets = []mcpPreset{
	{ID: "atlassian", Name: "Atlassian", URL: "https://mcp.atlassian.com/v2/mcp", Auth: mcpAuthOAuth, Description: "Jira, Confluence and Compass"},
	{ID: "github", Name: "GitHub", URL: "https://api.githubcopilot.com/mcp/", Auth: mcpAuthToken, Description: "Repositories, issues and pull requests", TokenURL: "https://github.com/settings/personal-access-tokens/new"},
	{ID: "linear", Name: "Linear", URL: "https://mcp.linear.app/mcp", Auth: mcpAuthOAuth, Description: "Issues, projects and cycles"},
	{ID: "notion", Name: "Notion", URL: "https://mcp.notion.com/mcp", Auth: mcpAuthOAuth, Description: "Pages and databases"},
	{ID: "sentry", Name: "Sentry", URL: "https://mcp.sentry.dev/mcp", Auth: mcpAuthOAuth, Description: "Errors, issues and releases"},
}

func mcpPresetByID(id string) (mcpPreset, bool) {
	for _, preset := range mcpPresets {
		if preset.ID == id {
			return preset, true
		}
	}
	return mcpPreset{}, false
}

// mcpSameServerURL compares server addresses ignoring a trailing slash.
func mcpSameServerURL(a, b string) bool {
	return strings.TrimSuffix(a, "/") == strings.TrimSuffix(b, "/")
}

// availableMCPPresets returns the presets that are not configured yet.
func availableMCPPresets(list []mcpServerSettings) []mcpPreset {
	available := []mcpPreset{}
	for _, preset := range mcpPresets {
		configured := false
		for _, server := range list {
			if server.ID == preset.ID || mcpSameServerURL(server.URL, preset.URL) {
				configured = true
				break
			}
		}
		if !configured {
			available = append(available, preset)
		}
	}
	return available
}

// applyMCPPreset fills a new server from a preset. Only the secret, if any,
// comes from the client.
func applyMCPPreset(input *mcpServerInput) error {
	if input.Preset == "" {
		return nil
	}
	preset, ok := mcpPresetByID(input.Preset)
	if !ok || input.ID != "" {
		return errors.New("Unknown MCP server preset.")
	}
	input.Name, input.URL, input.Auth = preset.Name, preset.URL, preset.Auth
	input.Scopes, input.ClientID, input.ClientSecret = nil, "", ""
	if preset.Auth == mcpAuthToken && strings.TrimSpace(input.Token) == "" {
		return errors.New("Paste an access token to connect " + preset.Name + ".")
	}
	return nil
}
