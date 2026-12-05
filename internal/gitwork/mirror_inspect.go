package gitwork

import (
	"bufio"
	"bytes"
	"context"
	"crypto/sha1"
	"encoding/binary"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"issue-desk-worker/internal/process"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"sort"
	"strings"
	"time"
)

var missingMirrorObject = regexp.MustCompile(`(?m)(?:^missing (?:blob|tree|commit|tag) |invalid sha1 pointer )([0-9a-f]{40})\b`)

// inspectMirror validates an independent object database before passing it to useCopy.
func inspectMirror(ctx context.Context, c Config, mirror, priorStderr string, useCopy func(string, []string) error) (objects []string, resultErr error) {
	dir, err := os.MkdirTemp(filepath.Dir(mirror), ".mirror-inspect-")
	if err != nil {
		return nil, err
	}
	defer func() {
		if err := os.RemoveAll(dir); err != nil {
			resultErr = errors.Join(resultErr, fmt.Errorf("検査用ディレクトリを削除できません: %w", err))
		}
	}()
	temp := filepath.Join(dir, "copy.git")
	if _, err = c.checked(ctx, c.Root, "init", "--bare", temp); err != nil {
		return nil, err
	}
	remote, err := c.checked(ctx, c.Root, "--git-dir", mirror, "remote", "get-url", "origin")
	if err != nil {
		return nil, err
	}
	args := []string{"--git-dir", temp, "fetch", "--no-tags", remote, "+refs/*:refs/remotes/inspection/*"}
	out, err := c.Run(ctx, c.Root, args...)
	if err != nil {
		return nil, err
	}
	if out.Code != 0 {
		return nil, CommandError(args, out)
	}
	check, err := c.Run(ctx, c.Root, "--git-dir", temp, "fsck", "--full")
	if err != nil {
		return nil, err
	}
	if check.Code != 0 {
		return nil, mirrorFailure(mirrorStageCopyFsck, check.Err, fmt.Errorf("取得したリポジトリの検査に失敗しました: %w", ErrMirrorCorrupt))
	}

	missing := map[string]bool{}
	before, err := c.Run(ctx, c.Root, "--git-dir", mirror, "fsck", "--full")
	if err != nil {
		return nil, err
	}
	for _, m := range missingMirrorObject.FindAllStringSubmatch(before.Out+"\n"+before.Err, -1) {
		missing[m[1]] = true
	}
	diagnostic := before.Err
	if before.Code == 0 || diagnostic == "" {
		// The initial failure can be the only stderr when a writer settles during inspection.
		diagnostic = priorStderr
	}
	// Refs are read before the objects are copied: a commit that lands in between
	// advances a ref past the copy only if it is read afterwards, and that would
	// make a sound mirror look broken.
	refs, err := c.checked(ctx, c.Root, "--git-dir", mirror, "for-each-ref", "--format=%(refname) %(objectname)")
	if err != nil {
		if ctx.Err() != nil {
			return nil, ctx.Err()
		}
		return nil, fmt.Errorf("%w: 参照を確認できません", ErrMirrorCorrupt)
	}
	source := filepath.Join(mirror, "objects")
	dirs, err := os.ReadDir(source)
	if err != nil {
		return nil, err
	}
	var brokenPacks []string
	for _, d := range dirs {
		if d.Name() == "pack" && d.IsDir() {
			brokenPacks, err = inspectMirrorPacks(ctx, c, filepath.Join(source, "pack"), dir, temp, diagnostic, missing)
			if err != nil {
				return nil, err
			}
		} else if d.IsDir() && len(d.Name()) == 2 {
			entries, e := os.ReadDir(filepath.Join(source, d.Name()))
			if errors.Is(e, os.ErrNotExist) {
				// A concurrent prune removed the emptied directory after it was listed.
				continue
			}
			if e != nil {
				return nil, e
			}
			for _, entry := range entries {
				// Git writes tmp_obj_* while storing an object; it is not damage and is kept.
				if isGitTemporaryFile(entry.Name()) {
					continue
				}
				id := d.Name() + entry.Name()
				if !sha.MatchString(id) || !entry.Type().IsRegular() {
					return nil, mirrorFailure(mirrorStageNonObject, diagnostic, ErrMirrorCorrupt)
				}
				path := filepath.Join(source, d.Name(), entry.Name())
				valid, e := validLooseObject(ctx, path, id)
				if errors.Is(e, os.ErrNotExist) {
					// Packed or renamed by a concurrent writer after it was listed.
					continue
				}
				if e != nil {
					return nil, e
				}
				if !valid {
					missing[id] = true
					continue
				}
				if err = os.MkdirAll(filepath.Join(temp, "objects", d.Name()), 0700); err != nil {
					return nil, err
				}
				if err = copyMirrorFile(ctx, path, filepath.Join(temp, "objects", d.Name(), entry.Name())); err != nil {
					if errors.Is(err, os.ErrNotExist) {
						continue
					}
					return nil, err
				}
			}
		}
	}
	for _, line := range strings.Split(refs, "\n") {
		if line == "" {
			continue
		}
		fields := strings.Fields(line)
		if len(fields) != 2 || !sha.MatchString(fields[1]) {
			return nil, ErrMirrorCorrupt
		}
		// A private namespace retains even refs that have different remote values.
		ref := "refs/mirror-inspect/" + strings.TrimPrefix(fields[0], "refs/")
		if _, err = c.checked(ctx, c.Root, "--git-dir", temp, "update-ref", ref, fields[1]); err != nil {
			if ctx.Err() != nil {
				return nil, ctx.Err()
			}
			return nil, fmt.Errorf("%w: 参照を復元できません", ErrMirrorCorrupt)
		}
	}
	check, err = c.Run(ctx, c.Root, "--git-dir", temp, "fsck", "--full")
	if err != nil {
		return nil, err
	}
	if check.Code != 0 {
		return nil, mirrorFailure(mirrorStageCopyFsck, check.Err, fmt.Errorf("%w: objectを復元できません", ErrMirrorCorrupt))
	}
	result := make([]string, 0, len(missing))
	for id := range missing {
		result = append(result, id)
	}
	if len(result) == 0 {
		return nil, mirrorFailure(mirrorStageUnidentified, diagnostic, ErrMirrorUnidentified)
	}
	sort.Strings(result)
	if err := verifyMirrorObjects(ctx, c, temp, result); err != nil {
		if errors.Is(err, ErrMirrorCorrupt) {
			err = mirrorFailure(mirrorStageRestore, diagnostic, err)
		}
		return nil, err
	}
	if len(brokenPacks) != 0 {
		return nil, &MirrorRecoveryRequired{Objects: result, Packs: brokenPacks}
	}
	if useCopy != nil {
		if err := useCopy(temp, result); err != nil {
			return nil, err
		}
	}
	return result, nil
}

// gitRepackTemporaryFile matches regular pack files before Git renames them.
var gitRepackTemporaryFile = regexp.MustCompile(`^\.tmp-[0-9]+-pack-[0-9a-f]{40}\.(idx|pack)$`)

// inspectMirrorPacks validates each copied pack independently, including packs
// that happen to share a name with a sound copy fetched from the remote.
func inspectMirrorPacks(ctx context.Context, c Config, source, stage, repo, diagnostic string, missing map[string]bool) ([]string, error) {
	entries, err := os.ReadDir(source)
	if errors.Is(err, os.ErrNotExist) {
		return nil, mirrorFailure(mirrorStageUnidentified, diagnostic, ErrMirrorUnidentified)
	}
	if err != nil {
		return nil, err
	}
	pairs := map[string]uint8{}
	var stems []string
	for _, entry := range entries {
		name := entry.Name()
		if isGitTemporaryFile(name) || (entry.Type().IsRegular() && gitRepackTemporaryFile.MatchString(name)) {
			continue
		}
		if !entry.Type().IsRegular() {
			return nil, mirrorFailure(mirrorStageNonObject, diagnostic, ErrMirrorCorrupt)
		}
		stem, ext := strings.TrimSuffix(name, filepath.Ext(name)), filepath.Ext(name)
		if ext != ".idx" && ext != ".pack" {
			// Pack sidecars describe the source layout, not the inspection copy.
			continue
		}
		if !strings.HasPrefix(stem, "pack-") || !sha.MatchString(strings.TrimPrefix(stem, "pack-")) {
			return nil, mirrorFailure(mirrorStageNonObject, diagnostic, ErrMirrorCorrupt)
		}
		if pairs[stem] == 0 {
			stems = append(stems, stem)
		}
		if ext == ".idx" {
			pairs[stem] |= 1
		} else {
			pairs[stem] |= 2
		}
	}
	target := filepath.Join(repo, "objects", "pack")
	var broken []string
	for _, stem := range stems {
		if pairs[stem] != 3 {
			// Let the caller recheck the original after a possible repack.
			return nil, fmt.Errorf("%w: packと索引がそろっていません", ErrMirrorCorrupt)
		}
		for _, ext := range []string{".idx", ".pack"} {
			name := stem + ext
			if err := copyMirrorFile(ctx, filepath.Join(source, name), filepath.Join(stage, name)); err != nil {
				if errors.Is(err, os.ErrNotExist) {
					return nil, mirrorFailure(mirrorStageUnidentified, diagnostic, ErrMirrorUnidentified)
				}
				return nil, err
			}
		}
		index := filepath.Join(stage, stem+".idx")
		check, err := c.Run(ctx, c.Root, "--git-dir", repo, "verify-pack", index)
		if err != nil {
			return nil, err
		}
		if check.Code != 0 {
			if err := addMirrorPackObjects(ctx, index, strings.TrimPrefix(stem, "pack-"), missing); err != nil {
				if errors.Is(err, ErrMirrorCorrupt) {
					err = mirrorFailure(mirrorStageRestore, diagnostic, err)
				}
				return nil, err
			}
			broken = append(broken, stem)
			continue
		}
		for _, ext := range []string{".idx", ".pack"} {
			name := stem + ext
			if err := os.Link(filepath.Join(stage, name), filepath.Join(target, name)); err != nil && !errors.Is(err, os.ErrExist) {
				return nil, err
			}
		}
	}
	sort.Strings(broken)
	return broken, nil
}

// addMirrorPackObjects gets the complete object list from an intact SHA-1
// index. The index has independent integrity and identifies its pack in its trailer.
func addMirrorPackObjects(ctx context.Context, path, packID string, objects map[string]bool) error {
	file, err := os.Open(path)
	if err != nil {
		return err
	}
	defer file.Close()
	info, err := file.Stat()
	if err != nil {
		return err
	}
	const fanoutSize = 256 * 4
	const trailerSize = 2 * sha1.Size
	contentSize := info.Size() - trailerSize
	if contentSize < fanoutSize {
		return fmt.Errorf("%w: pack索引が短すぎます", ErrMirrorCorrupt)
	}
	var trailer [trailerSize]byte
	if _, err := file.ReadAt(trailer[:], contentSize); err != nil {
		return err
	}
	hash := sha1.New()
	if _, err := io.Copy(hash, contextReader{ctx: ctx, reader: io.NewSectionReader(file, 0, contentSize+sha1.Size)}); err != nil {
		return err
	}
	if hex.EncodeToString(trailer[:sha1.Size]) != packID {
		return fmt.Errorf("%w: pack索引の対応先が一致しません", ErrMirrorCorrupt)
	}
	if !bytes.Equal(hash.Sum(nil), trailer[sha1.Size:]) {
		return fmt.Errorf("%w: pack索引のチェックサムが一致しません", ErrMirrorCorrupt)
	}
	var prefix [8]byte
	if _, err := file.ReadAt(prefix[:], 0); err != nil {
		return err
	}
	var header, entrySize, objectOffset int64 = fanoutSize, sha1.Size + 4, 4
	version2 := binary.BigEndian.Uint32(prefix[:4]) == 0xff744f63
	if version2 {
		if binary.BigEndian.Uint32(prefix[4:]) != 2 || contentSize < fanoutSize+8 {
			return fmt.Errorf("%w: pack索引の形式を認識できません", ErrMirrorCorrupt)
		}
		header, entrySize, objectOffset = fanoutSize+8, sha1.Size, 0
	}
	var size [4]byte
	if _, err := file.ReadAt(size[:], header-4); err != nil {
		return err
	}
	count := int64(binary.BigEndian.Uint32(size[:]))
	expected := header + count*entrySize
	if version2 {
		expected += count * 8 // CRC32 and 32-bit offset tables.
	}
	extra := contentSize - expected
	if count == 0 || extra < 0 || (!version2 && extra != 0) || extra%8 != 0 || extra/8 > count {
		return fmt.Errorf("%w: pack索引のobject件数と長さが一致しません", ErrMirrorCorrupt)
	}
	reader := bufio.NewReader(contextReader{ctx: ctx, reader: io.NewSectionReader(file, header, count*entrySize)})
	var entry [sha1.Size + 4]byte
	previous := ""
	for range count {
		if _, err := io.ReadFull(reader, entry[:entrySize]); err != nil {
			return err
		}
		id := hex.EncodeToString(entry[objectOffset : objectOffset+sha1.Size])
		if previous >= id {
			return fmt.Errorf("%w: pack索引内のobjectの順序が不正です", ErrMirrorCorrupt)
		}
		objects[id] = true
		previous = id
	}
	return nil
}

func verifyMirrorObjects(ctx context.Context, c Config, repo string, ids []string) error {
	for batch := range slices.Chunk(ids, 512) {
		args := append(c.args(), "--git-dir", repo, "cat-file", "--batch-check=%(objectname) %(objecttype)")
		out, err := process.Run(ctx, c.Git, args, process.Options{
			Dir: c.Root, Timeout: 5 * time.Minute, Input: strings.Join(batch, "\n") + "\n",
			Env: map[string]string{"GIT_TERMINAL_PROMPT": "0", "GIT_CONFIG_NOSYSTEM": "1", "GIT_CONFIG_GLOBAL": "/dev/null"},
		})
		if err != nil {
			return err
		}
		lines := strings.Split(strings.TrimSuffix(out.Out, "\n"), "\n")
		if out.Code != 0 || len(lines) != len(batch) {
			return fmt.Errorf("%w: object確認の応答件数が一致しません", ErrMirrorCorrupt)
		}
		for i, line := range lines {
			id, kind, _ := strings.Cut(line, " ")
			if id != batch[i] || (kind != "commit" && kind != "tree" && kind != "blob" && kind != "tag") {
				return fmt.Errorf("%w: 健全な検査用コピーにobjectがありません", ErrMirrorCorrupt)
			}
		}
	}
	return nil
}

// isGitTemporaryFile reports the files Git creates while writing an object or pack
// (tmp_obj_*, tmp_pack_*, tmp_idx_*); a concurrent writer renames them when done.
func isGitTemporaryFile(name string) bool { return strings.HasPrefix(name, "tmp_") }

func copyMirrorFile(ctx context.Context, src, dst string) error {
	input, err := os.Open(src)
	if err != nil {
		return err
	}
	defer input.Close()
	output, err := os.OpenFile(dst, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0600)
	if errors.Is(err, os.ErrExist) {
		return nil
	}
	if err != nil {
		return err
	}
	_, err = io.Copy(output, contextReader{ctx: ctx, reader: input})
	if closeErr := output.Close(); err == nil {
		err = closeErr
	}
	return err
}

type contextReader struct {
	ctx    context.Context
	reader io.Reader
}

func (r contextReader) Read(p []byte) (int, error) {
	if err := r.ctx.Err(); err != nil {
		return 0, err
	}
	return r.reader.Read(p)
}
