//go:build !unix

package config

import (
	"io/fs"
	"os"
)

func checkOwner(path string, fi fs.FileInfo) error { return nil }

func openNoBlock(path string) (*os.File, error) { return os.Open(path) }
