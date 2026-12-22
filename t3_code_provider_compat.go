package main

import (
	"slices"
	"strings"

	"github.com/tdewolff/parse/v2/js"
)

// A compact bundle can split a driver, probes and adapters into separate
// chunks. Follow static bindings in the inspected ASAR only. Never fetch,
// import or evaluate a module from the installation.
func (m *t3JSModule) providerBinding(expr js.IExpr) (*t3JSModule, string) {
	v := t3JSVar(expr)
	if v == nil || !m.parse() || (v.Decl != js.NoDecl && !slices.Contains(m.tree.Declared, v)) {
		return nil, ""
	}
	name := string(v.Name())
	if ref, imported := m.imports[name]; imported {
		return m.modules[ref.file].resolveExport(ref.symbol)
	}
	return m, name
}

func (m *t3JSModule) providerName(expr js.IExpr) string {
	_, name := m.providerBinding(expr)
	return name
}

// Match () => import("./chunk") with a literal referring to a sibling.
func (m *t3JSModule) providerChunk(loader js.IExpr) *t3JSModule {
	fn, ok := loader.(*js.ArrowFunc)
	if !ok || len(fn.Params.List) != 0 || fn.Params.Rest != nil || len(fn.Body.List) != 1 {
		return nil
	}
	call, ok := t3JSReturn(&fn.Body).(*js.CallExpr)
	if !ok || len(call.Args.List) != 1 {
		return nil
	}
	op, ok := call.X.(*js.LiteralExpr)
	file, relative := strings.CutPrefix(t3JSString(t3JSArg(call, 0)), "./")
	if !ok || op.TokenType != js.ImportToken || !relative || strings.ContainsAny(file, "/\\:") {
		return nil
	}
	return m.modules[file]
}

func t3ProviderGenerator(expr js.IExpr, trace string) *js.FuncDecl {
	call, ok := expr.(*js.CallExpr)
	if !ok || t3JSString(t3JSArg(call.X, 0)) != trace {
		return nil
	}
	fn, ok := t3JSArg(call, 0).(*js.FuncDecl)
	if !ok || !fn.Generator || len(fn.Body.List) == 0 {
		return nil
	}
	return fn
}

// A trace label alone cannot show that the wrapper consumes the supplied
// loader. Look for its fields on the wrapper's own parameter.
func t3ProviderLazyWrapper(expr js.IExpr, text bool) bool {
	trace := "ProviderAdapter.makeLazy"
	if text {
		trace = "ProviderTextGeneration.makeLazy"
	}
	fn := t3ProviderGenerator(expr, trace)
	if fn == nil || len(fn.Params.List) != 1 {
		return false
	}
	param, ok := fn.Params.List[0].Binding.(*js.Var)
	if !ok {
		return false
	}
	var load, module, create bool
	js.Walk(t3JSVisit(func(n js.INode) bool {
		if field, ok := n.(*js.DotExpr); ok && t3JSVar(field.X) == param {
			switch t3JSCode(field.Y) {
			case "load":
				load = true
			case "loadModule":
				module = true
			case "create":
				create = true
			}
		}
		return true
	}), &fn.Body)
	return text && load || !text && module && create
}

// Follow the adapter or text-generation factory returned by the live
// driver. Direct builds pass a ready instance. Lazy builds bind a named
// export to a callback that must call that exact binding. Retain the module
// and export to inspect the v1 adapter's internal environment merge.
func (d *t3CompactDriver) providerFactory(expr js.IExpr, symbol string, text bool) (js.IExpr, *t3JSModule, js.IExpr) {
	call := t3JSCall(expr)
	if call == nil {
		return nil, nil, nil
	}
	options := t3JSArg(call, 0)
	load, loader := t3JSField(options, "load"), t3JSField(options, "loadModule")
	if load == nil && loader == nil {
		return expr, nil, nil
	}
	owner, name := d.module.providerBinding(call.X)
	if owner == nil || t3JSVar(t3JSField(options, "driver")) != d.driverKind || len(call.Args.List) != 1 || !t3ProviderLazyWrapper(owner.values[name], text) {
		return nil, nil, nil
	}
	create := t3JSField(options, "create")
	if text {
		// load: effect(() => import(...)).pipe(flatMap(({make: f}) => f(...)))
		if loader != nil || create != nil {
			return nil, nil, nil
		}
		pipe, ok := load.(*js.CallExpr)
		if !ok || len(pipe.Args.List) != 1 {
			return nil, nil, nil
		}
		method, ok := pipe.X.(*js.DotExpr)
		if !ok || t3JSCode(method.Y) != "pipe" {
			return nil, nil, nil
		}
		loader, create = t3JSArg(method.X, 0), t3JSArg(t3JSArg(pipe, 0), 0)
	} else if load != nil {
		return nil, nil, nil
	}
	fn, ok := create.(*js.ArrowFunc)
	if !ok || len(fn.Params.List) != 1 || fn.Params.Rest != nil || fn.Params.List[0].Default != nil || len(fn.Body.List) != 1 {
		return nil, nil, nil
	}
	params, ok := fn.Params.List[0].Binding.(*js.BindingObject)
	if !ok || len(params.List) != 1 || params.Rest != nil {
		return nil, nil, nil
	}
	field := params.List[0]
	local, ok := field.Value.Binding.(*js.Var)
	if !ok || field.Key == nil || !field.Key.IsIdent([]byte(symbol)) || field.Value.Default != nil {
		return nil, nil, nil
	}
	result := t3JSReturn(&fn.Body)
	invoked := t3JSCall(result)
	if invoked == nil {
		return nil, nil, nil
	}
	target := invoked.X
	if symbol == "OpenCodeAdapterDriver" {
		method, ok := target.(*js.DotExpr)
		if !ok || t3JSCode(method.Y) != "create" {
			return nil, nil, nil
		}
		target = method.X
	}
	if t3JSVar(target) != local {
		return nil, nil, nil
	}
	module, export := d.module.providerChunk(loader).resolveExport(symbol)
	if module == nil {
		return nil, nil, nil
	}
	value := module.values[export]
	// Both v2 chunks export "make". Check the actual traced factory, not
	// just the public alias. Inspect the v1 adapter's create method separately.
	label := symbol
	if symbol == "make" {
		label = "OpenCode2Adapter.make"
		if text {
			label = "OpenCode2TextGeneration.make"
		}
	}
	if symbol != "OpenCodeAdapterDriver" && t3ProviderGenerator(value, label) == nil {
		return nil, nil, nil
	}
	return result, module, value
}
