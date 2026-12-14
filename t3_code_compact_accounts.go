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

func (d *t3CompactDriver) instanceEnvironment() (string, string) {
	var environment, merger string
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
			if len(call.Args.List) != 2 || base == nil || t3JSName(base.X) != "makeMuseEnvironment" {
				continue
			}
		} else if len(call.Args.List) != 1 {
			continue
		}
		if merge := t3JSName(call.X); d.module.instanceMerger(merge) {
			if environment != "" {
				// Don't let map iteration order select an ambiguous account.
				return "", ""
			}
			environment, merger = name, merge
		}
	}
	return environment, merger
}

func (d *t3CompactDriver) factoryOutput(field string) *js.CallExpr {
	return t3JSCall(d.locals[t3JSName(t3JSField(d.result, field))])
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
	if env == "" {
		return false
	}
	session := t3JSOptions(d.factoryOutput("orchestrationAdapter"), 0)
	text := d.factoryOutput("textGeneration")
	generation := t3JSOptions(text, 1)
	config := t3JSVar(t3JSField(session, "settings"))
	catalog := t3JSVar(t3JSField(session, "modelCatalog"))
	if config == nil || text == nil || t3JSVar(t3JSArg(text, 0)) != config || catalog == nil || t3JSVar(t3JSField(generation, "modelCatalog")) != catalog ||
		t3JSName(t3JSField(session, "environment")) != env || t3JSName(t3JSField(generation, "environment")) != env {
		return false
	}
	for _, value := range d.locals {
		options := t3JSOptions(t3JSCall(value), 0)
		if probe := t3JSCall(t3JSField(options, "checkProvider")); probe != nil && t3JSVar(t3JSArg(probe, 0)) == config && t3JSName(t3JSArg(probe, 1)) == env {
			return true
		}
	}
	return false
}

func (d *t3CompactDriver) hasOpenCode2() bool {
	adapter, text := d.factoryOutput("orchestrationAdapter"), d.factoryOutput("textGeneration")
	if adapter == nil || text == nil || t3JSName(adapter.X) != "selectOpenCodeRuntimeAdapter" || t3JSName(text.X) != "selectOpenCodeRuntimeTextGeneration" {
		return false
	}
	opts := t3JSOptions(adapter, 0)
	return t3JSField(opts, "v1") != nil && t3JSField(opts, "v2") != nil && len(text.Args.List) == 3 &&
		d.module.values["classifyOpenCodeCliVersion"] != nil && strings.Contains(t3JSCode(d.module.values["classifyOpenCodeProbeResponse"]), "/api/info")
}

func (d *t3CompactDriver) scopedOpenCode() bool {
	env, merge := d.instanceEnvironment()
	if env == "" {
		return false
	}
	selection := t3JSOptions(d.factoryOutput("orchestrationAdapter"), 0)
	text := d.factoryOutput("textGeneration")
	if text == nil || !d.openCodeProbe(selection, env) || !d.openCodeAdapter(selection, merge) {
		return false
	}
	// The v1 text generator owns a different server from interactive v1.
	// Both v2 operations must use the same scoped server.
	first := t3JSService(t3JSArg(text, 1), "OpenCodeServerOwner")
	second := t3JSService(t3JSArg(text, 2), "OpenCode2Server")
	if first == "" || second == "" || first == second || second != t3JSService(t3JSField(selection, "v2"), "OpenCode2Server") {
		return false
	}
	for _, key := range []string{first, second} {
		opts := t3JSOptions(t3JSCall(d.locals[key]), 0)
		if t3JSField(opts, "binaryPath") == nil || t3JSField(opts, "directory") == nil || t3JSName(t3JSField(opts, "environment")) != env {
			return false
		}
	}
	return true
}

func t3JSService(expr js.IExpr, service string) string {
	y, ok := expr.(*js.YieldExpr)
	if !ok || !y.Generator {
		return ""
	}
	pipe, ok := y.X.(*js.CallExpr)
	if !ok {
		return ""
	}
	method, ok := pipe.X.(*js.DotExpr)
	if !ok || t3JSCode(method.Y) != "pipe" {
		return ""
	}
	for _, arg := range pipe.Args.List {
		if t3JSName(t3JSArg(arg.Value, 0)) == service {
			return t3JSName(t3JSArg(arg.Value, 1))
		}
	}
	return ""
}

func (d *t3CompactDriver) openCodeProbe(selection js.IExpr, env string) bool {
	probe := t3JSCall(d.locals[t3JSName(t3JSField(selection, "probe"))])
	if probe == nil || t3JSName(probe.X) != "makeOpenCodeRuntimeProbe" {
		return false
	}
	invoke := t3JSCall(t3JSArg(probe, 0))
	if invoke == nil {
		return false
	}
	wrapped := t3JSCall(t3JSArg(invoke, 0))
	if wrapped == nil || t3JSName(t3JSArg(wrapped, 0)) != env || !d.module.probeEnvironment(t3JSName(wrapped.X)) {
		return false
	}
	wrapper, ok := d.locals[t3JSName(invoke.X)].(*js.ArrowFunc)
	if !ok || len(wrapper.Params.List) != 1 {
		return false
	}
	param, ok := wrapper.Params.List[0].Binding.(*js.Var)
	inner := t3JSCall(t3JSReturn(&wrapper.Body))
	if !ok || inner == nil || t3JSName(inner.X) != "probeOpenCodeRuntime" || t3JSVar(t3JSArg(inner, 1)) != param {
		return false
	}
	fallback := d.locals[t3JSName(t3JSField(selection, "resolve"))]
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

func (d *t3CompactDriver) openCodeAdapter(selection js.IExpr, merge string) bool {
	instance := t3JSCall(d.locals[t3JSName(t3JSField(selection, "v1"))])
	if instance == nil || t3JSVar(t3JSField(t3JSOptions(instance, 0), "environment")) != d.env {
		return false
	}
	method, ok := instance.X.(*js.DotExpr)
	if !ok || t3JSCode(method.Y) != "create" {
		return false
	}
	owner, adapter := d.module.resolve(t3JSName(method.X))
	if owner != d.module {
		return false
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
	if mix == nil || t3JSName(mix.X) != merge {
		return false
	}
	source, ok := t3JSArg(mix, 0).(*js.DotExpr)
	return ok && t3JSVar(source.X) == param && t3JSCode(source.Y) == "environment"
}
