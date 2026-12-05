// Command check-ai-usage-boundary keeps raw AI execution inside its existing
// accounting entry points.
package main

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"go/ast"
	"go/importer"
	"go/parser"
	"go/token"
	"go/types"
	"io"
	"os"
	"os/exec"
	"path/filepath"
)

type symbol struct {
	pkg   string
	owner string
	name  string
}

type boundary struct {
	target      symbol
	callers     []symbol
	constructor symbol
	callback    *callbackBoundary
}

type callbackBoundary struct {
	caller   symbol
	dispatch symbol
	arg      int
}

type useForm uint8

const (
	directCall useForm = iota + 1
	executorInitialization
)

var boundaries = []boundary{
	{
		target:      symbol{pkg: "issue-desk-worker/internal/providers", name: "Call"},
		constructor: symbol{pkg: "issue-desk-worker/internal/execution", name: "New"},
	},
	{
		target:      symbol{pkg: "issue-desk-worker/internal/execution", owner: "Executor", name: "Call"},
		constructor: symbol{pkg: "issue-desk-worker/internal/execution", name: "New"},
		callback: &callbackBoundary{
			caller:   symbol{pkg: "issue-desk-worker/internal/execution", owner: "Executor", name: "callAIWithSettings"},
			dispatch: symbol{pkg: "issue-desk-worker/internal/execution", owner: "Executor", name: "retryTransient"},
			arg:      3,
		},
		// Replace these with the common recorded execution entry point when it
		// takes over recording the result of all three paths.
		callers: []symbol{
			{pkg: "issue-desk-worker/internal/execution", owner: "Executor", name: "callAIWithSettings"},
			{pkg: "issue-desk-worker/internal/execution", owner: "Executor", name: "retryClaudeWithAPIKey"},
			{pkg: "issue-desk-worker/internal/execution", owner: "Executor", name: "callReportCompletionOnce"},
		},
	},
}

type listedPackage struct {
	ImportPath      string
	Dir             string
	Export          string
	CompiledGoFiles []string
	DepOnly         bool
}

func main() {
	if err := check(".", goCommand(), boundaries); err != nil {
		fmt.Fprintln(os.Stderr, err)
		os.Exit(1)
	}
}

func goCommand() string {
	if command := os.Getenv("GO"); command != "" {
		return command
	}
	return "go"
}

func check(root, goExe string, rules []boundary) error {
	cmd := exec.Command(goExe, "list", "-deps", "-export", "-compiled", "-json", "./...")
	cmd.Dir = root
	raw, err := cmd.Output()
	if err != nil {
		var exit *exec.ExitError
		if errors.As(err, &exit) {
			return fmt.Errorf("AI呼出入口の検査でパッケージを取得できません: %w\n%s", err, exit.Stderr)
		}
		return err
	}

	decoder := json.NewDecoder(bytes.NewReader(raw))
	exports := make(map[string]string)
	var packages []listedPackage
	for {
		var pkg listedPackage
		if err := decoder.Decode(&pkg); err != nil {
			if errors.Is(err, io.EOF) {
				break
			}
			return err
		}
		exports[pkg.ImportPath] = pkg.Export
		if !pkg.DepOnly {
			packages = append(packages, pkg)
		}
	}
	if len(packages) == 0 {
		return errors.New("AI呼出入口の検査対象パッケージがありません")
	}

	files := token.NewFileSet()
	load := importer.ForCompiler(files, "gc", func(path string) (io.ReadCloser, error) {
		archive := exports[path]
		if archive == "" {
			return nil, fmt.Errorf("型情報の無いパッケージ: %s", path)
		}
		return os.Open(archive)
	})
	for _, rule := range rules {
		if err := checkTarget(load, rule.target); err != nil {
			return err
		}
	}
	var findings []error
	for _, pkg := range packages {
		parsed := make([]*ast.File, 0, len(pkg.CompiledGoFiles))
		for _, name := range pkg.CompiledGoFiles {
			if !filepath.IsAbs(name) {
				name = filepath.Join(pkg.Dir, name)
			}
			file, err := parser.ParseFile(files, name, nil, 0)
			if err != nil {
				return err
			}
			parsed = append(parsed, file)
		}
		info := &types.Info{Defs: map[*ast.Ident]types.Object{}, Uses: map[*ast.Ident]types.Object{}}
		config := &types.Config{Importer: load}
		if _, err := config.Check(pkg.ImportPath, files, parsed, info); err != nil {
			return err
		}
		for _, file := range parsed {
			for _, decl := range file.Decls {
				findings = append(findings, checkDeclaration(files, decl, info, rules)...)
			}
		}
	}
	return errors.Join(findings...)
}

func checkTarget(load types.Importer, target symbol) error {
	pkg, err := load.Import(target.pkg)
	if err != nil {
		return err
	}
	if target.owner == "" && matches(pkg.Scope().Lookup(target.name), target) {
		return nil
	}
	if obj := pkg.Scope().Lookup(target.owner); obj != nil {
		typ := types.Unalias(obj.Type())
		if member, _, _ := types.LookupFieldOrMethod(typ, true, pkg, target.name); matches(member, target) {
			return nil
		}
	}
	return fmt.Errorf("AI呼出入口の検査対象を解決できません: %s %s %s", target.pkg, target.owner, target.name)
}

func checkDeclaration(files *token.FileSet, decl ast.Decl, info *types.Info, rules []boundary) []error {
	var caller symbol
	if fn, ok := decl.(*ast.FuncDecl); ok {
		caller = functionSymbol(info.Defs[fn.Name])
	}
	var findings []error
	uses := make(map[symbol]int)
	forms := make(map[*ast.Ident]useForm)
	ast.PreorderStack(decl, nil, func(node ast.Node, stack []ast.Node) bool {
		switch node := node.(type) {
		case *ast.CallExpr:
			forms[symbolIdent(node.Fun)] = directCall
		case *ast.KeyValueExpr:
			key, value := symbolIdent(node.Key), symbolIdent(node.Value)
			if isExecutionInitialization(info, rules, caller, key, value) {
				forms[key] = executorInitialization
				forms[value] = executorInitialization
			}
		case *ast.Ident:
			for _, rule := range rules {
				if !matches(info.Uses[node], rule.target) {
					continue
				}
				uses[rule.target]++
				if uses[rule.target] == 1 && allowedUse(rule, caller, forms[node]) && callbacksAllowed(rule.callback, caller, stack, info) {
					continue
				}
				findings = append(findings, fmt.Errorf("%s: %s は使用量を記録するAI実行入口を通してください", files.Position(node.Pos()), node.Name))
			}
		}
		return true
	})
	return findings
}

func symbolIdent(expr ast.Expr) *ast.Ident {
	switch expr := ast.Unparen(expr).(type) {
	case *ast.Ident:
		return expr
	case *ast.SelectorExpr:
		return expr.Sel
	default:
		return nil
	}
}

// Only the constructor's direct injection of the raw provider into the
// executor field is exempted. A method or function value saved elsewhere is
// rejected even within a known entry point.
func isExecutionInitialization(info *types.Info, rules []boundary, caller symbol, key, value *ast.Ident) bool {
	var field, provider bool
	for _, rule := range rules {
		if rule.constructor.name == "" || rule.constructor != caller {
			continue
		}
		field = field || matches(info.Uses[key], rule.target)
		provider = provider || matches(info.Uses[value], rule.target)
	}
	return field && provider
}

func allowedUse(rule boundary, caller symbol, form useForm) bool {
	switch form {
	case executorInitialization:
		return caller == rule.constructor
	case directCall:
		for _, allowed := range rule.callers {
			if caller == allowed {
				return true
			}
		}
	}
	return false
}

// A bound function may hand work to a specific retry API. All other
// function literals are separate execution scopes, even in a permitted caller.
func callbacksAllowed(boundary *callbackBoundary, caller symbol, stack []ast.Node, info *types.Info) bool {
	seen := false
	for i, ancestor := range stack {
		literal, ok := ancestor.(*ast.FuncLit)
		if !ok {
			continue
		}
		if seen || boundary == nil || caller != boundary.caller || i == 0 {
			return false
		}
		dispatch, ok := stack[i-1].(*ast.CallExpr)
		if !ok || len(dispatch.Args) <= boundary.arg || dispatch.Args[boundary.arg] != literal ||
			!matches(info.Uses[symbolIdent(dispatch.Fun)], boundary.dispatch) {
			return false
		}
		seen = true
	}
	return boundary == nil || caller != boundary.caller || seen
}

func matches(obj types.Object, target symbol) bool {
	if obj == nil || obj.Pkg() == nil || obj.Pkg().Path() != target.pkg || obj.Name() != target.name {
		return false
	}
	if field, ok := obj.(*types.Var); ok && field.IsField() && target.owner != "" {
		owner := obj.Pkg().Scope().Lookup(target.owner)
		if owner != nil {
			if structure, ok := owner.Type().Underlying().(*types.Struct); ok {
				for candidate := range structure.Fields() {
					if candidate == field {
						return true
					}
				}
			}
		}
		return false
	}
	return functionSymbol(obj) == target
}

func functionSymbol(obj types.Object) symbol {
	fn, ok := obj.(*types.Func)
	if !ok || fn.Pkg() == nil {
		return symbol{}
	}
	result := symbol{pkg: fn.Pkg().Path(), name: fn.Name()}
	if receiver := fn.Signature().Recv(); receiver != nil {
		typ := types.Unalias(receiver.Type())
		if ptr, ok := typ.(*types.Pointer); ok {
			typ = types.Unalias(ptr.Elem())
		}
		if named, ok := typ.(*types.Named); ok {
			result.owner = named.Obj().Name()
		}
	}
	return result
}
