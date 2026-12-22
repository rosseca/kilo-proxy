package main

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// Use the same drivers as the eager fixture, but defer the live factories
// and share the probe and environment dependencies across chunks as in 0.1.17.
func t3LazyProviderFixture() map[string][]byte {
	const helpers = `
 import {p as runtimeProbe,r as check} from "./probe.mjs";
 import {m as base,s as Service,t as Service2} from "./base.mjs";
 const a=trace("ProviderAdapter.makeLazy")(function*(p){return yield* wrap(p.loadModule(),p.create)}),
       b=trace("ProviderTextGeneration.makeLazy")(function*(p){return yield* p.load.pipe(h)});
 `
	registry := strings.NewReplacer(
		"makeMuseEnvironment(", "base(",
		"makeOpenCodeRuntimeProbe(", "runtimeProbe(",
		"probeOpenCodeRuntime(", "check(",
		"yield*adapter(", `yield*a({driver:mu,loadModule:()=>import("./mu.mjs"),create:({makeMuseAdapter:f})=>f(`,
		":{}}),", ":{}})}),",
		"yield*text(c,{environment:g,modelCatalog:list})", `yield*b({driver:mu,load:lazy(()=>import("./mu.mjs")).pipe(map(({makeMuseTextGeneration:f})=>f(c,{environment:g,modelCatalog:list})))})`,
		"yield*runtime.create({environment:r}).pipe(h)", `yield*a({driver:op,loadModule:()=>import("./entry.mjs"),create:({OpenCodeAdapterDriver:f})=>f.create({environment:r})})`,
		"yield*newAdapter().pipe(bind(OpenCode2Server,server))", `yield*a({driver:op,loadModule:()=>import("./two.mjs"),create:({make:f})=>f(c).pipe(bind(Service2,server))})`,
		"yield*text1().pipe(bind(OpenCodeServerOwner,owner))", `yield*b({driver:op,load:lazy(()=>import("./one.mjs")).pipe(map(({makeOpenCodeTextGeneration:f})=>f(c).pipe(bind(Service,owner))))})`,
		"yield*text2().pipe(bind(OpenCode2Server,server))", `yield*b({driver:op,load:lazy(()=>import("./twoText.mjs")).pipe(map(({make:f})=>f().pipe(bind(Service2,server))))})`,
	).Replace(t3CompactRegistryFixture)
	return map[string][]byte{
		"registry.mjs": []byte(helpers + registry),
		"merge.mjs":    []byte(t3CompactMergerFixture),
		"clean.mjs":    []byte(t3CompactEnvironmentFixture),
		"base.mjs":     []byte(`const makeMuseEnvironment=e=>e,OpenCodeServerOwner={},OpenCode2Server={}; export {makeMuseEnvironment as m,OpenCodeServerOwner as s,OpenCode2Server as t}`),
		"probe.mjs": []byte(`function classifyOpenCodeProbeResponse(p){return p==="/api/info"}
   const classifyOpenCodeCliVersion=v=>v,makeOpenCodeRuntimeProbe=run=>run,probeOpenCodeRuntime=(a,b)=>a;
   export{makeOpenCodeRuntimeProbe as p,probeOpenCodeRuntime as r}`),
		"mu.mjs": []byte(`const a=trace("makeMuseAdapter")(function*(p){return p}),b=trace("makeMuseTextGeneration")(function*(c,p){return p});
   export{a as makeMuseAdapter,b as makeMuseTextGeneration}`),
		"entry.mjs": []byte(`export{r as OpenCodeAdapterDriver} from "./one.mjs"`),
		"one.mjs": []byte(`import{m as $env}from"./merge.mjs";
   const adapter={create:trace("OpenCodeAdapterV2Driver.create")(function*(p){
    return yield*make({environment:yield*$env(p.environment,h)})
   })},text=trace("makeOpenCodeTextGeneration")(function*(p){return p});
   export{adapter as r,text as makeOpenCodeTextGeneration}`),
		"two.mjs":     []byte(`const factory=trace("OpenCode2Adapter.make")(function*(p){return p});export{factory as make}`),
		"twoText.mjs": []byte(`const factory=trace("OpenCode2TextGeneration.make")(function*(){return yield* p});export{factory as make}`),
	}
}

func TestT3CodeCompactLazyAccounts(t *testing.T) {
	for _, tc := range []struct{ name, affected, file, from, to string }{
		{"original", "", "", "", ""},
		{"relay", "", "entry", `export{r as OpenCodeAdapterDriver} from "./one.mjs"`, `import{r as $ref}from"./one.mjs";export{$ref as OpenCodeAdapterDriver}`},
		{"missing", "muse", "registry", `import("./mu.mjs")`, `import("./absent.mjs")`},
		{"dynamic", "muse", "registry", `import("./mu.mjs")`, `import("./"+file)`},
		{"wrong-driver", "muse", "registry", "driver:mu", "driver:op"},
		{"wrong-wrapper", "muse", "registry", "yield*b({driver:mu", "yield*a({driver:mu"},
		{"wrong-muse-base", "muse", "registry", "let g=yield*merge(r,base", "let g=yield*merge(r,other"},
		{"replaced-create", "muse", "registry", "=>f({settings", "=>other({settings"},
		{"text-shadow", "muse", "registry", "makeMuseTextGeneration:f})=>f(c", "makeMuseTextGeneration:g})=>g(c"},
		{"wrong-text-export", "muse", "mu", "b as makeMuseTextGeneration", "b as obsolete"},
		{"swapped-muse", "muse", "mu", "b as makeMuseTextGeneration", "a as makeMuseTextGeneration"},
		{"duplicate-export", "muse", "mu", "a as makeMuseAdapter", "a as makeMuseAdapter,b as makeMuseAdapter"},
		{"wrong-environment", "opencode", "one", "$env(p.environment", "$env(p.config"},
		{"unrelated-merger", "opencode", "one", `import{m as $env}from"./merge.mjs"`, `const $env=x=>x`},
		{"probe-owner", "opencode", "probe", "/api/info", "/other"},
		{"missing-fallback", "opencode", "registry", "resolve:chosen", "resolve:other"},
		{"wrong-text-resolver", "opencode", "registry", "selectOpenCodeRuntimeTextGeneration(chosen,", "selectOpenCodeRuntimeTextGeneration(other,"},
		{"reexport-cycle", "opencode", "entry", `r as OpenCodeAdapterDriver} from "./one.mjs"`, `OpenCodeAdapterDriver} from "./entry.mjs"`},
		{"wrong-reexport", "opencode", "entry", "r as OpenCodeAdapterDriver", "makeOpenCodeTextGeneration as OpenCodeAdapterDriver"},
		{"swapped-v2", "opencode", "registry", `import("./twoText.mjs")`, `import("./two.mjs")`},
		{"service-shadow", "opencode", "registry", "make:f})=>f(c)", "make:server})=>server(c)"},
		{"service-mismatch", "opencode", "registry", "bind(Service,owner)", "bind(Service,server)"},
		{"unscoped-adapter", "opencode", "registry", "f.create({environment:r", "f.create({environment:g"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			files := t3LazyProviderFixture()
			if tc.file != "" {
				file := tc.file + ".mjs"
				src := string(files[file])
				if !strings.Contains(src, tc.from) {
					t.Fatal("invalid fixture")
				}
				files[file] = []byte(strings.Replace(src, tc.from, tc.to, 1))
			}
			var got t3CodeInstallation
			inspectT3CompactDrivers(&got, files)
			if len(got.SupportedProviders) != 3 || got.MuseKiloSupported != (tc.affected != "muse") || got.OpenCodeKiloSupported != (tc.affected != "opencode") {
				t.Fatalf("incorrect lazy provider isolation: %+v", got)
			}
		})
	}
}

func TestT3CodeCompactLazyWrapperRequiresItsOwnLoader(t *testing.T) {
	for _, tc := range []struct{ from, to string }{
		{"p.create", "fake.create"},
		{"p.loadModule()", "(()=>loadModule())()"},
		{"p.load.pipe(h)", "other.load.pipe(h)"},
		{"p.load.pipe(h)", "((p)=>p.load.pipe(h))(other)"},
	} {
		files := t3LazyProviderFixture()
		source := string(files["registry.mjs"])
		if !strings.Contains(source, tc.from) {
			t.Fatal("invalid fixture")
		}
		files["registry.mjs"] = []byte(strings.Replace(source, tc.from, tc.to, 1))
		var got t3CodeInstallation
		inspectT3CompactDrivers(&got, files)
		if got.OpenCodeKiloSupported || got.MuseKiloSupported || len(got.SupportedProviders) != 3 {
			t.Errorf("wrapper ignored %s", tc.from)
		}
	}
}

func TestT3CodeCompactInlinedOpenCodeProbe(t *testing.T) {
	const probe = `
 function decide(v){let n=major(v??"")?.major;if(v&&n!==void 0)return{generation:n>=2?"v2":"v1",version:v}}
 function classifyOpenCodeProbeResponse(p){return decide(p==="/api/info"?info:other)}
 const cmd=trace("probeOpenCodeBinary")(function*(exe,env){
  let out=yield*runtime.runOpenCodeCommand({binaryPath:exe,args:["--version"],...env===void 0?{}:{environment:env}}).pipe(timeout);
  return decide(parse(out))||fail()
 }),remote=trace("probeOpenCodeServer")(function*(url,password,env){return classifyOpenCodeProbeResponse(url)}),
 makeOpenCodeRuntimeProbe=run=>run,
 probeOpenCodeRuntime=(c,e)=>c.serverUrl.trim().length>0?remote(c.serverUrl,c.serverPassword,e):cmd(c.binaryPath,e)
 export{makeOpenCodeRuntimeProbe as p,probeOpenCodeRuntime as r}`
	for _, tc := range []struct {
		name, from, to string
		valid          bool
	}{
		{"inline", "decide", "decide", true},
		{"renamed", "decide", "$min", true},
		{"not-version", "--version", "--help", false},
		{"wrong-branch", "cmd(c.binaryPath,e)", "unrelated(c.binaryPath,e)", false},
		{"always-remote", "c.serverUrl.trim().length>0", "true", false},
		{"wrong-server", "remote(c.serverUrl,c.serverPassword,e)", "other(c.serverUrl,c.serverPassword,e)", false},
		{"wrong-url", "remote(c.serverUrl,", "remote(other.serverUrl,", false},
		{"wrong-password", "c.serverPassword", "other.serverPassword", false},
		{"wrong-remote-environment", "c.serverPassword,e)", "c.serverPassword,host)", false},
		{"extra-remote-argument", "c.serverPassword,e)", "c.serverPassword,e,host)", false},
		{"no-environment", "environment:env", "environment:host", false},
		{"spread-overrides-command", "{environment:env}", `{environment:env,binaryPath:other,args:["--help"]}`, false},
		{"inverted-spread", "env===void 0", "env!==void 0", false},
		{"not-output", "parse(out)", "parse(other)", false},
		{"different-classifier", "decide(parse(out))", "decoy(parse(out))", false},
		{"reversed-generation", `"v2":"v1"`, `"v1":"v2"`, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			files := t3LazyProviderFixture()
			if !strings.Contains(probe, tc.from) {
				t.Fatal("invalid fixture")
			}
			files["probe.mjs"] = []byte(strings.ReplaceAll(probe, tc.from, tc.to))
			var got t3CodeInstallation
			inspectT3CompactDrivers(&got, files)
			if got.OpenCode2Supported != tc.valid || got.OpenCodeKiloSupported != tc.valid || !got.MuseKiloSupported {
				t.Fatalf("incorrect inline probe detection: %+v", got)
			}
		})
	}
}

func TestT3CodeCompactRegistrySupersedesLegacyDeclarations(t *testing.T) {
	const legacy = `// providerInstances homePath binaryPath customModels claudeAgent valueRedacted provider-env- base64url secretsDir .bin settings.json server-runtime.json CODEX_HOME CLAUDE_CONFIG_DIR message.dispatch provider-session.detach
const kindGrok = ProviderDriverKind.make("grok");
const GrokDriver = {driverKind:kindGrok,configSchema:GrokSettings,defaultConfig:()=>decode({}),create:()=>{}};
const BUILT_IN_DRIVERS = [
GrokDriver,
];`
	dir := t.TempDir()
	if err := os.Mkdir(filepath.Join(dir, "resources"), 0700); err != nil {
		t.Fatal(err)
	}
	files := map[string][]byte{
		"package.json":                        []byte(`{"name":"t3code","main":"apps/desktop/dist-electron/main.cjs","version":"0.1.17"}`),
		"apps/desktop/dist-electron/main.cjs": []byte("T3CODE_HOME T3CODE_DISABLE_AUTO_UPDATE userData client-settings.json providerModelPreferences hiddenModels modelOrder"),
		"apps/server/dist/legacy.mjs":         []byte(legacy),
	}
	cache := new(t3CodeInspectionCache)
	inspect := func() t3CodeInstallation {
		t.Helper()
		writeT3CodeFixtureASAR(t, filepath.Join(dir, "resources", "app.asar"), files)
		got, err := inspectT3CodeInstallationWithCache(filepath.Join(dir, "t3code"), "linux", cache)
		if err != nil {
			t.Fatal(err)
		}
		return got
	}
	if got := inspect(); len(got.SupportedProviders) != 1 || got.SupportedProviders[0].ID != "grok" {
		t.Fatalf("legacy registry lost: %+v", got)
	}
	for k, src := range t3LazyProviderFixture() {
		files["apps/server/dist/"+k] = src
	}
	got := inspect()
	if len(got.SupportedProviders) != 3 || !got.OpenCodeKiloSupported || !got.MuseKiloSupported {
		t.Fatalf("stale declaration masked active drivers: %+v", got)
	}
	for _, provider := range got.SupportedProviders {
		if provider.ID == "grok" {
			t.Fatal("inactive legacy driver added to compact registry")
		}
	}
	const key = "apps/server/dist/registry.mjs"
	source := string(files[key])
	for _, invalid := range []string{
		strings.Replace(source, "[O,A,M]", "[O,A,M,...unknown]", 1),
		strings.Replace(source, "[O,A,M]", "[...unknown,O,A,M]", 1),
		source + "register({drivers:active,configMap:config});",
	} {
		files[key] = []byte(invalid)
		if got := inspect(); len(got.SupportedProviders) != 0 || got.OpenCode2Supported || got.OpenCodeKiloSupported || got.MuseKiloSupported {
			t.Errorf("ambiguous compact registry revived legacy drivers: %+v", got)
		}
	}
	files[key], files["apps/server/dist/second.mjs"] = []byte(source), []byte(source)
	if got := inspect(); len(got.SupportedProviders) != 0 {
		t.Fatal("two live registries revived legacy drivers")
	}
	active := strings.NewReplacer("antigravity", "grok", "Antigravity", "Grok").Replace(t3CompactRegistryFixture)
	grok := compactT3Fixture(active)
	if len(grok.SupportedProviders) != 3 || grok.SupportedProviders[0].ID != "grok" {
		t.Fatal("active Grok factory rejected")
	}
}

func TestT3CodeCompactReexportedEnvironment(t *testing.T) {
	for _, tc := range []struct {
		source string
		valid  bool
	}{
		{`export {m as target} from "./merge.mjs"`, true},
		{`export {m as target} from './merge.mjs'`, true},
		{`export {m as target} from "./merge.mjs'"`, false},
		{`export {m as target} from '"./merge.mjs'`, false},
		{`import{m as $alias}from"./merge.mjs";export{$alias as target}`, true},
		{`export {m as target} from "../merge.mjs"`, false},
		{`export {target} from "./alias.mjs"`, false},
		{`export {m as target} from "./merge.mjs";export {missing as target} from "./merge.mjs"`, false},
	} {
		files := t3LazyProviderFixture()
		files["alias.mjs"] = []byte(tc.source)
		files["test.mjs"] = []byte(`import{target as env}from"./alias.mjs"`)
		if parseT3Modules(files)["test.mjs"].instanceMerger("env") != tc.valid {
			t.Errorf("wrong resolution for %s", tc.source)
		}
	}
}
