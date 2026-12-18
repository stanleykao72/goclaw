//go:build windows

package tools

import (
	"errors"
	"os"
	"syscall"
)

// NonBlocking has no meaning for files opened on Windows.
const NonBlocking = 0

// CheckSingleRegular reports whether the open file is a regular file with one
// name. It looks at the handle, so the path cannot be swapped under it.
func CheckSingleRegular(f *os.File) error {
	info, err := f.Stat()
	if err != nil || !info.Mode().IsRegular() {
		return errors.New("not a regular file")
	}
	var fi syscall.ByHandleFileInformation
	if err := syscall.GetFileInformationByHandle(syscall.Handle(f.Fd()), &fi); err != nil || fi.NumberOfLinks > 1 {
		return errors.New("hardlinked file")
	}
	return nil
}
