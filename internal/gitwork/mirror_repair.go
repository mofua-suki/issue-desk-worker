package gitwork

import (
	"bufio"
	"compress/zlib"
	"context"
	"crypto/sha1"
	"errors"
	"fmt"
	"io"
	"issue-desk-worker/internal/process"
	"log"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"time"
)

// ErrMirrorCorrupt indicates that local objects could not be restored safely.
var ErrMirrorCorrupt = errors.New("制御用リポジトリが破損し、ローカルの作業を復元できません")
var objectIDPattern = regexp.MustCompile(`\b[0-9a-f]{40}\b`)
var objectPathPattern = regexp.MustCompile(`objects/([0-9a-f]{2})/([0-9a-f]{38})`)

func fetchMirror(ctx context.Context, c Config, repo, mirror string) error {
	args := []string{"--git-dir", mirror, "fetch", "--prune", "origin"}
	out, err := c.Run(ctx, c.Root, args...)
	if err != nil {
		return err
	}
	quarantineRoot := filepath.Join(c.Root, "control", "quarantine", strings.ReplaceAll(repo, "/", "__"))
	if out.Code == 0 {
		if entries, readErr := os.ReadDir(quarantineRoot); readErr == nil && len(entries) > 0 {
			return verifyMirror(ctx, c, mirror)
		}
		return nil
	}
	original := CommandError(args, out)
	lower := strings.ToLower(out.Err)
	if !strings.Contains(lower, "corrupt") && !strings.Contains(lower, "object file") && !strings.Contains(lower, "inflate") && !strings.Contains(lower, "unpack") && !strings.Contains(lower, "bad object") {
		return original
	}
	fsck, err := c.Run(ctx, c.Root, "--git-dir", mirror, "fsck", "--full")
	if err != nil {
		return err
	}
	text := out.Err + "\n" + fsck.Out + "\n" + fsck.Err
	ids := map[string]bool{}
	for _, id := range objectIDPattern.FindAllString(text, -1) {
		ids[id] = true
	}
	for _, m := range objectPathPattern.FindAllStringSubmatch(text, -1) {
		ids[m[1]+m[2]] = true
	}
	var moved []string
	var quarantine string
	for id := range ids {
		source := filepath.Join(mirror, "objects", id[:2], id[2:])
		info, statErr := os.Lstat(source)
		if statErr != nil || !info.Mode().IsRegular() {
			continue
		}
		valid, checkErr := validLooseObject(source, id)
		if checkErr != nil {
			return fmt.Errorf("%w: 破損objectを検査できません", ErrMirrorCorrupt)
		}
		if valid {
			continue
		}
		if quarantine == "" {
			quarantine, err = os.MkdirTemp(filepath.Join(c.Root, "control", "quarantine", strings.ReplaceAll(repo, "/", "__")), time.Now().UTC().Format("20060102T150405.000000000-"))
			if errors.Is(err, os.ErrNotExist) {
				if err = os.MkdirAll(filepath.Join(c.Root, "control", "quarantine", strings.ReplaceAll(repo, "/", "__")), 0700); err == nil {
					quarantine, err = os.MkdirTemp(filepath.Join(c.Root, "control", "quarantine", strings.ReplaceAll(repo, "/", "__")), time.Now().UTC().Format("20060102T150405.000000000-"))
				}
			}
			if err != nil {
				return fmt.Errorf("%w: 破損objectを退避できません", ErrMirrorCorrupt)
			}
		}
		if err = os.Rename(source, filepath.Join(quarantine, id)); err != nil {
			return fmt.Errorf("%w: 破損objectを退避できません", ErrMirrorCorrupt)
		}
		moved = append(moved, id[:12])
	}
	if len(moved) == 0 {
		if entries, readErr := os.ReadDir(quarantineRoot); readErr == nil && len(entries) > 0 {
			if verifyErr := verifyMirror(ctx, c, mirror); verifyErr != nil {
				return verifyErr
			}
		}
		return original
	}
	sort.Strings(moved)
	log.Printf("mirror_repair repo=%q quarantined=%d objects=%s", repo, len(moved), strings.Join(moved, ","))
	// Refetch without negotiation: existing refs may themselves point at missing objects.
	retryArgs := []string{"--git-dir", mirror, "fetch", "--prune", "--refetch", "origin"}
	retry, runErr := c.Run(ctx, c.Root, retryArgs...)
	if runErr != nil {
		return runErr
	}
	if retry.Code != 0 {
		return fmt.Errorf("%w: 再取得に失敗しました", ErrMirrorCorrupt)
	}
	return verifyMirror(ctx, c, mirror)
}

func verifyMirror(ctx context.Context, c Config, mirror string) error {
	check, err := c.Run(ctx, c.Root, "--git-dir", mirror, "fsck", "--full")
	if err != nil {
		return err
	}
	if check.Code != 0 {
		// fsck also reports broken unreachable objects. Only objects reachable
		// from local branches are needed to preserve unpublished work.
		return verifyReachableObjects(ctx, c, mirror)
	}
	return nil
}

// Stream the reachable IDs into one batch reader and hash every object, including
// packed objects, without keeping the list or object contents in memory.
func verifyReachableObjects(ctx context.Context, c Config, mirror string) error {
	checkCtx, cancel := context.WithTimeout(ctx, 5*time.Minute)
	defer cancel()
	env := process.CleanEnv(map[string]string{"GIT_TERMINAL_PROMPT": "0", "GIT_CONFIG_NOSYSTEM": "1", "GIT_CONFIG_GLOBAL": "/dev/null"})
	list := exec.CommandContext(checkCtx, c.Git, c.args("--git-dir", mirror, "rev-list", "--objects", "--no-object-names", "--branches")...)
	batch := exec.CommandContext(checkCtx, c.Git, c.args("--git-dir", mirror, "cat-file", "--batch")...)
	list.Dir, batch.Dir = c.Root, c.Root
	list.Env, batch.Env = env, env
	readIDs, writeIDs, err := os.Pipe()
	if err != nil {
		return err
	}
	defer readIDs.Close()
	defer writeIDs.Close()
	list.Stdout, batch.Stdin = writeIDs, readIDs
	output, err := batch.StdoutPipe()
	if err != nil {
		return err
	}
	if err = batch.Start(); err != nil {
		return err
	}
	if err = list.Start(); err != nil {
		cancel()
		_ = batch.Wait()
		return err
	}
	_ = readIDs.Close()
	_ = writeIDs.Close()
	valid := checkBatchObjects(bufio.NewReader(output), mirror)
	checkErr := checkCtx.Err()
	if !valid {
		cancel()
	}
	listErr, batchErr := list.Wait(), batch.Wait()
	if ctx.Err() != nil {
		return ctx.Err()
	}
	if valid {
		checkErr = checkCtx.Err()
	}
	if checkErr != nil {
		return checkErr
	}
	if !valid || listErr != nil || batchErr != nil {
		return ErrMirrorCorrupt
	}
	return nil
}

func checkBatchObjects(reader *bufio.Reader, mirror string) bool {
	for {
		header, err := reader.ReadString('\n')
		if err == io.EOF && header == "" {
			return true
		}
		if err != nil || len(header) > 128 {
			return false
		}
		fields := strings.Fields(header)
		if len(fields) != 3 || !sha.MatchString(fields[0]) {
			return false
		}
		path := filepath.Join(mirror, "objects", fields[0][:2], fields[0][2:])
		if _, err := os.Lstat(path); err == nil {
			valid, err := validLooseObject(path, fields[0])
			if err != nil || !valid {
				return false
			}
		} else if !errors.Is(err, os.ErrNotExist) {
			return false
		}
		typ := fields[1]
		if typ != "blob" && typ != "tree" && typ != "commit" && typ != "tag" {
			return false
		}
		size, err := strconv.ParseInt(fields[2], 10, 64)
		if err != nil || size < 0 {
			return false
		}
		hash := sha1.New()
		fmt.Fprintf(hash, "%s %d\x00", typ, size)
		if _, err = io.CopyN(hash, reader, size); err != nil {
			return false
		}
		separator, err := reader.ReadByte()
		if err != nil || separator != '\n' || fmt.Sprintf("%x", hash.Sum(nil)) != fields[0] {
			return false
		}
	}
}

// validLooseObject reads the complete compressed stream without buffering blobs.
func validLooseObject(path, id string) (bool, error) {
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
	if _, err = io.Copy(hash, reader); err != nil {
		return false, nil
	}
	return fmt.Sprintf("%x", hash.Sum(nil)) == id, nil
}
