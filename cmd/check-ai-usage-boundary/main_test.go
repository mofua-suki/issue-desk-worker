package main

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestExecutionBoundary(t *testing.T) {
	root := t.TempDir()
	write := func(name, content string) {
		t.Helper()
		path := filepath.Join(root, name)
		if err := os.MkdirAll(filepath.Dir(path), 0700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(path, []byte(content), 0600); err != nil {
			t.Fatal(err)
		}
	}
	write("go.mod", "module example.org/fixture\ngo 1.27\n")
	write("provider/provider.go", `package provider
type Runner struct{}
func (*Runner) Call() {}
func Call() {}
`)
	service := `package service
import p "example.org/fixture/provider"
type Executor struct{ Call func() }
func New() Executor { return Executor{Call: p.Call} }
func (e Executor) run() { e.Call() }
func run(r *p.Runner) { r.Call() }
type Other struct{ Call func() }
func unmeteredNameOnly(o Other) { o.Call() }
`
	write("service/service.go", service)
	rules := []boundary{
		{target: symbol{"example.org/fixture/provider", "", "Call"}, constructor: symbol{"example.org/fixture/service", "", "New"}},
		{target: symbol{"example.org/fixture/provider", "Runner", "Call"}, callers: []symbol{{"example.org/fixture/service", "", "run"}}},
		{target: symbol{"example.org/fixture/service", "Executor", "Call"}, constructor: symbol{"example.org/fixture/service", "", "New"}, callers: []symbol{{"example.org/fixture/service", "Executor", "run"}}},
	}
	goExe := goCommand()
	if err := check(root, goExe, rules); err != nil {
		t.Fatalf("既存の入口と無関係な同名フィールド: %v", err)
	}

	write("service/bypass.go", `package service
import . "example.org/fixture/provider"
type Alias = Runner
type wrapped struct{ Executor }
var callback = (*Alias).Call
func bypass(e wrapped) {
 call := e.Call
 call()
 Call()
}
`)
	err := check(root, goExe, rules)
	for _, position := range []string{"bypass.go:5:25:", "bypass.go:7:12:", "bypass.go:9:2:"} {
		if err == nil || !strings.Contains(err.Error(), position) {
			t.Errorf("迂回 %s を拒否: %v", position, err)
		}
	}

	write("service/service.go", strings.Replace(service, "func run(r *p.Runner) { r.Call() }",
		"func run(r *p.Runner) { invoke := r.Call; invoke(); invoke() }", 1))
	err = check(root, goExe, rules)
	if err == nil || !strings.Contains(err.Error(), "service.go:6:37:") {
		t.Errorf("既存の実行境界での関数値化も拒否: %v", err)
	}
}

func TestCallbackBoundary(t *testing.T) {
	root := t.TempDir()
	if err := os.WriteFile(filepath.Join(root, "go.mod"), []byte("module example.org/callback\ngo 1.27\n"), 0600); err != nil {
		t.Fatal(err)
	}
	const header = `package callback
type Executor struct { Call func() }
func (e Executor) retry(fn func()) { fn() }
var saved func()
`
	executor := symbol{pkg: "example.org/callback", owner: "Executor"}
	target := executor
	target.name = "Call"
	caller := executor
	caller.name = "run"
	dispatch := executor
	dispatch.name = "retry"
	rules := []boundary{{target: target, callers: []symbol{caller},
		callback: &callbackBoundary{caller: caller, dispatch: dispatch, arg: 0}}}
	file := filepath.Join(root, "callback.go")
	goExe := goCommand()
	for _, tc := range []struct {
		name, body string
		reject     bool
	}{
		{"direct retry callback", "e.retry(func() { e.Call() })", false},
		{"direct call outside retry callback", "e.Call()", true},
		{"saved callback", "saved = func() { e.Call() }", true},
		{"nested saved callback", "e.retry(func() { saved = func() { e.Call() } })", true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			code := header + "func (e Executor) run() { " + tc.body + " }\n"
			if err := os.WriteFile(file, []byte(code), 0600); err != nil {
				t.Fatal(err)
			}
			err := check(root, goExe, rules)
			if tc.reject {
				if err == nil || !strings.Contains(err.Error(), "callback.go:5:") {
					t.Fatalf("保存されるコールバックの呼出を拒否: %v", err)
				}
			} else if err != nil {
				t.Fatalf("既存の再試行コールバックを許可: %v", err)
			}
		})
	}
}
