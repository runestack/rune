package local

import (
	"errors"
	"fmt"
	"io/fs"
	"os"
	"strconv"

	"golang.org/x/sys/unix"
)

// openFiles is replaced in tests.
var openFiles = "/proc/self/fd"

// openIfRegular opens a file, or returns errNotRegular. Only opening a device can
// already have an effect, and name may be one by now. So this looks at what is
// there first, and then opens that and not the name again.
func (t volumeTree) openIfRegular(name string) (*os.File, error) {
	found, err := t.OpenFile(name, unix.O_PATH, 0)
	if err != nil {
		return nil, err
	}
	defer found.Close()
	if err := checkRegular(found, name); err != nil {
		return nil, err
	}
	f, err := os.OpenFile(openFiles+"/"+strconv.Itoa(int(found.Fd())), os.O_RDONLY|openFile, 0)
	if errors.Is(err, fs.ErrNotExist) {
		// Not wrapped, as the file itself is there: it must not count as deleted.
		return nil, fmt.Errorf("open %s: %s can't be used, is /proc mounted?", name, openFiles)
	}
	if pathErr := (*fs.PathError)(nil); errors.As(err, &pathErr) {
		pathErr.Path = name
	}
	return f, err
}
