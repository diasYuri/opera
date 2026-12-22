//go:build !windows

package contextfiles

import (
	"os"
	"syscall"
)

const auditOpenFlags = os.O_RDONLY | syscall.O_NONBLOCK
