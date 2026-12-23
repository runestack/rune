//go:build windows

package local

// No volume driver runs on Windows; this keeps the package building.
const nonBlock = 0
