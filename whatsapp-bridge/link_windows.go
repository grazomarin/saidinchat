package main

import (
	"errors"
	"os"
	"os/exec"
	"syscall"

	"golang.org/x/sys/windows"
)

// apart gives a program a group of its own, so that Ctrl+C in the bridge does not end it.
func apart(cmd *exec.Cmd) {
	cmd.SysProcAttr = &syscall.SysProcAttr{CreationFlags: windows.CREATE_NEW_PROCESS_GROUP | windows.DETACHED_PROCESS}
}

// lockedElsewhere takes the lock on file for as long as it is open, unless another program has it.
// A file system without locks does not keep the bridge from running.
func lockedElsewhere(file *os.File) bool {
	const now = windows.LOCKFILE_EXCLUSIVE_LOCK | windows.LOCKFILE_FAIL_IMMEDIATELY
	err := windows.LockFileEx(windows.Handle(file.Fd()), now, 0, 1, 0, &windows.Overlapped{})
	return errors.Is(err, windows.ERROR_LOCK_VIOLATION)
}

// inUse reports whether a file could not be moved because a program has it open.
func inUse(err error) bool {
	return errors.Is(err, windows.ERROR_SHARING_VIOLATION) || errors.Is(err, windows.ERROR_ACCESS_DENIED)
}

// nobodyListens reports whether a call failed because no program has the port. Windows has a number
// of its own for that, which syscall.ECONNREFUSED does not match.
func nobodyListens(err error) bool {
	return errors.Is(err, windows.WSAECONNREFUSED)
}

// windowSize returns 0, 0 if it is not known.
func windowSize(file *os.File) (columns, rows int) {
	var screen windows.ConsoleScreenBufferInfo
	if err := windows.GetConsoleScreenBufferInfo(windows.Handle(file.Fd()), &screen); err != nil {
		return 0, 0
	}
	return int(screen.Window.Right-screen.Window.Left) + 1, int(screen.Window.Bottom-screen.Window.Top) + 1
}

// movesCursor has the console obey the codes that move the cursor, if it can.
func movesCursor(file *os.File) bool {
	var mode uint32
	console := windows.Handle(file.Fd())
	if err := windows.GetConsoleMode(console, &mode); err != nil {
		return false
	}
	return windows.SetConsoleMode(console, mode|windows.ENABLE_VIRTUAL_TERMINAL_PROCESSING) == nil
}

// inputWaits leaves the waiting to the read.
func inputWaits(_ *os.File, done <-chan struct{}) bool {
	select {
	case <-done:
		return false
	default:
		return true
	}
}
