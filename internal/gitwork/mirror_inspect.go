package gitwork

import (
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strings"
)

var missingMirrorObject = regexp.MustCompile(`(?m)(?:^missing (?:blob|tree|commit|tag) |invalid sha1 pointer )([0-9a-f]{40})\b`)

// inspectMirror builds an independent object database. The original remains read-only.
func inspectMirror(ctx context.Context, c Config, mirror string) (objects []string, resultErr error) {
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
		return nil, fmt.Errorf("取得したリポジトリの検査に失敗しました: %w", ErrMirrorCorrupt)
	}

	missing := map[string]bool{}
	before, err := c.Run(ctx, c.Root, "--git-dir", mirror, "fsck", "--full")
	if err != nil {
		return nil, err
	}
	for _, m := range missingMirrorObject.FindAllStringSubmatch(before.Out+"\n"+before.Err, -1) {
		missing[m[1]] = true
	}
	source := filepath.Join(mirror, "objects")
	dirs, err := os.ReadDir(source)
	if err != nil {
		return nil, err
	}
	for _, d := range dirs {
		if d.Name() == "pack" && d.IsDir() {
			entries, e := os.ReadDir(filepath.Join(source, "pack"))
			if e != nil {
				return nil, e
			}
			for _, entry := range entries {
				if !entry.Type().IsRegular() {
					return nil, ErrMirrorCorrupt
				}
				if err = copyMirrorFile(ctx, filepath.Join(source, "pack", entry.Name()), filepath.Join(temp, "objects", "pack", entry.Name())); err != nil {
					return nil, err
				}
			}
		} else if d.IsDir() && len(d.Name()) == 2 {
			entries, e := os.ReadDir(filepath.Join(source, d.Name()))
			if e != nil {
				return nil, e
			}
			for _, entry := range entries {
				id := d.Name() + entry.Name()
				if !sha.MatchString(id) || !entry.Type().IsRegular() {
					return nil, ErrMirrorCorrupt
				}
				path := filepath.Join(source, d.Name(), entry.Name())
				valid, e := validLooseObject(ctx, path, id)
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
					return nil, err
				}
			}
		}
	}
	refs, err := c.checked(ctx, c.Root, "--git-dir", mirror, "for-each-ref", "--format=%(refname) %(objectname)")
	if err != nil {
		if ctx.Err() != nil {
			return nil, ctx.Err()
		}
		return nil, fmt.Errorf("%w: 参照を確認できません", ErrMirrorCorrupt)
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
		return nil, fmt.Errorf("%w: objectを復元できません", ErrMirrorCorrupt)
	}
	result := make([]string, 0, len(missing))
	for id := range missing {
		out, e := c.Run(ctx, c.Root, "--git-dir", temp, "cat-file", "-e", id)
		if e != nil {
			return nil, e
		}
		if out.Code != 0 {
			return nil, fmt.Errorf("%w: objectを復元できません", ErrMirrorCorrupt)
		}
		result = append(result, id)
	}
	if len(result) == 0 {
		return nil, fmt.Errorf("%w: 破損箇所を特定できません", ErrMirrorCorrupt)
	}
	sort.Strings(result)
	return result, nil
}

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
