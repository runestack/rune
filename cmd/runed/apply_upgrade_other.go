//go:build !linux

package main

import (
	"fmt"
	"io"
)

func runApplyUpgrade(_ []string, stderr io.Writer) int {
	return linuxOnly("apply-upgrade", stderr)
}

func runInstallUpgrader(_ []string, stderr io.Writer) int {
	return linuxOnly("runed install-upgrader", stderr)
}

func linuxOnly(name string, stderr io.Writer) int {
	fmt.Fprintf(stderr, "%s: only works on linux with systemd\n", name)
	return 1
}
