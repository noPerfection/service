package service

import (
	"bytes"
	"errors"
	"fmt"
	"go/ast"
	"go/format"
	"go/parser"
	"go/printer"
	"go/token"
	"os"
	"path"
	"path/filepath"
	"strconv"
	"strings"

	"github.com/noPerfection/service/package_url"
	"github.com/noPerfection/topology/config"
)

type hostPackageAST struct {
	info   *package_url.PackageInfo
	fset   *token.FileSet
	files  []*ast.File
	consts map[string]string
	funcs  map[string]*ast.FuncDecl
}

func loadHostPackage(hostModuleURL string) (*hostPackageAST, error) {
	if hostModuleURL == "" {
		return nil, fmt.Errorf("host module url is empty")
	}

	info, err := package_url.New(hostModuleURL)
	if err != nil {
		return nil, fmt.Errorf("package_url.New(%q): %w", hostModuleURL, err)
	}
	if !info.IsMain() {
		return nil, fmt.Errorf("host module %q is not a main package", hostModuleURL)
	}

	sourceFiles := info.SourceFiles()
	if len(sourceFiles) == 0 {
		return nil, fmt.Errorf("host module %q has no source files", hostModuleURL)
	}

	fset := token.NewFileSet()
	files := make([]*ast.File, 0, len(sourceFiles))
	for _, sourceFile := range sourceFiles {
		file, err := parser.ParseFile(fset, sourceFile, nil, parser.ParseComments)
		if err != nil {
			return nil, fmt.Errorf("parser.ParseFile(%q): %w", sourceFile, err)
		}
		files = append(files, file)
	}

	host := &hostPackageAST{
		info:   info,
		fset:   fset,
		files:  files,
		consts: packageConsts(files),
		funcs:  packageFuncs(files),
	}
	return host, nil
}

func packageConsts(files []*ast.File) map[string]string {
	consts := make(map[string]string)
	for _, file := range files {
		for _, decl := range file.Decls {
			gen, ok := decl.(*ast.GenDecl)
			if !ok || gen.Tok != token.CONST {
				continue
			}
			for _, spec := range gen.Specs {
				valueSpec, ok := spec.(*ast.ValueSpec)
				if !ok {
					continue
				}
				for i, name := range valueSpec.Names {
					if name.Name == "_" {
						continue
					}
					if i >= len(valueSpec.Values) {
						continue
					}
					if value, ok := stringExpr(valueSpec.Values[i], consts); ok {
						consts[name.Name] = value
					}
				}
			}
		}
	}
	return consts
}

func packageFuncs(files []*ast.File) map[string]*ast.FuncDecl {
	funcs := make(map[string]*ast.FuncDecl)
	for _, file := range files {
		for _, decl := range file.Decls {
			fn, ok := decl.(*ast.FuncDecl)
			if !ok || fn.Name == nil || fn.Recv != nil {
				continue
			}
			funcs[fn.Name.Name] = fn
		}
	}
	return funcs
}

func importLocalName(files []*ast.File, importPath string) (string, bool) {
	for _, file := range files {
		for _, decl := range file.Decls {
			gen, ok := decl.(*ast.GenDecl)
			if !ok || gen.Tok != token.IMPORT {
				continue
			}
			for _, spec := range gen.Specs {
				importSpec, ok := spec.(*ast.ImportSpec)
				if !ok || importSpec.Path == nil {
					continue
				}
				pathValue, err := strconv.Unquote(importSpec.Path.Value)
				if err != nil || pathValue != importPath {
					continue
				}
				if importSpec.Name != nil {
					return importSpec.Name.Name, true
				}
				return path.Base(pathValue), true
			}
		}
	}
	return "", false
}

func findMainFunc(files []*ast.File) *ast.FuncDecl {
	for _, file := range files {
		for _, decl := range file.Decls {
			fn, ok := decl.(*ast.FuncDecl)
			if ok && fn.Name.Name == "main" && fn.Recv == nil {
				return fn
			}
		}
	}
	return nil
}

const startInprocTopologyCall = "startInprocTopology()"

var hostServiceConstructors = []string{"New", "NewExt", "NewProxy"}

// HostMainSourceContains reports whether main.go contains substr, or when substr is
// startInprocTopologyCall whether main() actively calls startInprocTopology().
func HostMainSourceContains(hostModuleURL string, substr string) (bool, error) {
	host, err := loadHostPackage(hostModuleURL)
	if err != nil {
		return false, fmt.Errorf("loadHostPackage: %w", err)
	}
	return hostMainSourceContains(host, substr), nil
}

func hostMainSourceContains(host *hostPackageAST, substr string) bool {
	if host == nil {
		return false
	}
	if substr == startInprocTopologyCall {
		return hostMainReferencesStartInprocTopologyCall(host)
	}
	mainPath := filepath.Join(hostPackageDir(host), "main.go")
	content, err := os.ReadFile(mainPath)
	if err != nil {
		return false
	}
	return strings.Contains(string(content), substr)
}

func hostMainReferencesStartInprocTopologyCall(host *hostPackageAST) bool {
	if host == nil {
		return false
	}
	mainFn := findMainFunc(host.files)
	return mainFn != nil && mainBodyCallsStartInprocTopology(mainFn)
}

func mainBodyCallsStartInprocTopology(mainFn *ast.FuncDecl) bool {
	if mainFn == nil || mainFn.Body == nil {
		return false
	}
	found := false
	ast.Inspect(mainFn.Body, func(node ast.Node) bool {
		call, ok := node.(*ast.CallExpr)
		if !ok {
			return true
		}
		ident, ok := call.Fun.(*ast.Ident)
		if ok && ident.Name == "startInprocTopology" {
			found = true
			return false
		}
		return true
	})
	return found
}

// EnsureStartInprocTopologyCall inserts startInprocTopology() before the host service Start() in main.go.
// When mainAnchorVar is non-empty, it names the host service variable in main() instead of matching
// service.New(serviceName) on the service package.
// When topologyVar is non-empty, startInprocTopology is called with that main() variable.
func EnsureStartInprocTopologyCall(hostModuleURL string, serviceName string, mainAnchorVar, topologyVar string) (mainEdited bool, err error) {
	if hostModuleURL == "" {
		return false, fmt.Errorf("host module url is empty")
	}
	if serviceName == "" {
		return false, fmt.Errorf("service name is empty")
	}

	host, err := loadHostPackage(hostModuleURL)
	if err != nil {
		return false, fmt.Errorf("loadHostPackage: %w", err)
	}

	file, mainFn := findMainFile(host)
	if mainFn == nil || mainFn.Body == nil {
		return false, fmt.Errorf("main() not found in host package")
	}
	mainPath := host.fset.File(file.Pos()).Name()
	if mainBodyCallsStartInprocTopology(mainFn) {
		patched, patchErr := patchMainStartInprocTopologyCall(mainFn, topologyVar)
		if patchErr != nil {
			return false, patchErr
		}
		if !patched {
			return false, nil
		}
		if err := writeGoFile(host.fset, file, mainPath); err != nil {
			return false, err
		}
		return true, nil
	}

	servicePkg := serviceImportLocalName(host.files)
	var appIdent string
	if strings.TrimSpace(mainAnchorVar) != "" {
		appIdent, err = hostAppIdentFromMainAnchorVar(mainFn, mainAnchorVar)
		if err != nil {
			return false, err
		}
	} else {
		appIdent, err = hostAppIdentFromServiceConstructor(mainFn, servicePkg, serviceName, host.consts)
		if err != nil {
			if errors.Is(err, ErrDynamicServiceName) {
				return false, fmt.Errorf("%w: please add startInprocTopology() before the host service Start() in %s", err, mainPath)
			}
			return false, err
		}
	}

	insertAt := insertIndexBeforeIdentStart(mainFn, appIdent)
	if insertAt >= len(mainFn.Body.List) {
		return false, fmt.Errorf("host service %q Start() not found in main()", appIdent)
	}

	stmts := buildStartInprocTopologyStmts(mainFn, appIdent, topologyVar)
	mainFn.Body.List = append(mainFn.Body.List[:insertAt], append(stmts, mainFn.Body.List[insertAt:]...)...)

	if err := writeGoFile(host.fset, file, mainPath); err != nil {
		return false, err
	}
	return true, nil
}

func hostAppIdentFromServiceConstructor(mainFn *ast.FuncDecl, servicePkg, serviceName string, consts map[string]string) (string, error) {
	if mainFn == nil || mainFn.Body == nil {
		return "", fmt.Errorf("main() body is nil")
	}

	var appIdent string
	ast.Inspect(mainFn.Body, func(node ast.Node) bool {
		stmt, ok := node.(*ast.AssignStmt)
		if !ok || len(stmt.Lhs) == 0 || len(stmt.Rhs) == 0 {
			return true
		}
		call, ok := stmt.Rhs[0].(*ast.CallExpr)
		if !ok {
			return true
		}
		sel, ok := call.Fun.(*ast.SelectorExpr)
		if !ok {
			return true
		}
		pkgIdent, ok := sel.X.(*ast.Ident)
		if !ok || pkgIdent.Name != servicePkg {
			return true
		}
		if !isHostServiceConstructor(sel.Sel.Name) {
			return true
		}
		matches, dynamic, err := constructorMatchesServiceName(call, serviceName, consts)
		if err != nil {
			return true
		}
		if dynamic {
			return true
		}
		if !matches {
			return true
		}
		if lhs, ok := stmt.Lhs[0].(*ast.Ident); ok {
			appIdent = lhs.Name
			return false
		}
		return true
	})
	if appIdent != "" {
		return appIdent, nil
	}
	if hasDynamicHostServiceConstructor(mainFn, servicePkg) {
		return "", ErrDynamicServiceName
	}
	return "", fmt.Errorf("host service constructor for %q not found in main()", serviceName)
}

func hostAppIdentFromMainAnchorVar(mainFn *ast.FuncDecl, anchorVar string) (string, error) {
	anchorVar = strings.TrimSpace(anchorVar)
	if mainFn == nil || mainFn.Body == nil {
		return "", fmt.Errorf("main() body is nil")
	}
	if anchorVar == "" {
		return "", fmt.Errorf("main anchor var is empty")
	}
	if !mainDeclaresIdent(mainFn, anchorVar) {
		return "", fmt.Errorf("main-anchor-var %q not found in main()", anchorVar)
	}
	if insertIndexBeforeIdentStart(mainFn, anchorVar) >= len(mainFn.Body.List) {
		return "", fmt.Errorf("main-anchor-var %q has no Start() call in main()", anchorVar)
	}
	return anchorVar, nil
}

func mainDeclaresIdent(mainFn *ast.FuncDecl, name string) bool {
	if mainFn == nil || mainFn.Body == nil || name == "" {
		return false
	}
	found := false
	ast.Inspect(mainFn.Body, func(node ast.Node) bool {
		stmt, ok := node.(*ast.AssignStmt)
		if !ok {
			return true
		}
		for _, lhs := range stmt.Lhs {
			if id, ok := lhs.(*ast.Ident); ok && id.Name == name {
				found = true
				return false
			}
		}
		return true
	})
	return found
}

func isHostServiceConstructor(name string) bool {
	for _, constructor := range hostServiceConstructors {
		if name == constructor {
			return true
		}
	}
	return false
}

func constructorMatchesServiceName(call *ast.CallExpr, serviceName string, consts map[string]string) (matches bool, dynamic bool, err error) {
	if len(call.Args) == 0 {
		return serviceName == "main", false, nil
	}
	name, evalErr := evalStringExpr(call.Args[0], consts)
	if evalErr != nil {
		return false, true, evalErr
	}
	return name == serviceName, false, nil
}

func hasDynamicHostServiceConstructor(mainFn *ast.FuncDecl, servicePkg string) bool {
	found := false
	ast.Inspect(mainFn.Body, func(node ast.Node) bool {
		stmt, ok := node.(*ast.AssignStmt)
		if !ok || len(stmt.Rhs) == 0 {
			return true
		}
		call, ok := stmt.Rhs[0].(*ast.CallExpr)
		if !ok {
			return true
		}
		sel, ok := call.Fun.(*ast.SelectorExpr)
		if !ok {
			return true
		}
		pkgIdent, ok := sel.X.(*ast.Ident)
		if !ok || pkgIdent.Name != servicePkg {
			return true
		}
		if !isHostServiceConstructor(sel.Sel.Name) {
			return true
		}
		if len(call.Args) == 0 {
			return true
		}
		if _, evalErr := evalStringExpr(call.Args[0], map[string]string{}); evalErr != nil {
			found = true
			return false
		}
		return true
	})
	return found
}

func patchMainStartInprocTopologyCall(mainFn *ast.FuncDecl, topologyVar string) (patched bool, err error) {
	topologyVar = strings.TrimSpace(topologyVar)
	if mainFn == nil || mainFn.Body == nil || topologyVar == "" {
		return false, nil
	}
	if !mainDeclaresIdent(mainFn, topologyVar) {
		return false, fmt.Errorf("main-topology-var %q not found in main()", topologyVar)
	}
	patched = false
	ast.Inspect(mainFn.Body, func(node ast.Node) bool {
		ifStmt, ok := node.(*ast.IfStmt)
		if !ok || ifStmt.Init == nil {
			return true
		}
		assign, ok := ifStmt.Init.(*ast.AssignStmt)
		if !ok || len(assign.Rhs) != 1 {
			return true
		}
		call, ok := assign.Rhs[0].(*ast.CallExpr)
		if !ok {
			return true
		}
		ident, ok := call.Fun.(*ast.Ident)
		if !ok || ident.Name != "startInprocTopology" {
			return true
		}
		if len(call.Args) == 1 {
			return false
		}
		call.Args = []ast.Expr{&ast.Ident{Name: topologyVar}}
		patched = true
		return false
	})
	return patched, nil
}

func buildStartInprocTopologyStmts(mainFn *ast.FuncDecl, appIdent, topologyVar string) []ast.Stmt {
	startCall := &ast.CallExpr{Fun: &ast.Ident{Name: "startInprocTopology"}}
	if strings.TrimSpace(topologyVar) != "" && mainDeclaresIdent(mainFn, topologyVar) {
		startCall.Args = []ast.Expr{&ast.Ident{Name: topologyVar}}
	}
	ifStmt := &ast.IfStmt{
		Init: &ast.AssignStmt{
			Lhs: []ast.Expr{&ast.Ident{Name: "err"}},
			Tok: token.DEFINE,
			Rhs: []ast.Expr{startCall},
		},
		Cond: &ast.BinaryExpr{
			X:  &ast.Ident{Name: "err"},
			Op: token.NEQ,
			Y:  &ast.Ident{Name: "nil"},
		},
		Body: &ast.BlockStmt{List: []ast.Stmt{
			&ast.ExprStmt{X: &ast.CallExpr{
				Fun:  &ast.Ident{Name: "panic"},
				Args: []ast.Expr{&ast.Ident{Name: "err"}},
			}},
		}},
	}
	if !mainUsesPanicOnStartError(mainFn, appIdent) {
		ifStmt.Body = &ast.BlockStmt{List: []ast.Stmt{
			&ast.ReturnStmt{Results: []ast.Expr{&ast.Ident{Name: "err"}}},
		}}
	}
	return []ast.Stmt{ifStmt}
}

func mainUsesPanicOnStartError(mainFn *ast.FuncDecl, appIdent string) bool {
	if mainFn == nil || mainFn.Body == nil || appIdent == "" {
		return true
	}
	usesPanic := true
	ast.Inspect(mainFn.Body, func(node ast.Node) bool {
		ifStmt, ok := node.(*ast.IfStmt)
		if !ok || ifStmt.Init == nil {
			return true
		}
		assign, ok := ifStmt.Init.(*ast.AssignStmt)
		if !ok || len(assign.Rhs) != 1 {
			return true
		}
		call, ok := assign.Rhs[0].(*ast.CallExpr)
		if !ok {
			return true
		}
		sel, ok := call.Fun.(*ast.SelectorExpr)
		if !ok || sel.Sel.Name != "Start" {
			return true
		}
		ident, ok := sel.X.(*ast.Ident)
		if !ok || ident.Name != appIdent {
			return true
		}
		for _, stmt := range ifStmt.Body.List {
			if _, ok := stmt.(*ast.ExprStmt); ok {
				if exprStmt, ok := stmt.(*ast.ExprStmt); ok {
					if panicCall, ok := exprStmt.X.(*ast.CallExpr); ok {
						if panicIdent, ok := panicCall.Fun.(*ast.Ident); ok && panicIdent.Name == "panic" {
							usesPanic = true
							return false
						}
					}
				}
			}
			if _, ok := stmt.(*ast.ReturnStmt); ok {
				usesPanic = false
				return false
			}
		}
		return true
	})
	return usesPanic
}

func findSetServiceConfigLiteral(host *hostPackageAST, targetName string) (*ast.CompositeLit, error) {
	mainFn := findMainFunc(host.files)
	if mainFn == nil || mainFn.Body == nil {
		return nil, ErrNoModuleURL
	}

	var matched *ast.CompositeLit
	ast.Inspect(mainFn.Body, func(node ast.Node) bool {
		call, ok := node.(*ast.CallExpr)
		if !ok || len(call.Args) == 0 {
			return true
		}
		sel, ok := call.Fun.(*ast.SelectorExpr)
		if !ok || sel.Sel.Name != "SetServiceConfig" {
			return true
		}
		if _, ok := sel.X.(*ast.Ident); !ok {
			return true
		}

		lit, err := resolveServiceConfigArg(host, call.Args[0])
		if err != nil {
			return true
		}
		name, err := structStringField(lit, "Name", host.consts)
		if err != nil {
			return true
		}
		if name != targetName {
			return true
		}
		matched = lit
		return false
	})

	if matched == nil {
		return nil, ErrNoModuleURL
	}
	return matched, nil
}

func resolveServiceConfigArg(host *hostPackageAST, expr ast.Expr) (*ast.CompositeLit, error) {
	switch value := expr.(type) {
	case *ast.CompositeLit:
		return value, nil
	case *ast.CallExpr:
		ident, ok := value.Fun.(*ast.Ident)
		if !ok {
			return nil, ErrDynamicModuleURL
		}
		fn, ok := host.funcs[ident.Name]
		if !ok {
			return nil, ErrDynamicModuleURL
		}
		if len(value.Args) > 0 {
			return nil, ErrDynamicModuleURL
		}
		return returnStructLiteral(fn)
	default:
		return nil, ErrDynamicModuleURL
	}
}

func returnStructLiteral(fn *ast.FuncDecl) (*ast.CompositeLit, error) {
	if fn == nil || fn.Body == nil {
		return nil, ErrDynamicModuleURL
	}
	var lit *ast.CompositeLit
	for _, stmt := range fn.Body.List {
		ret, ok := stmt.(*ast.ReturnStmt)
		if !ok || len(ret.Results) == 0 {
			continue
		}
		composite, ok := ret.Results[0].(*ast.CompositeLit)
		if !ok {
			return nil, ErrDynamicModuleURL
		}
		lit = composite
	}
	if lit == nil {
		return nil, ErrDynamicModuleURL
	}
	return lit, nil
}

func structStringField(lit *ast.CompositeLit, fieldName string, consts map[string]string) (string, error) {
	if lit == nil {
		return "", ErrNoModuleURL
	}
	for _, elt := range lit.Elts {
		kv, ok := elt.(*ast.KeyValueExpr)
		if !ok {
			continue
		}
		key, ok := kv.Key.(*ast.Ident)
		if !ok || key.Name != fieldName {
			continue
		}
		return evalStringExpr(kv.Value, consts)
	}
	return "", ErrNoModuleURL
}

func findModuleURLStringLit(host *hostPackageAST, serviceName string) (*ast.BasicLit, error) {
	configLit, err := findSetServiceConfigLiteral(host, serviceName)
	if err != nil {
		return nil, err
	}
	for _, elt := range configLit.Elts {
		kv, ok := elt.(*ast.KeyValueExpr)
		if !ok {
			continue
		}
		key, ok := kv.Key.(*ast.Ident)
		if !ok || key.Name != "ModuleUrl" {
			continue
		}
		return stringValueLit(host.files, kv.Value)
	}
	return nil, ErrNoModuleURL
}

func stringValueLit(files []*ast.File, expr ast.Expr) (*ast.BasicLit, error) {
	switch value := expr.(type) {
	case *ast.BasicLit:
		if value.Kind != token.STRING {
			return nil, ErrDynamicModuleURL
		}
		return value, nil
	case *ast.Ident:
		return findConstStringLit(files, value.Name)
	default:
		return nil, ErrDynamicModuleURL
	}
}

func findConstStringLit(files []*ast.File, name string) (*ast.BasicLit, error) {
	for _, file := range files {
		for _, decl := range file.Decls {
			gen, ok := decl.(*ast.GenDecl)
			if !ok || gen.Tok != token.CONST {
				continue
			}
			for _, spec := range gen.Specs {
				valueSpec, ok := spec.(*ast.ValueSpec)
				if !ok {
					continue
				}
				for i, ident := range valueSpec.Names {
					if ident.Name != name {
						continue
					}
					if i >= len(valueSpec.Values) {
						return nil, ErrNoModuleURL
					}
					lit, ok := valueSpec.Values[i].(*ast.BasicLit)
					if !ok || lit.Kind != token.STRING {
						return nil, ErrDynamicModuleURL
					}
					return lit, nil
				}
			}
		}
	}
	return nil, ErrNoModuleURL
}

func writeHostPackage(host *hostPackageAST) error {
	if host == nil || host.fset == nil {
		return fmt.Errorf("host package ast is nil")
	}
	for _, file := range host.files {
		filePath := host.fset.File(file.Pos()).Name()
		if filePath == "" {
			return fmt.Errorf("host source file path is empty")
		}
		var buf bytes.Buffer
		if err := printer.Fprint(&buf, host.fset, file); err != nil {
			return fmt.Errorf("printer.Fprint(%q): %w", filePath, err)
		}
		formatted, err := format.Source(buf.Bytes())
		if err != nil {
			return fmt.Errorf("format.Source(%q): %w", filePath, err)
		}
		if err := os.WriteFile(filePath, formatted, 0o644); err != nil {
			return fmt.Errorf("write %q: %w", filePath, err)
		}
	}
	return nil
}
func evalStringExpr(expr ast.Expr, consts map[string]string) (string, error) {
	if value, ok := stringExpr(expr, consts); ok {
		return value, nil
	}
	return "", ErrDynamicModuleURL
}

func stringExpr(expr ast.Expr, consts map[string]string) (string, bool) {
	switch value := expr.(type) {
	case *ast.BasicLit:
		if value.Kind != token.STRING {
			return "", false
		}
		unquoted, err := strconv.Unquote(value.Value)
		if err != nil {
			return "", false
		}
		return unquoted, true
	case *ast.Ident:
		if consts == nil {
			return "", false
		}
		constValue, ok := consts[value.Name]
		return constValue, ok
	default:
		return "", false
	}
}

func findMainFile(host *hostPackageAST) (*ast.File, *ast.FuncDecl) {
	for _, file := range host.files {
		for _, decl := range file.Decls {
			fn, ok := decl.(*ast.FuncDecl)
			if ok && fn.Name.Name == "main" && fn.Recv == nil {
				return file, fn
			}
		}
	}
	return nil, nil
}

func serviceImportLocalName(files []*ast.File) string {
	if name, ok := importLocalName(files, "github.com/noPerfection/service"); ok {
		return name
	}
	return "service"
}

func inprocVarName(localName string) string {
	return localName + "App"
}

func inprocStarted(mainFn *ast.FuncDecl, localName, varName string) bool {
	if mainFn == nil || mainFn.Body == nil {
		return false
	}
	hasNew := false
	hasStart := false
	ast.Inspect(mainFn.Body, func(node ast.Node) bool {
		switch stmt := node.(type) {
		case *ast.AssignStmt:
			if len(stmt.Rhs) != 1 {
				return true
			}
			call, ok := stmt.Rhs[0].(*ast.CallExpr)
			if !ok {
				return true
			}
			sel, ok := call.Fun.(*ast.SelectorExpr)
			if !ok || sel.Sel.Name != "New" {
				return true
			}
			if ident, ok := sel.X.(*ast.Ident); ok && ident.Name == localName {
				if len(stmt.Lhs) > 0 {
					if lhs, ok := stmt.Lhs[0].(*ast.Ident); ok && lhs.Name == varName {
						hasNew = true
					}
				}
			}
		case *ast.CallExpr:
			sel, ok := stmt.Fun.(*ast.SelectorExpr)
			if !ok || sel.Sel.Name != "Start" {
				return true
			}
			if ident, ok := sel.X.(*ast.Ident); ok && ident.Name == varName {
				hasStart = true
			}
		}
		return true
	})
	return hasNew && hasStart
}

func hostAppIdentFromNew(mainFn *ast.FuncDecl, servicePkg string) string {
	if mainFn == nil || mainFn.Body == nil {
		return ""
	}
	var appIdent string
	ast.Inspect(mainFn.Body, func(node ast.Node) bool {
		stmt, ok := node.(*ast.AssignStmt)
		if !ok || len(stmt.Lhs) == 0 || len(stmt.Rhs) == 0 {
			return true
		}
		call, ok := stmt.Rhs[0].(*ast.CallExpr)
		if !ok {
			return true
		}
		sel, ok := call.Fun.(*ast.SelectorExpr)
		if !ok || sel.Sel.Name != "New" {
			return true
		}
		if ident, ok := sel.X.(*ast.Ident); !ok || ident.Name != servicePkg {
			return true
		}
		if lhs, ok := stmt.Lhs[0].(*ast.Ident); ok {
			appIdent = lhs.Name
			return false
		}
		return true
	})
	return appIdent
}

func insertIndexBeforeIdentStart(mainFn *ast.FuncDecl, ident string) int {
	if mainFn == nil || mainFn.Body == nil || ident == "" {
		return len(mainFn.Body.List)
	}
	for i, stmt := range mainFn.Body.List {
		if stmtCallsIdentStart(stmt, ident) {
			return i
		}
	}
	return len(mainFn.Body.List)
}

func stmtCallsIdentStart(stmt ast.Stmt, ident string) bool {
	found := false
	ast.Inspect(stmt, func(node ast.Node) bool {
		call, ok := node.(*ast.CallExpr)
		if !ok {
			return true
		}
		sel, ok := call.Fun.(*ast.SelectorExpr)
		if !ok || sel.Sel.Name != "Start" {
			return true
		}
		if id, ok := sel.X.(*ast.Ident); ok && id.Name == ident {
			found = true
			return false
		}
		return true
	})
	return found
}

func inprocImportLocalName(pkgInfo *package_url.PackageInfo) string {
	if pkgInfo == nil {
		return ""
	}
	files := pkgInfo.SourceFiles()
	if len(files) > 0 {
		fset := token.NewFileSet()
		file, err := parser.ParseFile(fset, files[0], nil, parser.PackageClauseOnly)
		if err == nil && file.Name != nil {
			return file.Name.Name
		}
	}
	base := path.Base(pkgInfo.ImportClause())
	return strings.NewReplacer("-", "").Replace(base)
}

func ensureImportInFile(file *ast.File, pkgInfo *package_url.PackageInfo) string {
	importPath := pkgInfo.ImportClause()
	localName := inprocImportLocalName(pkgInfo)
	for _, decl := range file.Decls {
		gen, ok := decl.(*ast.GenDecl)
		if !ok || gen.Tok != token.IMPORT {
			continue
		}
		for _, spec := range gen.Specs {
			importSpec, ok := spec.(*ast.ImportSpec)
			if !ok || importSpec.Path == nil {
				continue
			}
			pathValue, err := strconv.Unquote(importSpec.Path.Value)
			if err != nil || pathValue != importPath {
				continue
			}
			if importSpec.Name != nil {
				return importSpec.Name.Name
			}
			return localName
		}
		importSpec := &ast.ImportSpec{
			Path: &ast.BasicLit{Kind: token.STRING, Value: strconv.Quote(importPath)},
		}
		if localName != path.Base(importPath) {
			importSpec.Name = &ast.Ident{Name: localName}
		}
		gen.Specs = append(gen.Specs, importSpec)
		return localName
	}

	newImport := &ast.ImportSpec{
		Path: &ast.BasicLit{Kind: token.STRING, Value: strconv.Quote(importPath)},
	}
	if localName != path.Base(importPath) {
		newImport.Name = &ast.Ident{Name: localName}
	}
	importDecl := &ast.GenDecl{
		Tok:   token.IMPORT,
		Specs: []ast.Spec{newImport},
	}
	insertAt := 1
	if len(file.Decls) == 0 {
		insertAt = 0
	}
	file.Decls = append(file.Decls[:insertAt], append([]ast.Decl{importDecl}, file.Decls[insertAt:]...)...)
	return localName
}

const inprocTopologyFilename = "inproc_topology.go"

const inprocTopologySkeleton = `// This file is managed by no perfection.
package main

import (
	"github.com/noPerfection/service"
)

func startInprocTopology() error {
	inprocTopology, err := service.NewInprocExtension()
	if err != nil {
		return err
	}

	return inprocTopology.Start()
}
`

const inprocTopologySkeletonWithPath = `// This file is managed by no perfection.
package main

import (
	"github.com/noPerfection/service"
)

func startInprocTopology(topologyPath string) error {
	inprocTopology, err := service.NewInprocExtension()
	if err != nil {
		return err
	}
	if err := inprocTopology.SetTopologyParams(map[string]any{
		service.TopologyParamFilepath: topologyPath,
	}); err != nil {
		return err
	}

	return inprocTopology.Start()
}
`

const inprocTopologyFuncPathParam = "topologyPath"

func inprocTopologySkeletonSource(topologyVar string) string {
	if strings.TrimSpace(topologyVar) != "" {
		return inprocTopologySkeletonWithPath
	}
	return inprocTopologySkeleton
}

// getInprocServices returns resolved SetService names from the host's inproc_topology.go.
func getInprocServices(hostModuleURL string) ([]string, error) {
	if hostModuleURL == "" {
		return nil, fmt.Errorf("host module url is empty")
	}
	host, err := loadHostPackage(hostModuleURL)
	if err != nil {
		return nil, fmt.Errorf("loadHostPackage: %w", err)
	}
	filePath := filepath.Join(hostPackageDir(host), inprocTopologyFilename)
	if _, err := os.Stat(filePath); err != nil {
		if os.IsNotExist(err) {
			return nil, nil
		}
		return nil, fmt.Errorf("stat %q: %w", filePath, err)
	}
	file, err := parser.ParseFile(host.fset, filePath, nil, parser.ParseComments)
	if err != nil {
		return nil, fmt.Errorf("parser.ParseFile(%q): %w", filePath, err)
	}
	fn := findFuncDecl(file, "startInprocTopology")
	if fn == nil {
		return nil, fmt.Errorf("%q: startInprocTopology not found", filePath)
	}
	registrations := listInprocTopologyRegistrations(fn, host)
	names := make([]string, 0, len(registrations))
	for _, reg := range registrations {
		if reg.name == "" {
			continue
		}
		names = append(names, reg.name)
	}
	return names, nil
}

// RemoveInprocTopologyServices removes SetService wiring and service constructors for serviceNames.
func RemoveInprocTopologyServices(hostModuleURL string, serviceNames []string) (edited bool, err error) {
	if hostModuleURL == "" {
		return false, fmt.Errorf("host module url is empty")
	}
	if len(serviceNames) == 0 {
		return false, nil
	}
	wantNames := make(map[string]struct{}, len(serviceNames))
	for _, name := range serviceNames {
		if name == "" {
			continue
		}
		wantNames[name] = struct{}{}
	}
	if len(wantNames) == 0 {
		return false, nil
	}

	host, err := loadHostPackage(hostModuleURL)
	if err != nil {
		return false, fmt.Errorf("loadHostPackage: %w", err)
	}
	file, filePath, err := loadInprocTopologyFile(host, "")
	if err != nil {
		return false, err
	}
	fn := findFuncDecl(file, "startInprocTopology")
	if fn == nil || fn.Body == nil {
		return false, fmt.Errorf("%q: startInprocTopology not found", filePath)
	}
	removeVars := serviceVarsForNames(fn, host, wantNames)
	if len(removeVars) == 0 {
		return false, nil
	}
	before := len(fn.Body.List)
	removeServiceVarsFromFn(fn, removeVars)
	if len(fn.Body.List) == before {
		return false, nil
	}
	pruneUnusedImportsInFile(file, fn)
	if err := writeGoFile(host.fset, file, filePath); err != nil {
		return false, err
	}
	return true, nil
}

func serviceVarsForNames(fn *ast.FuncDecl, host *hostPackageAST, serviceNames map[string]struct{}) map[string]struct{} {
	removeVars := make(map[string]struct{})
	for _, reg := range listInprocTopologyRegistrations(fn, host) {
		if reg.serviceVar == "" {
			continue
		}
		if _, ok := serviceNames[reg.name]; ok {
			removeVars[reg.serviceVar] = struct{}{}
		}
	}
	return removeVars
}

func removeServiceVarsFromFn(fn *ast.FuncDecl, removeVars map[string]struct{}) {
	if fn == nil || fn.Body == nil || len(removeVars) == 0 {
		return
	}
	filtered := make([]ast.Stmt, 0, len(fn.Body.List))
	for i := 0; i < len(fn.Body.List); i++ {
		stmt := fn.Body.List[i]
		if setServiceIfUsesVar(stmt, removeVars) {
			continue
		}
		if assignDefinesRemovedVar(stmt, removeVars) {
			if i+1 < len(fn.Body.List) && isErrReturnIf(stmt, fn.Body.List[i+1]) {
				i++
			}
			continue
		}
		filtered = append(filtered, stmt)
	}
	fn.Body.List = filtered
}

func setServiceIfUsesVar(stmt ast.Stmt, removeVars map[string]struct{}) bool {
	ifStmt, ok := stmt.(*ast.IfStmt)
	if !ok || ifStmt.Init == nil {
		return false
	}
	assign, ok := ifStmt.Init.(*ast.AssignStmt)
	if !ok || len(assign.Rhs) != 1 {
		return false
	}
	call, ok := assign.Rhs[0].(*ast.CallExpr)
	if setServiceCallExpr(call) == nil || len(call.Args) < 2 {
		return false
	}
	ident, ok := call.Args[1].(*ast.Ident)
	if !ok {
		return false
	}
	_, remove := removeVars[ident.Name]
	return remove
}

func assignDefinesRemovedVar(stmt ast.Stmt, removeVars map[string]struct{}) bool {
	assign, ok := stmt.(*ast.AssignStmt)
	if !ok || len(assign.Lhs) == 0 {
		return false
	}
	ident, ok := assign.Lhs[0].(*ast.Ident)
	if !ok {
		return false
	}
	_, remove := removeVars[ident.Name]
	return remove
}

func isErrReturnIf(assignStmt, ifStmt ast.Stmt) bool {
	if _, ok := assignStmt.(*ast.AssignStmt); !ok {
		return false
	}
	ifStmtNode, ok := ifStmt.(*ast.IfStmt)
	if !ok || ifStmtNode.Init != nil || ifStmtNode.Body == nil || len(ifStmtNode.Body.List) != 1 {
		return false
	}
	ret, ok := ifStmtNode.Body.List[0].(*ast.ReturnStmt)
	if !ok || len(ret.Results) != 1 {
		return false
	}
	retIdent, ok := ret.Results[0].(*ast.Ident)
	return ok && retIdent.Name == "err"
}

func pruneUnusedImportsInFile(file *ast.File, fn *ast.FuncDecl) {
	if file == nil || fn == nil || fn.Body == nil {
		return
	}
	used := make(map[string]struct{})
	for _, decl := range file.Decls {
		gen, ok := decl.(*ast.GenDecl)
		if !ok || gen.Tok != token.IMPORT {
			continue
		}
		for _, spec := range gen.Specs {
			importSpec, ok := spec.(*ast.ImportSpec)
			if !ok || importSpec.Path == nil {
				continue
			}
			pathValue, err := strconv.Unquote(importSpec.Path.Value)
			if err != nil || pathValue != "github.com/noPerfection/service" {
				continue
			}
			localName := path.Base(pathValue)
			if importSpec.Name != nil {
				localName = importSpec.Name.Name
			}
			used[localName] = struct{}{}
		}
	}
	ast.Inspect(fn.Body, func(node ast.Node) bool {
		sel, ok := node.(*ast.SelectorExpr)
		if !ok {
			return true
		}
		if ident, ok := sel.X.(*ast.Ident); ok {
			used[ident.Name] = struct{}{}
		}
		return true
	})
	for _, decl := range file.Decls {
		gen, ok := decl.(*ast.GenDecl)
		if !ok || gen.Tok != token.IMPORT {
			continue
		}
		filtered := make([]ast.Spec, 0, len(gen.Specs))
		for _, spec := range gen.Specs {
			importSpec, ok := spec.(*ast.ImportSpec)
			if !ok || importSpec.Path == nil {
				continue
			}
			pathValue, err := strconv.Unquote(importSpec.Path.Value)
			if err != nil {
				filtered = append(filtered, spec)
				continue
			}
			if pathValue == "github.com/noPerfection/service" {
				filtered = append(filtered, spec)
				continue
			}
			localName := path.Base(pathValue)
			if importSpec.Name != nil {
				localName = importSpec.Name.Name
			}
			if _, ok := used[localName]; ok {
				filtered = append(filtered, spec)
			}
		}
		gen.Specs = filtered
	}
}

type inprocTopologyRegistration struct {
	name       string
	serviceVar string
}

func listInprocTopologyRegistrations(fn *ast.FuncDecl, host *hostPackageAST) []inprocTopologyRegistration {
	if fn == nil || fn.Body == nil {
		return nil
	}
	seen := make(map[string]struct{})
	var registrations []inprocTopologyRegistration
	ast.Inspect(fn.Body, func(node ast.Node) bool {
		call := setServiceCallFromNode(node)
		if call == nil || len(call.Args) < 2 {
			return true
		}
		name, err := evalStringExpr(call.Args[0], host.consts)
		if err != nil || name == "" {
			return true
		}
		if _, ok := seen[name]; ok {
			return true
		}
		seen[name] = struct{}{}
		serviceVar := ""
		if ident, ok := call.Args[1].(*ast.Ident); ok {
			serviceVar = ident.Name
		}
		registrations = append(registrations, inprocTopologyRegistration{name: name, serviceVar: serviceVar})
		return true
	})
	return registrations
}

// WriteInprocTopologyFile regenerates inproc_topology.go from the managed skeleton and services.
func WriteInprocTopologyFile(hostModuleURL string, services []config.Service) error {
	if hostModuleURL == "" {
		return fmt.Errorf("host module url is empty")
	}
	host, err := loadHostPackage(hostModuleURL)
	if err != nil {
		return fmt.Errorf("loadHostPackage: %w", err)
	}
	filePath := filepath.Join(hostPackageDir(host), inprocTopologyFilename)
	file, err := parser.ParseFile(host.fset, filePath, inprocTopologySkeletonSource(""), parser.ParseComments)
	if err != nil {
		return fmt.Errorf("parser.ParseFile(%q skeleton): %w", filePath, err)
	}
	fn := findFuncDecl(file, "startInprocTopology")
	if fn == nil || fn.Body == nil {
		return fmt.Errorf("%q: startInprocTopology not found", filePath)
	}
	inprocVar := inprocTopologyVarName(fn)
	if inprocVar == "" {
		inprocVar = "inprocTopology"
	}
	if err := appendInprocTopologyServices(file, fn, host, inprocVar, services, ""); err != nil {
		return err
	}
	return writeGoFile(host.fset, file, filePath)
}

// readInprocTopologyFileContent returns the on-disk inproc_topology.go bytes before mutation.
func readInprocTopologyFileContent(hostModuleURL string) (content []byte, existed bool, err error) {
	if hostModuleURL == "" {
		return nil, false, fmt.Errorf("host module url is empty")
	}
	host, err := loadHostPackage(hostModuleURL)
	if err != nil {
		return nil, false, fmt.Errorf("loadHostPackage: %w", err)
	}
	filePath := filepath.Join(hostPackageDir(host), inprocTopologyFilename)
	content, err = os.ReadFile(filePath)
	if os.IsNotExist(err) {
		return nil, false, nil
	}
	if err != nil {
		return nil, false, fmt.Errorf("read %q: %w", filePath, err)
	}
	return content, true, nil
}

// restoreInprocTopologyFileContent puts inproc_topology.go back to its pre-mutation state.
func restoreInprocTopologyFileContent(hostModuleURL string, content []byte, existed bool) error {
	if hostModuleURL == "" {
		return fmt.Errorf("host module url is empty")
	}
	host, err := loadHostPackage(hostModuleURL)
	if err != nil {
		return fmt.Errorf("loadHostPackage: %w", err)
	}
	filePath := filepath.Join(hostPackageDir(host), inprocTopologyFilename)
	if !existed {
		if err := os.Remove(filePath); err != nil && !os.IsNotExist(err) {
			return fmt.Errorf("remove %q: %w", filePath, err)
		}
		return nil
	}
	if err := os.MkdirAll(filepath.Dir(filePath), 0o755); err != nil {
		return fmt.Errorf("mkdir %q: %w", filepath.Dir(filePath), err)
	}
	if err := os.WriteFile(filePath, content, 0o644); err != nil {
		return fmt.Errorf("write %q: %w", filePath, err)
	}
	return nil
}

// DeleteInprocTopologyFile removes the managed inproc_topology.go from the host main package.
func DeleteInprocTopologyFile(hostModuleURL string) error {
	if hostModuleURL == "" {
		return fmt.Errorf("host module url is empty")
	}
	host, err := loadHostPackage(hostModuleURL)
	if err != nil {
		return fmt.Errorf("loadHostPackage: %w", err)
	}
	filePath := filepath.Join(hostPackageDir(host), inprocTopologyFilename)
	if err := os.Remove(filePath); err != nil && !os.IsNotExist(err) {
		return fmt.Errorf("remove %q: %w", filePath, err)
	}
	return nil
}

// RemoveStartInprocTopologyCall removes the startInprocTopology() call from host main.go.
func RemoveStartInprocTopologyCall(hostModuleURL string) (mainEdited bool, err error) {
	if hostModuleURL == "" {
		return false, fmt.Errorf("host module url is empty")
	}
	host, err := loadHostPackage(hostModuleURL)
	if err != nil {
		return false, fmt.Errorf("loadHostPackage: %w", err)
	}
	file, mainFn := findMainFile(host)
	if mainFn == nil || mainFn.Body == nil {
		return false, nil
	}
	if !mainBodyCallsStartInprocTopology(mainFn) {
		return false, nil
	}
	mainPath := host.fset.File(file.Pos()).Name()
	filtered := make([]ast.Stmt, 0, len(mainFn.Body.List))
	for _, stmt := range mainFn.Body.List {
		if stmtReferencesStartInprocTopology(stmt) {
			mainEdited = true
			continue
		}
		filtered = append(filtered, stmt)
	}
	if !mainEdited {
		return false, nil
	}
	mainFn.Body.List = filtered
	if err := writeGoFile(host.fset, file, mainPath); err != nil {
		return false, err
	}
	return true, nil
}

// UpdateInprocTopology adds imports, service constructors, and SetService calls
// to the host main package's inproc_topology.go for each listed inproc service.
// When topologyVar is set, startInprocTopology(topologyPath) wiring is ensured for all legs.
func UpdateInprocTopology(hostModuleURL string, services []config.Service, topologyVar string) (edited bool, err error) {
	if len(services) == 0 && strings.TrimSpace(topologyVar) == "" {
		return false, nil
	}
	if hostModuleURL == "" {
		return false, fmt.Errorf("host module url is empty")
	}

	host, err := loadHostPackage(hostModuleURL)
	if err != nil {
		return false, fmt.Errorf("loadHostPackage: %w", err)
	}

	file, filePath, err := loadInprocTopologyFile(host, topologyVar)
	if err != nil {
		return false, err
	}

	fn := findFuncDecl(file, "startInprocTopology")
	if fn == nil || fn.Body == nil {
		return false, fmt.Errorf("%q: startInprocTopology not found", filePath)
	}

	inprocVar := inprocTopologyVarName(fn)
	if inprocVar == "" {
		inprocVar = "inprocTopology"
	}

	if strings.TrimSpace(topologyVar) != "" {
		pathEdited, pathErr := ensureInprocTopologyUsesTopologyPath(file, fn, inprocVar)
		if pathErr != nil {
			return false, pathErr
		}
		edited = pathEdited
	}

	pathParam := inprocTopologyPathParamName(topologyVar)
	for _, svc := range services {
		if inprocTopologyHasSetService(fn, svc.Name, host) {
			continue
		}
		if err := appendInprocTopologyServices(file, fn, host, inprocVar, []config.Service{svc}, pathParam); err != nil {
			return false, err
		}
		edited = true
	}
	if !edited {
		return false, nil
	}
	return true, writeGoFile(host.fset, file, filePath)
}

func inprocTopologyPathParamName(topologyVar string) string {
	if strings.TrimSpace(topologyVar) == "" {
		return ""
	}
	return inprocTopologyFuncPathParam
}

func appendInprocTopologyServices(file *ast.File, fn *ast.FuncDecl, host *hostPackageAST, inprocVar string, services []config.Service, pathParam string) error {
	if file == nil || fn == nil || fn.Body == nil {
		return fmt.Errorf("inproc topology function is nil")
	}
	var newStmts []ast.Stmt
	var setServiceStmts []ast.Stmt
	reservedVars := inprocServiceVarNames(fn)

	for _, svc := range services {
		if inprocTopologyHasSetService(fn, svc.Name, host) {
			continue
		}
		pkgInfo, err := package_url.New(svc.ModuleUrl)
		if err != nil {
			return fmt.Errorf("package_url.New(%q): %w", svc.ModuleUrl, err)
		}
		importPath := pkgInfo.ImportClause()
		if importPath == "" {
			return fmt.Errorf("service %q has empty import clause", svc.Name)
		}
		localName := ensureImportInFile(file, pkgInfo)
		varName, err := nextInprocServiceVarName(localName, reservedVars)
		if err != nil {
			return fmt.Errorf("nextInprocServiceVarName(%q): %w", svc.Name, err)
		}
		reservedVars[varName] = struct{}{}
		serviceNameExpr, err := findServiceNameExpr(host, svc.Name)
		if err != nil {
			return fmt.Errorf("findServiceNameExpr(%q): %w", svc.Name, err)
		}
		newFunc := inprocNewFuncName(pkgInfo)
		newStmts = append(newStmts, buildInprocServiceNewStmts(localName, newFunc, varName, pathParam)...)
		setServiceStmts = append(setServiceStmts, buildInprocSetServiceStmt(inprocVar, serviceNameExpr, varName))
	}
	if len(newStmts) == 0 && len(setServiceStmts) == 0 {
		return nil
	}
	insertAt := insertIndexBeforeSetService(fn, inprocVar)
	combined := append(newStmts, setServiceStmts...)
	fn.Body.List = append(fn.Body.List[:insertAt], append(combined, fn.Body.List[insertAt:]...)...)
	return nil
}

func listInprocTopologyServiceNames(fn *ast.FuncDecl, host *hostPackageAST) []string {
	if fn == nil || fn.Body == nil {
		return nil
	}
	seen := make(map[string]struct{})
	var names []string
	ast.Inspect(fn.Body, func(node ast.Node) bool {
		call := setServiceCallFromNode(node)
		if call == nil || len(call.Args) < 1 {
			return true
		}
		name, err := evalStringExpr(call.Args[0], host.consts)
		if err != nil || name == "" {
			return true
		}
		if _, ok := seen[name]; ok {
			return true
		}
		seen[name] = struct{}{}
		names = append(names, name)
		return true
	})
	return names
}

func stmtReferencesStartInprocTopology(stmt ast.Stmt) bool {
	if stmt == nil {
		return false
	}
	found := false
	ast.Inspect(stmt, func(node ast.Node) bool {
		call, ok := node.(*ast.CallExpr)
		if !ok {
			return true
		}
		ident, ok := call.Fun.(*ast.Ident)
		if ok && ident.Name == "startInprocTopology" {
			found = true
			return false
		}
		return true
	})
	return found
}

func loadInprocTopologyFile(host *hostPackageAST, topologyVar string) (*ast.File, string, error) {
	if host == nil || host.info == nil {
		return nil, "", fmt.Errorf("host package is nil")
	}

	hostDir := hostPackageDir(host)
	for _, file := range host.files {
		filePath := host.fset.File(file.Pos()).Name()
		if filepath.Base(filePath) == inprocTopologyFilename && filepath.Dir(filePath) == hostDir {
			return file, filePath, nil
		}
	}

	filePath := filepath.Join(hostDir, inprocTopologyFilename)
	if _, err := os.Stat(filePath); err == nil {
		file, err := parser.ParseFile(host.fset, filePath, nil, parser.ParseComments)
		if err != nil {
			return nil, "", fmt.Errorf("parser.ParseFile(%q): %w", filePath, err)
		}
		return file, filePath, nil
	}

	file, err := parser.ParseFile(host.fset, filePath, inprocTopologySkeletonSource(topologyVar), parser.ParseComments)
	if err != nil {
		return nil, "", fmt.Errorf("parser.ParseFile(%q skeleton): %w", filePath, err)
	}
	return file, filePath, nil
}

func ensureInprocTopologyUsesTopologyPath(file *ast.File, fn *ast.FuncDecl, inprocVar string) (edited bool, err error) {
	if fn == nil || fn.Body == nil {
		return false, fmt.Errorf("startInprocTopology body is nil")
	}
	pathParam := inprocTopologyFuncPathParam
	edited = ensureStartInprocTopologyPathParam(fn) || edited
	if inprocVar != "" && !legHasSetTopologyParams(fn, inprocVar) {
		insertAt := indexAfterServiceNewErrCheck(fn, inprocVar)
		if insertAt < 0 {
			return edited, fmt.Errorf("could not locate %q constructor in startInprocTopology", inprocVar)
		}
		stmt := buildSetTopologyParamsStmt(inprocVar, pathParam)
		fn.Body.List = append(fn.Body.List[:insertAt], append([]ast.Stmt{stmt}, fn.Body.List[insertAt:]...)...)
		edited = true
	}
	legVars := inprocServiceLegVarNames(fn, inprocVar)
	for _, legVar := range legVars {
		if legHasSetTopologyParams(fn, legVar) {
			continue
		}
		insertAt := indexAfterServiceNewErrCheck(fn, legVar)
		if insertAt < 0 {
			continue
		}
		stmt := buildSetTopologyParamsStmt(legVar, pathParam)
		fn.Body.List = append(fn.Body.List[:insertAt], append([]ast.Stmt{stmt}, fn.Body.List[insertAt:]...)...)
		edited = true
	}
	if edited && file != nil {
		_ = ensureImportInFile(file, mustServicePackageInfo())
	}
	return edited, nil
}

func mustServicePackageInfo() *package_url.PackageInfo {
	info, err := package_url.New("pkg:golang/github.com/noPerfection/service")
	if err != nil {
		panic(err)
	}
	return info
}

func ensureStartInprocTopologyPathParam(fn *ast.FuncDecl) bool {
	if fn == nil {
		return false
	}
	if fn.Type.Params != nil && len(fn.Type.Params.List) > 0 {
		return false
	}
	fn.Type.Params = &ast.FieldList{
		List: []*ast.Field{{
			Names: []*ast.Ident{{Name: inprocTopologyFuncPathParam}},
			Type:  &ast.Ident{Name: "string"},
		}},
	}
	return true
}

func inprocServiceLegVarNames(fn *ast.FuncDecl, skipVar string) []string {
	if fn == nil || fn.Body == nil {
		return nil
	}
	var names []string
	seen := make(map[string]struct{})
	for _, stmt := range fn.Body.List {
		assign, ok := stmt.(*ast.AssignStmt)
		if !ok || assign.Tok != token.DEFINE || len(assign.Lhs) < 1 || len(assign.Rhs) < 1 {
			continue
		}
		lhs, ok := assign.Lhs[0].(*ast.Ident)
		if !ok || lhs.Name == "" || lhs.Name == skipVar || lhs.Name == "err" {
			continue
		}
		call, ok := assign.Rhs[0].(*ast.CallExpr)
		if !ok {
			continue
		}
		if _, ok := call.Fun.(*ast.SelectorExpr); !ok {
			continue
		}
		if _, ok := seen[lhs.Name]; ok {
			continue
		}
		seen[lhs.Name] = struct{}{}
		names = append(names, lhs.Name)
	}
	return names
}

func indexAfterServiceNewErrCheck(fn *ast.FuncDecl, varName string) int {
	if fn == nil || fn.Body == nil || varName == "" {
		return -1
	}
	for i, stmt := range fn.Body.List {
		assign, ok := stmt.(*ast.AssignStmt)
		if !ok || assign.Tok != token.DEFINE || len(assign.Lhs) < 1 {
			continue
		}
		lhs, ok := assign.Lhs[0].(*ast.Ident)
		if !ok || lhs.Name != varName {
			continue
		}
		if i+1 < len(fn.Body.List) {
			return i + 2
		}
		return i + 1
	}
	return -1
}

func legHasSetTopologyParams(fn *ast.FuncDecl, legVar string) bool {
	if fn == nil || fn.Body == nil || legVar == "" {
		return false
	}
	found := false
	ast.Inspect(fn.Body, func(node ast.Node) bool {
		call, ok := node.(*ast.CallExpr)
		if !ok {
			return true
		}
		sel, ok := call.Fun.(*ast.SelectorExpr)
		if !ok || sel.Sel.Name != "SetTopologyParams" {
			return true
		}
		recv, ok := sel.X.(*ast.Ident)
		if !ok || recv.Name != legVar {
			return true
		}
		found = true
		return false
	})
	return found
}

func hostPackageDir(host *hostPackageAST) string {
	if host == nil {
		return ""
	}
	for _, file := range host.files {
		filePath := host.fset.File(file.Pos()).Name()
		if filepath.Base(filePath) == "main.go" {
			return filepath.Dir(filePath)
		}
	}
	if len(host.files) > 0 {
		return filepath.Dir(host.fset.File(host.files[0].Pos()).Name())
	}
	return host.info.Dir()
}

func findFuncDecl(file *ast.File, name string) *ast.FuncDecl {
	if file == nil {
		return nil
	}
	for _, decl := range file.Decls {
		fn, ok := decl.(*ast.FuncDecl)
		if !ok || fn.Name == nil || fn.Recv != nil {
			continue
		}
		if fn.Name.Name == name {
			return fn
		}
	}
	return nil
}
func findServiceNameExpr(host *hostPackageAST, serviceName string) (ast.Expr, error) {
	lit, err := findSetServiceConfigLiteral(host, serviceName)
	if err != nil {
		return &ast.BasicLit{Kind: token.STRING, Value: strconv.Quote(serviceName)}, nil
	}
	for _, elt := range lit.Elts {
		kv, ok := elt.(*ast.KeyValueExpr)
		if !ok {
			continue
		}
		key, ok := kv.Key.(*ast.Ident)
		if !ok || key.Name != "Name" {
			continue
		}
		return kv.Value, nil
	}
	return &ast.BasicLit{Kind: token.STRING, Value: strconv.Quote(serviceName)}, nil
}

func inprocTopologyVarName(fn *ast.FuncDecl) string {
	if fn == nil || fn.Body == nil {
		return ""
	}
	var varName string
	ast.Inspect(fn.Body, func(node ast.Node) bool {
		stmt, ok := node.(*ast.AssignStmt)
		if !ok || len(stmt.Lhs) == 0 || len(stmt.Rhs) == 0 {
			return true
		}
		call, ok := stmt.Rhs[0].(*ast.CallExpr)
		if !ok {
			return true
		}
		sel, ok := call.Fun.(*ast.SelectorExpr)
		if !ok || sel.Sel.Name != "NewInprocExtension" {
			return true
		}
		if lhs, ok := stmt.Lhs[0].(*ast.Ident); ok {
			varName = lhs.Name
			return false
		}
		return true
	})
	return varName
}

func inprocTopologyHasSetService(fn *ast.FuncDecl, serviceName string, host *hostPackageAST) bool {
	if fn == nil || fn.Body == nil {
		return false
	}
	found := false
	ast.Inspect(fn.Body, func(node ast.Node) bool {
		call := setServiceCallFromNode(node)
		if call == nil || len(call.Args) < 2 {
			return true
		}
		name, err := evalStringExpr(call.Args[0], host.consts)
		if err == nil && name == serviceName {
			found = true
			return false
		}
		return true
	})
	return found
}

func setServiceCallFromNode(node ast.Node) *ast.CallExpr {
	switch stmt := node.(type) {
	case *ast.CallExpr:
		return setServiceCallExpr(stmt)
	case *ast.IfStmt:
		if stmt.Init != nil {
			if assign, ok := stmt.Init.(*ast.AssignStmt); ok && len(assign.Rhs) == 1 {
				if call, ok := assign.Rhs[0].(*ast.CallExpr); ok {
					return setServiceCallExpr(call)
				}
			}
		}
	}
	return nil
}

func setServiceCallExpr(call *ast.CallExpr) *ast.CallExpr {
	if call == nil {
		return nil
	}
	sel, ok := call.Fun.(*ast.SelectorExpr)
	if !ok || sel.Sel.Name != "SetService" {
		return nil
	}
	return call
}

func inprocServiceVarNames(fn *ast.FuncDecl) map[string]struct{} {
	names := make(map[string]struct{})
	if fn == nil || fn.Body == nil {
		return names
	}
	ast.Inspect(fn.Body, func(node ast.Node) bool {
		stmt, ok := node.(*ast.AssignStmt)
		if !ok || len(stmt.Lhs) == 0 {
			return true
		}
		if ident, ok := stmt.Lhs[0].(*ast.Ident); ok {
			names[ident.Name] = struct{}{}
		}
		return true
	})
	return names
}

func nextInprocServiceVarName(localName string, reserved map[string]struct{}) (string, error) {
	if localName == "" {
		return "", fmt.Errorf("local package name is empty")
	}
	max := 0
	prefix := localName
	for name := range reserved {
		if !strings.HasPrefix(name, prefix) {
			continue
		}
		suffix := strings.TrimPrefix(name, prefix)
		if suffix == "" {
			continue
		}
		n, err := strconv.Atoi(suffix)
		if err != nil {
			continue
		}
		if n > max {
			max = n
		}
	}
	return fmt.Sprintf("%s%d", prefix, max+1), nil
}

func insertIndexBeforeSetService(fn *ast.FuncDecl, inprocVar string) int {
	if fn == nil || fn.Body == nil {
		return 0
	}
	for i, stmt := range fn.Body.List {
		if stmtHasSetServiceOn(stmt, inprocVar) {
			return i
		}
	}
	return insertIndexBeforeInprocStart(fn, inprocVar)
}

func insertIndexBeforeInprocStart(fn *ast.FuncDecl, inprocVar string) int {
	if fn == nil || fn.Body == nil {
		return 0
	}
	for i, stmt := range fn.Body.List {
		if stmtCallsIdentStart(stmt, inprocVar) {
			return i
		}
	}
	return len(fn.Body.List)
}

func stmtHasSetServiceOn(stmt ast.Stmt, inprocVar string) bool {
	found := false
	ast.Inspect(stmt, func(node ast.Node) bool {
		call := setServiceCallFromNode(node)
		if call == nil {
			return true
		}
		sel, ok := call.Fun.(*ast.SelectorExpr)
		if !ok {
			return true
		}
		if ident, ok := sel.X.(*ast.Ident); ok && ident.Name == inprocVar {
			found = true
			return false
		}
		return true
	})
	return found
}

func inprocNewFuncName(pkgInfo *package_url.PackageInfo) string {
	for _, name := range inprocNewFuncCandidates(pkgInfo) {
		if inprocPackageHasFunc(pkgInfo, name) {
			return name
		}
	}
	return "New"
}

func inprocNewFuncCandidates(pkgInfo *package_url.PackageInfo) []string {
	var candidates []string
	if pkgInfo != nil {
		base := pkgInfo.PackageName()
		if base != "" {
			parts := strings.Split(base, "-")
			for i, part := range parts {
				if part == "" {
					continue
				}
				parts[i] = strings.ToUpper(part[:1]) + part[1:]
			}
			candidates = append(candidates, "New"+strings.Join(parts, ""))
		}
	}
	return append(candidates, "New")
}

func inprocPackageHasFunc(pkgInfo *package_url.PackageInfo, funcName string) bool {
	if pkgInfo == nil || funcName == "" {
		return false
	}
	files := pkgInfo.SourceFiles()
	if len(files) == 0 {
		return false
	}
	fset := token.NewFileSet()
	for _, path := range files {
		file, err := parser.ParseFile(fset, path, nil, 0)
		if err != nil {
			continue
		}
		for _, decl := range file.Decls {
			fn, ok := decl.(*ast.FuncDecl)
			if !ok || fn.Name == nil || fn.Recv != nil {
				continue
			}
			if fn.Name.Name == funcName {
				return true
			}
		}
	}
	return false
}

func buildInprocServiceNewStmts(localName, newFunc, varName, pathParam string) []ast.Stmt {
	if newFunc == "" {
		newFunc = "New"
	}
	newCall := &ast.CallExpr{
		Fun: &ast.SelectorExpr{
			X:   &ast.Ident{Name: localName},
			Sel: &ast.Ident{Name: newFunc},
		},
	}
	stmts := []ast.Stmt{
		&ast.AssignStmt{
			Lhs: []ast.Expr{&ast.Ident{Name: varName}, &ast.Ident{Name: "err"}},
			Tok: token.DEFINE,
			Rhs: []ast.Expr{newCall},
		},
		&ast.IfStmt{
			Cond: &ast.BinaryExpr{
				X:  &ast.Ident{Name: "err"},
				Op: token.NEQ,
				Y:  &ast.Ident{Name: "nil"},
			},
			Body: &ast.BlockStmt{List: []ast.Stmt{
				&ast.ReturnStmt{Results: []ast.Expr{&ast.Ident{Name: "err"}}},
			}},
		},
	}
	if pathParam != "" {
		stmts = append(stmts, buildSetTopologyParamsStmt(varName, pathParam))
	}
	return stmts
}

func buildSetTopologyParamsStmt(legVar, pathParam string) ast.Stmt {
	setCall := &ast.CallExpr{
		Fun: &ast.SelectorExpr{
			X:   &ast.Ident{Name: legVar},
			Sel: &ast.Ident{Name: "SetTopologyParams"},
		},
		Args: []ast.Expr{
			&ast.CompositeLit{
				Type: &ast.MapType{
					Key:   &ast.Ident{Name: "string"},
					Value: &ast.Ident{Name: "any"},
				},
				Elts: []ast.Expr{
					&ast.KeyValueExpr{
						Key: &ast.SelectorExpr{
							X:   &ast.Ident{Name: "service"},
							Sel: &ast.Ident{Name: "TopologyParamFilepath"},
						},
						Value: &ast.Ident{Name: pathParam},
					},
				},
			},
		},
	}
	return &ast.IfStmt{
		Init: &ast.AssignStmt{
			Lhs: []ast.Expr{&ast.Ident{Name: "err"}},
			Tok: token.DEFINE,
			Rhs: []ast.Expr{setCall},
		},
		Cond: &ast.BinaryExpr{
			X:  &ast.Ident{Name: "err"},
			Op: token.NEQ,
			Y:  &ast.Ident{Name: "nil"},
		},
		Body: &ast.BlockStmt{List: []ast.Stmt{
			&ast.ReturnStmt{Results: []ast.Expr{&ast.Ident{Name: "err"}}},
		}},
	}
}

func buildInprocSetServiceStmt(inprocVar string, serviceNameExpr ast.Expr, varName string) ast.Stmt {
	setCall := &ast.CallExpr{
		Fun: &ast.SelectorExpr{
			X:   &ast.Ident{Name: inprocVar},
			Sel: &ast.Ident{Name: "SetService"},
		},
		Args: []ast.Expr{serviceNameExpr, &ast.Ident{Name: varName}},
	}
	return &ast.IfStmt{
		Init: &ast.AssignStmt{
			Lhs: []ast.Expr{&ast.Ident{Name: "err"}},
			Tok: token.DEFINE,
			Rhs: []ast.Expr{setCall},
		},
		Cond: &ast.BinaryExpr{
			X:  &ast.Ident{Name: "err"},
			Op: token.NEQ,
			Y:  &ast.Ident{Name: "nil"},
		},
		Body: &ast.BlockStmt{List: []ast.Stmt{
			&ast.ReturnStmt{Results: []ast.Expr{&ast.Ident{Name: "err"}}},
		}},
	}
}

func writeGoFile(fset *token.FileSet, file *ast.File, filePath string) error {
	if fset == nil || file == nil {
		return fmt.Errorf("file ast is nil")
	}
	if filePath == "" {
		return fmt.Errorf("file path is empty")
	}
	var buf bytes.Buffer
	if err := printer.Fprint(&buf, fset, file); err != nil {
		return fmt.Errorf("printer.Fprint(%q): %w", filePath, err)
	}
	formatted, err := format.Source(buf.Bytes())
	if err != nil {
		return fmt.Errorf("format.Source(%q): %w", filePath, err)
	}
	if err := os.WriteFile(filePath, formatted, 0o644); err != nil {
		return fmt.Errorf("write %q: %w", filePath, err)
	}
	return nil
}
