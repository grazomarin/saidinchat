package main

import (
	"fmt"
	"strconv"
	"sync"
	"time"

	waLog "go.mau.fi/whatsmeow/util/log"
)

// console is the terminal. While it shows how to link an account, routine lines stay away,
// and one line at the bottom may be updated in place.
type console struct {
	mu     sync.Mutex
	quiet  bool
	cursor bool      // whether a line can be written over
	line   string    // the one at the bottom, "" for none
	shown  time.Time // when it was last printed, without a cursor
}

var terminal console

const clearLine = "\r\x1b[K"

// say prints a routine line.
func say(format string, args ...any) {
	terminal.mu.Lock()
	defer terminal.mu.Unlock()
	if !terminal.quiet {
		fmt.Printf(format, args...)
	}
}

func (c *console) start(cursor bool) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.quiet, c.cursor = true, cursor
}

// finish leaves the line at the bottom where it is and lets the routine lines come back.
func (c *console) finish() {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.line != "" && c.cursor {
		fmt.Println()
	}
	c.quiet, c.line = false, ""
}

func (c *console) print(format string, args ...any) {
	c.above(func() { fmt.Printf(format, args...) })
}

// above has write print whole lines above the one at the bottom.
func (c *console) above(write func()) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.line == "" || !c.cursor {
		write()
		return
	}
	fmt.Print(clearLine)
	write()
	fmt.Print(clearLine + c.line)
}

// progress updates the line at the bottom, or prints it every ten seconds.
func (c *console) progress(line string) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if !c.quiet || line == c.line {
		return
	}
	if c.cursor {
		fmt.Print(clearLine + line)
	} else if time.Since(c.shown) >= 10*time.Second {
		fmt.Println(line)
		c.shown = time.Now()
	} else {
		return
	}
	c.line = line
}

// consoleLogger keeps the library's lines from tearing apart what console shows.
type consoleLogger struct{ waLog.Logger }

func (l consoleLogger) Errorf(msg string, args ...any) {
	terminal.above(func() { l.Logger.Errorf(msg, args...) })
}

func (l consoleLogger) Warnf(msg string, args ...any) {
	terminal.above(func() { l.Logger.Warnf(msg, args...) })
}

func (l consoleLogger) Infof(msg string, args ...any) {
	terminal.mu.Lock()
	defer terminal.mu.Unlock()
	if !terminal.quiet {
		l.Logger.Infof(msg, args...)
	}
}

func (l consoleLogger) Sub(module string) waLog.Logger { return consoleLogger{l.Logger.Sub(module)} }

// counted writes a number the way people read it: 1 chat, 1,284 messages.
func counted(n int, thing string) string {
	digits := strconv.Itoa(n)
	for i := len(digits) - 3; i > 0; i -= 3 {
		digits = digits[:i] + "," + digits[i:]
	}
	if n != 1 {
		thing += "s"
	}
	return digits + " " + thing
}
