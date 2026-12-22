package main

import "github.com/tdewolff/parse/v2/js"

// In some bundles the CLI classifier is inlined. Check the binary branch of
// the live runtime probe. Both CLI and HTTP versions must reach the same
// classifier, and the CLI must supply its --version result.
func (m *t3JSModule) inlineVersionProbe() bool {
	// Match the complete dispatch, including the condition. A valid binary
	// probe in a dead branch must not count as a usable CLI.
	module, routes := m.environmentHelper("probeOpenCodeRuntime", `(config, env) =>
		config.serverUrl.trim().length > 0
			? http(config.serverUrl, config.serverPassword, env)
			: cli(config.binaryPath, env)`)
	if routes == nil {
		return false
	}
	httpOwner, httpName := module.providerBinding(routes["http"])
	if httpOwner == nil || t3ProviderGenerator(httpOwner.values[httpName], "probeOpenCodeServer") == nil {
		return false
	}
	owner, name := module.providerBinding(routes["cli"])
	if owner == nil {
		return false
	}
	fn := t3ProviderGenerator(owner.values[name], "probeOpenCodeBinary")
	if fn == nil || len(fn.Params.List) != 2 {
		return false
	}
	result := t3JSReturn(&fn.Body)
	if fallback, ok := result.(*js.BinaryExpr); ok && fallback.Op == js.OrToken {
		result = fallback.X
	}
	classify, ok := result.(*js.CallExpr)
	remote, okRemote := m.values["classifyOpenCodeProbeResponse"].(*js.FuncDecl)
	if !ok || !okRemote {
		return false
	}
	server := t3JSCall(t3JSReturn(&remote.Body))
	if server == nil || t3JSVar(server.X) == nil || t3JSVar(server.X) != t3JSVar(classify.X) {
		return false
	}
	_, bindings := owner.environmentHelper(t3JSName(classify.X), `function classify(version){
		let major=parse(version??"")?.major
		if(version&&major!==void 0)return {generation:major>=2?"v2":"v1",version:version}
	}`)
	if bindings == nil {
		return false
	}
	output := t3JSVar(t3JSArg(t3JSArg(classify, 0), 0))
	if output == nil {
		return false
	}
	command := t3JSCall(t3JSBindings(&fn.Body)[string(output.Name())])
	if command == nil {
		return false
	}
	method, ok := command.X.(*js.DotExpr)
	if !ok || t3JSCode(method.Y) != "runOpenCodeCommand" {
		return false
	}
	// A conditional spread provides the scoped environment when defined.
	options, ok := t3JSArg(command, 0).(*js.ObjectExpr)
	if !ok || len(options.List) != 3 || !options.List[2].Spread {
		return false
	}
	scope, ok := options.List[2].Value.(*js.CondExpr)
	if !ok || t3JSCode(scope.X) != "{}" {
		return false
	}
	override, ok := scope.Y.(*js.ObjectExpr)
	if !ok || len(override.List) != 1 || t3JSVar(t3JSField(override, "environment")) != fn.Params.List[1].Binding {
		return false
	}
	guard, ok := scope.Cond.(*js.BinaryExpr)
	if !ok || guard.Op != js.EqEqEqToken || t3JSVar(guard.X) != fn.Params.List[1].Binding || t3JSCode(guard.Y) != "void 0" {
		return false
	}
	fixed := &js.ObjectExpr{List: options.List[:2]}
	args, ok := t3JSField(fixed, "args").(*js.ArrayExpr)
	return ok && len(args.List) == 1 && !args.List[0].Spread && t3JSString(args.List[0].Value) == "--version" && t3JSVar(t3JSField(fixed, "binaryPath")) == fn.Params.List[0].Binding
}
