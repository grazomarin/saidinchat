//go:build !windows

package main

import (
	"errors"
	"os"
	"os/exec"
	"syscall"
	"time"

	"golang.org/x/sys/unix"
)

// apart gives a program a session of its own, so that Ctrl+C in the bridge does not end it.
func apart(cmd *exec.Cmd) {
	cmd.SysProcAttr = &syscall.SysProcAttr{Setsid: true}
}

// lockedElsewhere takes the lock on file for as long as it is open, unless another program has it.
// A file system without locks does not keep the bridge from running.
func lockedElsewhere(file *os.File) bool {
	return errors.Is(unix.Flock(int(file.Fd()), unix.LOCK_EX|unix.LOCK_NB), unix.EWOULDBLOCK)
}

// inUse reports whether a file could not be moved because a program has it open. That is no
// obstacle here.
func inUse(error) bool { return false }

// nobodyListens reports whether a call failed because no program has the port.
func nobodyListens(err error) bool {
	return errors.Is(err, unix.ECONNREFUSED)
}

// windowSize returns 0, 0 if it is not known.
func windowSize(file *os.File) (columns, rows int) {
	size, err := unix.IoctlGetWinsize(int(file.Fd()), unix.TIOCGWINSZ)
	if err != nil {
		return 0, 0
	}
	return int(size.Col), int(size.Row)
}

// movesCursor reports whether a terminal obeys the codes that move the cursor.
func movesCursor(*os.File) bool {
	kind := os.Getenv("TERM")
	return kind != "" && kind != "dumb"
}

// inputWaits returns once something was typed, or false when done is closed. Reading right
// away could never be stopped, and a program that reads in the background, after Ctrl+Z and
// bg, is halted by the system.
func inputWaits(file *os.File, done <-chan struct{}) bool {
	fd := int(file.Fd())
	for {
		select {
		case <-done:
			return false
		default:
		}
		if front, err := unix.IoctlGetInt(fd, unix.TIOCGPGRP); err == nil && front != unix.Getpgrp() {
			time.Sleep(200 * time.Millisecond)
			continue
		}
		var ready unix.FdSet
		ready.Zero()
		ready.Set(fd)
		pause := unix.NsecToTimeval(int64(200 * time.Millisecond))
		n, err := unix.Select(fd+1, &ready, nil, nil, &pause)
		if n > 0 || err != nil && !errors.Is(err, unix.EINTR) {
			return true // a read says what is wrong
		}
	}
}
