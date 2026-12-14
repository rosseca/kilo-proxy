package main

import (
	"slices"
	"strings"
	"testing"
)

// Reduced dependency graph for a compact server. These names deliberately
// differ from both published packages and their source-level identifiers.
const t3CompactRegistryFixture = `
import {m as merge} from "./merge.mjs";
const ag=kind.make("antigravity"),defaultsA=decode(settingsA),
      mu=kind.make("muse"),defaultsM=decode(settingsM),
      op=kind.make("opencode"),defaultsO=decode(settingsO);
const A={driverKind:ag,metadata:{supportsMultipleInstances:!0},configSchema:settingsA,
 defaultConfig:()=>defaultsA({}),create:trace("AntigravityDriver.create")(function*({environment:r}){return start(r)})};
const M={driverKind:mu,metadata:{supportsMultipleInstances:true},configSchema:settingsM,
 defaultConfig:()=>defaultsM({}),create:trace("MuseDriver.create")(function*({config:c,environment:r}){
  let g=yield*merge(r,makeMuseEnvironment(host)),
      state=yield*snapshot({checkProvider:status(c,g,cwd).pipe(map)}),
      list=state.models,
      session=yield*adapter({settings:c,environment:g,modelCatalog:list,...log?{nativeEventLogger:log}:{}}),
      gen=yield*text(c,{environment:g,modelCatalog:list});
  return {orchestrationAdapter:session,textGeneration:gen}
 })};
function offline(e){return {...e,MISE_OFFLINE:"1"}}
function classifyOpenCodeProbeResponse(p){return p==="/api/info"}
const classifyOpenCodeCliVersion=v=>v;
const runtime={create:trace("OpenCodeAdapterV2Driver.create")(function*(p){
 let h=yield*host;
 return yield*make({environment:yield*merge(p.environment,h)})
})};
const O={driverKind:op,metadata:{supportsMultipleInstances:!0},configSchema:settingsO,
 defaultConfig:()=>defaultsO({}),create:trace("OpencodeDriver.create")(function*({environment:r,config:c}){
  let g=yield*merge(r),
      run=x=>probeOpenCodeRuntime(c,x).pipe(h),
      probe=yield*makeOpenCodeRuntimeProbe(run(offline(g))),
      chosen=probe.lastSuccess.pipe(match({onNone:()=>run(g).pipe(record)})),
      legacy=yield*runtime.create({environment:r}).pipe(h),
      server=yield*two({binaryPath:c.binaryPath,directory:cwd,environment:g}).pipe(h),
      adapter=selectOpenCodeRuntimeAdapter({probe:probe,resolve:chosen,v1:legacy,v2:yield*newAdapter().pipe(bind(OpenCode2Server,server))}),
      owner=yield*one({binaryPath:c.binaryPath,directory:cwd,...pw?{serverPassword:pw}:{},environment:g}),
      gen=selectOpenCodeRuntimeTextGeneration(chosen,yield*text1().pipe(bind(OpenCodeServerOwner,owner)),yield*text2().pipe(bind(OpenCode2Server,server)));
  return {orchestrationAdapter:adapter,textGeneration:gen}
 })};
const active=[O,A,M],usage=[A,M,O];
function defaults(){for (let item of active) {
 if (item.metadata.hasDefaultInstance===false) continue;
 init(item.driverKind)
}}
register({drivers:active,configMap:config});
`

func compactT3Fixture(source string) t3CodeInstallation {
	var installation t3CodeInstallation
	inspectT3CompactDrivers(&installation, map[string][]byte{
		"main-xyz.mjs": []byte(source),
		"merge.mjs":    []byte(t3CompactMergerFixture),
		"clean.mjs":    []byte(t3CompactEnvironmentFixture),
		"unrelated.js": []byte("const version = 'some other build';"),
	})
	return installation
}

func TestT3CodeCompactRegistrySurvivesRepack(t *testing.T) {
	renamed := strings.NewReplacer(
		"active", "$list7", "merge(", "joinEnv(", "as merge", "as joinEnv",
		"defaultsM", "zz", "offline", "$helper", "session", "$session",
		"settingsO", "$schema", "from \"./merge.mjs\"", "from './merge.mjs'", "\"", "`",
	).Replace(t3CompactRegistryFixture)
	for _, s := range []string{t3CompactRegistryFixture, renamed, strings.Replace(renamed, "[O,A,M]", "[M,O,{other:1},A]", 1)} {
		got := compactT3Fixture(s)
		if len(got.SupportedProviders) != 3 || !got.OpenCodeKiloSupported || !got.OpenCode2Supported || !got.MuseKiloSupported {
			t.Fatalf("repacking broke detection: %+v", got)
		}
	}
}

func TestT3CodeCompactRegistryRequiresLiveBindings(t *testing.T) {
	for _, test := range []struct{ name, from, to string }{
		{"usage-list-only", "drivers:active", "drivers:usage"},
		{"no-factory", "register({drivers:active,configMap:config});", "// register({drivers:active,configMap:config});"},
		{"commented", "item.driverKind", "/*item.driverKind*/ 'item.driverKind'"},
		{"no-defaults", "item.metadata.hasDefaultInstance", "item.metadata.label"},
		{"duplicate", "register({drivers:active", "register({drivers:active,configMap:c});register({drivers:active"},
		{"shadowed", "function defaults(){", "function defaults(){let active=[];"},
		{"unknown-spread", "[O,A,M]", "[O,A,M,...unknown]"},
	} {
		t.Run(test.name, func(t *testing.T) {
			s := strings.Replace(t3CompactRegistryFixture, test.from, test.to, 1)
			if s == t3CompactRegistryFixture || len(compactT3Fixture(s).SupportedProviders) != 0 {
				t.Fatal("unbound optional providers")
			}
		})
	}
}

func TestT3CodeCompactAccountChecksAreIndependent(t *testing.T) {
	for _, test := range []struct{ name, affected, from, to string }{
		{"removed", "antigravity", "[O,A,M]", "[O,M]"},
		{"ambiguous", "antigravity", "[O,A,M]", "[O,A,M,A]"},
		{"schema", "antigravity", "configSchema:settingsA", "configSchema:other"},
		{"label", "antigravity", "AntigravityDriver.create", "OtherDriver.create"},
		{"probe", "muse", "status(c,g,cwd)", "status(c,process.env,cwd)"},
		{"unscoped", "muse", "merge(r,makeMuseEnvironment", "merge([],makeMuseEnvironment"},
		{"ambiguous-environment", "muse", "let g=yield*merge(r,makeMuseEnvironment", "let other=yield*merge(r,makeMuseEnvironment(host)),g=yield*merge(r,makeMuseEnvironment"},
		{"session", "muse", "settings:c,environment:g", "settings:c,environment:r"},
		{"text", "muse", "text(c,{environment:g", "text(c,{environment:host"},
		{"spread", "muse", "nativeEventLogger:log", "environment:host"},
		{"probe", "opencode", "offline(g)", "offline(host)"},
		{"ambiguous-environment", "opencode", "let g=yield*merge(r),", "let other=yield*merge(r),g=yield*merge(r),"},
		{"probe-inner", "opencode", "probeOpenCodeRuntime(c,x)", "probeOpenCodeRuntime(c,host)"},
		{"probe-fallback", "opencode", "onNone:()=>run(g)", "onNone:()=>run(host)"},
		{"probe-shadow", "opencode", "onNone:()=>run(g)", "onNone:(g)=>run(g)"},
		{"interactive", "opencode", "runtime.create({environment:r", "runtime.create({environment:host"},
		{"nested", "opencode", "merge(p.environment,h)", "merge(p.config,h)"},
		{"v1", "opencode", "serverPassword:pw}:{},environment:g", "serverPassword:pw}:{},environment:r"},
		{"v2", "opencode", "directory:cwd,environment:g", "directory:cwd,environment:host"},
		{"binding", "opencode", "OpenCodeServerOwner,owner", "OpenCodeServerOwner,server"},
		{"duplicate-field", "opencode", "directory:cwd,environment:g", "directory:cwd,environment:g,environment:host"},
	} {
		t.Run(test.affected+"-"+test.name, func(t *testing.T) {
			s := strings.Replace(t3CompactRegistryFixture, test.from, test.to, 1)
			got := compactT3Fixture(s)
			if s == t3CompactRegistryFixture || got.MuseKiloSupported != (test.affected != "muse") || got.OpenCodeKiloSupported != (test.affected != "opencode") {
				t.Fatalf("incorrect isolation decision: %+v", got)
			}
			for _, id := range []string{"antigravity", "opencode", "muse"} {
				has := slices.ContainsFunc(got.SupportedProviders, func(p t3CodeProviderSupport) bool { return p.ID == id })
				if has != (id != "antigravity" || id != test.affected) {
					t.Fatalf("incorrect native provider set: %+v", got.SupportedProviders)
				}
			}
		})
	}
}
