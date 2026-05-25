//go:build !linux

package api

import (
	"os"
	"syscall"
)

// On non-Linux we still need this symbol so the package compiles, but
// the API server only runs on the JetKVM (linux/arm) at runtime.
func usrSignal() os.Signal { return syscall.SIGTERM }
