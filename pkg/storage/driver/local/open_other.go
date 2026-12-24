//go:build !linux

package local

import "os"

// openIfRegular opens a file, or returns errNotRegular. Without Linux's O_PATH, it
// can only look at what it has opened. Containers don't run here directly.
func (t volumeTree) openIfRegular(name string) (*os.File, error) {
	f, err := t.OpenFile(name, os.O_RDONLY|openFile, 0)
	if err != nil {
		return nil, err
	}
	if err := checkRegular(f, name); err != nil {
		_ = f.Close()
		return nil, err
	}
	return f, nil
}
