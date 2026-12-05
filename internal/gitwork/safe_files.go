package gitwork

import (
	"errors"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
	"unsafe"
)

// OpenChangedFile opens a regular file without following any path component.
// A missing component is reported as os.ErrNotExist for deleted paths.
func (w *Workspace) OpenChangedFile(name string) (*os.File, error) {
	clean := filepath.Clean(name)
	if filepath.IsAbs(name) || clean == ".." || strings.HasPrefix(clean, "../") || clean == "." {
		return nil, errors.New("変更パスが作業ツリー外です")
	}
	const oPath = 0x200000
	// The root itself must be a directory, not a link, and a missing root is
	// not a deleted changed path.
	fd, err := syscall.Open(w.Tree, oPath|syscall.O_DIRECTORY|syscall.O_NOFOLLOW|syscall.O_CLOEXEC, 0)
	if err != nil {
		return nil, errors.New("作業ツリーを開けません")
	}
	defer syscall.Close(fd)
	path, err := syscall.BytePtrFromString(clean)
	if err != nil {
		return nil, err
	}
	// Resolve the complete path in one openat2 call under the pinned root and
	// do not retain a parent descriptor that can be moved outside the tree.
	// With RESOLVE_BENEATH the kernel (fs/namei.c, v6.12) rejects a racing
	// "..": handle_dots() returns -EAGAIN when mount_lock or rename_lock changed
	// during the walk. complete_walk() also checks path_is_under(&nd->path,
	// &nd->root) for every scoped lookup and returns -EXDEV otherwise, so a
	// parent moved outside the tree mid-walk cannot yield a file outside it.
	// A move after the walk keeps the inode that was inside the tree.
	how := struct{ flags, mode, resolve uint64 }{
		flags:   oPath | syscall.O_NOFOLLOW | syscall.O_CLOEXEC,
		resolve: 0x08 | 0x04 | 0x02 | 0x01, // BENEATH, NO_SYMLINKS, NO_MAGICLINKS, NO_XDEV
	}
	const sysOpenat2 = 437
	var beforeFD int
	for attempt := 0; ; attempt++ {
		result, _, errno := syscall.Syscall6(sysOpenat2, uintptr(fd), uintptr(unsafe.Pointer(path)), uintptr(unsafe.Pointer(&how)), unsafe.Sizeof(how), 0, 0)
		if errno == 0 {
			beforeFD = int(result)
			break
		}
		if errno == syscall.EAGAIN && attempt < 2 {
			continue
		}
		if errno == syscall.ENOENT || errno == syscall.ENOTDIR {
			return nil, os.ErrNotExist
		}
		return nil, errno
	}
	before := os.NewFile(uintptr(beforeFD), name)
	defer before.Close()
	info, err := before.Stat()
	if err != nil {
		return nil, err
	}
	if info.IsDir() {
		// A tracked file replaced by a directory is a deleted file; the
		// directory's own files are listed and checked separately.
		return nil, os.ErrNotExist
	}
	if !info.Mode().IsRegular() {
		return nil, errors.New("変更に通常でないファイルがあります")
	}
	// Reopen the pinned inode, not its mutable directory entry. Opening a
	// replacement device even briefly could block or have side effects.
	fileFD, err := syscall.Open("/proc/self/fd/"+strconv.Itoa(beforeFD), syscall.O_RDONLY|syscall.O_NONBLOCK|syscall.O_CLOEXEC, 0)
	if err != nil {
		// A missing procfs is not a deleted worktree path.
		return nil, errors.New("検査したファイルを開けません")
	}
	file := os.NewFile(uintptr(fileFD), name)
	opened, err := file.Stat()
	if err != nil {
		file.Close()
		return nil, err
	}
	if !opened.Mode().IsRegular() || !os.SameFile(info, opened) {
		file.Close()
		return nil, errors.New("変更したファイルが検査中に置き換わりました")
	}
	return file, nil
}
