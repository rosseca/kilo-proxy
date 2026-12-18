package main

import (
	"bytes"
	"html/template"
	"net/http"
	"strings"
	"sync"
)

// mcpCallbackPageCSP keeps the sign-in result page self-contained: inline
// styles and inline SVG only, no scripts, network loads or framing.
const mcpCallbackPageCSP = "default-src 'none'; style-src 'unsafe-inline'; img-src data:; frame-ancestors 'none'; base-uri 'none'; form-action 'none'"

var (
	mcpCallbackLogoOnce sync.Once
	mcpCallbackLogo     template.HTML
)

// mcpCallbackLogoSVG returns the embedded Kilo Proxy mark as trusted inline SVG.
func mcpCallbackLogoSVG() template.HTML {
	mcpCallbackLogoOnce.Do(func() {
		data, err := assets.ReadFile("ui/logo-mark.svg")
		if err != nil {
			return
		}
		svg := strings.Replace(string(data), "<svg ", `<svg class="logo" aria-hidden="true" `, 1)
		mcpCallbackLogo = template.HTML(svg) // #nosec G203 -- static asset embedded at build time.
	})
	return mcpCallbackLogo
}

type mcpCallbackPage struct {
	Title   string
	Heading string
	Message string
	Server  string
	Logo    template.HTML
	Success bool
}

var mcpCallbackTemplate = template.Must(template.New("mcp-callback").Parse(`<!DOCTYPE html>
<html lang="en">
<head>
<meta charset="utf-8">
<meta name="viewport" content="width=device-width, initial-scale=1">
<meta name="color-scheme" content="light dark">
<title>{{.Title}} · Kilo Proxy</title>
<style>
:root{--forest:#202720;--citrus:#e8f36a;--ivory:#f4f5ef;--ok:#2f9e5b;--err:#c8463b;--muted:#5d665d;--card:#ffffff;--line:#e3e6dc}
@media (prefers-color-scheme:dark){:root{--ivory:#151a15;--card:#1d241d;--line:#2d362d;--muted:#a4ada4}}
*{box-sizing:border-box}
body{margin:0;min-height:100vh;display:grid;place-items:center;background:var(--ivory);color:var(--forest);font:15px/1.5 -apple-system,BlinkMacSystemFont,"Segoe UI",Inter,Roboto,sans-serif;padding:24px}
@media (prefers-color-scheme:dark){body{color:#eef1e8}}
.card{width:100%;max-width:440px;background:var(--card);border:1px solid var(--line);border-radius:20px;padding:36px 32px 28px;text-align:center;box-shadow:0 18px 50px -24px rgba(32,39,32,.35)}
.brand{display:inline-flex;align-items:center;gap:10px;font-weight:600;letter-spacing:-.01em;margin-bottom:28px}
.logo{width:30px;height:30px}
@media (prefers-color-scheme:dark){.logo path[fill="#202720"]{fill:#eef1e8}}
.badge{width:76px;height:76px;margin:0 auto 20px;border-radius:50%;display:grid;place-items:center;animation:pop .35s ease-out}
.badge.ok{background:color-mix(in srgb,var(--ok) 14%,transparent);color:var(--ok)}
.badge.err{background:color-mix(in srgb,var(--err) 14%,transparent);color:var(--err)}
.badge svg{width:40px;height:40px}
.badge.ok path{stroke-dasharray:30;stroke-dashoffset:30;animation:draw .45s .15s ease-out forwards}
h1{margin:0 0 8px;font-size:22px;letter-spacing:-.02em}
p{margin:0;color:var(--muted)}
.server{display:inline-block;margin:14px 0 0;padding:4px 12px;border-radius:999px;background:var(--citrus);color:#202720;font-weight:600;font-size:13px}
.detail{margin-top:18px;padding:12px 14px;border-radius:12px;background:color-mix(in srgb,var(--err) 8%,transparent);color:inherit;font:13px/1.45 ui-monospace,SFMono-Regular,Menlo,monospace;text-align:left;word-break:break-word}
.hint{margin-top:24px;padding-top:18px;border-top:1px solid var(--line);font-size:13px}
@keyframes pop{from{transform:scale(.6);opacity:0}to{transform:scale(1);opacity:1}}
@keyframes draw{to{stroke-dashoffset:0}}
@media (prefers-reduced-motion:reduce){.badge,.badge.ok path{animation:none;stroke-dashoffset:0}}
</style>
</head>
<body>
<main class="card" role="main">
<div class="brand">{{.Logo}}<span>Kilo Proxy</span></div>
{{if .Success}}<div class="badge ok" aria-hidden="true"><svg viewBox="0 0 24 24" fill="none" stroke="currentColor" stroke-width="2.6" stroke-linecap="round" stroke-linejoin="round"><path d="M5 12.5l4.5 4.5L19 7.5"/></svg></div>
{{else}}<div class="badge err" aria-hidden="true"><svg viewBox="0 0 24 24" fill="none" stroke="currentColor" stroke-width="2.6" stroke-linecap="round"><path d="M7 7l10 10M17 7L7 17"/></svg></div>
{{end}}<h1>{{.Heading}}</h1>
{{if .Success}}<p>Kilo Proxy now holds the connection and shares it with every app it prepares.</p>
{{if .Server}}<span class="server">{{.Server}}</span>{{end}}
{{else}}<p>Kilo Proxy could not finish connecting{{if .Server}} to <strong>{{.Server}}</strong>{{end}}.</p>
{{if .Message}}<div class="detail">{{.Message}}</div>{{end}}
{{end}}<p class="hint">{{if .Success}}You can close this window and return to Kilo Proxy.{{else}}Close this window and try <strong>Connect</strong> again in Kilo Proxy → Settings → MCP servers.{{end}}</p>
</main>
</body>
</html>
`))

// writeMCPCallbackPage renders the branded sign-in result page. Message and
// server name are escaped by html/template; only the embedded logo is trusted.
func writeMCPCallbackPage(w http.ResponseWriter, status int, server, message string) {
	page := mcpCallbackPage{Server: server, Message: message, Logo: mcpCallbackLogoSVG(), Success: status == http.StatusOK}
	if page.Success {
		page.Title, page.Heading = "Connected", "Connected"
	} else {
		page.Title, page.Heading = "Sign-in failed", "Sign-in failed"
	}
	var body bytes.Buffer
	if err := mcpCallbackTemplate.Execute(&body, page); err != nil {
		http.Error(w, message, status)
		return
	}
	w.Header().Set("Content-Security-Policy", mcpCallbackPageCSP)
	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	w.WriteHeader(status)
	_, _ = w.Write(body.Bytes())
}
