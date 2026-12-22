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
	exports map[string]t3JSImport
}

type t3JSImport struct{ file, symbol string }

// Keep ambiguous references unresolved even when a later declaration looks
// valid. Only sibling modules present in the bounded ASAR index can match.
func t3JSReference(index map[string]t3JSImport, name, symbol string, module []byte) {
	var file string
	if module != nil {
		// Strip only the matching delimiters. A quote inside the literal
		// belongs to the filename and must not resolve to a different file.
		if len(module) < 2 || module[0] != module[len(module)-1] || module[0] != '"' && module[0] != '\'' {
			index[name] = t3JSImport{}
			return
		}
		path := string(module[1 : len(module)-1])
		var ok bool
		if file, ok = strings.CutPrefix(path, "./"); !ok || file == "" || strings.ContainsAny(file, "/\\:") {
			symbol = ""
		}
	}
	if _, duplicate := index[name]; duplicate {
		symbol = ""
	}
	index[name] = t3JSImport{file, symbol}
}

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
	m.exports = make(map[string]t3JSImport)
	for _, statement := range tree.List {
		switch decl := statement.(type) {
		case *js.ImportStmt:
			for _, alias := range decl.List {
				local, remote := string(alias.Binding), string(alias.Name)
				if remote == "" {
					remote = local
				}
				t3JSReference(m.imports, local, remote, decl.Module)
			}
		case *js.ExportStmt:
			for _, alias := range decl.List {
				local, remote := string(alias.Name), string(alias.Binding)
				if local == "" {
					local = remote
				}
				t3JSReference(m.exports, remote, local, decl.Module)
			}
		}
	}
	m.tree = tree
	return true
}

// Follow named re-exports and import aliases. Bound the depth even for
// cyclic graphs. A bare symbol in an unrelated chunk is never evidence.
func (m *t3JSModule) resolveExport(symbol string) (*t3JSModule, string) {
	for depth := 0; depth < 8 && symbol != "" && m.parse(); depth++ {
		ref := m.exports[symbol]
		if ref.symbol == "" {
			break
		}
		if ref.file == "" {
			if imported, ok := m.imports[ref.symbol]; ok {
				ref = imported
			} else if m.values[ref.symbol] != nil {
				return m, ref.symbol
			} else {
				break
			}
		}
		m, symbol = m.modules[ref.file], ref.symbol
	}
	return nil, ""
}

func (m *t3JSModule) resolve(name string) (*t3JSModule, js.IExpr) {
	if name == "" || !m.parse() {
		return nil, nil
	}
	if ref, ok := m.imports[name]; ok {
		m, name = m.modules[ref.file].resolveExport(ref.symbol)
		if m == nil {
			return nil, nil
		}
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
