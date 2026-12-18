//go:build !windows

package tools

import (
	"errors"
	"os"
	"syscall"
)

// NonBlocking keeps opening a path that turned into a FIFO from waiting forever.
const NonBlocking = syscall.O_NONBLOCK

// CheckSingleRegular reports whether the open file is a regular file with one
// name. It looks at the handle, so the path cannot be swapped under it.
func CheckSingleRegular(f *os.File) error {
	info, err := f.Stat()
	if err != nil || !info.Mode().IsRegular() {
		return errors.New("not a regular file")
	}
	if st, ok := info.Sys().(*syscall.Stat_t); !ok || st.Nlink > 1 {
		return errors.New("hardlinked file")
	}
	return nil
}
