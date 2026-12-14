package main

import (
	"strings"
	"testing"
)

// Exercise import aliases, lexical shadowing and the two AppImage cleanup
// forms used by compact T3 bundles. No app, Node process or network needed.
const t3CompactEnvironmentFixture = `
const keys=["APPIMAGE","APPDIR","ARGV0","OWD"],
      sep={PATH:/:/,LD_LIBRARY_PATH:/[:;]/,XDG_DATA_DIRS:/:/,GSETTINGS_SCHEMA_DIR:/:/};
function norm(e){return{absolute:e.startsWith("/"),parts:e.split("/").filter(e=>e!==""&&e!==".")}}
function inside(e,t){let n=norm(e);return n.absolute!==t.absolute||n.parts.length<t.parts.length||n.parts.includes("..")?!1:t.parts.every((e,t)=>n.parts[t]===e)}
function clean(e){
 if(e.APPIMAGE===void 0&&e.APPDIR===void 0)return e;
 let t={...e};for(let e of keys)t[e]=void 0;
 let n=e.APPDIR?norm(e.APPDIR):void 0;
 if(n&&n.parts.length>0)for(let[e,r]of Object.entries(sep)){
   let i=t[e];if(i===void 0)continue;
   let a=i.split(r),o=a.filter(e=>!inside(e,n));
   o.length!==a.length&&(t[e]=o.length===0?void 0:o.length===1&&o[0]===""?":":o.join(":"))
 }
 return t
}
const allowed=new Set(["CODEX_HOME","CLAUDE_CONFIG_DIR","GROK_HOME"]);
function expand(e,t){return e&&(e==="~"?t:e.startsWith("~/")||e.startsWith("~\\")?p.join(t,e.slice(2)):e)}
function home(e,t,n){return allowed.has(e)?expand(t,n):t}
export{home as h,clean as c};
`

const t3CompactMergerFixture = `
import{h as H,c as C}from"./clean.mjs";
const $merge=fn(function*(e,t=process.env){
 let n=C(t);if(!e||e.length===0)return n;
 let r=yield*homeDir,i=(yield*platform)==="win32",a={...n};
 for(let t of e){
   let e=i?t.name.toUpperCase():t.name;
   if(i)for(let t of Object.keys(a))t.toUpperCase()===e&&delete a[t];
   typeof t.value=="string"?a[e]=H(e,t.value,r):delete a[e]
 }
 return a
});
export{$merge as m};
`

func TestT3CodeCompactInstanceEnvironment(t *testing.T) {
	check := func(clean, merge string) bool {
		modules := parseT3Modules(map[string][]byte{
			"clean.mjs":  []byte(clean),
			"merge.mjs":  []byte(merge),
			"driver.mjs": []byte(`import{m as $helper}from"./merge.mjs";`),
		})
		return modules["driver.mjs"].instanceMerger("$helper")
	}
	clean, merge := t3CompactEnvironmentFixture, t3CompactMergerFixture
	if !check(clean, merge) {
		t.Fatal("valid compact merger rejected")
	}
	old := strings.NewReplacer("t[e]=void 0", "delete t[e]", "t[e]=o.length===0?void 0:", "o.length===0?delete t[e]:t[e]=").Replace(clean)
	if !check(old, merge) {
		t.Fatal("older AppImage cleanup rejected")
	}
	repack := strings.NewReplacer(`"`, "`", "allowed", "$7", "inside", "partUnder")
	if !check(repack.Replace(clean), strings.ReplaceAll(merge, "H", "otherAlias")) {
		t.Fatal("changed identifiers or template literals broke environment recognition")
	}
	for _, tc := range []struct{ name, before, after string }{
		{"missing-import", "h as H", "other as H"},
		{"not-a-copy", "a={...n}", "a=n"},
		{"wrong-environment", "let t of e", "let t of n"},
		{"wrong-shadow", "t.toUpperCase()===e", "t.toUpperCase()===i"},
		{"wrong-key", "a[e]=H", "a[r]=H"},
		{"wrong-value", "H(e,t.value,r)", "H(e,t.name,r)"},
		{"wrong-result", "return a", "return n"},
		{"scrub-host", "let t={...e}", "let t=e"},
		{"scrub-keys", "APPIMAGE", "HOME"},
		{"scrub-path", "LD_LIBRARY_PATH", "MUSE_HOME"},
		{"scrub-mutated", "function norm", "keys.push('HOME');function norm"},
		{"traversal", `includes("..")`, `includes(".")`},
		{"allowed-mutated", "function home", "allowed.add('META_API_KEY');function home"},
		{"allowed-changed", "GROK_HOME", "HOME"},
		{"wrong-expansion", "expand(t,n):t", "expand(t,n):n"},
		{"shadowed-global", "const allowed", "const Set=other;const allowed"},
		{"extra-side-effect", "return a", "delete a.HOME;return a"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			a, b := strings.Replace(clean, tc.before, tc.after, 1), strings.Replace(merge, tc.before, tc.after, 1)
			if a == clean && b == merge {
				t.Fatal("invalid fixture")
			}
			if check(a, b) {
				t.Fatal("incompatible account environment accepted")
			}
		})
	}
}

func TestT3CodeCompactProbeEnvironment(t *testing.T) {
	for _, tc := range []struct {
		body  string
		valid bool
	}{
		{`return{...a,MISE_OFFLINE:"1"}`, true},
		{`return{...process.env,MISE_OFFLINE:"1"}`, false},
		{`return{...a,MISE_OFFLINE:"1",HOME:"other"}`, false},
		{`return{...a,MISE_OFFLINE:"0"}`, false},
		{`/*return{...a,MISE_OFFLINE:"1"}*/return {}`, false},
	} {
		m := parseT3Modules(map[string][]byte{"probe.mjs": []byte("function probe(a){" + tc.body + "}")})["probe.mjs"]
		if m.probeEnvironment("probe") != tc.valid {
			t.Errorf("wrong probe result for %q", tc.body)
		}
	}
}
