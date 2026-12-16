package cmd

import (
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path/filepath"
)

// secretFile is an --out-file for a secret the server shows only once. Open it
// before asking the server for the secret: a path that can't be written has to
// fail while nothing has been issued yet. That matters most for the bootstrap
// token, which the server never issues twice.
type secretFile struct {
	f       *os.File
	created bool
	saved   bool
}

func openSecretFile(path string) (*secretFile, error) {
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
	return &secretFile{f: f, created: created}, nil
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
	fi, err := s.f.Stat()
	if err != nil {
		return err
	}
	// A pipe or /dev/stdout can't be truncated.
	if fi.Mode().IsRegular() {
		if err := s.f.Truncate(0); err != nil {
			return err
		}
	}
	if _, err := s.f.WriteString(secret); err != nil {
		return err
	}
	return s.f.Close()
}

// discard removes the file again if this opened it for nothing. Defer it.
func (s *secretFile) discard() {
	if s.saved {
		return
	}
	_ = s.f.Close()
	if s.created {
		_ = os.Remove(s.f.Name())
	}
}
