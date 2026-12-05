package testlint

import (
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

const sampleTests = `package sample

import (
	"go/parser"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
)

func TestRead(t *testing.T) {
	b, _ := os.ReadFile("../../README.md")
	if strings.Contains(string(b), "x") {
	}
}

func readShipped(t *testing.T) {
	for _, name := range []string{"run.sh", "compose.yaml"} {
		b, _ := os.ReadFile(filepath.Join("..", "deploy", name))
		if string(b) != "x" {
		}
	}
}

func TestCompose(t *testing.T) {
	b, _ := os.ReadFile("../../deploy/" + "compose.yaml")
	if strings.Contains(string(b), "x") {
	}
}

func TestComposeShort(t *testing.T) {
	b, _ := os.ReadFile("../../deploy/compose.yml")
	if strings.Contains(string(b), "x") {
	}
}

func TestManifest(t *testing.T) {
	for _, name := range []string{"package.json"} {
		b, _ := os.ReadFile(filepath.Join("..", "..", name))
		if strings.Contains(string(b), "x") {
		}
	}
}

func TestModule(t *testing.T) {
	b, _ := os.ReadFile("../../scripts/check.mts")
	if strings.Contains(string(b), "x") {
	}
}

func TestDockerfile(t *testing.T) {
	b, _ := os.ReadFile(filepath.Join("..", "..", "Dockerfile.tools"))
	if strings.Contains(string(b), "x") {
	}
}

func TestFixture(t *testing.T) {
	b, _ := os.ReadFile("testdata/a.go")
	if strings.Contains(string(b), "x") {
	}
}

func TestCreatedFile(t *testing.T) {
	tree := t.TempDir()
	b, _ := os.ReadFile(filepath.Join(tree, "README.md"))
	if strings.Contains(string(b), "x") {
	}
}

func TestErrorOnly(t *testing.T) {
	if _, err := os.ReadFile("main.go"); err != nil {
	}
}

func TestMeasure(t *testing.T) {
	if os.Getenv("RUN") == "" {
		t.Skip("off")
	}
	measure()
}

func TestRealEnvironment(t *testing.T) {
	enabled := os.Getenv("RUN") == "1"
	if !enabled {
		t.Skip("off")
	}
	run()
}

func TestLookupElse(t *testing.T) {
	t.Run("case", func(t *testing.T) {
		if _, ok := os.LookupEnv("RUN"); ok {
			run()
		} else {
			t.Skipf("off")
		}
	})
}

func TestMissingTool(t *testing.T) {
	if _, err := exec.LookPath("docker"); err != nil {
		t.Skip("no docker")
	}
	env := []string{"PATH=" + os.Getenv("PATH")}
	run(env)
}

func TestHelperProcess(t *testing.T) {
	if os.Getenv("HELPER") == "" {
		return
	}
	os.Exit(0)
}

func TestEnvSetsUpOnly(t *testing.T) {
	if os.Getenv("CI") != "" {
		t.Setenv("HOME", t.TempDir())
	}
	run()
}

func TestReturnUnlessSet(t *testing.T) {
	if os.Getenv("RUN") == "" {
		return
	}
	run()
}

func TestElseIfChain(t *testing.T) {
	if os.Getenv("MODE") == "a" {
		run()
	} else if ready() {
		run()
	} else {
		t.Skip("off")
	}
}

func TestSwitchEnv(t *testing.T) {
	switch os.Getenv("MODE") {
	case "full":
		run()
	default:
		t.SkipNow()
	}
}

func TestSwitchOther(t *testing.T) {
	switch mode() {
	case "a":
		return
	}
	run()
}

func helperReturns(t *testing.T) {
	if os.Getenv("CI") == "" {
		return
	}
	run()
}

func TestSubtestDisabled(t *testing.T) {
	t.Run("later", func(t *testing.T) {
		t.Skip("later")
	})
}

func TestSubtestConditional(t *testing.T) {
	t.Run("root", func(t *testing.T) {
		if os.Geteuid() == 0 {
			t.Skip("root")
		}
		run()
	})
}

func TestCrasher(t *testing.T) {
	if os.Getenv("BE_CRASHER") == "1" {
		crash()
		return
	}
	cmd := exec.Command(os.Args[0], "-test.run=TestCrasher")
	cmd.Env = append(os.Environ(), "BE_CRASHER=1")
	if err := cmd.Run(); err == nil {
		t.Fatal("no crash")
	}
}

func TestClosureDefault(t *testing.T) {
	get := func(k string) string {
		if v := os.Getenv(k); v != "" {
			return v
		}
		return "def"
	}
	run(get("MODE"))
}

func TestLogThenReturn(t *testing.T) {
	t.Run("case", func(t *testing.T) {
		if os.Getenv("RUN") == "" {
			t.Log("off")
			return
		}
		run()
	})
}

func TestClosureSkip(t *testing.T) {
	need := func() {
		if os.Getenv("RUN") == "" {
			t.Skip("off")
		}
	}
	need()
}

func TestDisabled(t *testing.T) {
	t.Skip("later")
	run()
}

func TestRootOnly(t *testing.T) {
	if os.Geteuid() == 0 {
		t.Skip("root bypasses modes")
	}
	run()
}

func TestCompare(t *testing.T) {
	if legacyResult() != result() {
	}
}
`

func TestDetectionAndAllowlist(t *testing.T) {
	root := t.TempDir()
	if err := os.WriteFile(filepath.Join(root, "sample_test.go"), []byte(sampleTests), 0600); err != nil {
		t.Fatal(err)
	}
	if err := os.Mkdir(filepath.Join(root, "fixtures"), 0700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(root, "fixtures", "ignored_test.go"), []byte("invalid"), 0600); err != nil {
		t.Fatal(err)
	}
	found, files, err := scan(root)
	if err != nil {
		t.Fatal(err)
	}
	var keys []string
	for _, f := range found {
		keys = append(keys, f.key())
	}
	want := []string{
		"sample_test.go|" + wholeFile + "|b:go/parser",
		"sample_test.go|TestClosureSkip|" + markEnvSkip,
		"sample_test.go|TestCompare|" + markLegacy,
		"sample_test.go|TestComposeShort|" + markProduct,
		"sample_test.go|TestCompose|" + markProduct,
		"sample_test.go|TestDisabled|" + markSkipped,
		"sample_test.go|TestDockerfile|" + markProduct,
		"sample_test.go|TestElseIfChain|" + markEnvSkip,
		"sample_test.go|TestLogThenReturn|" + markEnvSkip,
		"sample_test.go|TestLookupElse|" + markEnvSkip,
		"sample_test.go|TestManifest|" + markProduct,
		"sample_test.go|TestMeasure|" + markEnvSkip,
		"sample_test.go|TestModule|" + markProduct,
		"sample_test.go|TestRead|" + markProduct,
		"sample_test.go|TestRealEnvironment|" + markEnvSkip,
		"sample_test.go|TestReturnUnlessSet|" + markEnvSkip,
		"sample_test.go|TestSubtestDisabled|" + markSkipped,
		"sample_test.go|TestSwitchEnv|" + markEnvSkip,
		"sample_test.go|readShipped|" + markProduct,
	}
	if files != 1 || strings.Join(keys, "\n") != strings.Join(want, "\n") {
		t.Fatalf("files = %d, findings:\n%s", files, strings.Join(keys, "\n"))
	}
	var allow strings.Builder
	for _, f := range found {
		fmt.Fprintf(&allow, "%s\t理由\n", f.key())
	}
	if p := check(found, allow.String()); len(p) != 0 {
		t.Fatal(p)
	}
	if p := check(found[:len(found)-1], allow.String()); len(p) != 1 || p[0] != "検出されない許可項目（削除する）: "+want[len(want)-1] {
		t.Fatal(p)
	}
	if p := check(found, allow.String()+want[0]+"\t理由\n"); len(p) != 1 || p[0] != "重複した許可項目: "+want[0] {
		t.Fatal(p)
	}
	if p := check(found[:1], want[0]+"\t \n"); len(p) != 2 || !strings.HasPrefix(p[1], "理由のない許可項目: ") {
		t.Fatal(p)
	}
	p := check(found, "# 注記だけ\n")
	if len(p) != len(want) {
		t.Fatal(p)
	}
	for i, key := range want {
		if p[i] != key+": "+guidance {
			t.Fatalf("diagnostic = %q", p[i])
		}
	}
}

func TestUnrunScripts(t *testing.T) {
	root := t.TempDir()
	files := map[string]string{
		"a/check.test.sh":                                "",
		"nested/a/check.test.sh":                         "",
		"first/overwrite.test.sh":                        "",
		"second/overwrite.test.sh":                       "",
		"first/prior.test.sh":                            "",
		"second/prior.test.sh":                           "",
		"deploy/unstarted.test.sh":                       "",
		"deploy/echo.test.sh":                            "",
		"deploy/docker-echo.test.sh":                     "",
		"deploy/combined.test.sh":                        "",
		"deploy/argument.test.sh":                        "",
		"deploy/docker-argument.test.sh":                 "",
		"deploy/go-node.test.mts":                        "",
		"deploy/go-check.test.mjs":                       "",
		"deploy/docker-check.test.mjs":                   "",
		"deploy/go-long-noexec.test.sh":                  "",
		"deploy/go-noexec.test.sh":                       "",
		"deploy/go.test.sh":                              "echo ok",
		"deploy/variable.test.sh":                        "echo ok",
		"deploy/process-variable.test.sh":                "",
		"deploy/go-spread.test.sh":                       "",
		"deploy/process.test.sh":                         "echo ok",
		"deploy/go-errexit.test.sh":                      "",
		"deploy/docker-errexit.test.sh":                  "",
		"deploy/exec-image.test.mts":                     "",
		"deploy/go-eval.test.mjs":                        "",
		"deploy/docker-eval.test.mjs":                    "",
		"deploy/image.test.mjs":                          "",
		"deploy/continued.test.mjs":                      "",
		"deploy/comment.test.sh":                         "",
		"deploy/copied.test.mts":                         "",
		"deploy/string.test.sh":                          "",
		"deploy/sample.test.sh":                          "",
		"deploy/fixtures/x.test.sh":                      "",
		"deploy/plain.sh":                                "",
		"deploy/client/macos-live-check/install.test.sh": "",
		"other/install.test.sh":                          "",
		"deploy/image/duplicate.test.mjs":                "",
		"other/duplicate.test.mjs":                       "",
		"internal/a/runner_test.go": `package a

// exec.Command("bash", "../../deploy/comment.test.sh") は実行しない
func TestRun(t *testing.T) {
	exec.Command("bash", "../../nested/a/check.test.sh").Run()
    exec.Command("bash", "../../deploy/unstarted.test.sh")
    exec.Command("echo", "../../deploy/echo.test.sh").Run()
    exec.Command("bash", "../../deploy/combined.test.sh").CombinedOutput()
	exec.Command("bash", filepath.Join("..", "..", "deploy", "go.test.sh")).Run()
	script := "../../deploy/variable.test.sh"
	exec.CommandContext(ctx, "bash", script).Run()
	process.Run(ctx, "bash", []string{"../../deploy/process.test.sh"}, process.Options{})
	processArgs := []string{"../../deploy/process-variable.test.sh"}
	process.Run(ctx, "bash", processArgs, process.Options{})
	commandArgs := []string{"-ue", "../../deploy/go-spread.test.sh"}
	exec.Command("bash", commandArgs...).Run()
	exec.Command("bash", "-e", "-o", "pipefail", "../../deploy/go-errexit.test.sh").Run()
	exec.Command("sh", "../../deploy/plain.sh", "../../deploy/argument.test.sh").Run()
	exec.Command("node", "--test", "../../deploy/go-node.test.mts").Run()
	exec.Command("node", "--check", "../../deploy/go-check.test.mjs").Run()
	exec.Command("bash", "-n", "../../deploy/go-noexec.test.sh").Run()
	exec.Command("bash", "-o", "noexec", "../../deploy/go-long-noexec.test.sh").Run()
	exec.Command("node", "-e", "../../deploy/go-eval.test.mjs").Run()
	exec.Command("bash", "../../deploy/client/macos-live-check/install.test.sh").Run()
	name := "string.test.sh"
	_ = name
}
`,
		"internal/testlint/self_test.go": `package testlint

func TestSample(t *testing.T) { exec.Command("bash", "deploy/sample.test.sh") }
`,
		"Dockerfile.tools": `FROM node
COPY first/overwrite.test.sh /opt/overwrite.test.sh
COPY second/overwrite.test.sh /opt/overwrite.test.sh
RUN echo deploy/docker-echo.test.sh
RUN sh /opt/overwrite.test.sh
COPY first/prior.test.sh /opt/prior.test.sh
RUN sh /opt/prior.test.sh
COPY second/prior.test.sh /opt/prior.test.sh
COPY deploy/copied.test.mts /opt/
RUN echo /opt/copied.test.mts
COPY deploy/image/duplicate.test.mjs /opt/image-tools/
# RUN node --test /opt/comment.test.sh
ENV A=1 \
 B=continued.test.mjs
RUN true \
 && node --test --test-concurrency=1 /opt/image.test.mjs
RUN node --test /opt/image-tools/duplicate.test.mjs
RUN bash -e deploy/docker-errexit.test.sh
RUN sh deploy/plain.sh deploy/docker-argument.test.sh
RUN ["node", "--check", "deploy/docker-check.test.mjs"]
COPY deploy/exec-image.test.mts /opt/
RUN ["node", "--test", "--test-concurrency", "1", "/opt/exec-image.test.mts"]
RUN ["node", "--eval", "deploy/docker-eval.test.mjs"]
`,
	}
	for name, body := range files {
		path := filepath.Join(root, filepath.FromSlash(name))
		if err := os.MkdirAll(filepath.Dir(path), 0700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(path, []byte(body), 0600); err != nil {
			t.Fatal(err)
		}
	}
	got, err := unrunScripts(root)
	if err != nil {
		t.Fatal(err)
	}
	var names []string
	for _, p := range got {
		names = append(names, strings.SplitN(strings.TrimPrefix(p, "どの検証からも実行されないテスト: "), ":", 2)[0])
	}
	want := []string{"a/check.test.sh", "deploy/argument.test.sh", "deploy/comment.test.sh", "deploy/continued.test.mjs", "deploy/copied.test.mts", "deploy/docker-argument.test.sh", "deploy/docker-check.test.mjs", "deploy/docker-echo.test.sh", "deploy/docker-eval.test.mjs", "deploy/echo.test.sh", "deploy/go-check.test.mjs", "deploy/go-eval.test.mjs", "deploy/go-long-noexec.test.sh", "deploy/go-noexec.test.sh", "deploy/sample.test.sh", "deploy/string.test.sh", "deploy/unstarted.test.sh", "first/overwrite.test.sh", "other/duplicate.test.mjs", "other/install.test.sh", "second/prior.test.sh"}
	if strings.Join(names, ",") != strings.Join(want, ",") {
		t.Fatalf("got %q", got)
	}
}
