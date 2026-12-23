//go:build !windows

package local

import "syscall"

const nonBlock = syscall.O_NONBLOCK
