package execution

import (
	"context"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"

	"issue-desk-worker/internal/journal"
)

func sandboxPlacementFixture(t *testing.T) (*Executor, *journal.Record, string) {
	t.Helper()
	root := t.TempDir()
	tree := filepath.Join(root, "runtime", "workspaces", "tree")
	if err := os.MkdirAll(tree, 0700); err != nil {
		t.Fatal(err)
	}
	executable := filepath.Join(root, "sandbox")
	script := `#!/bin/sh
printf 'temp=%s\ncache=%s\nmod=%s\npath=%s\nconfig=%s\nxdgcache=%s\ndata=%s\nstate=%s\n' "$TMPDIR" "$GOCACHE" "$GOMODCACHE" "$GOPATH" "$XDG_CONFIG_HOME" "$XDG_CACHE_HOME" "$XDG_DATA_HOME" "$XDG_STATE_HOME"
printf 'args=%s\n' "$*"
mkdir -p "$GOCACHE" "$GOMODCACHE" "$GOPATH" "$XDG_CACHE_HOME" || exit 2
`
	if err := os.WriteFile(executable, []byte(script), 0700); err != nil {
		t.Fatal(err)
	}
	e := &Executor{Config: Configuration{Fleet: Fleet{RuntimeDir: filepath.Join(root, "runtime"), WorkerTokenFile: filepath.Join(root, "private", "token"), Codex: executable}}}
	return e, &journal.Record{Tree: tree}, root
}

func placementRun(t *testing.T, e *Executor, r *journal.Record) (string, string) {
	t.Helper()
	out, err := e.sandbox(context.Background(), r, []string{"/bin/true"}, 10)
	if err != nil || out.Code != 0 {
		t.Fatalf("sandbox: %v code=%d %s %s", err, out.Code, out.Out, out.Err)
	}
	lines := strings.Split(out.Out, "\n")
	if len(lines) < 9 || !strings.HasPrefix(lines[0], "temp=") {
		t.Fatalf("unexpected output %q", out.Out)
	}
	temp := strings.TrimPrefix(lines[0], "temp=")
	for _, line := range lines[1:8] {
		_, value, ok := strings.Cut(line, "=")
		if !ok || !containsPath(temp, value) {
			t.Fatalf("environment outside temporary directory: %q", line)
		}
	}
	if _, err := os.Stat(temp); !os.IsNotExist(err) {
		t.Fatalf("temporary directory remains: %s (%v)", temp, err)
	}
	return temp, out.Out
}

func TestSandboxTempPlacement(t *testing.T) {
	e, r, root := sandboxPlacementFixture(t)
	tmpfs, err := os.MkdirTemp("/dev/shm", "worker-placement-")
	if err != nil {
		t.Fatal(err)
	}
	defer os.RemoveAll(tmpfs)
	t.Setenv("ISSUE_DESK_SANDBOX_TMPFS_DIR", tmpfs)
	temp, output := placementRun(t, e, r)
	if filepath.Dir(temp) != tmpfs {
		t.Fatalf("expected tmpfs, got %s", temp)
	}
	for path, permission := range map[string]string{filepath.Join(root, "private"): "deny", filepath.Join(r.Tree, ".git"): "deny", temp: "write"} {
		if !strings.Contains(output, strconv.Quote(path)+"="+strconv.Quote(permission)) {
			t.Fatalf("sandbox policy missing %s=%s", path, permission)
		}
	}
	t.Run("unwritable", func(t *testing.T) {
		if os.Geteuid() == 0 {
			t.Skip("root bypasses Unix directory mode bits")
		}
		unwritable := filepath.Join(tmpfs, "unwritable")
		if err := os.Mkdir(unwritable, 0500); err != nil {
			t.Fatal(err)
		}
		t.Setenv("ISSUE_DESK_SANDBOX_TMPFS_DIR", unwritable)
		temp, _ = placementRun(t, e, r)
		if filepath.Dir(temp) != filepath.Join(e.Config.RuntimeDir, "workspaces") {
			t.Fatalf("unwritable tmpfs did not fall back: %s", temp)
		}
		if err := os.Remove(unwritable); err != nil {
			t.Fatal(err)
		}

	})

	for _, candidate := range []string{filepath.Join(root, "missing"), root, filepath.Join(root, "sandbox")} {
		t.Setenv("ISSUE_DESK_SANDBOX_TMPFS_DIR", candidate)
		temp, _ = placementRun(t, e, r)
		if filepath.Dir(temp) != filepath.Join(e.Config.RuntimeDir, "workspaces") {
			t.Fatalf("expected fallback, got %s", temp)
		}
	}
	t.Setenv("ISSUE_DESK_SANDBOX_TMPFS_DIR", tmpfs)
	// process.CleanEnv deliberately does not inherit arbitrary variables; use a fixture script that signals a full tmpfs.
	script := "#!/bin/sh\ncase \"$TMPDIR\" in " + tmpfs + "/*) echo 'no space left on device' >&2; exit 1;; esac\nprintf 'temp=%s\\ncache=%s\\nmod=%s\\npath=%s\\nconfig=%s\\nxdgcache=%s\\ndata=%s\\nstate=%s\\nargs=%s\\n' \"$TMPDIR\" \"$GOCACHE\" \"$GOMODCACHE\" \"$GOPATH\" \"$XDG_CONFIG_HOME\" \"$XDG_CACHE_HOME\" \"$XDG_DATA_HOME\" \"$XDG_STATE_HOME\" \"$*\"\n"
	if err := os.WriteFile(e.Config.Codex, []byte(script), 0700); err != nil {
		t.Fatal(err)
	}
	temp, _ = placementRun(t, e, r)
	if filepath.Dir(temp) != filepath.Join(e.Config.RuntimeDir, "workspaces") {
		t.Fatalf("full tmpfs did not fall back: %s", temp)
	}
	entries, err := os.ReadDir(tmpfs)
	if err != nil || len(entries) != 0 {
		t.Fatalf("tmpfs not cleaned: %v %v", entries, err)
	}
}

func TestSandboxTempNotReusedAcrossRuns(t *testing.T) {
	e, r, _ := sandboxPlacementFixture(t)
	tmpfs, err := os.MkdirTemp("/dev/shm", "worker-placement-")
	if err != nil {
		t.Fatal(err)
	}
	defer os.RemoveAll(tmpfs)
	for _, candidate := range []string{tmpfs, ""} {
		t.Setenv("ISSUE_DESK_SANDBOX_TMPFS_DIR", candidate)
		first, _ := placementRun(t, e, r)
		second, _ := placementRun(t, e, r)
		if first == second {
			t.Fatal("temporary directory reused")
		}
		entries, err := os.ReadDir(filepath.Dir(first))
		if err != nil {
			t.Fatal(err)
		}
		for _, entry := range entries {
			if strings.HasPrefix(entry.Name(), ".test-") {
				t.Fatalf("cache remains: %s", entry.Name())
			}
		}
	}
}

func TestSandboxTempSeparateProtectsAntigravityDir(t *testing.T) {
	e, r, root := sandboxPlacementFixture(t)
	base, err := os.MkdirTemp("/dev/shm", "agy-placement-")
	if err != nil {
		t.Fatal(err)
	}
	defer os.RemoveAll(base)
	protected := filepath.Join(base, "protected")
	child := filepath.Join(protected, "child")
	if err := os.MkdirAll(child, 0700); err != nil {
		t.Fatal(err)
	}
	link := filepath.Join(root, "link")
	if err := os.Symlink(protected, link); err != nil {
		t.Fatal(err)
	}
	t.Setenv("ISSUE_DESK_AGY_DIR", link)
	for _, candidate := range []string{base, protected, child} {
		if sandboxTempSeparate(candidate, e.Config.RuntimeDir, r.Tree, e.Config.WorkerTokenFile) {
			t.Fatalf("overlap accepted: %s", candidate)
		}
		t.Setenv("ISSUE_DESK_SANDBOX_TMPFS_DIR", candidate)
		temp, _ := placementRun(t, e, r)
		if filepath.Dir(temp) != filepath.Join(e.Config.RuntimeDir, "workspaces") {
			t.Fatalf("fallback: %s", temp)
		}
	}
	other := filepath.Join(base, "other")
	if err := os.Mkdir(other, 0700); err != nil {
		t.Fatal(err)
	}
	if !sandboxTempSeparate(other, e.Config.RuntimeDir, r.Tree, e.Config.WorkerTokenFile) {
		t.Fatal("separate candidate rejected")
	}
	t.Setenv("ISSUE_DESK_AGY_DIR", "")
	empty := sandboxTempSeparate(protected, e.Config.RuntimeDir, r.Tree, e.Config.WorkerTokenFile)
	if err := os.Unsetenv("ISSUE_DESK_AGY_DIR"); err != nil {
		t.Fatal(err)
	}
	if !empty || empty != sandboxTempSeparate(protected, e.Config.RuntimeDir, r.Tree, e.Config.WorkerTokenFile) {
		t.Fatal("empty and unset differ")
	}
}

func TestStartupSweepPreservesAntigravityCredentials(t *testing.T) {
	e, r, root := sandboxPlacementFixture(t)
	for _, mode := range []string{"same", "ancestor", "workspace"} {
		t.Run(mode, func(t *testing.T) {
			base := filepath.Join(root, mode)
			protected := filepath.Join(base, ".test-credentials")
			candidate := base
			if mode == "same" {
				protected = base
				candidate = base
			}
			if mode == "workspace" {
				protected = filepath.Join(e.Config.RuntimeDir, "workspaces", ".test-credentials")
			}
			if err := os.MkdirAll(filepath.Join(protected, ".test-nested"), 0700); err != nil {
				t.Fatal(err)
			}
			file := filepath.Join(protected, ".test-nested", "auth")
			if err := os.WriteFile(file, []byte("synthetic"), 0600); err != nil {
				t.Fatal(err)
			}
			t.Setenv("ISSUE_DESK_AGY_DIR", protected)
			t.Setenv("ISSUE_DESK_SANDBOX_TMPFS_DIR", candidate)
			if err := sweepStaleTemps(e.Config.RuntimeDir); err != nil {
				t.Fatal(err)
			}
			data, err := os.ReadFile(file)
			if err != nil || string(data) != "synthetic" {
				t.Fatalf("credential changed: %q %v", data, err)
			}
			if mode != "workspace" {
				temp, _ := placementRun(t, e, r)
				if filepath.Dir(temp) != filepath.Join(e.Config.RuntimeDir, "workspaces") {
					t.Fatalf("fallback: %s", temp)
				}
			}
		})
	}
}

func TestSandboxRejectsProtectedDiskTemp(t *testing.T) {
	for _, mode := range []string{"same", "ancestor", "descendant", "symlink"} {
		t.Run(mode, func(t *testing.T) {
			e, r, root := sandboxPlacementFixture(t)
			workspace := filepath.Join(e.Config.RuntimeDir, "workspaces")
			protected := workspace
			switch mode {
			case "ancestor":
				protected = e.Config.RuntimeDir
			case "descendant":
				protected = filepath.Join(workspace, "credentials")
			case "symlink":
				protected = filepath.Join(root, "linked-workspace")
				if err := os.Symlink(workspace, protected); err != nil {
					t.Fatal(err)
				}
			}
			if err := os.MkdirAll(protected, 0700); err != nil {
				t.Fatal(err)
			}
			marker := filepath.Join(root, "executed")
			if err := os.WriteFile(e.Config.Codex, []byte("#!/bin/sh\ntouch "+strconv.Quote(marker)+"\n"), 0700); err != nil {
				t.Fatal(err)
			}
			t.Setenv("ISSUE_DESK_AGY_DIR", protected)
			t.Setenv("ISSUE_DESK_SANDBOX_TMPFS_DIR", "")
			if _, err := e.sandbox(context.Background(), r, []string{"/bin/true"}, 10); err == nil {
				t.Fatal("sandbox started with overlapping protected directory")
			}
			if _, err := os.Stat(marker); !os.IsNotExist(err) {
				t.Fatalf("sandbox executable ran: %v", err)
			}
			matches, err := filepath.Glob(filepath.Join(workspace, ".test-*"))
			if err != nil || len(matches) != 0 {
				t.Fatalf("temporary directories created: %v (%v)", matches, err)
			}
		})
	}
}
