package main

import (
	"strings"

	"github.com/tdewolff/parse/v2"
	"github.com/tdewolff/parse/v2/js"
)

// A static index of the installed package. Only parse chunks needed for the
// registry and its imports. Never run bundled JS or resolve against disk.
type t3JSModule struct {
	source  []byte
	modules map[string]*t3JSModule
	tree    *js.AST
	values  map[string]js.IExpr
	imports map[string]t3JSImport
	exports map[string]string
}

type t3JSImport struct{ file, symbol string }

func parseT3Modules(sources map[string][]byte) map[string]*t3JSModule {
	modules := make(map[string]*t3JSModule, len(sources))
	for filename, source := range sources {
		modules[filename] = &t3JSModule{source: source, modules: modules}
	}
	return modules
}

func (m *t3JSModule) parse() bool {
	if m == nil {
		return false
	}
	if m.source == nil {
		return m.tree != nil
	}
	input := parse.NewInputBytes(m.source)
	defer input.Restore()
	m.source = nil
	tree, err := js.Parse(input, js.Options{})
	if err != nil {
		return false
	}
	m.values = t3JSBindings(&tree.BlockStmt)
	m.imports = make(map[string]t3JSImport)
	m.exports = make(map[string]string)
	for _, statement := range tree.List {
		switch decl := statement.(type) {
		case *js.ImportStmt:
			file := strings.Trim(string(decl.Module), "\"'")
			if !strings.HasPrefix(file, "./") {
				continue
			}
			for _, alias := range decl.List {
				local, remote := string(alias.Binding), string(alias.Name)
				if remote == "" {
					remote = local
				}
				m.imports[local] = t3JSImport{file[2:], remote}
			}
		case *js.ExportStmt:
			if decl.Module != nil {
				continue
			}
			for _, alias := range decl.List {
				local, remote := string(alias.Name), string(alias.Binding)
				if local == "" {
					local = remote
				}
				m.exports[remote] = local
			}
		}
	}
	m.tree = tree
	return true
}

// Only accept a direct top-level binding or a named import of one. No
// concatenation of coincidentally identical minifier names across chunks.
func (m *t3JSModule) resolve(name string) (*t3JSModule, js.IExpr) {
	if name == "" || !m.parse() {
		return nil, nil
	}
	if ref, ok := m.imports[name]; ok {
		m = m.modules[ref.file]
		if !m.parse() {
			return nil, nil
		}
		name = m.exports[ref.symbol]
	}
	if value := m.values[name]; value != nil {
		return m, value
	}
	return nil, nil
}

func t3JSBindings(block *js.BlockStmt) map[string]js.IExpr {
	values := make(map[string]js.IExpr)
	for _, stmt := range block.List {
		switch decl := stmt.(type) {
		case *js.VarDecl:
			for _, item := range decl.List {
				if v, ok := item.Binding.(*js.Var); ok {
					values[string(v.Name())] = item.Default
				}
			}
		case *js.FuncDecl:
			if decl.Name != nil {
				values[string(decl.Name.Name())] = decl
			}
		}
	}
	return values
}

type t3JSVisit func(js.INode) bool

func (visit t3JSVisit) Enter(n js.INode) js.IVisitor {
	if visit(n) {
		return visit
	}
	return nil
}
func (t3JSVisit) Exit(js.INode) {}

func t3JSName(expr js.IExpr) string {
	if v, ok := expr.(*js.Var); ok {
		return string(v.Name())
	}
	return ""
}

func t3JSCode(node js.INode) string {
	if node == nil {
		return ""
	}
	var output strings.Builder
	node.JS(&output)
	return output.String()
}

// Reject ambiguous fields and overrides when inspecting contract objects.
func t3JSField(expr js.IExpr, key string) js.IExpr {
	obj, ok := expr.(*js.ObjectExpr)
	if !ok {
		return nil
	}
	var result js.IExpr
	for _, p := range obj.List {
		if p.Spread || p.Name == nil || p.Name.IsComputed() {
			return nil
		}
		if p.Name.IsIdent([]byte(key)) {
			if result != nil {
				return nil
			}
			result = p.Value
		}
	}
	return result
}
