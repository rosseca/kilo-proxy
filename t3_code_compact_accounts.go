package main

import (
	"strings"

	"github.com/tdewolff/parse/v2/js"
)

// Follow the input of Effect.pipe, not one of its error handlers.
func t3JSCall(expr js.IExpr) *js.CallExpr {
	if y, ok := expr.(*js.YieldExpr); ok && y.Generator {
		expr = y.X
	}
	call, ok := expr.(*js.CallExpr)
	if !ok {
		return nil
	}
	if method, ok := call.X.(*js.DotExpr); ok && t3JSCode(method.Y) == "pipe" {
		call, _ = method.X.(*js.CallExpr)
	}
	return call
}

func (d *t3CompactDriver) instanceEnvironment() (*js.Var, js.IExpr) {
	var environment *js.Var
	var merger js.IExpr
	for name, value := range d.locals {
		y, ok := value.(*js.YieldExpr)
		if !ok || !y.Generator {
			continue
		}
		call, ok := y.X.(*js.CallExpr)
		if !ok || t3JSVar(t3JSArg(call, 0)) != d.env {
			continue
		}
		if d.kind == "muse" {
			base := t3JSCall(t3JSArg(call, 1))
			if len(call.Args.List) != 2 || base == nil || d.module.providerName(base.X) != "makeMuseEnvironment" {
				continue
			}
		} else if len(call.Args.List) != 1 {
			continue
		}
		if owner, merge := d.module.providerBinding(call.X); owner != nil && owner.instanceMerger(merge) {
			if environment != nil || d.bindings[name] == nil {
				// Don't let map iteration order select an ambiguous account.
				return nil, nil
			}
			environment, merger = d.bindings[name], owner.values[merge]
		}
	}
	return environment, merger
}

func (d *t3CompactDriver) factoryOutput(field string) *js.CallExpr {
	return t3JSCall(d.output(field))
}

func (d *t3CompactDriver) output(field string) js.IExpr {
	ref := t3JSVar(t3JSField(d.result, field))
	if ref == nil || d.bindings[string(ref.Name())] != ref {
		return nil
	}
	return d.locals[string(ref.Name())]
}

// Two option objects contain conditional spreads (native logger and server
// password). Only allow those fields and never an environment override.
func t3JSOptions(call *js.CallExpr, index int) js.IExpr {
	if call == nil {
		return nil
	}
	obj, ok := t3JSArg(call, index).(*js.ObjectExpr)
	if !ok {
		return nil
	}
	result := &js.ObjectExpr{}
	for _, p := range obj.List {
		if !p.Spread {
			result.List = append(result.List, p)
			continue
		}
		branch, ok := p.Value.(*js.CondExpr)
		if !ok {
			return nil
		}
		for _, side := range []js.IExpr{branch.X, branch.Y} {
			part, ok := side.(*js.ObjectExpr)
			if !ok {
				return nil
			}
			for _, entry := range part.List {
				if entry.Name == nil || !(entry.Name.IsIdent([]byte("serverPassword")) || entry.Name.IsIdent([]byte("nativeEventLogger"))) {
					return nil
				}
			}
		}
	}
	return result
}

func (d *t3CompactDriver) scopedMuse() bool {
	env, _ := d.instanceEnvironment()
	if env == nil {
		return false
	}
	sessionCall, _, _ := d.providerFactory(d.output("orchestrationAdapter"), "makeMuseAdapter", false)
	textCall, _, _ := d.providerFactory(d.output("textGeneration"), "makeMuseTextGeneration", true)
	session := t3JSOptions(t3JSCall(sessionCall), 0)
	text := t3JSCall(textCall)
	generation := t3JSOptions(text, 1)
	config := t3JSVar(t3JSField(session, "settings"))
	catalog := t3JSVar(t3JSField(session, "modelCatalog"))
	if config == nil || text == nil || t3JSVar(t3JSArg(text, 0)) != config || catalog == nil || t3JSVar(t3JSField(generation, "modelCatalog")) != catalog ||
		t3JSVar(t3JSField(session, "environment")) != env || t3JSVar(t3JSField(generation, "environment")) != env {
		return false
	}
	for _, value := range d.locals {
		options := t3JSOptions(t3JSCall(value), 0)
		if probe := t3JSCall(t3JSField(options, "checkProvider")); probe != nil && t3JSVar(t3JSArg(probe, 0)) == config && t3JSVar(t3JSArg(probe, 1)) == env {
			return true
		}
	}
	return false
}

func (d *t3CompactDriver) hasOpenCode2() bool {
	adapter, text := d.factoryOutput("orchestrationAdapter"), d.factoryOutput("textGeneration")
	if adapter == nil || text == nil || d.module.providerName(adapter.X) != "selectOpenCodeRuntimeAdapter" || d.module.providerName(text.X) != "selectOpenCodeRuntimeTextGeneration" {
		return false
	}
	opts := t3JSOptions(adapter, 0)
	resolve := t3JSVar(t3JSField(opts, "resolve"))
	if resolve == nil || t3JSVar(t3JSArg(text, 0)) != resolve {
		return false
	}
	probe := t3JSCall(d.locals[t3JSName(t3JSField(opts, "probe"))])
	if probe == nil {
		return false
	}
	owner, name := d.module.providerBinding(probe.X)
	return t3JSField(opts, "v1") != nil && t3JSField(opts, "v2") != nil && len(text.Args.List) == 3 &&
		owner != nil && name == "makeOpenCodeRuntimeProbe" && strings.Contains(t3JSCode(owner.values["classifyOpenCodeProbeResponse"]), "/api/info") &&
		(owner.values["classifyOpenCodeCliVersion"] != nil || owner.inlineVersionProbe())
}

func (d *t3CompactDriver) scopedOpenCode() bool {
	env, merge := d.instanceEnvironment()
	if env == nil || merge == nil {
		return false
	}
	selection := t3JSOptions(d.factoryOutput("orchestrationAdapter"), 0)
	text := d.factoryOutput("textGeneration")
	if text == nil || !d.openCodeProbe(selection, env) || !d.openCodeAdapter(selection, merge) {
		return false
	}
	// The v1 text generator owns a different server from interactive v1.
	// Both v2 operations must use the same scoped server.
	first := d.service(t3JSArg(text, 1), "makeOpenCodeTextGeneration", "OpenCodeServerOwner", true)
	second := d.service(t3JSArg(text, 2), "make", "OpenCode2Server", true)
	if first == "" || second == "" || first == second || second != d.service(t3JSField(selection, "v2"), "make", "OpenCode2Server", false) {
		return false
	}
	for _, key := range []string{first, second} {
		opts := t3JSOptions(t3JSCall(d.locals[key]), 0)
		if t3JSField(opts, "binaryPath") == nil || t3JSField(opts, "directory") == nil || t3JSVar(t3JSField(opts, "environment")) != env {
			return false
		}
	}
	return true
}

func (d *t3CompactDriver) service(expr js.IExpr, symbol, service string, text bool) string {
	y, ok := expr.(*js.YieldExpr)
	if !ok || !y.Generator {
		return ""
	}
	inner, _, _ := d.providerFactory(y.X, symbol, text)
	pipe, ok := inner.(*js.CallExpr)
	if !ok {
		return ""
	}
	method, ok := pipe.X.(*js.DotExpr)
	if !ok || t3JSCode(method.Y) != "pipe" {
		return ""
	}
	var bound string
	for _, arg := range pipe.Args.List {
		if d.module.providerName(t3JSArg(arg.Value, 0)) == service {
			ref := t3JSVar(t3JSArg(arg.Value, 1))
			if bound != "" || ref == nil || d.bindings[string(ref.Name())] != ref {
				return ""
			}
			bound = string(ref.Name())
		}
	}
	return bound
}

func (d *t3CompactDriver) openCodeProbe(selection js.IExpr, env *js.Var) bool {
	probe := t3JSCall(d.locals[t3JSName(t3JSField(selection, "probe"))])
	if probe == nil {
		return false
	}
	owner, factory := d.module.providerBinding(probe.X)
	if owner == nil || factory != "makeOpenCodeRuntimeProbe" {
		return false
	}
	invoke := t3JSCall(t3JSArg(probe, 0))
	if invoke == nil {
		return false
	}
	wrapped := t3JSCall(t3JSArg(invoke, 0))
	if wrapped == nil || t3JSVar(t3JSArg(wrapped, 0)) != env {
		return false
	}
	if owner, name := d.module.providerBinding(wrapped.X); owner == nil || !owner.probeEnvironment(name) {
		return false
	}
	wrapper, ok := d.locals[t3JSName(invoke.X)].(*js.ArrowFunc)
	if !ok || len(wrapper.Params.List) != 1 {
		return false
	}
	param, ok := wrapper.Params.List[0].Binding.(*js.Var)
	inner := t3JSCall(t3JSReturn(&wrapper.Body))
	if !ok || inner == nil || t3JSVar(t3JSArg(inner, 1)) != param {
		return false
	}
	if module, name := d.module.providerBinding(inner.X); module != owner || name != "probeOpenCodeRuntime" {
		return false
	}
	fallback := d.locals[t3JSName(t3JSField(selection, "resolve"))]
	if fallback == nil {
		return false
	}
	valid := false
	matches := 0
	js.Walk(t3JSVisit(func(n js.INode) bool {
		if obj, ok := n.(*js.ObjectExpr); ok {
			if f, ok := t3JSField(obj, "onNone").(*js.ArrowFunc); ok {
				call := t3JSCall(t3JSReturn(&f.Body))
				matches++
				valid = call != nil && t3JSVar(call.X) == t3JSVar(invoke.X) && t3JSVar(t3JSArg(call, 0)) == t3JSVar(t3JSArg(wrapped, 0))
			}
		}
		return true
	}), fallback)
	return valid && matches == 1
}

func (d *t3CompactDriver) openCodeAdapter(selection js.IExpr, merge js.IExpr) bool {
	raw, owner, adapter := d.providerFactory(d.locals[t3JSName(t3JSField(selection, "v1"))], "OpenCodeAdapterDriver", false)
	instance := t3JSCall(raw)
	if instance == nil || t3JSVar(t3JSField(t3JSOptions(instance, 0), "environment")) != d.env {
		return false
	}
	method, ok := instance.X.(*js.DotExpr)
	if !ok || t3JSCode(method.Y) != "create" {
		return false
	}
	if owner == nil {
		var name string
		owner, name = d.module.providerBinding(method.X)
		if owner == nil {
			return false
		}
		adapter = owner.values[name]
	}
	factory := t3JSField(adapter, "create")
	fn, ok := t3JSArg(factory, 0).(*js.FuncDecl)
	if !ok || !fn.Generator || len(fn.Params.List) != 1 {
		return false
	}
	param, ok := fn.Params.List[0].Binding.(*js.Var)
	if !ok {
		return false
	}
	opts := t3JSOptions(t3JSCall(t3JSReturn(&fn.Body)), 0)
	mix := t3JSCall(t3JSField(opts, "environment"))
	if mix == nil {
		return false
	}
	// Minifiers can bind the same imported merger to different local names.
	module, name := owner.providerBinding(mix.X)
	if module == nil || module.values[name] != merge {
		return false
	}
	source, ok := t3JSArg(mix, 0).(*js.DotExpr)
	return ok && t3JSVar(source.X) == param && t3JSCode(source.Y) == "environment"
}
