package providers

import (
	"os"
	"syscall"
)

func agyReviewRegularFile(info os.FileInfo) bool {
	stat, ok := info.Sys().(*syscall.Stat_t)
	return ok && stat.Nlink == 1 && info.Mode().IsRegular()
}

func openAgyReviewToken(root *os.Root) (*os.File, error) {
	return root.OpenFile(agyTokenName, os.O_RDONLY|syscall.O_NOFOLLOW|syscall.O_NONBLOCK, 0)
}
