package main

import (
	"bytes"
	"encoding/json"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"runtime"
	"strings"
	"testing"
)

func browserHelperResults(t *testing.T, input any) map[string][]json.RawMessage {
	t.Helper()
	node, err := exec.LookPath("node")
	if err != nil {
		t.Skip("Node is required for parity with the optional browser helpers")
	}
	body, err := json.Marshal(input)
	if err != nil {
		t.Fatal(err)
	}
	script := `import {codexCatalog} from './ui/codex-catalog.mjs';
import {launchCommand} from './ui/client-config.mjs';
import {claudeLaunch} from './ui/claude-helper.mjs';
import {editorLaunch} from './ui/editor-helper.mjs';
import {xcodeSelectionPayload,xcodeChatGuide} from './ui/xcode-helper.mjs';
let data='';for await(const part of process.stdin)data+=part;const input=JSON.parse(data);
const out={catalogs:input.catalogs.map(c=>c.xcode?xcodeSelectionPayload('codex',c.models,c.initial).catalog:codexCatalog(c.models,c.initial)),commands:input.commands.map(c=>c.kind==='claude'?claudeLaunch(c.shell,c.language):c.kind==='opencode'?editorLaunch(c.appPath,c.model,c.shell):launchCommand(c)),guides:input.guides.map(c=>xcodeChatGuide(c.baseURL,c.key,c.language))};process.stdout.write(JSON.stringify(out));`
	cmd := exec.Command(node, "--input-type=module", "-e", script)
	cmd.Stdin = bytes.NewReader(body)
	output, err := cmd.CombinedOutput()
	if err != nil {
		t.Fatalf("browser helper fixture: %v\n%s", err, output)
	}
	var result map[string][]json.RawMessage
	if err = json.Unmarshal(output, &result); err != nil {
		t.Fatal(err)
	}
	return result
}

func TestNativeHelpersMatchBrowserCatalogsAndCommands(t *testing.T) {
	type catalogCase struct {
		name    string
		models  []nativeModelChoice
		initial string
		xcode   bool
	}
	choice := func(id string) nativeModelChoice { return nativeModelChoice{Model: modelInfo{ID: id}} }
	all := []nativeModelChoice{}
	for id := range nativeKnownReasoning {
		all = append(all, choice(id))
	}
	toolsYes, toolsNo := true, false
	cases := []catalogCase{
		{"all exact presets", all, "openai/gpt-5.6-sol", false},
		{"unknown, duplicate, image and context", []nativeModelChoice{{Model: modelInfo{ID: "v/one", Name: "One", ContextWindow: 123000, InputModalities: []string{"text", "image"}}}, choice("v/two"), choice("v/one"), choice("bad id")}, "v/two", false},
		{"tilde ID", []nativeModelChoice{choice("~z-ai/glm-5.3-flash")}, "", false},
		{"gateway labels", []nativeModelChoice{choice("litellm/team/catalog-model"), choice("chatgpt/model"), choice("openai/model")}, "", false},
		{"manual override", []nativeModelChoice{{Model: modelInfo{ID: "openai/gpt-5.6-sol", ReasoningEfforts: []string{"low", "max"}}, ReasoningCustom: true, ReasoningLevels: []string{"high", "low", "oops", "low"}, DefaultReasoning: "high"}}, "", false},
		{"manual disable", []nativeModelChoice{{Model: modelInfo{ID: "openai/gpt-5.6-sol", ReasoningEfforts: []string{"low", "max"}}, ReasoningCustom: true}}, "", false},
		{"metadata wins", []nativeModelChoice{{Model: modelInfo{ID: "openai/gpt-5.6-sol", ReasoningEfforts: []string{"none", "low", "max"}}}, {Model: modelInfo{ID: "vendor/new", ReasoningEfforts: []string{"high", "low", "invalid", "low"}}}}, "", false},
		{"labels", []nativeModelChoice{{Model: modelInfo{ID: "v/a", Name: "Original"}, DisplayName: " A\nB "}, {Model: modelInfo{ID: "v/b", Name: "Fallback"}, DisplayName: "   "}, {Model: modelInfo{ID: "v/c"}, DisplayName: strings.Repeat("é", 90)}, {Model: modelInfo{ID: "v/d"}, DisplayName: strings.Repeat("x", 79) + "🔑"}}, "", false},
		{"Xcode limits", []nativeModelChoice{choice("z-ai/glm-5.3"), choice("openai/gpt-6-astra"), choice("v/unknown")}, "z-ai/glm-5.3", true},
		{"tool capability", []nativeModelChoice{{Model: modelInfo{ID: "v/tools", Tools: &toolsYes}}, {Model: modelInfo{ID: "v/plain", Tools: &toolsNo}}, choice("v/unknown")}, "", false},
		{"context policies", []nativeModelChoice{
			{Model: modelInfo{ID: "v/recommended", ContextWindow: 1050000, MaxOutputTokens: 128000}, ContextPreset: contextPresetRecommended},
			{Model: modelInfo{ID: "v/low", ContextWindow: 1050000, MaxOutputTokens: 128000}, ContextPreset: contextPresetLow},
			{Model: modelInfo{ID: "v/maximum", ContextWindow: 1050000, MaxOutputTokens: 128000}, ContextPreset: contextPresetMaximum},
			{Model: modelInfo{ID: "v/custom", ContextWindow: 1050000, MaxOutputTokens: 128000}, ContextPreset: contextPresetCustom, ContextTokens: 400000},
			{Model: modelInfo{ID: "v/output-cap", ContextWindow: 1050000, MaxOutputTokens: 128000}, ContextPreset: contextPresetRecommended, MaximumOutputTokens: 4096},
		}, "v/low", false},
	}
	browserCatalogs := []map[string]any{}
	for _, c := range cases {
		models := []map[string]any{}
		for _, m := range c.models {
			data, _ := json.Marshal(m.Model)
			var value map[string]any
			_ = json.Unmarshal(data, &value)
			value["displayName"] = m.DisplayName
			if m.ContextPreset != "" {
				value["contextPreset"], value["contextTokens"] = m.ContextPreset, m.ContextTokens
			}
			if m.MaximumOutputTokens > 0 {
				value["maximumOutputTokens"] = m.MaximumOutputTokens
			}
			if m.ReasoningCustom {
				levels := append([]string{}, m.ReasoningLevels...)
				value["reasoningLevels"] = levels
				value["defaultReasoning"] = m.DefaultReasoning
			}
			models = append(models, value)
		}
		browserCatalogs = append(browserCatalogs, map[string]any{"models": models, "initial": c.initial, "xcode": c.xcode})
	}
	commands := []map[string]any{}
	nativeCommands := []string{}
	for _, language := range []string{"en", "es"} {
		for _, catalog := range []bool{false, true} {
			for _, platform := range []string{"macos", "linux", "windows"} {
				path := "/Applications/Team's $Codex.app"
				if platform == "windows" {
					path = `C:\Team's $Codex\Codex.exe`
				}
				key := "a'b$()`\\key"
				command, err := codexLaunchCommand(true, "unix", platform, path, key, language, catalog)
				if err != nil {
					t.Fatal(err)
				}
				commands = append(commands, map[string]any{"client": "codex", "platform": platform, "appPath": path, "key": key, "language": language, "catalog": catalog})
				nativeCommands = append(nativeCommands, command)
			}
			for _, shell := range []string{"unix", "powershell"} {
				command, err := codexLaunchCommand(false, shell, "", "", "a'b$()", language, catalog)
				if err != nil {
					t.Fatal(err)
				}
				commands = append(commands, map[string]any{"client": "codex-cli", "shell": shell, "key": "a'b$()", "language": language, "catalog": catalog})
				nativeCommands = append(nativeCommands, command)
			}
		}
	}
	for _, language := range []string{"en", "es"} {
		for _, shell := range []string{"unix", "powershell"} {
			command, err := claudeLaunchCommand(shell, language)
			if err != nil {
				t.Fatal(err)
			}
			commands = append(commands, map[string]any{"kind": "claude", "shell": shell, "language": language})
			nativeCommands = append(nativeCommands, command)
		}
	}
	for _, shell := range []string{"unix", "powershell"} {
		path := "/tmp/Team's $settings.json"
		command, err := openCodeLaunchCommand(path, "vendor/model", shell)
		if err != nil {
			t.Fatal(err)
		}
		commands = append(commands, map[string]any{"kind": "opencode", "appPath": path, "model": "vendor/model", "shell": shell})
		nativeCommands = append(nativeCommands, command)
	}
	guides := []map[string]any{}
	nativeGuides := []string{}
	for _, language := range []string{"en", "es"} {
		guides = append(guides, map[string]any{"kind": "xcode", "baseURL": "http://127.0.0.1:8877/v1/", "key": "synthetic-key", "language": language})
		nativeGuides = append(nativeGuides, xcodeChatGuide("http://127.0.0.1:8877/v1/", "synthetic-key", language))
	}
	results := browserHelperResults(t, map[string]any{"catalogs": browserCatalogs, "commands": commands, "guides": guides})
	for i, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			data, err := buildCodexCatalog(c.models, c.initial, c.xcode)
			if err != nil {
				t.Fatal(err)
			}
			var got, want any
			if json.Unmarshal(data, &got) != nil || json.Unmarshal(results["catalogs"][i], &want) != nil {
				t.Fatal("invalid catalog fixture")
			}
			if !reflect.DeepEqual(got, want) {
				t.Fatalf("native catalog differs from browser:\n%s\nwant:\n%s", data, results["catalogs"][i])
			}
		})
	}
	for name, expected := range map[string][]string{"commands": nativeCommands, "guides": nativeGuides} {
		for i, got := range expected {
			var want string
			_ = json.Unmarshal(results[name][i], &want)
			if got != want {
				t.Errorf("%s case%d differs:\n%s\nwant:\n%s", name, i, got, want)
			}
		}
	}
}

func TestNativeHelperValidationAndReasoningOwnership(t *testing.T) {
	for _, models := range [][]nativeModelChoice{nil, {{Model: modelInfo{ID: "bad id"}}}} {
		if _, err := buildCodexCatalog(models, "", false); err == nil {
			t.Fatal("invalid empty catalog accepted")
		}
	}
	many := []nativeModelChoice{}
	for i := range 51 {
		many = append(many, nativeModelChoice{Model: modelInfo{ID: fmt.Sprintf("vendor/%d", i)}})
	}
	if _, err := buildCodexCatalog(many, "", false); err == nil {
		t.Fatal("more than50 models accepted")
	}
	choice := nativeModelChoice{Model: modelInfo{ID: "openai/gpt-5.6-sol"}}
	levels, _ := nativeReasoningFor(choice)
	levels[0] = "corrupted"
	if next, _ := nativeReasoningFor(choice); next[0] == "corrupted" {
		t.Fatal("caller changed shared reasoning preset")
	}
	for _, test := range []struct{ shell, platform, path, key string }{
		{"bash", "macos", "/Applications/Codex.app", "key"}, {"unix", "mobile", "/App", "key"}, {"unix", "macos", "relative.app", "key"}, {"unix", "windows", "relative.exe", "key"}, {"unix", "macos", "/App\n--args", "key"}, {"unix", "macos", "/App", ""}, {"unix", "macos", "/App", "key\x00arg"},
	} {
		if _, err := codexLaunchCommand(true, test.shell, test.platform, test.path, test.key, "en", false); err == nil {
			t.Fatalf("unsafe launcher accepted: %+v", test)
		}
	}
	if _, err := claudeLaunchCommand("cmd", "en"); err == nil {
		t.Fatal("unknown Claude shell accepted")
	}
	for _, args := range [][3]string{{"relative", "vendor/model", "unix"}, {"/tmp/config", "vendor/model\nboom", "unix"}, {"/tmp/config", "vendor/model", "cmd"}} {
		if _, err := openCodeLaunchCommand(args[0], args[1], args[2]); err == nil {
			t.Fatal("unsafe OpenCode launcher accepted")
		}
	}
	for _, path := range []string{`C:\Team\Codex.exe`, `\\server\share\Codex.exe`} {
		if _, err := codexLaunchCommand(true, "powershell", "windows", path, "test-key", "en", true); err != nil {
			t.Fatal(err)
		}
	}
}

func TestNativeUnixCommandsQuoteArgumentsAndScopeEnvironment(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("Unix execution is covered on macOS and Linux")
	}
	root := t.TempDir()
	bin := filepath.Join(root, "bin")
	if err := os.MkdirAll(bin, 0700); err != nil {
		t.Fatal(err)
	}
	for _, profile := range []string{".codex-kilo-desktop", ".codex-kilo-cli", ".claude-kilo"} {
		dir := filepath.Join(root, profile)
		_ = os.MkdirAll(dir, 0700)
		for _, file := range []string{"config.toml", "models.json", "settings.json"} {
			if err := os.WriteFile(filepath.Join(dir, file), []byte("{}"), 0600); err != nil {
				t.Fatal(err)
			}
		}
	}
	write := func(name, script string) {
		t.Helper()
		if err := os.WriteFile(filepath.Join(bin, name), []byte("#!/bin/sh\n"+script), 0700); err != nil {
			t.Fatal(err)
		}
	}
	write("open", `printf '%s\n' "$@"`)
	write("codex", `printf '%s\n%s\n' "$CODEX_HOME" "$KILO_LOCAL_API_KEY"`)
	write("claude", `printf '%s\n%s\n%s\n%s\n' "$CLAUDE_CONFIG_DIR" "${ANTHROPIC_AUTH_TOKEN-unset}" "$1" "$2"`)
	write("opencode", `printf '%s\n%s\n%s\n%s\n' "$OPENCODE_CONFIG" "${OPENCODE_CONFIG_CONTENT-unset}" "$1" "$2"`)
	marker := filepath.Join(root, "injected")
	key := "a'b$(touch " + marker + ")`touch " + marker + "`\\key"
	appPath := "/Applications/Team's $(touch ignored).app"
	run := func(command string) (string, error) {
		t.Helper()
		command = strings.ReplaceAll(command, "$HOME", "$KILO_HELPER_TEST_PROFILE")
		cmd := exec.Command("/bin/sh", "-c", command)
		cmd.Env = append(os.Environ(), "PATH="+bin+":"+os.Getenv("PATH"), "KILO_HELPER_TEST_PROFILE="+root, "CODEX_HOME=parent-home", "KILO_LOCAL_API_KEY=parent-key", "ANTHROPIC_AUTH_TOKEN=parent-token", "OPENCODE_CONFIG_CONTENT=conflicting-inline")
		output, err := cmd.CombinedOutput()
		return string(output), err
	}
	command, err := codexLaunchCommand(true, "unix", "macos", appPath, key, "en", true)
	if err != nil {
		t.Fatal(err)
	}
	output, err := run(command)
	if err != nil {
		t.Fatalf("macOS launcher: %v %s", err, output)
	}
	for _, expected := range []string{appPath, "KILO_LOCAL_API_KEY=" + key, "CODEX_HOME=" + filepath.Join(root, ".codex-kilo-desktop")} {
		if !strings.Contains(output, expected+"\n") {
			t.Fatalf("quoted argument lost: %q in %q", expected, output)
		}
	}
	if _, err = os.Stat(marker); !os.IsNotExist(err) {
		t.Fatal("shell expanded a credential")
	}
	command, _ = codexLaunchCommand(false, "unix", "", "", key, "en", true)
	output, err = run(command + "\nprintf '%s\\n%s\\n' \"$CODEX_HOME\" \"$KILO_LOCAL_API_KEY\"")
	if err != nil || output != filepath.Join(root, ".codex-kilo-cli")+"\n"+key+"\nparent-home\nparent-key\n" {
		t.Fatalf("CLI environment escaped scope: %v %q", err, output)
	}
	if err = os.Remove(filepath.Join(root, ".codex-kilo-cli/models.json")); err != nil {
		t.Fatal(err)
	}
	if output, err = run(command); err == nil || !strings.Contains(output, "models.json") {
		t.Fatal("Codex started without its catalog")
	}
	command, _ = claudeLaunchCommand("unix", "en")
	output, err = run(command)
	if err != nil || output != filepath.Join(root, ".claude-kilo")+"\nunset\n--settings\n"+filepath.Join(root, ".claude-kilo/settings.json")+"\n" {
		t.Fatalf("Claude environment reset failed: %v %q", err, output)
	}
	configPath := filepath.Join(root, "Team's config.json")
	_ = os.WriteFile(configPath, []byte("{}"), 0600)
	command, _ = openCodeLaunchCommand(configPath, "vendor/model", "unix")
	output, err = run(command)
	if err != nil || output != configPath+"\nunset\n--model\nkilo-local/vendor/model\n" {
		t.Fatalf("OpenCode arguments changed: %v %q", err, output)
	}
}

func TestNativePowerShellCommandsQuoteAndRestoreEnvironment(t *testing.T) {
	t.Parallel()
	var err error
	powershell := os.Getenv("KILO_TEST_POWERSHELL_BINARY")
	if powershell == "" {
		if runtime.GOOS != "windows" {
			t.Skip("PowerShell execution is covered on Windows; set KILO_TEST_POWERSHELL_BINARY to run here")
		}
		powershell, err = exec.LookPath("pwsh")
		if err != nil {
			powershell, err = exec.LookPath("powershell")
		}
		if err != nil {
			t.Skip("PowerShell execution is covered on Windows")
		}
	}
	root := t.TempDir()
	for _, profile := range []string{".codex-kilo-desktop", ".codex-kilo-cli", ".claude-kilo"} {
		dir := filepath.Join(root, profile)
		if err = os.MkdirAll(dir, 0700); err != nil {
			t.Fatal(err)
		}
		for _, name := range []string{"config.toml", "models.json", "settings.json"} {
			if err = os.WriteFile(filepath.Join(dir, name), []byte("{}"), 0600); err != nil {
				t.Fatal(err)
			}
		}
	}
	configPath := filepath.Join(root, "Team's config.json")
	if err = os.WriteFile(configPath, []byte("{}"), 0600); err != nil {
		t.Fatal(err)
	}
	// PowerShell 7.5 distinguishes absent variables from existing empty values.
	// Exercise the real Env: provider instead of accepting either state as unset.
	names := append([]string{"CODEX_HOME", "KILO_LOCAL_API_KEY", "CODEX_ELECTRON_USER_DATA_PATH", "OPENCODE_CONFIG", "OPENCODE_CONFIG_CONTENT", "CLAUDE_CONFIG_DIR"}, nativeClaudeResetEnv...)
	quotedNames := make([]string, len(names))
	for i, name := range names {
		quotedNames[i] = helperPowerShellQuote(name)
	}
	prefix := `$ErrorActionPreference='Stop'
$kiloTestNames = @(` + strings.Join(quotedNames, ", ") + `)
function Get-KiloTestEnvironment {
  $result = @{}
  foreach ($name in $kiloTestNames) {
    $result[$name] = @{exists=(Test-Path -LiteralPath "Env:$name");value=[Environment]::GetEnvironmentVariable($name, 'Process')}
  }
  return $result
}
function Complete-KiloTestChild($result) {
  $result.env = Get-KiloTestEnvironment
  $result | ConvertTo-Json -Depth 5 -Compress
  if ($env:KILO_HELPER_TEST_FAILURE -eq 'true') { throw 'Synthetic client failure' }
}
function codex { Complete-KiloTestChild @{home=$env:CODEX_HOME;key=$env:KILO_LOCAL_API_KEY} }
function Start-Process { param([string]$FilePath,[object[]]$ArgumentList) Complete-KiloTestChild @{path=$FilePath;args=$ArgumentList;home=$env:CODEX_HOME;key=$env:KILO_LOCAL_API_KEY;ui=$env:CODEX_ELECTRON_USER_DATA_PATH} }
function claude { Complete-KiloTestChild @{dir=$env:CLAUDE_CONFIG_DIR;args=$args} }
function opencode { Complete-KiloTestChild @{config=$env:OPENCODE_CONFIG;args=$args} }
`
	key := "key'$(throw 'injection')`evil"
	desktopCommand, err := codexLaunchCommand(true, "powershell", "windows", `C:\Team's $Codex\Codex.exe`, key, "en", true)
	if err != nil {
		t.Fatal(err)
	}
	cliCommand, err := codexLaunchCommand(false, "powershell", "", "", key, "en", true)
	if err != nil {
		t.Fatal(err)
	}
	claudeCommand, err := claudeLaunchCommand("powershell", "en")
	if err != nil {
		t.Fatal(err)
	}
	openCodeCommand, err := openCodeLaunchCommand(configPath, "vendor/model", "powershell")
	if err != nil {
		t.Fatal(err)
	}
	cases := []struct {
		name, command string
		values        map[string]string
		absent        []string
	}{
		{"codex-desktop", desktopCommand, map[string]string{"key": key, "path": `C:\Team's $Codex\Codex.exe`, "home": filepath.Join(root, ".codex-kilo-desktop")}, nil},
		{"codex-cli", cliCommand, map[string]string{"key": key, "home": filepath.Join(root, ".codex-kilo-cli")}, nil},
		{"claude", claudeCommand, map[string]string{"dir": filepath.Join(root, ".claude-kilo")}, nativeClaudeResetEnv},
		{"opencode", openCodeCommand, map[string]string{"config": configPath}, []string{"OPENCODE_CONFIG_CONTENT"}},
	}
	for _, state := range []string{"value", "absent", "empty"} {
		for _, failure := range []bool{false, true} {
			for _, tc := range cases {
				t.Run(fmt.Sprintf("%s/%s/failure=%v", tc.name, state, failure), func(t *testing.T) {
					setup := `foreach ($name in $kiloTestNames) {
  Remove-Item -LiteralPath "Env:$name" -ErrorAction SilentlyContinue
`
					if state == "value" {
						setup += `  Set-Item -LiteralPath "Env:$name" -Value 'parent-''value$'` + "\n"
					} else if state == "empty" {
						setup += `  Set-Item -LiteralPath "Env:$name" -Value ''` + "\n"
					}
					setup += "}\nGet-KiloTestEnvironment | ConvertTo-Json -Depth 5 -Compress\n$kiloTestFailed = $false\n"
					command := strings.ReplaceAll(tc.command, "$env:USERPROFILE", "$env:KILO_HELPER_TEST_PROFILE")
					command = strings.ReplaceAll(command, "$env:LOCALAPPDATA", "$env:KILO_HELPER_TEST_PROFILE")
					script := prefix + setup + "try {\n" + command + "\n} catch { $kiloTestFailed = $true }\n" + `@{env=(Get-KiloTestEnvironment);failed=$kiloTestFailed} | ConvertTo-Json -Depth 5 -Compress`
					cmd := exec.Command(powershell, "-NoProfile", "-NonInteractive", "-Command", script)
					cmd.Env = append(os.Environ(), "KILO_HELPER_TEST_PROFILE="+root, fmt.Sprintf("KILO_HELPER_TEST_FAILURE=%v", failure))
					out, err := cmd.CombinedOutput()
					if err != nil {
						t.Fatalf("PowerShell failed: %v\n%s", err, out)
					}
					decoder := json.NewDecoder(bytes.NewReader(out))
					var before, child, after map[string]any
					if decoder.Decode(&before) != nil || decoder.Decode(&child) != nil || decoder.Decode(&after) != nil {
						t.Fatalf("PowerShell returned invalid fixture output: %s", out)
					}
					if !reflect.DeepEqual(after["env"], before) {
						t.Fatalf("PowerShell did not restore exact presence and values:\nbefore=%+v\nafter=%+v", before, after)
					}
					if after["failed"] != failure {
						t.Fatalf("Unexpected client failure state: %+v", after)
					}
					for name, value := range tc.values {
						if child[name] != value {
							t.Fatalf("Child %s changed: got %v, want %q", name, child[name], value)
						}
					}
					childEnv, ok := child["env"].(map[string]any)
					if !ok {
						t.Fatal("Child did not report its environment")
					}
					for _, name := range tc.absent {
						entry, ok := childEnv[name].(map[string]any)
						if !ok || entry["exists"] != false || entry["value"] != nil {
							t.Fatalf("Conflicting %s was not removed: %+v", name, entry)
						}
					}
				})
			}
		}
	}
}

func TestNativeReasoningDefaultSelectorKeepsPublishedLevels(t *testing.T) {
	choice := nativeModelChoice{Model: modelInfo{ID: "openai/gpt-5.6-sol"}, DefaultReasoning: "high"}
	levels, initial := nativeReasoningFor(choice)
	if initial != "high" || !reflect.DeepEqual(levels, nativeKnownReasoning[choice.Model.ID].Levels) {
		t.Fatalf("default selector changed levels: %v %s", levels, initial)
	}
	choice.Model.ReasoningEfforts = []string{"low", "max"}
	if _, initial = nativeReasoningFor(choice); initial != "low" {
		t.Fatal("default selector invented an unsupported effort")
	}
	choice.DefaultReasoning = "max"
	if _, initial = nativeReasoningFor(choice); initial != "max" {
		t.Fatal("default selector ignored gateway-supported choice")
	}
	choice.ReasoningCustom = true
	choice.ReasoningLevels = []string{}
	if levels, initial = nativeReasoningFor(choice); len(levels) != 0 || initial != "" {
		t.Fatal("default selector overrode explicit reasoning disable")
	}
}

func TestCodexCatalogDoesNotInferNativeSearchFromFunctionCalling(t *testing.T) {
	yes, no := true, false
	data, err := buildCodexCatalog([]nativeModelChoice{
		{Model: modelInfo{ID: "deepseek/deepseek-v4.1-flash", Tools: &yes}},
		{Model: modelInfo{ID: "vendor/no-tools", Tools: &no}},
		{Model: modelInfo{ID: "vendor/unknown"}},
	}, "", false)
	if err != nil {
		t.Fatal(err)
	}
	var catalog struct {
		Models []map[string]any `json:"models"`
	}
	if err := json.Unmarshal(data, &catalog); err != nil {
		t.Fatal(err)
	}
	got := map[string]any{}
	for _, model := range catalog.Models {
		got[model["slug"].(string)] = model["supports_search_tool"]
	}
	want := map[string]any{"deepseek/deepseek-v4.1-flash": false, "vendor/no-tools": false, "vendor/unknown": false}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("supports_search_tool = %v, want %v", got, want)
	}
}
