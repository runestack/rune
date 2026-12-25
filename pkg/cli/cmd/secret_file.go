package cmd

import (
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
)

// secretFile is an --out-file for a secret the server shows only once. Open it
// before asking the server for the secret: a path that can't be written has to
// fail while nothing has been issued yet. That matters most for the bootstrap
// token, which the server never issues twice.
type secretFile struct {
	f *os.File
	// What the path led to when this was opened. On macOS /dev/stdout differs
	// from the file behind it, so f.Stat() is no substitute.
	info    fs.FileInfo
	regular bool
	created bool
	saved   bool
}

func openSecretFile(path string) (*secretFile, error) {
	path, err := expandHome(path)
	if err != nil {
		return nil, err
	}
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		return nil, fmt.Errorf("cannot write the token file: %w", err)
	}
	created := true
	f, err := os.OpenFile(path, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o600)
	if errors.Is(err, fs.ErrExist) {
		// Not truncated until there is a token to replace its content with.
		created = false
		f, err = os.OpenFile(path, os.O_WRONLY|os.O_CREATE, 0o600)
	}
	if err != nil {
		return nil, fmt.Errorf("cannot write the token file: %w", err)
	}
	s := &secretFile{f: f, created: created}
	if s.regular, err = s.restrict(); err != nil {
		s.discard()
		return nil, fmt.Errorf("cannot make the token file private: %w", err)
	}
	return s, nil
}

// expandHome expands ~/, which the shell leaves alone in --out-file=~/token. A
// directory really named "~" is dangerous to clean up, so no path makes one.
func expandHome(path string) (string, error) {
	if !strings.HasPrefix(path, "~") {
		return path, nil
	}
	if path != "~" && !strings.HasPrefix(path, "~/") {
		return "", fmt.Errorf("cannot expand %q: use the full path", path)
	}
	home, err := os.UserHomeDir()
	if err != nil {
		return "", err
	}
	return filepath.Join(home, path[1:]), nil
}

// restrict makes a file that already existed as private as a new one. It leaves
// a pipe or a device such as /dev/stdout alone, and reports which it is.
func (s *secretFile) restrict() (regular bool, err error) {
	fi, err := s.f.Stat()
	if err != nil || !fi.Mode().IsRegular() {
		return false, err
	}
	if s.info, err = os.Stat(s.f.Name()); err != nil {
		return false, err
	}
	return true, s.f.Chmod(0o600)
}

// save writes the secret. If that fails, it prints the secret to fallback,
// because there is no other copy.
func (s *secretFile) save(secret string, fallback io.Writer) error {
	err := s.write(secret)
	if err == nil {
		s.saved = true
		return nil
	}
	fmt.Fprintln(fallback, secret)
	return fmt.Errorf("the token was issued but could not be written to %s: %w\nit is printed above: save it now, it can't be shown again", s.f.Name(), err)
}

func (s *secretFile) write(secret string) error {
	// A pipe or a device can't be truncated.
	if s.regular {
		if err := s.f.Truncate(0); err != nil {
			return err
		}
	}
	if _, err := s.f.WriteString(secret); err != nil {
		return err
	}
	// Another run may have removed the file while it was still empty.
	if s.regular {
		if fi, err := os.Stat(s.f.Name()); err != nil {
			return err
		} else if !os.SameFile(fi, s.info) {
			return errors.New("another file has taken its place")
		}
	}
	return s.f.Close()
}

// discard removes the file again if this opened it for nothing. Defer it.
// Another run given the same path may have saved its token there meanwhile, so
// a file that has content or isn't the one created here stays.
func (s *secretFile) discard() {
	if s.saved {
		return
	}
	_ = s.f.Close()
	if !s.created {
		return
	}
	if fi, err := os.Lstat(s.f.Name()); err == nil && os.SameFile(fi, s.info) && fi.Size() == 0 {
		_ = os.Remove(s.f.Name())
	}
}
