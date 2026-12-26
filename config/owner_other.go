//go:build !unix

package config

import "io/fs"

func checkOwner(path string, fi fs.FileInfo) error { return nil }
