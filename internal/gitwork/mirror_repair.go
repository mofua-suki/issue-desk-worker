package gitwork

import (
	"bufio"
	"compress/zlib"
	"context"
	"crypto/sha1"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"issue-desk-worker/internal/gitea"
	"issue-desk-worker/internal/process"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"time"
)

// ErrMirrorCorrupt indicates that local objects could not be restored safely.
var ErrMirrorCorrupt = errors.New("制御用リポジトリが破損し、ローカルの作業を復元できません")

// MirrorRecoveryRequired reports objects recoverable from the remote or readable
// local objects, which still need to be repaired in the original mirror.
type MirrorRecoveryRequired struct {
	Objects []string
	// Packs lists the validated pack names without file extensions. A nonempty
	// list requires pack replacement instead of a loose-object repair.
	Packs []string
}

func (e *MirrorRecoveryRequired) Error() string {
	return "制御用リポジトリの補完が必要です"
}

// IsMirrorTerminal reports errors that must stop workspace opening and recovery.
func IsMirrorTerminal(err error) bool {
	var recovery *MirrorRecoveryRequired
	return errors.Is(err, ErrMirrorCorrupt) || errors.As(err, &recovery)
}

func fetchMirror(ctx context.Context, c Config, repo, mirror string) error {
	if err := recoverMirrorJournal(mirror); err != nil {
		return err
	}
	check, err := c.Run(ctx, c.Root, "--git-dir", mirror, "fsck", "--full")
	if err != nil {
		return err
	}
	if check.Code != 0 {
		if err := inspectAndRepairMirror(ctx, c, mirror, check); err != nil {
			return err
		}
	}
	args := []string{"--git-dir", mirror, "fetch", "--prune", "origin"}
	out, err := c.Run(ctx, c.Root, args...)
	if err != nil {
		return err
	}
	if out.Code != 0 {
		return CommandError(args, out)
	}
	return nil
}

// PrepareRecoveryMirror restores a pending repair before a saved recovery reads the mirror.
func PrepareRecoveryMirror(ctx context.Context, c Config, repo string) error {
	if !filepath.IsAbs(c.Root) || !gitea.ValidRepo(repo) {
		return errors.New("復旧対象のリポジトリが不正です")
	}
	lock := repositoryLock(c.Root + "/" + repo)
	lock.Lock()
	defer lock.Unlock()
	mirror := filepath.Join(c.Root, "control", "repos", strings.ReplaceAll(repo, "/", "__")+".git")
	if err := cleanupDirectory(mirror); err != nil {
		return err
	}
	return fetchMirror(ctx, c, repo, mirror)
}

// validLooseObject reads the complete compressed stream without buffering blobs.
func validLooseObject(ctx context.Context, path, id string) (bool, error) {
	file, err := os.Open(path)
	if err != nil {
		return false, err
	}
	defer file.Close()
	reader, err := zlib.NewReader(file)
	if err != nil {
		return false, nil
	}
	defer reader.Close()
	hash := sha1.New()
	if _, err = io.Copy(hash, contextReader{ctx: ctx, reader: reader}); err != nil {
		if ctx.Err() != nil {
			return false, ctx.Err()
		}
		return false, nil
	}
	return fmt.Sprintf("%x", hash.Sum(nil)) == id, nil
}

// mirrorJournal records only validated object names; all paths are derived locally.
type mirrorJournalEntry struct {
	ID      string
	Existed bool
}

func syncMirrorDir(path string) error {
	f, err := os.Open(path)
	if err != nil {
		return err
	}
	defer f.Close()
	return f.Sync()
}

func cleanupMirrorJournal(dir string) error {
	info, err := os.Lstat(dir)
	if errors.Is(err, os.ErrNotExist) {
		return nil
	}
	if err != nil {
		return err
	}
	if !info.IsDir() {
		return ErrMirrorCorrupt
	}
	items, err := os.ReadDir(dir)
	if errors.Is(err, os.ErrNotExist) {
		return nil
	}
	if err != nil {
		return err
	}
	if len(items) == 0 {
		return os.Remove(dir)
	}
	data, err := os.ReadFile(filepath.Join(dir, "journal.json"))
	if err != nil {
		return fmt.Errorf("%w: 完了した修復記録が不正です", ErrMirrorCorrupt)
	}
	var entries []mirrorJournalEntry
	if json.Unmarshal(data, &entries) != nil || len(entries) == 0 {
		return ErrMirrorCorrupt
	}
	allowed := map[string]bool{"journal.json": true, "committed": true}
	for _, e := range entries {
		if !sha.MatchString(e.ID) || !e.Existed || allowed["old-"+e.ID] {
			return ErrMirrorCorrupt
		}
		allowed["old-"+e.ID] = true
		allowed["new-"+e.ID] = true
	}
	for _, item := range items {
		if !allowed[item.Name()] || !item.Type().IsRegular() {
			return ErrMirrorCorrupt
		}
	}
	for _, item := range items {
		if item.Name() != "journal.json" {
			if err := os.Remove(filepath.Join(dir, item.Name())); err != nil {
				return err
			}
		}
	}
	if err := os.Remove(filepath.Join(dir, "journal.json")); err != nil {
		return err
	}
	return os.Remove(dir)
}

func clearMirrorJournal(dir string) error {
	complete := strings.TrimSuffix(dir, ".repair-journal") + ".repair-complete"
	if _, err := os.Lstat(complete); err == nil {
		return fmt.Errorf("%w: 完了した修復記録が残っています", ErrMirrorCorrupt)
	} else if !errors.Is(err, os.ErrNotExist) {
		return err
	}
	if err := os.Rename(dir, complete); err != nil {
		return err
	}
	if err := syncMirrorDir(filepath.Dir(dir)); err != nil {
		return err
	}
	if err := cleanupMirrorJournal(complete); err != nil {
		return err
	}
	return syncMirrorDir(filepath.Dir(dir))
}

func recoverMirrorJournal(mirror string) error {
	// Older workers used a shared, unowned staging name. Worker replacement
	// requires the previous worker to have stopped before this code runs.
	parent := filepath.Dir(mirror)
	items, err := os.ReadDir(parent)
	if err != nil {
		return err
	}
	for _, item := range items {
		const prefix = ".mirror-repair-"
		if !item.IsDir() || !strings.HasPrefix(item.Name(), prefix) {
			continue
		}
		suffix := strings.TrimPrefix(item.Name(), prefix)
		if suffix == "" || strings.Trim(suffix, "0123456789") != "" {
			continue
		}
		if err := os.RemoveAll(filepath.Join(parent, item.Name())); err != nil {
			return err
		}
	}
	// The caller holds the repository lock, so this mirror's staging directory
	// cannot be in use by another repair in this worker.
	if err := os.RemoveAll(mirror + ".repair-stage"); err != nil {
		return err
	}
	complete := mirror + ".repair-complete"
	if err := cleanupMirrorJournal(complete); err != nil {
		return err
	}
	dir := mirror + ".repair-journal"
	data, err := os.ReadFile(filepath.Join(dir, "journal.json"))
	if errors.Is(err, os.ErrNotExist) {
		if _, e := os.Lstat(dir); errors.Is(e, os.ErrNotExist) {
			return nil
		}
		return fmt.Errorf("%w: 修復記録が不完全です", ErrMirrorCorrupt)
	}
	if err != nil {
		return err
	}
	var entries []mirrorJournalEntry
	if json.Unmarshal(data, &entries) != nil || len(entries) == 0 {
		return ErrMirrorCorrupt
	}
	seen := map[string]bool{}
	for _, e := range entries {
		if !sha.MatchString(e.ID) || !e.Existed || seen[e.ID] {
			return ErrMirrorCorrupt
		}
		seen[e.ID] = true
	}
	if _, err = os.Stat(filepath.Join(dir, "committed")); err == nil {
		return clearMirrorJournal(dir)
	} else if !errors.Is(err, os.ErrNotExist) {
		return err
	}
	for _, e := range entries {
		dst := filepath.Join(mirror, "objects", e.ID[:2], e.ID[2:])
		backup := filepath.Join(dir, "old-"+e.ID)
		if _, err = os.Lstat(backup); err == nil {
			if err = os.Rename(backup, dst); err != nil {
				return err
			}
			if err = syncMirrorDir(filepath.Dir(dst)); err != nil {
				return err
			}
			if err = syncMirrorDir(dir); err != nil {
				return err
			}
		} else if !errors.Is(err, os.ErrNotExist) {
			return err
		}
	}
	return clearMirrorJournal(dir)
}

// writeMirrorObject streams a verified copy into a loose object without buffering blobs.
func writeMirrorObject(ctx context.Context, c Config, source, id, dst string) error {
	args := append(c.args(), "--git-dir", source, "cat-file", "--batch")
	ctx, cancel := context.WithTimeout(ctx, 5*time.Minute)
	defer cancel()
	cmd := exec.CommandContext(ctx, c.Git, args...)
	cmd.Dir = c.Root
	cmd.Env = process.CleanEnv(map[string]string{"GIT_TERMINAL_PROMPT": "0", "GIT_CONFIG_NOSYSTEM": "1", "GIT_CONFIG_GLOBAL": "/dev/null"})
	cmd.Stdin = strings.NewReader(id + "\n")
	out, err := cmd.StdoutPipe()
	if err != nil {
		return err
	}
	if err = cmd.Start(); err != nil {
		return err
	}
	defer func() { _ = cmd.Process.Kill(); _ = cmd.Wait() }()
	r := bufio.NewReader(out)
	line, err := r.ReadString('\n')
	if err != nil {
		return err
	}
	fields := strings.Fields(line)
	if len(fields) != 3 || fields[0] != id {
		return ErrMirrorCorrupt
	}
	size, err := strconv.ParseInt(fields[2], 10, 64)
	if err != nil || size < 0 {
		return ErrMirrorCorrupt
	}
	switch fields[1] {
	case "blob", "tree", "commit", "tag":
	default:
		return ErrMirrorCorrupt
	}
	f, err := os.OpenFile(dst, os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0600)
	if err != nil {
		return err
	}
	zw := zlib.NewWriter(f)
	h := sha1.New()
	w := io.MultiWriter(zw, h)
	_, err = fmt.Fprintf(w, "%s %d\x00", fields[1], size)
	if err == nil {
		_, err = io.CopyN(w, r, size)
	}
	if closeErr := zw.Close(); err == nil {
		err = closeErr
	}
	if err == nil {
		err = f.Sync()
	}
	if closeErr := f.Close(); err == nil {
		err = closeErr
	}
	if err != nil {
		return err
	}
	if fmt.Sprintf("%x", h.Sum(nil)) != id {
		return ErrMirrorCorrupt
	}
	return nil
}

func repairMirror(ctx context.Context, c Config, mirror, source string, ids []string, afterReplace func(int) error) error {
	if len(ids) == 0 {
		return ErrMirrorCorrupt
	}
	parent := filepath.Dir(mirror)
	stage := mirror + ".repair-stage"
	if err := os.Mkdir(stage, 0700); err != nil {
		return err
	}
	defer func() {
		if stage != "" {
			_ = os.RemoveAll(stage)
		}
	}()
	entries := make([]mirrorJournalEntry, 0, len(ids))
	seen := map[string]bool{}
	for _, id := range ids {
		if !sha.MatchString(id) || seen[id] {
			return ErrMirrorCorrupt
		}
		seen[id] = true
		dst := filepath.Join(mirror, "objects", id[:2], id[2:])
		info, e := os.Lstat(dst)
		if errors.Is(e, os.ErrNotExist) {
			return &MirrorRecoveryRequired{Objects: ids}
		}
		if e != nil {
			return e
		}
		exists := true
		if !info.Mode().IsRegular() {
			return ErrMirrorCorrupt
		}
		valid, err := validLooseObject(ctx, dst, id)
		if err != nil {
			return err
		}
		if valid {
			return ErrMirrorCorrupt
		}
		if err = writeMirrorObject(ctx, c, source, id, filepath.Join(stage, "new-"+id)); err != nil {
			return err
		}
		entries = append(entries, mirrorJournalEntry{ID: id, Existed: exists})
	}
	data, err := json.Marshal(entries)
	if err != nil {
		return err
	}
	journal := filepath.Join(stage, "journal.json")
	f, err := os.OpenFile(journal, os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0600)
	if err != nil {
		return err
	}
	_, err = f.Write(data)
	if err == nil {
		err = f.Sync()
	}
	if e := f.Close(); err == nil {
		err = e
	}
	if err != nil {
		return err
	}
	if err = syncMirrorDir(stage); err != nil {
		return err
	}
	dir := mirror + ".repair-journal"
	if err = os.Rename(stage, dir); err != nil {
		return err
	}
	stage = ""
	if err = syncMirrorDir(parent); err != nil {
		return err
	}
	for i, e := range entries {
		if err = ctx.Err(); err != nil {
			return err
		}
		dst := filepath.Join(mirror, "objects", e.ID[:2], e.ID[2:])
		if err = os.MkdirAll(filepath.Dir(dst), 0700); err != nil {
			return err
		}
		if e.Existed {
			if err = os.Rename(dst, filepath.Join(dir, "old-"+e.ID)); err != nil {
				return err
			}
			if err = syncMirrorDir(dir); err != nil {
				return err
			}
			if err = syncMirrorDir(filepath.Dir(dst)); err != nil {
				return err
			}
		}
		if err = os.Rename(filepath.Join(dir, "new-"+e.ID), dst); err != nil {
			return err
		}
		if err = syncMirrorDir(filepath.Dir(dst)); err != nil {
			return err
		}
		if err = syncMirrorDir(dir); err != nil {
			return err
		}
		if afterReplace != nil {
			if err = afterReplace(i); err != nil {
				return err
			}
		}
	}
	check, err := c.Run(ctx, c.Root, "--git-dir", mirror, "fsck", "--full")
	if err != nil {
		return err
	}
	if check.Code != 0 {
		return mirrorFailure(mirrorStageAfterRepair, check.Err, ErrMirrorCorrupt)
	}
	f, err = os.OpenFile(filepath.Join(dir, "committed"), os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0600)
	if err != nil {
		return err
	}
	err = f.Sync()
	if e := f.Close(); err == nil {
		err = e
	}
	if err != nil {
		return err
	}
	if err = syncMirrorDir(dir); err != nil {
		return err
	}
	return clearMirrorJournal(dir)
}
