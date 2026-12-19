//go:build unix

package source

import (
	"fmt"
	"os"
	"syscall"
)

// fileID gives the file's identity: its device and inode.
func fileID(st os.FileInfo) string {
	if s, ok := st.Sys().(*syscall.Stat_t); ok {
		return fmt.Sprintf("%d-%d", s.Dev, s.Ino)
	}
	return ""
}
