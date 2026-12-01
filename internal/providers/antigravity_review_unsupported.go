//go:build !linux || !amd64

package providers

import "os"

func agyReviewRegularFile(os.FileInfo) bool { return false }

func openAgyReviewToken(*os.Root) (*os.File, error) { return nil, os.ErrInvalid }
