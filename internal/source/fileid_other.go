//go:build !unix

package source

import "os"

// fileID gives the file's identity, where the system has one to give.
func fileID(os.FileInfo) string { return "" }
