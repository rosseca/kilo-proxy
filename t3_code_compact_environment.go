package main

import (
	"strings"

	"github.com/tdewolff/parse/v2"
	"github.com/tdewolff/parse/v2/js"
)

// These short bundled helpers form the boundary between the host environment
// and per-account settings. Compare their complete code, allowing local names
// and import aliases to change with the bundler. Never evaluate installed JS.
type t3EnvBindings map[string]*js.Var

func (b t3EnvBindings) name(key string) string {
	if v := b[key]; v != nil {
		return string(v.Name())
	}
	return ""
}

func t3EnvReferences(node js.INode) []*js.Var {
	var refs []*js.Var
	js.Walk(t3JSVisit(func(n js.INode) bool {
		if v, ok := n.(*js.Var); ok {
			for v.Link != nil {
				v = v.Link
			}
			refs = append(refs, v)
		}
		return true
	}), node)
	return refs
}

func (m *t3JSModule) environmentHelper(name, template string) (*t3JSModule, t3EnvBindings) {
	module, actual := m.resolve(name)
	if actual == nil {
		return nil, nil
	}
	tree, err := js.Parse(parse.NewInputString("const expected = "+template), js.Options{})
	if err != nil {
		return nil, nil
	}
	expected := t3JSBindings(&tree.BlockStmt)["expected"]
	want, have := t3EnvReferences(expected), t3EnvReferences(actual)
	if len(want) != len(have) {
		return nil, nil
	}
	// The templates use a distinct name per lexical binding. A minifier can
	// reuse names in nested scopes but cannot substitute one binding for another.
	bindings, reverse := t3EnvBindings{}, map[*js.Var]string{}
	for i, ref := range want {
		key, value := string(ref.Name()), have[i]
		switch key {
		case "process", "Object", "Set":
			if key != string(value.Name()) || value.Decl != js.NoDecl {
				return nil, nil
			}
		}
		if bindings[key] != nil && bindings[key] != value || reverse[value] != "" && reverse[value] != key {
			return nil, nil
		}
		bindings[key], reverse[value] = value, key
	}
	// Rewrite only our disposable template. Source ASTs are shared by all
	// checks. These helpers use only plain strings without substitutions.
	for i, ref := range want {
		ref.Data = have[i].Name()
	}
	quotes := strings.NewReplacer("`", `"`, "'", `"`)
	if quotes.Replace(t3JSCode(expected)) != quotes.Replace(t3JSCode(actual)) {
		return nil, nil
	}
	return module, bindings
}

func (m *t3JSModule) probeEnvironment(name string) bool {
	_, probe := m.environmentHelper(name, `function probe(env) {
		return {...env, MISE_OFFLINE:"1"}
	}`)
	return probe != nil
}

func (m *t3JSModule) instanceMerger(name string) bool {
	module, merger := m.environmentHelper(name, `effect(function*(environment, base = process.env) {
		let host = scrub(base)
		if (!environment || environment.length === 0) return host
		let home = yield* homeDirectory, windows = (yield* platform) === "win32", next = {...host}
		for (let variable of environment) {
			let key = windows ? variable.name.toUpperCase() : variable.name
			if (windows) for (let inherited of Object.keys(next))
				inherited.toUpperCase() === key && delete next[inherited]
			typeof variable.value == "string" ? next[key] = expand(key, variable.value, home) : delete next[key]
		}
		return next
	})`)
	return merger != nil && module.homeExpansion(merger.name("expand")) && module.appImageScrubber(merger.name("scrub"))
}

// The allowlist and path tables are private constants. Reject another reference
// because it could mutate their contents before an instance is created.
func (m *t3JSModule) environmentTable(variable *js.Var, template string) bool {
	if variable == nil || variable.Decl != js.LexicalDecl || variable.Uses != 2 {
		return false
	}
	owner, bindings := m.environmentHelper(string(variable.Name()), template)
	return owner == m && bindings != nil
}

func (m *t3JSModule) homeExpansion(name string) bool {
	module, expansion := m.environmentHelper(name, `function expand(key, value, home) {
		return paths.has(key) ? expandPath(value, home) : value
	}`)
	if expansion == nil || !module.environmentTable(expansion["paths"], `new Set(["CODEX_HOME","CLAUDE_CONFIG_DIR","GROK_HOME"])`) {
		return false
	}
	_, path := module.environmentHelper(expansion.name("expandPath"), `function expandPath(value, home) {
		return value && (value === "~" ? home : value.startsWith("~/") || value.startsWith("~\\") ? nodePath.join(home, value.slice(2)) : value)
	}`)
	return path != nil
}

func (m *t3JSModule) appImageScrubber(name string) bool {
	// T3 used delete for absent AppImage variables and now masks them with
	// undefined. Both forms operate on a copy before instance overrides.
	const scrub = `function scrub(env) {
		if (env.APPIMAGE === void 0 && env.APPDIR === void 0) return env
		let next = {...env}
		for (let key of keys) next[key] = void 0
		let dir = env.APPDIR ? normalize(env.APPDIR) : void 0
		if (dir && dir.parts.length > 0) for (let [name, separator] of Object.entries(separators)) {
			let value = next[name]
			if (value === void 0) continue
			let parts = value.split(separator), kept = parts.filter(part => !under(part, dir))
			kept.length !== parts.length && (next[name] = kept.length === 0 ? void 0 : kept.length === 1 && kept[0] === "" ? ":" : kept.join(":"))
		}
		return next
	}`
	module, vars := m.environmentHelper(name, scrub)
	if vars == nil {
		legacy := strings.NewReplacer("next[key] = void 0", "delete next[key]", "next[name] = kept.length === 0 ? void 0 :", "kept.length === 0 ? delete next[name] : next[name] =").Replace(scrub)
		module, vars = m.environmentHelper(name, legacy)
	}
	if vars == nil || !module.environmentTable(vars["keys"], `["APPIMAGE","APPDIR","ARGV0","OWD"]`) ||
		!module.environmentTable(vars["separators"], `{PATH:/:/,LD_LIBRARY_PATH:/[:;]/,XDG_DATA_DIRS:/:/,GSETTINGS_SCHEMA_DIR:/:/}`) {
		return false
	}
	_, normalize := module.environmentHelper(vars.name("normalize"), `function normalize(path) {
		return {absolute:path.startsWith("/"),parts:path.split("/").filter(segment => segment !== "" && segment !== ".")}
	}`)
	owner, under := module.environmentHelper(vars.name("under"), `function under(segment, dir) {
		let path = normalize(segment)
		return path.absolute !== dir.absolute || path.parts.length < dir.parts.length || path.parts.includes("..") ? !1 : dir.parts.every((part,index) => path.parts[index] === part)
	}`)
	return normalize != nil && owner == module && under["normalize"] == vars["normalize"]
}
