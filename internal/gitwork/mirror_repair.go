package gitwork

import (
	"compress/zlib"
	"context"
	"crypto/sha1"
	"errors"
	"fmt"
	"io"
	"os"
)

// ErrMirrorCorrupt indicates that local objects could not be restored safely.
var ErrMirrorCorrupt = errors.New("制御用リポジトリが破損し、ローカルの作業を復元できません")

// MirrorRecoveryRequired reports objects recoverable from the remote or readable
// local objects, which still need to be repaired in the original mirror.
type MirrorRecoveryRequired struct{ Objects []string }

func (e *MirrorRecoveryRequired) Error() string {
	return "制御用リポジトリの補完が必要です"
}

// IsMirrorTerminal reports errors that must stop workspace opening and recovery.
func IsMirrorTerminal(err error) bool {
	var recovery *MirrorRecoveryRequired
	return errors.Is(err, ErrMirrorCorrupt) || errors.As(err, &recovery)
}

func fetchMirror(ctx context.Context, c Config, repo, mirror string) error {
	check, err := c.Run(ctx, c.Root, "--git-dir", mirror, "fsck", "--full")
	if err != nil {
		return err
	}
	if check.Code != 0 {
		objects, err := inspectMirror(ctx, c, mirror)
		if err != nil {
			return err
		}
		return &MirrorRecoveryRequired{Objects: objects}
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
