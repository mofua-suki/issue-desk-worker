package gitwork

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"syscall"
	"testing"
	"time"
)

// 実行PCの利用者の ~/.config/git/ignore と attributes は、仕事のGit操作に効かない。
// 効くと、利用者が無視している名前の変更がコミットから黙って抜ける。
func TestRunIgnoresPerUserIgnoreFile(t *testing.T) {
	// 子のGitへ渡る環境はHOMEを残し、XDG_CONFIG_HOMEを落とす（process.CleanEnv）。
	home := t.TempDir()
	config := filepath.Join(home, ".config", "git")
	if err := os.MkdirAll(config, 0700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(config, "ignore"), []byte("*.txt\n"), 0600); err != nil {
		t.Fatal(err)
	}
	t.Setenv("HOME", home)
	t.Setenv("XDG_CONFIG_HOME", filepath.Join(home, ".config"))
	tree := t.TempDir()
	cleanupTestGit(t, tree, "init", "-q")
	if err := os.WriteFile(filepath.Join(tree, "a.txt"), []byte("1\n"), 0600); err != nil {
		t.Fatal(err)
	}
	out, err := Config{Git: "git"}.Checked(context.Background(), tree, "status", "--porcelain")
	if err != nil || out != "?? a.txt" {
		t.Fatalf("利用者の無視の一覧が効きました: %q %v", out, err)
	}
}

// 利用者の ~/.config/git/attributes も効かない。効くと、改行の扱いなどが実行PCごとに変わる。
func TestRunIgnoresPerUserAttributesFile(t *testing.T) {
	home := t.TempDir()
	config := filepath.Join(home, ".config", "git")
	if err := os.MkdirAll(config, 0700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(config, "attributes"), []byte("*.txt marked\n"), 0600); err != nil {
		t.Fatal(err)
	}
	t.Setenv("HOME", home)
	t.Setenv("XDG_CONFIG_HOME", filepath.Join(home, ".config"))
	tree := t.TempDir()
	cleanupTestGit(t, tree, "init", "-q")
	out, err := Config{Git: "git"}.Checked(context.Background(), tree, "check-attr", "marked", "--", "a.txt")
	if err != nil || out != "a.txt: marked: unspecified" {
		t.Fatalf("利用者の属性の一覧が効きました: %q %v", out, err)
	}
}

// Unmerged は未解決の競合のファイルだけを返し、競合が無ければ空を返す。
func TestWorkspaceUnmergedListsConflicts(t *testing.T) {
	tree := t.TempDir()
	git := func(args ...string) {
		t.Helper()
		cleanupTestGit(t, tree, append([]string{"-c", "user.name=t", "-c", "user.email=t@invalid"}, args...)...)
	}
	write := func(name, body string) {
		t.Helper()
		if err := os.WriteFile(filepath.Join(tree, name), []byte(body), 0600); err != nil {
			t.Fatal(err)
		}
	}
	git("init", "-q", "-b", "main")
	write("a.txt", "base\n")
	write("b.txt", "base\n")
	git("add", ".")
	git("commit", "-q", "-m", "base")
	w := &Workspace{Config: Config{Git: "git"}, Tree: tree}
	if paths, err := w.Unmerged(context.Background()); err != nil || paths != nil {
		t.Fatalf("競合が無いのに返しました: %q %v", paths, err)
	}
	git("checkout", "-q", "-b", "other")
	write("a.txt", "other\n")
	git("commit", "-q", "-am", "other")
	git("checkout", "-q", "main")
	write("a.txt", "main\n")
	git("commit", "-q", "-am", "main")
	cmd := []string{"-c", "user.name=t", "-c", "user.email=t@invalid", "merge", "other"}
	if out, _ := (Config{Git: "git"}).Run(context.Background(), tree, cmd...); out.Code == 0 {
		t.Fatal("競合が起きませんでした")
	}
	paths, err := w.Unmerged(context.Background())
	if err != nil || !slices.Equal(paths, []string{"a.txt"}) {
		t.Fatalf("競合のファイル: %q %v", paths, err)
	}
}

func TestValidateFilesRejectsFIFO(t *testing.T) {
	tree := t.TempDir()
	if err := syscall.Mkfifo(filepath.Join(tree, "pipe"), 0600); err != nil {
		t.Fatal(err)
	}
	done := make(chan error, 1)
	go func() { done <- (&Workspace{Tree: tree}).ValidateFiles([]string{"pipe"}) }()
	select {
	case err := <-done:
		if err == nil {
			t.Fatal("FIFO was accepted")
		}
	case <-time.After(5 * time.Second):
		t.Fatal("FIFO validation blocked")
	}
}

func TestValidateFilesRejectsSymlinkParents(t *testing.T) {
	tree := t.TempDir()
	for _, target := range []string{filepath.Join(tree, "inside"), t.TempDir()} {
		if err := os.MkdirAll(target, 0700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(target, "file"), []byte("synthetic content"), 0600); err != nil {
			t.Fatal(err)
		}
		link := filepath.Join(tree, "link")
		// A link inside the tree is relative so that it exercises
		// RESOLVE_NO_SYMLINKS; RESOLVE_BENEATH alone already refuses the
		// absolute link to the outside target.
		dest := target
		if rel, err := filepath.Rel(tree, target); err == nil && !strings.HasPrefix(rel, "..") {
			dest = rel
		}
		if err := os.Symlink(dest, link); err != nil {
			t.Fatal(err)
		}
		w := &Workspace{Tree: tree}
		if err := w.ValidateFiles([]string{"link/file"}); err == nil {
			t.Fatal("parent symlink accepted")
		}
		// No descriptor of the link target is handed out, so its content
		// cannot be read. This does not rely on atime (noatime mounts).
		file, err := w.OpenChangedFile("link/file")
		if file != nil {
			file.Close()
			t.Fatal("opened the link target")
		}
		if err == nil || errors.Is(err, os.ErrNotExist) {
			t.Fatalf("parent symlink not rejected: %v", err)
		}
		if err := os.Remove(link); err != nil {
			t.Fatal(err)
		}
	}
}

func TestOpenChangedFileRejectsMovedDirectory(t *testing.T) {
	base := t.TempDir()
	tree := filepath.Join(base, "tree")
	parent := filepath.Join(tree, "parent")
	if err := os.MkdirAll(parent, 0700); err != nil {
		t.Fatal(err)
	}
	outside := filepath.Join(base, "moved")
	if err := os.Rename(parent, outside); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(outside, "file"), []byte("synthetic outside content"), 0600); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(outside, parent); err != nil {
		t.Fatal(err)
	}
	file, err := (&Workspace{Tree: tree}).OpenChangedFile("parent/file")
	if file != nil {
		file.Close()
		t.Fatal("opened file outside the tree")
	}
	if err == nil {
		t.Fatal("accepted moved directory")
	}
}

func TestValidateFilesRejectsLinkedOrMissingRoot(t *testing.T) {
	base := t.TempDir()
	outside := filepath.Join(base, "outside")
	if err := os.MkdirAll(outside, 0700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(outside, "file"), []byte("synthetic outside content"), 0600); err != nil {
		t.Fatal(err)
	}
	link := filepath.Join(base, "tree")
	if err := os.Symlink(outside, link); err != nil {
		t.Fatal(err)
	}
	for _, tree := range []string{link, filepath.Join(base, "missing")} {
		if err := (&Workspace{Tree: tree}).ValidateFiles([]string{"file"}); err == nil {
			t.Fatalf("accepted root %s", tree)
		}
	}
}

func TestValidateFilesAcceptsFileReplacedByDirectory(t *testing.T) {
	tree := t.TempDir()
	if err := os.MkdirAll(filepath.Join(tree, "a"), 0700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(tree, "a", "b"), []byte("normal change"), 0600); err != nil {
		t.Fatal(err)
	}
	if err := (&Workspace{Tree: tree}).ValidateFiles([]string{"a", "a/b"}); err != nil {
		t.Fatal(err)
	}
}

func TestChangedFilesAcceptDotDotPrefixName(t *testing.T) {
	base := t.TempDir()
	tree := filepath.Join(base, "tree")
	outside := filepath.Join(base, "outside")
	insideFile := filepath.Join(tree, "..foo", "file")
	if err := os.MkdirAll(filepath.Dir(insideFile), 0700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(insideFile, []byte("synthetic inside content"), 0600); err != nil {
		t.Fatal(err)
	}
	outsideFile := filepath.Join(outside, "file")
	if err := os.MkdirAll(outside, 0700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(outsideFile, []byte("synthetic outside content"), 0600); err != nil {
		t.Fatal(err)
	}

	w := &Workspace{Tree: tree}
	if err := w.ValidateFiles([]string{"..foo/file"}); err != nil {
		t.Fatalf("ValidateFiles rejected ..foo/file: %v", err)
	}
	file, err := w.OpenChangedFile("..foo/file")
	if err != nil {
		t.Fatalf("OpenChangedFile rejected ..foo/file: %v", err)
	}
	defer file.Close()
	wantInfo, err := os.Stat(insideFile)
	if err != nil {
		t.Fatal(err)
	}
	gotInfo, err := file.Stat()
	if err != nil {
		t.Fatal(err)
	}
	if !os.SameFile(wantInfo, gotInfo) {
		t.Fatal("OpenChangedFile opened a different file")
	}

	if err := verifyRecoveryUntracked(context.Background(), tree, "..foo/file\x00"); err != nil {
		t.Fatalf("verifyRecoveryUntracked rejected ..foo/file: %v", err)
	}

	for _, bad := range []string{"../outside/file", "..", ".", outsideFile} {
		if f, err := w.OpenChangedFile(bad); err == nil {
			f.Close()
			t.Fatalf("OpenChangedFile accepted %q", bad)
		} else if f != nil {
			f.Close()
			t.Fatalf("OpenChangedFile returned file for %q", bad)
		}
		if err := verifyRecoveryUntracked(context.Background(), tree, bad+"\x00"); err == nil {
			t.Fatalf("verifyRecoveryUntracked accepted %q", bad)
		}
	}
}
