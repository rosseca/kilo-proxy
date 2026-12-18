//go:build desktop

package main

import (
	"encoding/json"
	"net/url"
	"strings"
	"time"

	"gioui.org/layout"
)

// Settings → MCP servers: the desktop front end of the MCP gateway. It uses
// the same admin API as the browser panel and headless clients.

// A colon cannot occur in a saved server ID (including one named "new").
const mcpNewServerEditor = ":new"

type nativeMCPState struct {
	revision         uint64
	loaded           bool
	loadedAt         time.Time
	servers          []mcpServerView
	presets          []mcpPreset
	connecting       string // Token preset whose token field is open.
	login            mcpLoginView
	authorizationURL string
	editing          string // "", mcpNewServerEditor or a server ID.
	pollScheduled    bool
}

type nativeMCPResponse struct {
	Servers          []mcpServerView `json:"servers"`
	Presets          []mcpPreset     `json:"presets"`
	Saved            string          `json:"saved"`
	Login            mcpLoginView    `json:"login"`
	AuthorizationURL string          `json:"authorizationURL"`
	Imported         []string        `json:"imported"`
	Warning          string          `json:"warning"`
}

func (u *nativeUI) acceptMCP(raw json.RawMessage) nativeMCPResponse {
	var response nativeMCPResponse
	if json.Unmarshal(raw, &response) == nil {
		u.mcp.servers, u.mcp.presets, u.mcp.login, u.mcp.loaded = response.Servers, response.Presets, response.Login, true
		if response.Login.Status != "pending" {
			u.mcp.authorizationURL = ""
		}
	}
	return response
}

func (u *nativeUI) loadMCP() {
	if u.busy["GET"+mcpServersEndpoint] {
		return
	}
	u.mcp.loadedAt = time.Now()
	revision := u.mcp.revision
	u.clientRequest("GET", mcpServersEndpoint, nil, func(raw json.RawMessage, err error) {
		// A response started before a write must not undo the newer view.
		if revision != u.mcp.revision {
			return
		}
		// A failed load is not retried on every frame; the next action or a
		// pending sign-in loads the list again.
		u.mcp.loaded = true
		if err != nil {
			u.noticeError(err)
			return
		}
		u.acceptMCP(raw)
	})
}

func (u *nativeUI) postMCP(path string, payload any, done func(nativeMCPResponse)) {
	u.clientRequest("POST", path, payload, func(raw json.RawMessage, err error) {
		if err != nil {
			u.noticeError(err)
			u.loadMCP()
			return
		}
		u.mcp.revision++
		response := u.acceptMCP(raw)
		if done != nil {
			done(response)
		}
		if response.Warning != "" {
			u.setNotice(nativeToneWarning, response.Warning)
		}
	})
}

// pollMCPLogin refreshes the list while a browser sign-in is pending.
func (u *nativeUI) pollMCPLogin() {
	if u.mcp.login.Status != "pending" || u.mcp.pollScheduled {
		return
	}
	u.mcp.pollScheduled = true
	time.AfterFunc(2*time.Second, func() {
		u.enqueue(func() {
			u.mcp.pollScheduled = false
			if u.page == "settings" || u.page == "connection" {
				u.loadMCP()
			}
		})
	})
}

func (u *nativeUI) startMCPLogin(id string) {
	u.postMCP(mcpLoginEndpoint, map[string]string{"id": id}, func(response nativeMCPResponse) {
		link, err := url.Parse(response.AuthorizationURL)
		if err != nil || link.Scheme != "https" && !(link.Scheme == "http" && mcpLoopbackHost(link.Hostname())) {
			u.setNotice(nativeToneWarning, u.tr("Could not start the MCP sign-in. Try again.", "No se pudo iniciar sesión en el servidor MCP. Vuelve a intentarlo."))
			return
		}
		u.mcp.authorizationURL = link.String()
		u.openValidatedExternalURL(u.mcp.authorizationURL)
	})
}

func (u *nativeUI) openMCPEditor(server *mcpServerView) {
	for _, field := range []string{"name", "url", "token", "clientId", "clientSecret", "scopes"} {
		u.setValue("mcp.edit."+field, "")
	}
	u.setValue("mcp.edit.auth", mcpAuthOAuth)
	u.mcp.editing = mcpNewServerEditor
	if server != nil {
		u.mcp.editing = server.ID
		u.setValue("mcp.edit.name", server.Name)
		u.setValue("mcp.edit.url", server.URL)
		u.setValue("mcp.edit.auth", server.Auth)
		u.setValue("mcp.edit.clientId", server.ClientID)
		u.setValue("mcp.edit.scopes", strings.Join(server.Scopes, " "))
	}
}

func (u *nativeUI) closeMCPEditor() {
	u.mcp.editing = ""
	u.setValue("mcp.edit.token", "")
	u.setValue("mcp.edit.clientSecret", "")
}

func (u *nativeUI) saveMCPEditor() {
	address := strings.TrimSpace(u.value("mcp.edit.url"))
	if address == "" {
		u.setNotice(nativeToneWarning, u.tr("Enter the MCP server URL.", "Introduce la URL del servidor MCP."))
		return
	}
	auth := u.value("mcp.edit.auth")
	payload := map[string]any{"name": strings.TrimSpace(u.value("mcp.edit.name")), "url": address, "auth": auth}
	if u.mcp.editing != mcpNewServerEditor {
		payload["id"] = u.mcp.editing
	}
	switch auth {
	case mcpAuthToken:
		if token := strings.TrimSpace(u.value("mcp.edit.token")); token != "" {
			payload["token"] = token
		}
	case mcpAuthOAuth:
		payload["clientId"] = strings.TrimSpace(u.value("mcp.edit.clientId"))
		if secret := strings.TrimSpace(u.value("mcp.edit.clientSecret")); secret != "" {
			payload["clientSecret"] = secret
		}
		if scopes := strings.Fields(u.value("mcp.edit.scopes")); len(scopes) > 0 {
			payload["scopes"] = scopes
		}
	}
	u.postMCP(mcpServerSaveEndpoint, payload, func(response nativeMCPResponse) {
		u.closeMCPEditor()
		if response.Warning == "" {
			u.setNotice(nativeToneSuccess, u.tr("MCP server saved. Prepared agents were updated.", "Servidor MCP guardado. Se actualizaron los agentes preparados."))
		}
	})
}

func (u *nativeUI) mcpEditor(editable bool, existing *mcpServerView) layout.Widget {
	auth := u.value("mcp.edit.auth")
	fields := []layout.Widget{
		u.disabled(editable, u.field("mcp.edit.name", u.tr("Name", "Nombre"), "Atlassian", false)),
		u.disabled(editable, u.field("mcp.edit.url", u.tr("Server URL", "URL del servidor"), "https://mcp.example.com/mcp", false)),
		u.uxsRadioList("mcp.edit.auth:", []nativeChoice{
			{Value: mcpAuthOAuth, Label: u.tr("Sign in with OAuth", "Iniciar sesión con OAuth")},
			{Value: mcpAuthToken, Label: u.tr("Access token", "Token de acceso")},
			{Value: mcpAuthNone, Label: u.tr("No authentication", "Sin autenticación")},
		}, auth, editable, func(next string) { u.setValue("mcp.edit.auth", next) }),
	}
	switch auth {
	case mcpAuthToken:
		hint := ""
		if existing != nil && existing.Auth == mcpAuthToken && existing.HasSecret && existing.URL == strings.TrimSpace(u.value("mcp.edit.url")) {
			hint = u.tr("Leave blank to keep the saved token", "Deja vacío para conservar el token guardado")
		}
		fields = append(fields, u.disabled(editable, u.field("mcp.edit.token", u.tr("Access token", "Token de acceso"), hint, true)))
	case mcpAuthOAuth:
		fields = append(fields,
			u.disabled(editable, u.field("mcp.edit.scopes", u.tr("Scopes (optional)", "Scopes (opcional)"), "openid email", false)),
			u.disabled(editable, u.field("mcp.edit.clientId", u.tr("OAuth client ID (optional)", "ID de cliente OAuth (opcional)"), "", false)),
			u.disabled(editable, u.field("mcp.edit.clientSecret", u.tr("OAuth client secret (optional)", "Secreto de cliente OAuth (opcional)"), "", true)),
			u.note(u.tr("Leave the client empty when the server supports dynamic registration.", "Deja el cliente vacío si el servidor admite registro dinámico.")),
		)
	}
	fields = append(fields, u.pills(
		u.disabled(editable, u.primaryButton("mcp.edit.save", u.tr("Save", "Guardar"), u.saveMCPEditor)),
		u.disabled(editable, u.button("mcp.edit.cancel", u.tr("Cancel", "Cancelar"), u.closeMCPEditor)),
	))
	return u.column(fields...)
}

func (u *nativeUI) mcpServerRow(server mcpServerView, editable bool) layout.Widget {
	pending := u.mcp.login.Status == "pending" && u.mcp.login.ServerID == server.ID
	tone, label := nativeToneSuccess, u.tr("Connected", "Conectado")
	switch {
	case pending:
		tone, label = nativeToneInfo, u.tr("Waiting for browser sign-in", "Esperando el inicio de sesión en el navegador")
	case !server.Enabled:
		tone, label = nativeToneNeutral, u.tr("Off", "Desactivado")
	case server.Error != "":
		tone, label = nativeToneWarning, u.tr("Needs attention", "Requiere atención")
	case !server.Connected && server.Auth == mcpAuthOAuth:
		tone, label = nativeToneWarning, u.tr("Not signed in", "Sin iniciar sesión")
	case !server.Connected:
		tone, label = nativeToneWarning, u.tr("Missing token", "Falta el token")
	}
	value := []layout.Widget{
		u.uxsValue(u.uxsStatus(tone, label, ""), server.URL),
		u.disabled(editable, u.uxsToggle("mcp.enabled."+server.ID, u.tr("Share with agents", "Compartir con los agentes"), "", server.Enabled, func(on bool) {
			u.postMCP(mcpServerSaveEndpoint, map[string]any{"id": server.ID, "name": server.Name, "url": server.URL, "auth": server.Auth, "scopes": server.Scopes, "clientId": server.ClientID, "enabled": on}, nil)
		})),
	}
	actions := []layout.Widget{}
	if server.Auth == mcpAuthOAuth && !pending {
		connect := u.tr("Sign in", "Iniciar sesión")
		if server.Connected {
			connect = u.tr("Reconnect", "Volver a conectar")
		}
		actions = append(actions, u.disabled(editable, u.button("mcp.login."+server.ID, connect, func() { u.startMCPLogin(server.ID) })))
	}
	actions = append(actions,
		u.disabled(editable, u.button("mcp.copy."+server.ID, u.tr("Copy local URL", "Copiar URL local"), func() { u.copy(server.GatewayURL) })),
		u.disabled(editable, u.button("mcp.edit."+server.ID, u.tr("Edit", "Editar"), func() { u.openMCPEditor(&server) })),
	)
	if server.Auth == mcpAuthOAuth && server.Connected {
		actions = append(actions, u.disabled(editable, u.dangerButton("mcp.logout."+server.ID, u.tr("Sign out", "Cerrar sesión"), func() {
			u.postMCP(mcpLogoutEndpoint, map[string]string{"id": server.ID}, nil)
		})))
	}
	actions = append(actions, u.disabled(editable, u.dangerButton("mcp.delete."+server.ID, u.tr("Remove", "Quitar"), func() {
		u.postMCP(mcpServerDeleteEndpoint, map[string]string{"id": server.ID}, func(nativeMCPResponse) {
			if u.mcp.editing == server.ID {
				u.closeMCPEditor()
			}
		})
	})))
	value = append(value, u.pills(actions...))
	var below []layout.Widget
	if server.Error != "" {
		below = append(below, u.message(nativeToneWarning, server.Error))
	}
	if pending {
		buttons := []layout.Widget{}
		if link := u.mcp.authorizationURL; link != "" {
			buttons = append(buttons, u.button("mcp.open-login."+server.ID, u.tr("Open sign-in page", "Abrir la página de acceso"), func() { u.openValidatedExternalURL(link) }))
		}
		buttons = append(buttons, u.button("mcp.cancel-login."+server.ID, u.tr("Cancel sign-in", "Cancelar el inicio de sesión"), func() {
			u.postMCP(mcpLoginCancelEndpoint, map[string]any{}, nil)
		}))
		below = append(below, u.column(u.note(u.tr("Finish signing in in your browser.", "Termina de iniciar sesión en el navegador.")), u.pills(buttons...)))
	} else if u.mcp.login.Status == "error" && u.mcp.login.ServerID == server.ID && u.mcp.login.Error != "" {
		below = append(below, u.message(nativeToneWarning, u.mcp.login.Error))
	}
	if u.mcp.editing == server.ID {
		below = append(below, u.mcpEditor(editable, &server))
	}
	var panel layout.Widget
	if len(below) > 0 {
		panel = u.column(below...)
	}
	name := server.Name
	if name == "" {
		name = server.ID
	}
	return u.uxsRow(name, mcpGatewayEntryName(server.ID), u.column(value...), nil, panel)
}

func (u *nativeUI) mcpServersPanel() layout.Widget {
	// Reload while the section is on screen so servers added or signed in
	// elsewhere (browser panel, headless API) show up without a restart.
	if !u.mcp.loaded || time.Since(u.mcp.loadedAt) > mcpPanelRefresh {
		u.loadMCP()
	}
	u.pollMCPLogin()
	editable := !u.busy["POST"+mcpServerSaveEndpoint] && !u.busy["POST"+mcpServerDeleteEndpoint] && !u.busy["POST"+mcpLoginEndpoint] && !u.busy["POST"+mcpImportEndpoint] && !u.busy["POST"+mcpLogoutEndpoint] && !u.busy["POST"+mcpLoginCancelEndpoint]
	rows := []layout.Widget{}
	for _, server := range u.mcp.servers {
		rows = append(rows, u.mcpServerRow(server, editable))
	}
	if len(u.mcp.servers) == 0 {
		rows = append(rows, u.uxsRow(u.tr("No servers yet", "Aún no hay servidores"), "", u.uxsValue(u.uxsPlain(u.tr(
			"Connect a suggested server below or add your own.",
			"Conecta uno de los servidores sugeridos o añade el tuyo."))), nil, nil))
	}
	var add layout.Widget
	if u.mcp.editing == mcpNewServerEditor {
		add = u.mcpEditor(editable, nil)
	}
	rows = append(rows, u.uxsRow(
		u.tr("Add a server", "Añadir un servidor"),
		u.tr("Remote MCP servers over HTTPS", "Servidores MCP remotos por HTTPS"),
		u.uxsValue(u.uxsPlain(u.tr(
			"Sign in once for Codex, Claude Code, OpenCode 1 and Oh My Pi. Prepare T3 Code or Synara again to update their Kilo Codex profiles.",
			"Inicia sesión una vez para Codex, Claude Code, OpenCode 1 y Oh My Pi. Vuelve a preparar T3 Code o Synara para actualizar sus perfiles de Codex con Kilo."))),
		u.uxsActions(
			u.disabled(editable && u.mcp.editing != mcpNewServerEditor, u.button("mcp.add", u.tr("Add server", "Añadir servidor"), func() { u.openMCPEditor(nil) })),
			u.disabled(editable, u.button("mcp.import", u.tr("Import from Codex", "Importar de Codex"), func() {
				u.postMCP(mcpImportEndpoint, map[string]any{}, func(response nativeMCPResponse) {
					if len(response.Imported) == 0 {
						u.setNotice(nativeToneNeutral, u.tr("No new remote MCP servers were found in ~/.codex/config.toml.", "No se encontraron servidores MCP remotos nuevos en ~/.codex/config.toml."))
						return
					}
					u.setNotice(nativeToneSuccess, u.tr("Imported: ", "Importados: ")+strings.Join(response.Imported, ", ")+u.tr(". Sign in to each server.", ". Inicia sesión en cada servidor."))
				})
			})),
		),
		add,
	))
	blocks := []layout.Widget{u.uxsBlock(u.tr("MCP servers", "Servidores MCP"), u.tr("shared with your agents", "compartidos con tus agentes"), rows...)}
	if len(u.mcp.presets) > 0 {
		suggested := []layout.Widget{}
		for _, preset := range u.mcp.presets {
			suggested = append(suggested, u.mcpPresetRow(preset, editable))
		}
		blocks = append(blocks, u.uxsBlock(u.tr("Suggested servers", "Servidores sugeridos"), u.tr("one click to connect", "conéctalos con un clic"), suggested...))
	}
	return u.column(blocks...)
}

const mcpPanelRefresh = 5 * time.Second

// connectMCPPreset adds a preset and, for OAuth presets, opens the sign-in
// page straight away so connecting takes a single click.
func (u *nativeUI) connectMCPPreset(preset mcpPreset) {
	payload := map[string]string{"preset": preset.ID}
	if preset.Auth == mcpAuthToken {
		token := strings.TrimSpace(u.value("mcp.preset.token." + preset.ID))
		if token == "" {
			u.setNotice(nativeToneWarning, u.tr("Paste the access token first.", "Pega primero el token de acceso."))
			return
		}
		payload["token"] = token
	}
	u.postMCP(mcpServerSaveEndpoint, payload, func(response nativeMCPResponse) {
		u.setValue("mcp.preset.token."+preset.ID, "")
		u.mcp.connecting = ""
		if preset.Auth == mcpAuthOAuth && response.Saved != "" {
			u.startMCPLogin(response.Saved)
			return
		}
		u.setNotice(nativeToneSuccess, preset.Name+u.tr(" connected. Prepared agents were updated.", " conectado. Se actualizaron los agentes preparados."))
	})
}

func (u *nativeUI) mcpPresetRow(preset mcpPreset, editable bool) layout.Widget {
	busy := u.mcp.login.Status == "pending"
	var panel layout.Widget
	actions := []layout.Widget{}
	if preset.Auth == mcpAuthToken {
		if u.mcp.connecting == preset.ID {
			buttons := []layout.Widget{u.disabled(editable, u.primaryButton("mcp.preset.save."+preset.ID, u.tr("Connect", "Conectar"), func() { u.connectMCPPreset(preset) }))}
			if preset.TokenURL != "" {
				link := preset.TokenURL
				buttons = append(buttons, u.button("mcp.preset.token-link."+preset.ID, u.tr("Create a token", "Crear un token"), func() { u.openValidatedExternalURL(link) }))
			}
			buttons = append(buttons, u.button("mcp.preset.cancel."+preset.ID, u.tr("Cancel", "Cancelar"), func() { u.mcp.connecting = ""; u.setValue("mcp.preset.token."+preset.ID, "") }))
			panel = u.column(
				u.disabled(editable, u.field("mcp.preset.token."+preset.ID, u.tr("Access token", "Token de acceso"), "github_pat_…", true)),
				u.note(u.tr("Kilo Proxy keeps the token in the system credential store; agents never see it.", "Kilo Proxy guarda el token en el almacén de credenciales del sistema; los agentes nunca lo ven.")),
				u.pills(buttons...),
			)
		} else {
			actions = append(actions, u.disabled(editable, u.primaryButton("mcp.preset."+preset.ID, u.tr("Connect", "Conectar"), func() { u.mcp.connecting = preset.ID })))
		}
	} else {
		actions = append(actions, u.disabled(editable && !busy, u.primaryButton("mcp.preset."+preset.ID, u.tr("Connect", "Conectar"), func() { u.connectMCPPreset(preset) })))
	}
	how := u.tr("Sign in with your account", "Inicia sesión con tu cuenta")
	if preset.Auth == mcpAuthToken {
		how = u.tr("Personal access token", "Token de acceso personal")
	}
	var actionRow layout.Widget
	if len(actions) > 0 {
		actionRow = u.uxsActions(actions...)
	}
	return u.uxsRow(preset.Name, preset.Description, u.uxsValue(u.uxsPlain(how)), actionRow, panel)
}
