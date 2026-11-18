package xvfb

import "syscall"

// detachAttr puts the child in its own session so it survives us
// (Xvfb/x11vnc are shared daemons across runs, not per-run children).
func detachAttr() *syscall.SysProcAttr {
	return &syscall.SysProcAttr{Setsid: true}
}
