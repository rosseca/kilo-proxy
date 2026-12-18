//go:build desktop

package main

import "testing"

func TestNativeMCPEditorRoundTrip(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)
	t.Setenv("USERPROFILE", home)
	t.Setenv("CODEX_HOME", "")
	u := nativeTestUI(t)
	u.openMCPEditor(nil)
	u.setValue("mcp.edit.name", "New")
	u.setValue("mcp.edit.url", "https://service.test/mcp")
	u.setValue("mcp.edit.auth", mcpAuthToken)
	u.setValue("mcp.edit.token", "fixture")
	save := func() {
		t.Helper()
		u.saveMCPEditor()
		nativeTestWait(t, u, func() bool { return !u.busy["POST"+mcpServerSaveEndpoint] })
		if len(u.mcp.servers) != 1 || u.mcp.servers[0].ID != "new" || !u.mcp.servers[0].Connected || u.mcp.editing != "" || u.value("mcp.edit.token") != "" {
			t.Fatalf("save failed or left a duplicate, disconnected server or open editor: %s", u.notice)
		}
	}
	save()
	u.openMCPEditor(&u.mcp.servers[0])
	u.setValue("mcp.edit.name", "Renamed")
	save()
	if u.mcp.servers[0].Name != "Renamed" {
		t.Fatal("server not renamed")
	}
	u.openMCPEditor(nil)
	u.setValue("mcp.edit.clientSecret", "temporary")
	u.closeMCPEditor()
	if u.value("mcp.edit.clientSecret") != "" {
		t.Fatal("cancel left the client secret in the editor")
	}
}
