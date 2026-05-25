//go:build linux

package api

import (
	"os"
	"syscall"
)

func usrSignal() os.Signal { return syscall.SIGUSR1 }
