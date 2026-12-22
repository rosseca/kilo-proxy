package main

import (
	"bytes"
	"slices"
	"strings"

	"github.com/tdewolff/parse/v2/js"
)

// Compact builds change both module filenames and local names on unrelated
// edits. Follow registry -> factory -> instance environment instead of
// identifying the server by its release or a digest of every JS chunk.
func inspectT3CompactDrivers(inst *t3CodeInstallation, sources map[string][]byte) {
	modules := parseT3Modules(sources)
	found := map[string]*t3CompactDriver{}
	var registrations int
	var spread bool
	for file, source := range sources {
		if !bytes.Contains(source, []byte("configMap")) || !bytes.Contains(source, []byte("hasDefaultInstance")) {
			continue
		}
		m := modules[file]
		if !m.parse() {
			continue
		}
		for registry, uses := range m.driverRegistries() {
			registrations += uses
			for _, entry := range registry.List {
				if entry.Spread {
					spread = true
					continue
				}
				if driver := m.driver(entry.Value); driver != nil {
					if _, duplicate := found[driver.kind]; duplicate {
						found[driver.kind] = nil
					} else {
						found[driver.kind] = driver
					}
				}
			}
		}
	}
	if len(found) == 0 {
		return
	}
	// Legacy declarations may remain in an unrelated chunk. Once the live
	// compact registry is identified, use its drivers and account checks as
	// a unit. Never combine providers or grants from different registries.
	inst.SupportedProviders = nil
	inst.OpenCode2Supported, inst.OpenCodeKiloSupported, inst.MuseKiloSupported = false, false, false
	if registrations != 1 || spread {
		return
	}
	for _, p := range t3CodeOptionalProviders {
		if found[p.ID] != nil {
			inst.SupportedProviders = append(inst.SupportedProviders, p)
		}
	}
	if found[t3CodeACPRegistryDriver] != nil {
		inst.SupportedProviders = append(inst.SupportedProviders, t3CodeKiloACPSupport)
	}
	if d := found["opencode"]; d != nil {
		inst.OpenCode2Supported = d.hasOpenCode2()
		inst.OpenCodeKiloSupported = inst.OpenCode2Supported && d.scopedOpenCode()
	}
	if d := found["muse"]; d != nil {
		inst.MuseKiloSupported = d.scopedMuse()
	}
}

// The usage reader list also contains most drivers. Only take an array
// consumed both by default-instance synthesis and by the registry factory.
func (m *t3JSModule) driverRegistries() map[*js.ArrayExpr]int {
	candidates := make(map[*js.Var]bool)
	live := make(map[*js.Var]int)
	js.Walk(t3JSVisit(func(n js.INode) bool {
		switch v := n.(type) {
		case *js.ForOfStmt:
			if id := t3JSVar(v.Value); id != nil && slices.Contains(m.tree.Declared, id) {
				if _, ok := m.values[string(id.Name())].(*js.ArrayExpr); ok {
					if t3JSDefaultInstances(v) {
						candidates[id] = true
					}
				}
			}
		case *js.CallExpr:
			arg := t3JSArg(v, 0)
			if id := t3JSVar(t3JSField(arg, "drivers")); id != nil && t3JSField(arg, "configMap") != nil {
				live[id]++
			}
		}
		return true
	}), m.tree)
	result := make(map[*js.ArrayExpr]int)
	for v := range candidates {
		if registry, ok := m.values[string(v.Name())].(*js.ArrayExpr); ok && live[v] > 0 {
			result[registry] = live[v]
		}
	}
	return result
}

func t3JSDefaultInstances(loop *js.ForOfStmt) bool {
	decl, ok := loop.Init.(*js.VarDecl)
	if !ok || len(decl.List) != 1 {
		return false
	}
	item, ok := decl.List[0].Binding.(*js.Var)
	if !ok {
		return false
	}
	var kind, metadata bool
	js.Walk(t3JSVisit(func(n js.INode) bool {
		if access, ok := n.(*js.DotExpr); ok {
			switch t3JSCode(access.Y) {
			case "driverKind":
				kind = kind || t3JSVar(access.X) == item
			case "hasDefaultInstance":
				base, ok := access.X.(*js.DotExpr)
				metadata = metadata || ok && t3JSVar(base.X) == item && t3JSCode(base.Y) == "metadata"
			}
		}
		return true
	}), loop.Body)
	return kind && metadata
}

func t3JSVar(v js.IExpr) *js.Var {
	id, _ := v.(*js.Var)
	for id != nil && id.Link != nil {
		id = id.Link
	}
	return id
}

func t3JSArg(expr js.IExpr, i int) js.IExpr {
	if call, ok := expr.(*js.CallExpr); ok && i < len(call.Args.List) && !call.Args.List[i].Rest {
		return call.Args.List[i].Value
	}
	return nil
}

func t3JSReturn(block *js.BlockStmt) js.IExpr {
	if len(block.List) > 0 {
		if ret, ok := block.List[len(block.List)-1].(*js.ReturnStmt); ok {
			return ret.Value
		}
	}
	return nil
}

func t3JSString(e js.IExpr) string {
	switch v := e.(type) {
	case *js.LiteralExpr:
		if v.TokenType == js.StringToken {
			return string(v.Data[1 : len(v.Data)-1])
		}
	case *js.TemplateExpr:
		if v.Tag == nil && len(v.List) == 0 && len(v.Tail) >= 2 {
			return string(v.Tail[1 : len(v.Tail)-1])
		}
	}
	return ""
}

type t3CompactDriver struct {
	module     *t3JSModule
	kind       string
	driverKind *js.Var
	env        *js.Var
	bindings   map[string]*js.Var
	locals     map[string]js.IExpr
	result     js.IExpr
}

func (m *t3JSModule) driver(obj js.IExpr) *t3CompactDriver {
	if alias := t3JSName(obj); alias != "" {
		m, obj = m.resolve(alias)
		if m == nil {
			return nil
		}
	}
	kindName := t3JSName(t3JSField(obj, "driverKind"))
	kind, ok := m.values[kindName].(*js.CallExpr)
	if !ok || !strings.HasSuffix(t3JSCode(kind.X), ".make") || len(kind.Args.List) != 1 {
		return nil
	}
	id := t3JSString(t3JSArg(kind, 0))
	label := map[string]string{"cursor": "Cursor", "grok": "Grok", "opencode": "OpenCode", "antigravity": "Antigravity", "muse": "Muse", "pi": "Pi", "acpRegistry": "AcpRegistry"}[id]
	multi := t3JSCode(t3JSField(t3JSField(obj, "metadata"), "supportsMultipleInstances"))
	if label == "" || (multi != "!0" && multi != "true") {
		return nil
	}

	// A real schema supplies the decoder for this driver's default config.
	schema := t3JSVar(t3JSField(obj, "configSchema"))
	defaults, ok := t3JSField(obj, "defaultConfig").(*js.ArrowFunc)
	if !ok || schema == nil {
		return nil
	}
	fill, ok := t3JSReturn(&defaults.Body).(*js.CallExpr)
	if !ok || t3JSCode(t3JSArg(fill, 0)) != "{}" || t3JSVar(t3JSArg(m.values[t3JSName(fill.X)], 0)) != schema {
		return nil
	}

	create, ok := t3JSField(obj, "create").(*js.CallExpr)
	if !ok || !strings.EqualFold(t3JSString(t3JSArg(create.X, 0)), label+"Driver.create") {
		return nil
	}
	fn, ok := t3JSArg(create, 0).(*js.FuncDecl)
	if !ok || !fn.Generator || len(fn.Params.List) != 1 || len(fn.Body.List) == 0 {
		return nil
	}
	params, ok := fn.Params.List[0].Binding.(*js.BindingObject)
	if !ok || params.Rest != nil {
		return nil
	}
	var env *js.Var
	for _, p := range params.List {
		if p.Key != nil && p.Key.IsIdent([]byte("environment")) && p.Value.Default == nil {
			env, _ = p.Value.Binding.(*js.Var)
		}
	}
	if env == nil {
		return nil
	}
	// A deferred factory may reuse a short local name in a nested callback.
	// Keep lexical bindings so a shadow cannot stand in for the account.
	bindings := make(map[string]*js.Var)
	for _, v := range fn.Body.Declared {
		bindings[string(v.Name())] = v
	}
	return &t3CompactDriver{
		module: m, kind: id, driverKind: t3JSVar(t3JSField(obj, "driverKind")), env: env,
		bindings: bindings, locals: t3JSBindings(&fn.Body), result: t3JSReturn(&fn.Body),
	}
}
