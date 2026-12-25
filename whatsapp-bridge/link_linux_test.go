package main

import (
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strings"
	"sync"
	"syscall"
	"testing"
	"time"

	"golang.org/x/sys/unix"
)

// terminalProgram is a program that runs in a terminal of its own.
type terminalProgram struct {
	*testing.T
	cmd    *exec.Cmd
	screen *os.File
	ended  chan struct{}

	mu   sync.Mutex
	said strings.Builder
}

func openTerminal(t *testing.T) (screen, inside *os.File) {
	t.Helper()
	screen, err := os.OpenFile("/dev/ptmx", os.O_RDWR|syscall.O_NOCTTY, 0)
	if err != nil {
		t.Skip(err)
	}
	if err := unix.IoctlSetPointerInt(int(screen.Fd()), unix.TIOCSPTLCK, 0); err != nil {
		t.Skip(err)
	}
	number, err := unix.IoctlGetInt(int(screen.Fd()), unix.TIOCGPTN)
	if err != nil {
		t.Skip(err)
	}
	if inside, err = os.OpenFile(fmt.Sprintf("/dev/pts/%d", number), os.O_RDWR|syscall.O_NOCTTY, 0); err != nil {
		t.Skip(err)
	}
	if err := unix.IoctlSetWinsize(int(screen.Fd()), unix.TIOCSWINSZ, &unix.Winsize{Col: 80, Row: 24}); err != nil {
		t.Fatal(err)
	}
	return screen, inside
}

// startInTerminal starts the bridge. The only browser it can find is the given script.
func startInTerminal(t *testing.T, browser string, env ...string) *terminalProgram {
	t.Helper()
	return runInTerminal(t, browser, "", env...)
}

func runInTerminal(t *testing.T, browser, command string, env ...string) *terminalProgram {
	t.Helper()
	programs := t.TempDir()
	if err := os.WriteFile(filepath.Join(programs, "xdg-open"), []byte("#!/bin/sh\n"+browser), 0o700); err != nil {
		t.Fatal(err)
	}
	screen, inside := openTerminal(t)
	defer inside.Close()
	cmd := bridgeProgram(t, append([]string{"PATH=" + programs, "TERM=xterm", "DISPLAY=:99", "SSH_CONNECTION=", "SSH_CLIENT=", "SSH_TTY=",
		"WSL_DISTRO_NAME=", "WSL_INTEROP=", "OUT=" + programs}, env...)...)
	if command != "" {
		cmd.Args = append(cmd.Args, command)
	}
	cmd.Stdin, cmd.Stdout, cmd.Stderr = inside, inside, inside
	cmd.SysProcAttr = &syscall.SysProcAttr{Setsid: true, Setctty: true}
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	p := &terminalProgram{T: t, cmd: cmd, screen: screen, ended: make(chan struct{})}
	go func() {
		part := make([]byte, 4096)
		for {
			n, err := screen.Read(part)
			p.mu.Lock()
			p.said.Write(part[:n])
			p.mu.Unlock()
			if err != nil { // the bridge has closed its side
				return
			}
		}
	}()
	go func() {
		cmd.Wait()
		close(p.ended)
	}()
	t.Cleanup(func() {
		cmd.Process.Kill()
		<-p.ended
		screen.Close()
	})
	return p
}

func (p *terminalProgram) output() string {
	p.mu.Lock()
	defer p.mu.Unlock()
	return strings.ReplaceAll(p.said.String(), "\r\n", "\n")
}

func (p *terminalProgram) wait(text string) {
	p.Helper()
	for start := time.Now(); !strings.Contains(p.output(), text); time.Sleep(10 * time.Millisecond) {
		if time.Since(start) > time.Minute {
			p.Fatalf("%q does not come:\n%s", text, p.output())
		}
	}
}

func (p *terminalProgram) press(keys string) {
	p.Helper()
	if _, err := io.WriteString(p.screen, keys); err != nil {
		p.Fatal(err)
	}
}

// leave presses Ctrl+C.
func (p *terminalProgram) leave() {
	p.Helper()
	p.press("\x03")
	select {
	case <-p.ended:
	case <-time.After(10 * time.Second):
		p.Fatalf("still there after Ctrl+C:\n%s", p.output())
	}
	if code := p.cmd.ProcessState.ExitCode(); code != 0 {
		p.Errorf("exit code %d:\n%s", code, p.output())
	}
}

func TestALinkedBridgeInATerminalOpensNoPage(t *testing.T) {
	dir := linkedStore(t)
	p := startInTerminal(t, `echo opened > "$OUT/opened"`, "WHATSAPP_STORE="+dir)
	p.wait("Starting REST API server on")
	p.wait("ERROR") // no network
	p.press("\n\n15550102890\n")
	time.Sleep(300 * time.Millisecond)
	p.leave()
	said := p.output()
	if strings.Contains(said, "saidinchat") || strings.Contains(said, "browser") || !strings.Contains(said, "Starting WhatsApp client...") ||
		!strings.Contains(said, "Sending is on (WHATSAPP_READ_ONLY=1 turns it off)") {
		t.Errorf("said\n%s", said)
	}
	if found, _ := filepath.Glob(filepath.Join(filepath.Dir(dir), "*", "opened")); len(found) != 0 {
		t.Error("a browser was opened")
	}
}

func TestTheFirstStartInATerminalOpensThePage(t *testing.T) {
	out := t.TempDir()
	p := startInTerminal(t, `echo noise; printf %s "$1" > "$SEEN/new"; /bin/mv "$SEEN/new" "$SEEN/address"; /bin/sleep 3; echo done > "$SEEN/done"`, "SEEN="+out)
	p.wait("Leave this terminal open.")
	var address []byte
	waitUntil(t, "the browser", func() bool { address, _ = os.ReadFile(filepath.Join(out, "address")); return len(address) > 0 })
	base, key, _ := strings.Cut(string(address), "/#")
	if !regexp.MustCompile(`^http://127\.0\.0\.1:\d+/#[0-9a-f]{64}$`).Match(address) {
		t.Fatalf("the address is %s", address)
	}
	client := &http.Client{Timeout: 10 * time.Second, Transport: &http.Transport{}}
	get := func(method, address, header, value string) string {
		t.Helper()
		request, err := http.NewRequest(method, address, nil)
		if err != nil {
			t.Fatal(err)
		}
		request.Header.Set(header, value)
		answer, err := client.Do(request)
		if err != nil {
			t.Fatal(err)
		}
		defer answer.Body.Close()
		body, err := io.ReadAll(answer.Body)
		if err != nil || answer.StatusCode != http.StatusOK {
			t.Fatalf("%s: %d, %v, %s", address, answer.StatusCode, err, body)
		}
		return string(body)
	}
	if page := get("GET", base+"/", "Accept", "text/html"); !strings.Contains(page, "nonce=") {
		t.Errorf("the page is %s", page)
	}
	var session struct{ Session string }
	if err := json.Unmarshal([]byte(get("POST", base+"/session", "X-Link-Key", key)), &session); err != nil {
		t.Fatal(err)
	}
	waitUntil(t, "the state", func() bool {
		var state linkState
		if err := json.Unmarshal([]byte(get("GET", base+"/state?seen=1", "X-Link-Session", session.Session)), &state); err != nil {
			t.Fatal(err)
		}
		return state.Step == stepProblem && state.Problem.Retry // there is no network
	})

	var port, store string
	for _, setting := range p.cmd.Env {
		if value, ok := strings.CutPrefix(setting, "WHATSAPP_BRIDGE_PORT="); ok {
			port = value
		} else if value, ok := strings.CutPrefix(setting, "WHATSAPP_STORE="); ok {
			store = value
		}
	}
	token, err := os.ReadFile(filepath.Join(store, "api-token"))
	if err != nil {
		t.Fatal(err)
	}
	status := get("GET", "http://127.0.0.1:"+port+"/api/status", "Authorization", "Bearer "+string(token))
	if strings.TrimSpace(status) != `{"connected":false,"logged_in":false}` {
		t.Errorf("the API says %s", status)
	}

	start := time.Now()
	p.leave()
	if took := time.Since(start); took > 3*time.Second {
		t.Errorf("Ctrl+C took %v", took)
	}
	if said := p.output(); strings.Contains(said, "noise") || strings.Contains(said, key) || strings.Contains(said, "INFO") ||
		!strings.HasPrefix(said, "\nsaidinchat\n\nSending is on (WHATSAPP_READ_ONLY=1 turns it off)\n\nYour browser opens to link WhatsApp.") {
		t.Errorf("said %q", said)
	}
	waitUntil(t, "the browser to live on after Ctrl+C", func() bool { _, err := os.Stat(filepath.Join(out, "done")); return err == nil })
}

func TestTheTerminalTakesOverFromTheBrowser(t *testing.T) {
	const question = "Your phone number with the country code, or just Enter for a QR code: "
	for name, c := range map[string]struct {
		browser string
		env     []string
		enter   bool
	}{
		"the browser fails":      {browser: "exit 3"},
		"Enter":                  {browser: "exit 0", enter: true},
		"asked for the terminal": {browser: `echo opened`, env: []string{"WHATSAPP_LINK=terminal"}},
		"a server":               {browser: `echo opened`, env: []string{"DISPLAY=", "WAYLAND_DISPLAY="}},
	} {
		t.Run(name, func(t *testing.T) {
			p := startInTerminal(t, c.browser, c.env...)
			if c.enter {
				p.wait("press Enter and link here instead")
				p.press("\n")
			}
			p.wait(question)
			p.press("030 1234\n")
			p.wait("leave out the 0 at the front")
			p.press("+1 555 010 2890\n")
			p.wait("There is no connection to WhatsApp. Check your internet connection. Press Enter to try again.")
			p.press("\n")
			time.Sleep(200 * time.Millisecond)
			p.leave()
			if said := p.output(); strings.Contains(said, "opened") || strings.Contains(strings.Join(strings.Split(said, "\n")[8:], "\n"), "INFO") {
				t.Errorf("said %q", said)
			}
		})
	}
}

// The bridge must not read what is typed once linking is over: in the background, the system
// would halt it.
func TestReadingEndsWithTheLinking(t *testing.T) {
	screen, inside := openTerminal(t)
	defer screen.Close()
	defer inside.Close()
	done := make(chan struct{})
	lines := typedLines(inside, done, nil)
	for _, line := range []string{"first", "second"} {
		io.WriteString(screen, line+"\n")
		if got := <-lines; strings.TrimSpace(got) != line {
			t.Errorf("read %q, want %q", got, line)
		}
	}
	close(done)
	select {
	case line, open := <-lines:
		if open {
			t.Errorf("read %q", line)
		}
	case <-time.After(5 * time.Second):
		t.Error("still waits for somebody to type")
	}
	io.WriteString(screen, "x")
	if columns, rows := windowSize(inside); columns != 80 || rows != 24 {
		t.Errorf("the window is %d by %d", columns, rows)
	}
}

// Ctrl+D ends the command wherever it is, and nothing has changed.
func TestCtrlDEndsTheCommandForChats(t *testing.T) {
	store := storeForTheCommand(t)
	store.Close()
	dir := "WHATSAPP_STORE=" + storeDir()
	for name, before := range map[string][]string{
		"at the list":          {"keep it as it is: "},
		"at the last question": {"keep it as it is: ", "1\n", "Press Enter to share it", "\n", "Type yes to go on: "},
		"while the page waits": {"choose here instead.\n"},
		"in place of the page": {"choose here instead.\n", "\n", "keep it as it is: "},
	} {
		t.Run(name, func(t *testing.T) {
			browser, more := "exit 0", []string{dir}
			if before[0] == "keep it as it is: " {
				browser, more = "exit 1", append(more, "DISPLAY=", "WAYLAND_DISPLAY=")
			}
			p := runInTerminal(t, browser, "chats", more...)
			for i, text := range before {
				if i%2 == 0 {
					p.wait(text)
				} else {
					p.press(text)
				}
			}
			p.press("\x04")
			select {
			case <-p.ended:
			case <-time.After(20 * time.Second):
				t.Fatalf("still runs:\n%s", p.output())
			}
			if said := p.output(); !strings.HasSuffix(said, "Nothing has changed.\n") {
				t.Errorf("said\n%s", said)
			}
		})
	}
	store, err := NewMessageStore()
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()
	if n := countRows(t, store, "SELECT COUNT(*) FROM messages"); store.sharingMode() != shareAll || n == 0 {
		t.Errorf("mode %s, %d messages", store.sharingMode(), n)
	}
}

func TestTheCommandForChatsInATerminal(t *testing.T) {
	store := storeForTheCommand(t)
	store.Close()
	dir := "WHATSAPP_STORE=" + storeDir()

	// On a computer without a browser.
	p := runInTerminal(t, "exit 1", "chats", dir, "DISPLAY=", "WAYLAND_DISPLAY=")
	p.wait("keep it as it is: ")
	if said := p.output(); !strings.HasPrefix(said, "Which chats can your agent read?") {
		t.Errorf("said\n%s", said)
	}
	p.press("1\n")
	p.wait("Press Enter to share it")
	p.press("\n")
	p.wait("Type yes to go on: ")
	p.press("yes\n")
	<-p.ended
	if code := p.cmd.ProcessState.ExitCode(); code != 0 || !strings.HasSuffix(p.output(), "\nYour agent can read 1 chat.\n") {
		t.Errorf("exit code %d:\n%s", code, p.output())
	}

	// With one, and Ctrl+C instead of a choice.
	p = runInTerminal(t, "exit 0", "chats", dir)
	p.wait("choose here instead.\n")
	time.Sleep(200 * time.Millisecond)
	if said := p.output(); said != "Your browser opens with your chats. If it doesn't, press Enter and choose here instead.\n" {
		t.Errorf("said\n%s", said)
	}
	p.press("\n")
	p.wait("Picked: ")
	p.press("\x03")
	<-p.ended
	if code := p.cmd.ProcessState.ExitCode(); code != 130 || !strings.HasSuffix(p.output(), "Nothing has changed.\n") {
		t.Errorf("exit code %d:\n%s", code, p.output())
	}
}
