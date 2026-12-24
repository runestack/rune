//go:build !linux

package local

// Servers run on Linux; elsewhere runed is only for development.
func flush(string) error { return nil }
