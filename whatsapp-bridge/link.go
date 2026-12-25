package main

import (
	"bufio"
	"bytes"
	"context"
	cryptorand "crypto/rand"
	"crypto/subtle"
	"embed"
	"encoding/binary"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
	"net"
	"net/http"
	"net/netip"
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"regexp"
	"runtime"
	"slices"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"
	"unicode"

	"google.golang.org/protobuf/proto"
	"rsc.io/qr"

	"go.mau.fi/whatsmeow"
	waStore "go.mau.fi/whatsmeow/store"
	"go.mau.fi/whatsmeow/store/sqlstore"
	"go.mau.fi/whatsmeow/types"
	"go.mau.fi/whatsmeow/types/events"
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
	over   bool      // the bridge ends, and nothing is updated any more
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
	c.quiet, c.cursor, c.over = true, cursor, false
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

// last leaves the line at the bottom where it is, and prints what the bridge ends with.
func (c *console) last(line string) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.line != "" && c.cursor {
		fmt.Println()
	}
	c.line, c.over = "", true
	fmt.Print(line)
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
	if !c.quiet || c.over || line == c.line {
		return
	}
	if c.cursor {
		fmt.Print(clearLine + line)
	} else if line != "" && time.Since(c.shown) >= 10*time.Second {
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

// The steps of linking, in the words of the page.
const (
	stepStarting = "starting"
	stepScan     = "scan"
	stepPhone    = "phone"
	stepExpired  = "expired" // the codes ran out
	stepOther    = "other"   // refused, because the store holds the messages of another account
	stepLinking  = "linking" // the phone has agreed, and WhatsApp has yet to connect
	stepChoose   = "choose"  // linked, and somebody chooses the chats that the agent gets
	stepLinked   = "linked"
	stepChosen   = "chosen" // the command for choosing chats is done
	stepProblem  = "problem"
)

// linkState is what the page and the terminal show. The page gets it as JSON, without the
// fields that say nothing yet.
type linkState struct {
	Version   int            `json:"v"`
	Step      string         `json:"step"`
	QR        []string       `json:"qr,omitempty"`
	Code      string         `json:"code,omitempty"`
	ReadOnly  bool           `json:"read_only"`
	Again     *linkAgain     `json:"again,omitempty"`
	Account   *linkAccount   `json:"account,omitempty"`
	Messages  *int           `json:"messages,omitempty"`
	ChatCount *int           `json:"chat_count,omitempty"`
	Chats     []linkChat     `json:"chats,omitempty"`
	Agent     string         `json:"agent,omitempty"`
	Commands  *agentCommands `json:"commands,omitempty"`
	CanUnlink bool           `json:"can_unlink"`
	ByNumber  bool           `json:"by_number"`          // linking with a phone number, whatever the step
	Picks     int            `json:"picks,omitempty"`    // the version of the list to choose from, 0 while there is none
	CanKeep   bool           `json:"can_keep,omitempty"` // the choice from before can stay
	Shared    *int           `json:"shared,omitempty"`   // how many chats the agent gets, nil for all
	Idle      bool           `json:"idle,omitempty"`     // no bridge runs, which could ask the phone for messages
	Left      bool           `json:"left,omitempty"`     // see MessageStore.share
	Added     bool           `json:"added,omitempty"`    // chats came to those that were shared before
	Settled   bool           `json:"settled"`            // no more of the history has come for a minute
	Over      bool           `json:"over,omitempty"`     // the page's server ends, and the bridge goes on
	Store     string         `json:"store,omitempty"`
	Problem   *linkProblem   `json:"problem,omitempty"`
}

// linkAgain is about the messages from an earlier link.
type linkAgain struct {
	Messages int    `json:"messages"`
	Ending   string `json:"ending,omitempty"`
}

type linkAccount struct {
	Name   string `json:"name,omitempty"`
	Ending string `json:"ending,omitempty"`
}

type linkChat struct {
	ID       int    `json:"id"`
	Name     string `json:"name"`
	Messages int    `json:"messages"`
	Voice    int    `json:"voice"`
}

type linkProblem struct {
	Text  string `json:"text"`
	Retry bool   `json:"retry"`
}

// linkBoard holds the state, wakes whoever waits for the next one, and knows whether
// somebody looks at the page.
type linkBoard struct {
	mu       sync.Mutex
	state    linkState
	changed  chan struct{} // closed with the next change
	released chan struct{} // closed when the page's server ends

	asking, seeing      int // requests that wait right now, and those from a visible page
	lastAsked, lastSeen time.Time
	delivered           int // the newest version that a page has
}

func newLinkBoard() *linkBoard {
	return &linkBoard{state: linkState{Version: 1, Step: stepStarting}, changed: make(chan struct{}), released: make(chan struct{}), lastAsked: time.Now()}
}

// change edits the state. edit must put new values in place of slices and pointers,
// because others still read the old ones.
func (b *linkBoard) change(edit func(*linkState)) {
	b.mu.Lock()
	defer b.mu.Unlock()
	next := b.state
	edit(&next)
	if reflect.DeepEqual(next, b.state) {
		return
	}
	next.Version++
	b.state = next
	close(b.changed)
	b.changed = make(chan struct{})
}

// step goes to a step and drops what belonged to the one before.
func (b *linkBoard) step(name string, edit func(*linkState)) {
	b.change(func(s *linkState) {
		s.Step, s.QR, s.Code, s.Account, s.Problem, s.ByNumber, s.Settled = name, nil, "", nil, nil, false, false
		s.Picks, s.CanKeep, s.Shared = 0, false, nil
		if edit != nil {
			edit(s)
		}
	})
}

func (b *linkBoard) now() linkState {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.state
}

// next returns the state and a channel that is closed when there is a newer one.
func (b *linkBoard) next() (linkState, <-chan struct{}) {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.state, b.changed
}

// pollTime is how long a request for the state waits for news.
const pollTime = 20 * time.Second

// wait returns the state once it is not the one with this version any more.
func (b *linkBoard) wait(ctx context.Context, version int, seen bool) linkState {
	b.mu.Lock()
	defer b.mu.Unlock()
	b.asking++
	if seen {
		b.seeing++
	}
	defer func() {
		b.asking--
		b.lastAsked = time.Now()
		if seen {
			b.seeing--
			b.lastSeen = b.lastAsked
		}
	}()
	late := time.NewTimer(pollTime)
	defer late.Stop()
	for b.state.Version == version {
		changed := b.changed
		b.mu.Unlock()
		waiting := true
		select {
		case <-changed:
		case <-late.C:
			waiting = false
		case <-ctx.Done():
			waiting = false
		case <-b.released:
			waiting = false
		}
		b.mu.Lock()
		if !waiting {
			break
		}
	}
	return b.state
}

// release has the requests that wait answered now, with the last state.
func (b *linkBoard) release() {
	b.mu.Lock()
	defer b.mu.Unlock()
	select {
	case <-b.released:
	default:
		close(b.released)
	}
}

// watched reports whether somebody has looked at the page in the last 30 seconds.
func (b *linkBoard) watched() bool {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.seeing > 0 || !b.lastSeen.IsZero() && time.Since(b.lastSeen) < 30*time.Second
}

// unasked is how long no page has asked for the state.
func (b *linkBoard) unasked() time.Duration {
	b.mu.Lock()
	defer b.mu.Unlock()
	if b.asking > 0 {
		return 0
	}
	return time.Since(b.lastAsked)
}

func (b *linkBoard) deliver(version int) {
	b.mu.Lock()
	defer b.mu.Unlock()
	b.delivered = max(b.delivered, version)
}

func (b *linkBoard) upToDate() bool {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.delivered >= b.state.Version
}

// linkOrder is something the person asks for, on the page or in the terminal.
type linkOrder struct {
	do     string
	number string
	all    bool  // chats
	ids    []int // of chats, in the list
	reply  chan error
}

// errNotNow answers an order that is unknown or impossible at the moment.
var errNotNow = errors.New("not possible right now")

// advice is an error in words that help the person at the page or the terminal.
type advice string

func (a advice) Error() string { return string(a) }

//go:embed page/index.html page/*.woff2
var pageFiles embed.FS

// linkPage serves the page on a port of its own. It never has the token of the API: whoever
// takes over the page can link and unlink, and choose chats, but read no messages.
type linkPage struct {
	board   *linkBoard
	do      func(context.Context, linkOrder) error
	chats   func() pickList
	address string // with the port

	mu             sync.Mutex
	keys, sessions map[string]bool
}

func newLinkPage(address string, board *linkBoard, do func(context.Context, linkOrder) error, chats func() pickList) *linkPage {
	return &linkPage{board: board, do: do, chats: chats, address: address, keys: map[string]bool{}, sessions: map[string]bool{}}
}

func randomHex(bytes int) string {
	random := make([]byte, bytes)
	cryptorand.Read(random) // it ends the program rather than fail
	return hex.EncodeToString(random)
}

// newAddress is good for one page. The key is behind the #, which a browser sends nowhere.
func (p *linkPage) newAddress() string {
	key := randomHex(32)
	p.mu.Lock()
	defer p.mu.Unlock()
	p.keys[key] = true
	return "http://" + p.address + "/#" + key
}

// known compares in constant time. There are never more than a few.
func known(secrets map[string]bool, given string) (match string) {
	for secret := range secrets {
		if subtle.ConstantTimeCompare([]byte(secret), []byte(given)) == 1 {
			match = secret
		}
	}
	return match
}

func (p *linkPage) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Cache-Control", "no-store")
	w.Header().Set("Referrer-Policy", "no-referrer")
	w.Header().Set("X-Content-Type-Options", "nosniff")
	if !p.fromThePage(r) {
		http.Error(w, "Only the page that the bridge opened may use this address", http.StatusForbidden)
		return
	}
	r.Body = http.MaxBytesReader(w, r.Body, 256<<10) // some people have thousands of chats
	handle, method := p.file, http.MethodGet
	switch r.URL.Path {
	case "/":
		handle = p.index
	case "/session":
		handle, method = p.exchange, http.MethodPost
	case "/state":
		handle = p.withSession(p.state)
	case "/chats":
		handle = p.withSession(func(w http.ResponseWriter, _ *http.Request) { answerJSON(w, http.StatusOK, p.chats()) })
	case "/do":
		handle, method = p.withSession(p.order), http.MethodPost
	}
	if r.Method != method {
		http.Error(w, "Method not allowed", http.StatusMethodNotAllowed)
		return
	}
	handle(w, r)
}

// fromThePage keeps out other pages, which can send requests to any port of this computer
// or give their own name its address.
func (p *linkPage) fromThePage(r *http.Request) bool {
	if r.Host != p.address {
		return false
	}
	for _, origin := range r.Header["Origin"] {
		if origin != "http://"+p.address {
			return false
		}
	}
	for _, site := range r.Header["Sec-Fetch-Site"] {
		if site != "same-origin" && site != "none" {
			return false
		}
	}
	return true
}

func (p *linkPage) withSession(next http.HandlerFunc) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		p.mu.Lock()
		session := known(p.sessions, r.Header.Get("X-Link-Session"))
		p.mu.Unlock()
		if session == "" {
			http.Error(w, "This page is not signed in any more", http.StatusForbidden)
			return
		}
		next(w, r)
	}
}

func (p *linkPage) index(w http.ResponseWriter, _ *http.Request) {
	html, err := pageFiles.ReadFile("page/index.html")
	if err != nil {
		http.Error(w, err.Error(), http.StatusInternalServerError)
		return
	}
	nonce := randomHex(16)
	w.Header().Set("Content-Security-Policy", fmt.Sprintf("default-src 'none'; script-src 'nonce-%s'; style-src 'nonce-%s'; font-src 'self'; img-src data:; "+
		"connect-src 'self'; frame-ancestors 'none'; base-uri 'none'; form-action 'none'", nonce, nonce))
	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	html = bytes.Replace(html, []byte("__STEP__"), []byte(p.board.now().Step), 1)
	w.Write(bytes.ReplaceAll(html, []byte("__NONCE__"), []byte(nonce)))
}

var fontName = regexp.MustCompile(`^/([\w-]+\.woff2)$`)

func (p *linkPage) file(w http.ResponseWriter, r *http.Request) {
	if name := fontName.FindStringSubmatch(r.URL.Path); name != nil {
		if font, err := pageFiles.ReadFile("page/" + name[1]); err == nil {
			w.Header().Set("Cache-Control", "private, max-age=86400")
			w.Header().Set("Content-Type", "font/woff2")
			w.Write(font)
			return
		}
	}
	http.NotFound(w, r)
}

func (p *linkPage) exchange(w http.ResponseWriter, r *http.Request) {
	if fromAnotherUser(r.RemoteAddr, p.address) {
		http.Error(w, "This page belongs to another user of this computer", http.StatusForbidden)
		return
	}
	p.mu.Lock()
	key, session := known(p.keys, r.Header.Get("X-Link-Key")), ""
	if key != "" {
		session = randomHex(32)
		delete(p.keys, key)
		p.sessions[session] = true
	}
	p.mu.Unlock()
	if session == "" {
		http.Error(w, "This address was used before", http.StatusForbidden)
		return
	}
	answerJSON(w, http.StatusOK, map[string]string{"session": session})
}

// fromAnotherUser reports whether another user of this computer made a connection. Every user
// can see the arguments of the program that opens the browser, and the key is in them. Only
// Linux says whose a connection is. For root there are no secrets anyway, and the browser of
// Windows reaches a bridge in WSL as root.
func fromAnotherUser(client, server string) bool {
	from, err := netip.ParseAddrPort(client)
	to, err2 := netip.ParseAddrPort(server)
	if err != nil || err2 != nil {
		return false
	}
	for _, table := range []string{"/proc/net/tcp", "/proc/net/tcp6"} {
		lines, _ := os.ReadFile(table)
		if user, found := userOfConnection(string(lines), from, to); found {
			return user != 0 && user != os.Getuid()
		}
	}
	return false
}

func userOfConnection(table string, from, to netip.AddrPort) (user int, found bool) {
	number := func(address netip.AddrPort, wide bool) string {
		bytes := address.Addr().Unmap().AsSlice()
		if wide {
			mapped := address.Addr().As16()
			bytes = mapped[:]
		}
		written := ""
		for ; len(bytes) > 0; bytes = bytes[4:] {
			written += fmt.Sprintf("%08X", binary.NativeEndian.Uint32(bytes))
		}
		return fmt.Sprintf("%s:%04X", written, address.Port())
	}
	for _, wide := range []bool{false, true} {
		client, server := number(from, wide), number(to, wide)
		for line := range strings.Lines(table) {
			if part := strings.Fields(line); len(part) > 7 && part[1] == client && part[2] == server {
				user, err := strconv.Atoi(part[7])
				return user, err == nil
			}
		}
	}
	return 0, false
}

func (p *linkPage) state(w http.ResponseWriter, r *http.Request) {
	version, _ := strconv.Atoi(r.FormValue("after"))
	state := p.board.wait(r.Context(), version, r.FormValue("seen") == "1")
	if r.Context().Err() == nil && answerJSON(w, http.StatusOK, state) == nil {
		p.board.deliver(state.Version)
	}
}

func (p *linkPage) order(w http.ResponseWriter, r *http.Request) {
	var asked struct {
		Do, Number string
		All        bool
		Chats      []int
	}
	var tooLarge *http.MaxBytesError
	if err := json.NewDecoder(r.Body).Decode(&asked); errors.As(err, &tooLarge) {
		answerJSON(w, http.StatusRequestEntityTooLarge, map[string]string{"error": "Too long"})
		return
	} else if err != nil {
		answerJSON(w, http.StatusBadRequest, map[string]string{"error": "Invalid request format"})
		return
	}
	err := p.do(r.Context(), linkOrder{do: asked.Do, number: asked.Number, all: asked.All, ids: asked.Chats})
	var help advice
	switch {
	case err == nil:
		answerJSON(w, http.StatusOK, struct{}{})
	case errors.As(err, &help):
		answerJSON(w, http.StatusBadRequest, map[string]string{"error": err.Error()})
	default:
		answerJSON(w, http.StatusConflict, map[string]string{"error": "That is not possible right now"})
	}
}

func answerJSON(w http.ResponseWriter, code int, value any) error {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(code)
	return plainJSON(w).Encode(value)
}

// plainJSON leaves <, > and & as they are.
func plainJSON(w interface{ Write([]byte) (int, error) }) *json.Encoder {
	encoder := json.NewEncoder(w)
	encoder.SetEscapeHTML(false)
	return encoder
}

// qrRows returns one string for each row of modules, in which 1 is dark, without the light
// frame around the code.
func qrRows(text string) ([]string, error) {
	code, err := qr.Encode(text, qr.L)
	if err != nil {
		return nil, err
	}
	rows := make([]string, code.Size)
	for y := range rows {
		row := make([]byte, code.Size)
		for x := range row {
			row[x] = '0'
			if code.Black(x, y) {
				row[x] = '1'
			}
		}
		rows[y] = string(row)
	}
	return rows, nil
}

// cleanNumber returns the digits of a phone number with the country code. A number copied
// from a contact can have invisible characters around it, and many people write +44 (0)20.
func cleanNumber(typed string) (string, error) {
	number := strings.Map(func(r rune) rune {
		if unicode.IsSpace(r) || unicode.IsControl(r) || unicode.In(r, unicode.Cf, unicode.Pd) || r == '.' {
			return -1
		}
		return r
	}, typed)
	plus := strings.HasPrefix(number, "+")
	number = strings.TrimPrefix(number, "+")
	if !plus && strings.HasPrefix(number, "00") {
		plus, number = true, number[2:]
	}
	if plus {
		number = strings.Replace(number, "(0)", "", 1)
	}
	number = strings.NewReplacer("(", "", ")", "", "[", "", "]", "").Replace(number)
	switch {
	case number == "":
		return "", advice("Type your phone number with the country code, for example +1 555 010 2890.")
	case strings.Trim(number, "0123456789") != "":
		return "", advice("A phone number has only digits, for example +1 555 010 2890.")
	case number[0] == '0':
		return "", advice("Start with the country code and leave out the 0 at the front. For a number in Germany, 030 1234 5678 becomes +49 30 1234 5678.")
	case len(number) < 8 || len(number) > 15:
		return "", advice(fmt.Sprintf("With the country code, a phone number has 8 to 15 digits. This one has %d digits.", len(number)))
	}
	return number, nil
}

// The phone lists a new device by this name for as long as it is linked. For the icon there are
// only those of browsers and WhatsApp's own apps, so it stays the plain one.
func init() { waStore.DeviceProps.Os = proto.String("saidinchat") }

// deviceName is what the phone shows for this computer while it asks for the code. WhatsApp
// accepts only the names of real browsers and systems.
func deviceName(goos string) string {
	switch goos {
	case "darwin":
		return "Chrome (macOS)"
	case "windows":
		return "Chrome (Windows)"
	}
	return "Chrome (Linux)"
}

// agentCommands connect an agent to the MCP server.
type agentCommands struct {
	Claude string `json:"claude"`
	Codex  string `json:"codex"`
	Other  string `json:"other"`           // the entry for a configuration file
	Shell  string `json:"shell,omitempty"` // if not every terminal understands the first two
}

// agentSettings are names and values of environment variables.
type agentSettings [][2]string

// serverFolder finds the MCP server beside the folder of the bridge, "" if it is not there.
func serverFolder(bridges ...string) string {
	for _, bridge := range bridges {
		server, err := filepath.Abs(filepath.Join(bridge, "..", "whatsapp-mcp-server"))
		if err != nil {
			continue
		}
		if _, err := os.Stat(filepath.Join(server, "main.py")); err == nil {
			return server
		}
	}
	return ""
}

// settingsForAgent are those of the bridge that the MCP server needs, too. It looks for the
// store in the folder of the bridge, so any other place has to be named.
func settingsForAgent(server string, port int) (settings agentSettings) {
	if readOnly() {
		settings = append(settings, [2]string{"WHATSAPP_READ_ONLY", "1"})
	}
	if store, err := filepath.Abs(storeDir()); err == nil {
		usual, _ := os.Stat(filepath.Join(server, "..", "whatsapp-bridge", "store"))
		ours, _ := os.Stat(store)
		if os.Getenv("WHATSAPP_STORE") != "" || usual == nil || ours == nil || !os.SameFile(usual, ours) {
			settings = append(settings, [2]string{"WHATSAPP_STORE", store})
		}
	}
	if os.Getenv("WHATSAPP_BRIDGE_PORT") != "" {
		settings = append(settings, [2]string{"WHATSAPP_BRIDGE_PORT", strconv.Itoa(port)})
	}
	return settings
}

// commandsFor writes them for sh and zsh, or on Windows for PowerShell 7.
func commandsFor(goos, server, uv string, settings agentSettings) agentCommands {
	enter := "cd "
	if goos == "windows" && strings.ContainsAny(server, "[]") {
		enter += "-LiteralPath " // otherwise a pattern
	}
	enter += shellQuote(goos, server) + "\nuv sync\n"
	env, values := "", map[string]string{}
	for _, setting := range settings {
		env += " --env " + shellQuote(goos, setting[0]+"="+setting[1])
		values[setting[0]] = setting[1]
	}
	run := env + ` -- uv --directory "$PWD" run main.py`

	var entry bytes.Buffer
	encoder := plainJSON(&entry)
	encoder.SetIndent("", "  ")
	encoder.Encode(struct {
		Command string            `json:"command"`
		Args    []string          `json:"args"`
		Env     map[string]string `json:"env,omitempty"`
	}{uv, []string{"--directory", server, "run", "main.py"}, values})
	shell := ""
	if goos == "windows" {
		shell = "PowerShell"
	}
	return agentCommands{
		Shell:  shell,
		Claude: enter + "claude mcp add -s user whatsapp" + run,
		Codex:  enter + "codex mcp add whatsapp" + run,
		Other:  `"whatsapp": ` + strings.TrimSpace(entry.String()),
	}
}

var (
	plainForShell      = regexp.MustCompile(`^[\w@%+=:,./-]+$`)
	plainForPowerShell = regexp.MustCompile(`^[\w+=:./\\-]+$`)
)

func shellQuote(goos, text string) string {
	if goos == "windows" {
		if plainForPowerShell.MatchString(text) {
			return text
		}
		// It takes the curly ones for quotes, too.
		return "'" + regexp.MustCompile(`['\x{2018}-\x{201B}]`).ReplaceAllString(text, "$0$0") + "'"
	}
	if plainForShell.MatchString(text) {
		return text
	}
	return "'" + strings.ReplaceAll(text, "'", `'\''`) + "'"
}

// browserCommand returns what opens an address in the browser, nil if linking should
// happen in the terminal. A service manager gives the bridge no terminal.
func browserCommand(goos string, getenv func(string) string, find func(string) (string, error), terminal bool) []string {
	if !terminal || strings.EqualFold(strings.TrimSpace(getenv("WHATSAPP_LINK")), "terminal") ||
		getenv("SSH_CONNECTION")+getenv("SSH_CLIENT")+getenv("SSH_TTY") != "" {
		return nil
	}
	command := []string{"xdg-open"}
	switch {
	case goos == "darwin":
		command = []string{"open"}
	case goos == "windows":
		command = []string{"rundll32", "url.dll,FileProtocolHandler"}
	case getenv("WSL_DISTRO_NAME")+getenv("WSL_INTEROP") != "":
		command = []string{"wslview"} // the browser is on the Windows side
	case getenv("DISPLAY")+getenv("WAYLAND_DISPLAY") == "":
		return nil
	}
	if _, err := find(command[0]); err != nil {
		return nil
	}
	return command
}

// browserPause is how long a browser gets to say that it cannot start.
var browserPause = 2 * time.Second

// openBrowser returns an error if the browser fails right away. The program that opens it may
// run as long as the browser does.
func openBrowser(command []string, address string) error {
	cmd := exec.Command(command[0], append(command[1:len(command):len(command)], address)...)
	apart(cmd)
	if err := cmd.Start(); err != nil {
		return err
	}
	ended := make(chan error, 1)
	go func() { ended <- cmd.Wait() }()
	select {
	case err := <-ended:
		return err
	case <-time.After(browserPause):
		return nil
	}
}

const (
	retryPause = 10 * time.Second // before linking is tried again by itself
	codePause  = time.Minute      // for WhatsApp to send the first code
	showPause  = time.Minute      // for the page to end once nobody asks any more
	showLimit  = 2 * time.Hour    // for the page to end in any case
)

// startOver is not an exit code. It ends waitForEnd so that another account can be linked.
const startOver = -1

// attempt is one try to link, with a device, a client and a context of its own. What an
// earlier attempt still says can therefore not touch the login of a later one.
type attempt struct {
	client *whatsmeow.Client
	ctx    context.Context // the client works with it for as long as it runs
	cancel context.CancelFunc
	qr     <-chan whatsmeow.QRChannelItem

	reached   chan error    // how connecting went
	phoneCode chan any      // the code to type on the phone, or an error
	paired    chan any      // *events.PairSuccess or *events.PairError
	decided   chan struct{} // closed once one of them is noted
	refused   chan string   // why WhatsApp turned the connection down
	connected chan struct{}
	offline   chan struct{}
	endings   chan ending

	codes             atomic.Int32 // how many WhatsApp has sent
	lost              atomic.Bool  // the connection broke
	linked, loggedOut atomic.Bool
	login             atomic.Pointer[types.JID]
	silent            atomic.Bool

	mu       sync.Mutex
	over     bool   // may not finish a pairing any more
	pairing  bool   // is finishing one
	stranger string // the account that was refused

	// Only for try, which runs the attempt.
	given     int       // how many codes came out of qr
	until     time.Time // when the last of them runs out
	askedCode bool
	late      <-chan time.Time
}

// newLinkAttempt makes a client that listens and has yet to connect. owner is the account
// that the stored messages belong to, "" for anyone.
func newLinkAttempt(store *MessageStore, session *sqlstore.Container, logger waLog.Logger, owner string) (*attempt, error) {
	a := &attempt{reached: make(chan error, 1), phoneCode: make(chan any, 1), paired: make(chan any, 1), decided: make(chan struct{}), refused: make(chan string, 1),
		connected: make(chan struct{}, 1), offline: make(chan struct{}, 1), endings: make(chan ending, 4)}
	logger = attemptLogger{logger, &a.silent}
	a.client = newClient(session.NewDevice(), logger)
	a.client.PrePairCallback = func(jid types.JID, _, _ string) bool { return a.admit(jid, owner) }
	a.ctx, a.cancel = context.WithCancel(context.Background())
	listen(a.client, a.hear, store, session, logger, a.connected, a.endings) // first, so that it knows before qr does
	keepTrying(a.client, a.offline)
	qr, err := a.client.GetQRChannel(a.ctx)
	a.qr = qr
	return a, err
}

// admit is asked before anything of a new login is stored.
func (a *attempt) admit(jid types.JID, owner string) bool {
	a.mu.Lock()
	defer a.mu.Unlock()
	if a.over {
		return false
	}
	if owner != "" && owner != jid.User {
		a.stranger = jid.User
		a.silent.Store(true) // whatsmeow would call it a failure in its own words
		return false
	}
	a.pairing = true
	return true
}

func (a *attempt) isPairing() bool {
	a.mu.Lock()
	defer a.mu.Unlock()
	return a.pairing
}

// hear puts what linking has to know before the bridge's own handler, or after it.
func (a *attempt) hear(handle whatsmeow.EventHandlerWithSuccessStatus) uint32 {
	decide := sync.OnceFunc(func() { close(a.decided) })
	return a.client.AddEventHandlerWithSuccessStatus(func(evt any) bool {
		switch evt := evt.(type) {
		case *events.QR:
			a.codes.Store(int32(len(evt.Codes)))
		case *events.Disconnected:
			a.lost.Store(true)
		case *events.PairError:
			a.mu.Lock()
			a.pairing = false
			a.mu.Unlock()
			decide()
			tell(a.paired, any(evt))
		case *events.LoggedOut:
			a.loggedOut.Store(true)
			if !a.isLinked() {
				tell(a.refused, evt.Reason.String())
				return true
			}
		case *events.ConnectFailure:
			if !a.isLinked() {
				tell(a.refused, strings.TrimSpace(evt.Reason.String()+" "+evt.Message))
				return true
			}
		}
		stored := handle(evt)
		if evt, ok := evt.(*events.PairSuccess); ok {
			a.login.Store(&evt.ID)
			a.linked.Store(true)
			decide()
			tell(a.paired, any(evt))
		}
		return stored
	})
}

// isLinked waits for a phone that is just agreeing. whatsmeow connects with the new login at
// once, and WhatsApp may end that before the login is noted here.
func (a *attempt) isLinked() bool {
	if !a.linked.Load() && a.isPairing() {
		select {
		case <-a.decided:
		case <-time.After(5 * time.Second):
		}
	}
	return a.linked.Load()
}

// end gives the attempt up. It returns false if a phone has just agreed: then it is too
// late, and paired says how that went.
func (a *attempt) end() bool {
	a.mu.Lock()
	if a.pairing {
		a.mu.Unlock()
		return false
	}
	a.over = true
	a.mu.Unlock()
	a.close()
	return true
}

func (a *attempt) close() {
	if a.client == nil {
		return // there was none
	}
	if a.linked.Load() {
		// The handlers go last: without them, whatsmeow confirms messages that nobody has stored.
		cut := time.AfterFunc(time.Second, a.cancel) // Disconnect would wait for a connection attempt
		a.client.Disconnect()
		cut.Stop()
		a.client.RemoveEventHandlers()
		a.silent.Store(true)
		a.cancel()
		return
	}
	a.silent.Store(true)
	a.client.RemoveEventHandlers() // waits for the ones that run
	a.cancel()
	a.client.Disconnect()
}

// codesRanOut tells a last code that has run its time from a broken connection. The library
// says the same for both. WhatsApp hangs up at about that time, too.
func (a *attempt) codesRanOut() bool {
	return !a.lost.Load() || a.given > 0 && a.given >= int(a.codes.Load()) && time.Until(a.until) < 5*time.Second
}

// attemptLogger falls silent with its attempt.
type attemptLogger struct {
	waLog.Logger
	silent *atomic.Bool
}

func (l attemptLogger) Errorf(msg string, args ...any) {
	if !l.silent.Load() {
		l.Logger.Errorf(msg, args...)
	}
}

func (l attemptLogger) Warnf(msg string, args ...any) {
	if !l.silent.Load() {
		l.Logger.Warnf(msg, args...)
	}
}

func (l attemptLogger) Infof(msg string, args ...any) {
	if !l.silent.Load() {
		l.Logger.Infof(msg, args...)
	}
}

func (l attemptLogger) Sub(module string) waLog.Logger {
	return attemptLogger{l.Logger.Sub(module), l.silent}
}

// currentAPI answers for the client that is linked. A request that has begun ends with the
// client it began with.
type currentAPI struct{ handler atomic.Pointer[http.Handler] }

func (api *currentAPI) use(handler http.Handler) { api.handler.Store(&handler) }

func (api *currentAPI) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	(*api.handler.Load()).ServeHTTP(w, r)
}

// linker links an account, on the page or in the terminal, and then runs the bridge.
type linker struct {
	logger  waLog.Logger
	token   string
	api     *currentAPI
	stop    chan os.Signal
	trouble chan ending // what ends the bridge and does not come from WhatsApp

	board     *linkBoard
	choose    atomic.Pointer[chooser] // of the store that is linked
	orders    chan linkOrder
	over      chan struct{} // closed when the bridge ends
	shown     chan struct{} // closed when the terminal goes back to the usual
	closePage func()        // nil without a page

	store   *MessageStore
	session *sqlstore.Container
	before  storeBefore
	account linkAccount
	wrong   bool   // what is in the store came with an account that was unlinked
	note    string // stays on the page until the next link

	// These three talk to WhatsApp.
	connect   func(context.Context, *whatsmeow.Client) error
	pairPhone func(ctx context.Context, client *whatsmeow.Client, number string) (code string, err error)
	logout    func(context.Context, *whatsmeow.Client) error
}

// storeBefore is what was in the store before a link.
type storeBefore struct {
	messages int
	owner    string // "" if there are no messages, or if it is not known
	names    map[string]bool
}

func newLinker(logger waLog.Logger, token string, api *currentAPI, stop chan os.Signal, trouble chan ending, store *MessageStore, session *sqlstore.Container) (*linker, error) {
	l := &linker{logger: logger, token: token, api: api, stop: stop, trouble: trouble,
		board: newLinkBoard(), orders: make(chan linkOrder), over: make(chan struct{}), shown: make(chan struct{}), store: store, session: session,
		connect: func(ctx context.Context, client *whatsmeow.Client) error { return client.ConnectContext(ctx) },
		pairPhone: func(ctx context.Context, client *whatsmeow.Client, number string) (string, error) {
			return client.PairPhone(ctx, number, true, whatsmeow.PairClientChrome, deviceName(runtime.GOOS))
		},
		logout: func(ctx context.Context, client *whatsmeow.Client) error { return client.Logout(ctx) },
	}
	l.unlinkedAPI()
	return l, l.look()
}

// unlinkedAPI has the API say that nothing is connected. An attempt is no use to it: its
// client says that it is connected while it waits for a phone.
func (l *linker) unlinkedAPI() {
	l.api.use(restHandler(newClient(l.session.NewDevice(), l.logger), l.store, l.token))
}

// run returns the exit code. atOnce is for a page that waits for the first code.
func (l *linker) run(atOnce bool) int {
	defer close(l.over)
	for {
		a, code := l.link(atOnce)
		if a != nil {
			code = l.stay(a)
		}
		if code == startOver {
			l.unlink(a)
			atOnce = true
			continue
		}
		l.lastWords(code)
		if a != nil {
			a.close()
		}
		if l.store != nil {
			l.store.Close()
		}
		if l.session != nil {
			l.session.Close()
		}
		return code
	}
}

// lastWords gives the page three seconds to hear why the bridge ends.
func (l *linker) lastWords(code int) {
	if l.closePage == nil {
		return
	}
	for start := time.Now(); code != 0 && !l.board.upToDate() && l.board.unasked() < pollTime && time.Since(start) < 3*time.Second; {
		time.Sleep(20 * time.Millisecond)
	}
	l.closePage()
}

// do hands an order to whatever runs at the moment.
func (l *linker) do(ctx context.Context, order linkOrder) error {
	order.reply = make(chan error, 1)
	select {
	case l.orders <- order:
		return <-order.reply
	case <-ctx.Done():
	case <-l.over:
	}
	return errNotNow
}

func (l *linker) picks() pickList {
	if choose := l.choose.Load(); choose != nil {
		return choose.picks()
	}
	return pickList{Chats: []pick{}}
}

// look notes what is in the store before the next link.
func (l *linker) look() error {
	messages, err := l.store.Count()
	if err != nil {
		return err
	}
	owner, err := l.store.Owner()
	if err != nil {
		return err
	}
	folder, err := filepath.Abs(storeDir())
	if err != nil {
		return err
	}
	entries, err := os.ReadDir(folder)
	if err != nil {
		return err
	}
	// Before somebody can link: if that is cut short, nobody has chosen what to share.
	if err := l.store.decideLater(); err != nil {
		return err
	}
	l.before = storeBefore{messages: messages, names: map[string]bool{}}
	for _, entry := range entries {
		l.before.names[entry.Name()] = true
	}
	var again *linkAgain
	if messages > 0 {
		if owner == "" {
			if owner, err = author(l.store, l.session); err != nil {
				return err
			}
		}
		l.before.owner = owner
		again = &linkAgain{Messages: messages, Ending: lastDigits(owner)}
	}
	l.board.change(func(s *linkState) {
		s.ReadOnly, s.Store, s.Again, s.Commands = readOnly(), folder, again, commandsHere()
	})
	return nil
}

// author finds the owner of a store that an earlier version has logged out, by who wrote the
// messages that the account itself sent. It returns "" if that is not clear.
func author(store *MessageStore, session *sqlstore.Container) (number string, err error) {
	rows, err := store.db.Query("SELECT DISTINCT sender FROM messages WHERE is_from_me = 1")
	if err != nil {
		return "", err
	}
	defer rows.Close()
	for rows.Next() {
		var sender string
		if err := rows.Scan(&sender); err != nil {
			return "", err
		}
		// Most are hidden ids, which whatsmeow keeps together with the number.
		phone, err := session.LIDMap.GetPNForLID(context.Background(), types.NewJID(sender, types.HiddenUserServer))
		if err != nil {
			return "", err
		}
		if phone.IsEmpty() {
			phone = types.NewJID(sender, types.DefaultUserServer)
			if hidden, err := session.LIDMap.GetLIDForPN(context.Background(), phone); err != nil || hidden.IsEmpty() {
				return "", err
			}
		}
		if number != "" && number != phone.User {
			return "", nil
		}
		number = phone.User
	}
	return number, rows.Err()
}

func lastDigits(number string) string { return number[max(0, len(number)-4):] }

// commandsHere returns nil if the MCP server is not where it usually is.
func commandsHere() *agentCommands {
	bridges := []string{"."}
	if program, err := os.Executable(); err == nil {
		if real, err := filepath.EvalSymlinks(program); err == nil {
			program = real
		}
		bridges = []string{filepath.Dir(program), "."}
	}
	server := serverFolder(bridges...)
	port, err := restPort()
	if server == "" || err != nil {
		return nil
	}
	uv, err := exec.LookPath("uv") // the full path, because apps with a window may not find it by name
	if err != nil {
		uv = "uv"
	}
	commands := commandsFor(runtime.GOOS, server, uv, settingsForAgent(server, port))
	return &commands
}

// openStore opens what unlink has closed, once that is out of the way.
func (l *linker) openStore() error {
	if l.wrong {
		folder, err := putAside(l.before.names)
		if err != nil {
			return fmt.Errorf("The messages of the other account could not be moved out of the store folder, so nothing new was linked: %w", err)
		}
		l.wrong = false
		if l.closePage != nil { // without a page the terminal shows the note
			terminal.print("What came with the other account is now in %s\n", folder)
		}
		l.note = strings.TrimSpace("What came with the other account is now in " + folder + ". " + l.note)
	}
	if l.store != nil && l.session != nil {
		return nil
	}
	var err error
	if l.store == nil {
		if l.store, err = NewMessageStore(); err != nil {
			return fmt.Errorf("The store cannot be opened: %w", err)
		}
	}
	if l.session, err = openSession(newLogger("Database")); err != nil {
		l.session = nil
		return fmt.Errorf("The store cannot be opened: %w", err)
	}
	l.unlinkedAPI()
	return l.look()
}

// putAside moves the databases and the folders of chats into a new folder beside the store, or
// in it if there is no place beside it, such as with a disk of its own.
// The token stays, because the API goes on, and so does everything that was there before.
func putAside(before map[string]bool) (string, error) {
	store, err := filepath.Abs(storeDir())
	if err == nil {
		store, err = filepath.EvalSymlinks(store)
	}
	if err != nil {
		return "", err
	}
	folder, err := moveOut(store, filepath.Dir(store), before)
	if err != nil && folder == "" {
		folder, err = moveOut(store, store, before)
	}
	return folder, err
}

// moveOut returns no folder if nothing was moved.
func moveOut(store, parent string, before map[string]bool) (string, error) {
	entries, err := os.ReadDir(store)
	if err != nil {
		return "", err
	}
	name := filepath.Join(parent, "store-other-account-"+time.Now().Format("20060102-150405"))
	folder := name
	for i := 2; ; i++ {
		if err = os.Mkdir(folder, 0o700); !errors.Is(err, os.ErrExist) {
			break
		}
		folder = fmt.Sprintf("%s-%d", name, i)
	}
	if err != nil {
		return "", err
	}
	defer os.Remove(folder) // only works if nothing was moved
	var databases, chats []string
	for _, entry := range entries {
		switch name := entry.Name(); {
		case databaseFile.MatchString(name):
			databases = append(databases, name)
		case entry.IsDir() && strings.Contains(name, "@") && !before[name]:
			chats = append(chats, name)
		}
	}
	for i, name := range append(databases, chats...) {
		if err := moveFile(filepath.Join(store, name), filepath.Join(folder, name)); err != nil && i == 0 {
			return "", err
		} else if err != nil {
			return folder, err
		}
	}
	return folder, nil
}

// moveFile waits while somebody else has the file open, which only Windows minds: the library may
// still finish something in the database, or a virus scanner looks at it.
func moveFile(from, to string) error {
	for start := time.Now(); ; time.Sleep(50 * time.Millisecond) {
		if err := os.Rename(from, to); !inUse(err) || time.Since(start) > 5*time.Second {
			return err
		}
	}
}

var databaseFile = regexp.MustCompile(`^(messages|whatsapp)\.db(-wal|-shm|-journal)?$`)

// unlink takes back a link with the wrong account.
func (l *linker) unlink(a *attempt) {
	l.unlinkedAPI()
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()
	answered := make(chan error, 1)
	go func() { answered <- l.logout(ctx, a.client) }()
	var err error
	select {
	case err = <-answered:
	case signal := <-l.stop:
		tell(l.stop, signal) // for link, once the messages are out of the way
		cancel()
		err = <-answered
	}
	a.close()
	if err != nil && !a.loggedOut.Load() {
		l.logger.Warnf("WhatsApp did not confirm the logout: %v", err)
		l.note = "WhatsApp did not confirm that this computer was logged out. On your phone, open Linked devices and remove it there."
	}
	if err := forgetSession(l.session, *a.login.Load()); err != nil {
		l.logger.Errorf("Failed to delete the login: %v", err)
	}
	l.store.finish()
	l.store.Close()
	l.session.Close()
	l.store, l.session, l.wrong = nil, nil, true
}

// try is the part of linking until a phone agrees.
type try struct {
	*linker
	a       *attempt // nil while none runs
	number  string   // "" for a QR code
	phone   bool     // somebody types a code, although WhatsApp may have refused the number
	renewed bool     // codes were renewed without being asked for
	again   <-chan time.Time
	warned  string
}

// link returns the attempt that ended in a login, or in something that waitForEnd has to deal
// with. Without one it returns the exit code.
func (l *linker) link(atOnce bool) (*attempt, int) {
	t := &try{linker: l}
	if atOnce {
		t.begin(false)
	}
	for {
		a := t.a
		if a == nil {
			a = &attempt{} // which never says anything
		}
		select {
		case item, open := <-a.qr:
			t.hear(item, open)
		case err := <-a.reached:
			if err != nil {
				t.unreachable(err)
			}
		case <-a.late:
			t.unreachable(errors.New("no code for a minute"))
		case answer := <-a.phoneCode:
			t.showPhoneCode(answer)
		case reason := <-a.refused:
			t.problem(fmt.Sprintf("WhatsApp refused the connection (%s). Wait a while before you try again.", reason), false)
		case evt := <-a.paired:
			switch evt := evt.(type) {
			case *events.PairSuccess:
				if err := forgetOthers(l.session, evt.ID); err != nil {
					l.logger.Warnf("Failed to delete old logins: %v", err)
				}
				l.account = linkAccount{Name: printable(readable(evt.BusinessName)), Ending: lastDigits(evt.ID.User)}
				l.note = ""
				l.show(stepLinking, func(s *linkState) { s.Account = &linkAccount{Name: l.account.Name, Ending: l.account.Ending} })
				return a, 0
			case *events.PairError:
				if err := forgetSession(l.session, evt.ID); err != nil { // it may be stored in part
					l.logger.Warnf("Failed to delete the login that did not work: %v", err)
				}
				t.notPaired(evt.Error)
			}
		case end := <-a.endings:
			tell(a.endings, end)
			return a, 0
		case end := <-l.trouble:
			a.close()
			l.show(stepProblem, func(s *linkState) { s.Problem = &linkProblem{Text: end.reason} })
			l.logger.Errorf("%s", end.reason)
			return nil, end.code
		case <-t.again:
			if t.again = time.After(retryPause); l.board.watched() {
				t.begin(true)
			}
		case order := <-l.orders:
			order.reply <- t.obey(order)
		case <-l.stop:
			terminal.last("Disconnecting...\n")
			a.close()
			return nil, 0
		}
	}
}

// show goes to a step and keeps the note there.
func (l *linker) show(step string, edit func(*linkState)) {
	l.board.step(step, func(s *linkState) {
		if l.note != "" {
			s.Problem = &linkProblem{Text: l.note}
		}
		if edit != nil {
			edit(s)
		}
	})
}

// show keeps the page where the number is typed, whatever happens to it.
func (t *try) show(step string, edit func(*linkState)) {
	t.linker.show(step, func(s *linkState) {
		s.ByNumber = t.phone
		if edit != nil {
			edit(s)
		}
	})
}

// forgetOthers leaves only the login that has just been made. The start takes the first one.
func forgetOthers(container *sqlstore.Container, login types.JID) error {
	devices, err := container.GetAllDevices(context.Background())
	for _, device := range devices {
		if device.ID.String() != login.String() {
			err = errors.Join(err, device.Delete(context.Background()))
		}
	}
	return err
}

// give ends the running attempt, if there is one. It returns false if a phone has agreed at
// the last moment: then the attempt goes on, and paired says how that ends.
func (t *try) give() bool {
	if t.a != nil && !t.a.end() {
		return false
	}
	t.a = nil
	return true
}

// begin starts a new attempt; the one before must have ended. quietly leaves the problem on
// the page until there is a code.
func (t *try) begin(quietly bool) {
	t.again = nil
	if !quietly && t.number != "" {
		t.show(stepPhone, nil)
	} else if !quietly {
		t.show(stepStarting, nil)
	}
	if err := t.openStore(); err != nil {
		t.problem(err.Error(), false)
		return
	}
	a, err := newLinkAttempt(t.store, t.session, t.logger, t.before.owner)
	if err != nil {
		a.close()
		t.problem(fmt.Sprintf("Linking failed: %v", err), false)
		return
	}
	a.late = time.After(codePause)
	t.a = a
	go func() { a.reached <- t.connect(a.ctx, a.client) }()
}

// problem ends the attempt. Only a lost connection is worth another try without being asked.
func (t *try) problem(text string, again bool) {
	if !t.give() {
		return
	}
	t.show(stepProblem, func(s *linkState) { s.Problem = &linkProblem{Text: text, Retry: true} })
	t.again = nil
	if again {
		t.again = time.After(retryPause)
	}
}

const noConnection = "There is no connection to WhatsApp. Check your internet connection."

func (t *try) unreachable(err error) {
	if t.warned != err.Error() { // not every ten seconds
		t.warned = err.Error()
		t.logger.Warnf("No connection to WhatsApp: %v", err)
	}
	t.problem(noConnection, true)
}

func (t *try) hear(item whatsmeow.QRChannelItem, open bool) {
	a := t.a
	if a.isPairing() || len(a.refused)+len(a.endings)+len(a.paired) > 0 { // what happened comes another way
		if !open {
			a.qr = nil
		}
		return
	}
	if !open {
		item.Event = whatsmeow.QRChannelErrUnexpectedEvent.Event
	}
	switch item.Event {
	case whatsmeow.QRChannelEventCode:
		a.given++
		a.until, a.late = time.Now().Add(item.Timeout), nil
		t.showCode(item.Code)
	case whatsmeow.QRChannelScannedWithoutMultidevice.Event:
		t.board.change(func(s *linkState) {
			s.Problem = &linkProblem{Text: "Your phone cannot link devices yet. Update WhatsApp on the phone and scan again."}
		})
	case whatsmeow.QRChannelTimeout.Event:
		if !a.codesRanOut() {
			t.unreachable(errors.New("the connection broke"))
		} else if !t.give() {
			return
		} else if t.board.watched() && !t.renewed {
			t.renewed = true
			t.begin(false)
		} else {
			t.show(stepExpired, nil)
		}
	case whatsmeow.QRChannelEventPasskeyRequest, whatsmeow.QRChannelEventPasskeyResponse:
		t.problem("WhatsApp asks for the passkey of this account, and the bridge cannot answer that. "+
			"It may help to remove the passkey in WhatsApp on your phone, link the bridge, and add the passkey again.", false)
	case whatsmeow.QRChannelEventError:
		t.notPaired(item.Error)
	case whatsmeow.QRChannelErrUnexpectedEvent.Event, whatsmeow.QRChannelSuccess.Event, whatsmeow.QRChannelClientOutdated.Event:
		t.problem("WhatsApp stopped the linking without a reason.", false)
	default:
		t.problem(fmt.Sprintf("Linking stopped with %q, which this version of the bridge does not know.", printable(item.Event)), false)
	}
}

func (t *try) showCode(code string) {
	a := t.a
	if t.number != "" {
		if !a.askedCode { // the first code says that the connection is ready
			a.askedCode = true
			number := t.number
			go func() {
				code, err := t.pairPhone(a.ctx, a.client, number)
				if err != nil {
					a.phoneCode <- err
				} else {
					a.phoneCode <- code
				}
			}()
		}
		return
	}
	rows, err := qrRows(code)
	if err != nil {
		t.problem(fmt.Sprintf("Linking failed: %v", err), false)
		return
	}
	if t.board.now().Step == stepScan {
		t.board.change(func(s *linkState) { s.QR = rows })
	} else {
		t.show(stepScan, func(s *linkState) { s.QR = rows })
	}
}

func (t *try) showPhoneCode(answer any) {
	var refusal *whatsmeow.IQError
	switch answer := answer.(type) {
	case string:
		t.show(stepPhone, func(s *linkState) { s.Code = answer })
	case error:
		if !errors.As(answer, &refusal) || refusal.Code >= 500 {
			t.unreachable(errors.New("no answer to the phone number"))
			return
		}
		t.number = "" // trying again with the same one would not help
		text := "WhatsApp gave no code for this number. Check the number and its country code, or scan the QR code instead."
		if refusal.Code == 429 {
			text = "WhatsApp gives no more codes for this number at the moment. Wait a while, or scan the QR code instead."
		}
		t.problem(text, false)
	}
}

func (t *try) notPaired(err error) {
	t.a.mu.Lock()
	stranger := t.a.stranger
	t.a.mu.Unlock()
	if stranger == "" {
		t.problem(fmt.Sprintf("Linking failed: %v.", err), false)
		return
	}
	t.give()
	t.number, t.phone = "", false
	t.show(stepOther, func(s *linkState) { s.Account = &linkAccount{Ending: lastDigits(stranger)} })
}

func (t *try) obey(order linkOrder) error {
	state, number, phone := t.board.now(), t.number, t.phone
	switch order.do {
	case "retry":
		if state.Step != stepExpired && state.Step != stepProblem && state.Step != stepOther {
			return errNotNow
		}
		phone = number != ""
	case "scan":
		if t.a != nil && t.number == "" && state.Step != stepProblem {
			return nil // it does
		}
		number, phone = "", false
	case "phone":
		var err error
		if number, err = cleanNumber(order.number); err != nil {
			return err
		}
		phone = true
	default:
		return errNotNow
	}
	if !t.give() {
		return errNotNow
	}
	t.number, t.phone, t.renewed = number, phone, false
	t.begin(false)
	return nil
}

// stay runs the bridge with the account that was linked. It returns the exit code or startOver.
func (l *linker) stay(a *attempt) int {
	connected, endings, done := make(chan struct{}, 1), make(chan ending, 4), make(chan struct{})
	var following sync.WaitGroup
	following.Go(func() { l.follow(a, connected, endings, done) })
	code := waitForEnd(l.logger, a.client, a.offline, connected, endings, l.stop, func() { nameChats(l.store.life, l.store, a.client, l.logger) })
	close(done)
	following.Wait()
	if code == 1 && l.board.now().Step != stepProblem {
		l.show(stepProblem, func(s *linkState) {
			s.Problem = &linkProblem{Text: "WhatsApp did not answer. Check your internet connection and start the bridge again."}
		})
	}
	return code
}

// follow passes on what waitForEnd has to know, and keeps the page and the terminal up to date.
func (l *linker) follow(a *attempt, connected chan<- struct{}, endings chan<- ending, done <-chan struct{}) {
	// whatsmeow connects anew after a phone has agreed, and gives up if that fails.
	var ends atomic.Bool
	nudge := time.AfterFunc(retryPause, func() {
		if a.linked.Load() && !a.client.IsConnected() && !ends.Load() { // not during a ban
			l.board.change(func(s *linkState) {
				if s.Step == stepLinking {
					s.Problem = &linkProblem{Text: noConnection}
				}
			})
			a.client.InitialAutoReconnect = true
			l.connect(a.ctx, a.client)
		}
	})
	defer nudge.Stop()
	tick := time.NewTicker(time.Second)
	defer tick.Stop()
	view := &linkView{linker: l, a: a, numbers: map[string]int{}}
	store, lids := l.store, l.session.LIDMap
	l.choose.Store(&chooser{
		load: func() (sharingList, error) {
			mode, chats, err := store.chatsToShare(lids)
			return sharingList{mode, chats}, err
		},
		save: func(choice sharingChoice) (bool, error) { return store.share(choice, a.client.Store.GetAltJID) },
	})
	over := func(end ending) {
		ends.Store(true)
		l.show(stepProblem, func(s *linkState) { s.Problem = &linkProblem{Text: end.reason} })
		tell(endings, end)
	}
	for {
		select {
		case <-a.connected:
			if view.since.IsZero() {
				nudge.Stop()
				l.api.use(restHandler(a.client, l.store, l.token))
				view.start()
			}
			tell(connected, struct{}{})
		case <-tick.C:
			if !ends.Load() { // the page keeps the reason
				view.update()
			}
		case end := <-a.endings:
			over(end)
		case end := <-l.trouble:
			over(end)
		case order := <-l.orders:
			order.reply <- view.obey(order, endings)
		case <-done:
			return
		}
	}
}

// linkView shows how the chats arrive, for as long as somebody may want to see it.
type linkView struct {
	*linker
	a       *attempt
	since   time.Time // when WhatsApp connected
	writes  int64     // of the store, when they were last counted
	parts   int64     // of the history
	news    time.Time // when the last part came
	numbers map[string]int
	quiet   bool // the terminal shows nothing any more
}

func (v *linkView) start() {
	v.since, v.news = time.Now(), time.Now()
	if v.store.sharingMode() == shareAsking {
		v.enter(stepChoose)
	} else {
		v.enter(stepLinked)
	}
}

// enter goes to one of the two steps with an account that is linked.
func (v *linkView) enter(step string) {
	v.writes = -1
	state := linkState{Step: step, Messages: new(int), ChatCount: new(int)}
	v.count(&state)
	v.show(step, func(s *linkState) {
		s.Account = &linkAccount{Name: v.account.Name, Ending: v.account.Ending}
		s.Messages, s.ChatCount, s.Chats, s.CanUnlink = state.Messages, state.ChatCount, state.Chats, v.before.messages == 0
		s.Picks, s.Shared = state.Picks, state.Shared
		s.CanKeep = step == stepChoose && v.store.sharingMode() != shareAsking
	})
	v.update()
}

// count is what the store has for a step, if it has changed since the last time.
func (v *linkView) count(state *linkState) {
	writes := v.store.writes.Load()
	switch {
	case writes == v.writes:
	case state.Step == stepChoose && v.listReady():
		if version, err := v.choose.Load().refresh(); err == nil {
			v.writes, state.Picks = writes, version
		}
	case state.Step == stepLinked:
		if messages, chats, recent, err := v.store.overview(v.numbers); err == nil {
			v.writes = writes
			state.Messages, state.ChatCount, state.Chats, state.Shared = &messages, &chats, recent, nil
			if v.store.sharingMode() == shareChosen {
				state.Shared = &chats
			}
		}
	}
}

func (v *linkView) obey(order linkOrder, endings chan<- ending) error {
	state := v.board.now()
	choosing := state.Step == stepChoose
	switch {
	case order.do == "unlink" && (choosing || state.Step == stepLinked) && state.CanUnlink:
		v.show(stepStarting, func(s *linkState) { s.Messages, s.ChatCount, s.Chats, s.CanUnlink = nil, nil, nil, false })
		tell(endings, ending{code: startOver})
	case order.do == "share" && choosing:
		if _, err := v.choose.Load().share(order.all, order.ids); err != nil {
			v.writes = -1
			v.update() // the list may be another one now
			return err
		}
		go catchUpNow(v.a.client, v.store)
		v.enter(stepLinked)
	case order.do == "choose" && state.Step == stepLinked:
		v.enter(stepChoose)
	case order.do == "keep" && choosing && state.CanKeep:
		v.enter(stepLinked)
	default:
		return errNotNow
	}
	return nil
}

// listReady waits until the first part of the history is there. The chats in it would come
// one after the other otherwise, and push each other around.
func (v *linkView) listReady() bool {
	return v.store.sharingMode() != shareAsking || v.store.histories.Load() > 0 || time.Since(v.since) > 8*time.Second
}

func (v *linkView) update() {
	if v.since.IsZero() || v.quiet && v.closePage == nil {
		return
	}
	if v.account.Name == "" && time.Since(v.since) < 10*time.Minute {
		v.account.Name = v.ownName()
	}
	state := v.board.now()
	if state.Step != stepLinked && state.Step != stepChoose {
		return // unlinking has begun
	}
	if state.Step == stepChoose && !state.CanKeep && v.store.sharingMode() != shareAsking {
		v.enter(stepLinked) // somebody has chosen on the page of an agent, or with the command
		return
	}
	v.count(&state)
	if agent := lastAgent.Load(); agent != nil {
		state.Agent = *agent
	}
	v.board.change(func(s *linkState) {
		s.Account = &linkAccount{Name: v.account.Name, Ending: v.account.Ending}
		s.Messages, s.ChatCount, s.Chats, s.Agent = state.Messages, state.ChatCount, state.Chats, state.Agent
		s.Picks, s.Shared = state.Picks, state.Shared
	})
	if parts := v.store.histories.Load(); parts != v.parts {
		v.parts, v.news = parts, time.Now()
	}
	settled, late := v.parts > 0 && time.Since(v.news) >= showPause, time.Since(v.since) >= showLimit
	v.board.change(func(s *linkState) { s.Settled = settled })
	if v.closePage != nil && (late || v.board.unasked() >= showPause) {
		v.board.change(func(s *linkState) { s.Over = true })
		go v.closePage()
		v.closePage = nil
	}
	if !v.quiet && v.closePage == nil && (late || settled && state.Step == stepLinked) {
		v.quiet = true
		close(v.shown)
		terminal.finish()
		terminal.print("\nThe bridge keeps running and receives new messages. Press Ctrl+C to stop it.\n")
	}
}

// ownName is the name of the account. whatsmeow learns it some seconds after linking, and
// what it holds in memory may only be read by itself.
func (v *linkView) ownName() string {
	login := v.a.login.Load()
	if login == nil {
		return ""
	}
	device, err := v.session.GetDevice(context.Background(), *login)
	if err != nil || device == nil {
		return ""
	}
	return strings.TrimSpace(printable(readable(device.PushName)))
}

// Count returns how many messages are stored.
func (store *MessageStore) Count() (n int, err error) {
	err = store.db.QueryRow("SELECT COUNT(*) FROM messages").Scan(&n)
	return n, err
}

// overview counts what is stored and returns up to nine chats that have a name, those with
// the newest messages first. numbers holds the ids that chats got before.
func (store *MessageStore) overview(numbers map[string]int) (messages, chats int, recent []linkChat, err error) {
	if messages, err = store.Count(); err != nil {
		return 0, 0, nil, err
	}
	rows, err := store.db.Query(`SELECT jid, COALESCE(name, '') FROM chats WHERE shared OR (SELECT mode FROM sharing) IS NOT 'chosen'
		ORDER BY CAST(strftime('%s', last_message_time) AS INTEGER) DESC, jid`)
	if err != nil {
		return 0, 0, nil, err
	}
	defer rows.Close()
	var ids []string
	for rows.Next() {
		var id, name string
		if err := rows.Scan(&id, &name); err != nil {
			return 0, 0, nil, err
		}
		chats++
		if name = strings.TrimSpace(printable(readable(name))); len(recent) == 9 || !isRealName(name) {
			continue
		}
		if numbers[id] == 0 {
			numbers[id] = len(numbers) + 1
		}
		ids, recent = append(ids, id), append(recent, linkChat{ID: numbers[id], Name: name})
	}
	if err := rows.Err(); err != nil {
		return 0, 0, nil, err
	}
	rows.Close() // the next query needs the connection
	for i, id := range ids {
		err := store.db.QueryRow("SELECT COUNT(*), COUNT(CASE WHEN media_type = 'audio' THEN 1 END) FROM messages WHERE chat_jid = ?", id).
			Scan(&recent[i].Messages, &recent[i].Voice)
		if err != nil {
			return 0, 0, nil, err
		}
	}
	return messages, chats, recent, nil
}

// isRealName is false for the numbers that stand in for a name, such as "Group 120363…".
func isRealName(name string) bool {
	return strings.ContainsFunc(name, unicode.IsLetter) && !phoneNumber.MatchString(name)
}

// servePage starts the page's server. What it returns gives an address for the browser, and
// ends the server once the requests that wait have the last state.
func servePage(board *linkBoard, do func(context.Context, linkOrder) error, chats func() pickList) (newAddress func() string, end func(), err error) {
	listener, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		return nil, nil, err
	}
	page := newLinkPage(listener.Addr().String(), board, do, chats)
	server := &http.Server{Handler: page, ReadHeaderTimeout: 10 * time.Second, IdleTimeout: time.Minute, ErrorLog: log.New(io.Discard, "", 0)}
	go server.Serve(listener)
	return page.newAddress, sync.OnceFunc(func() {
		board.release()
		ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
		defer cancel()
		server.Shutdown(ctx)
		server.Close()
	}), nil
}

// linkFront is the terminal while an account is linked. With a page in the browser it says
// little, until somebody presses Enter.
type linkFront struct {
	board   *linkBoard
	do      func(context.Context, linkOrder) error
	chats   func() pickList
	giveUp  func(ending)
	lines   <-chan string // what is typed, nil or closed if nobody can type
	size    func() (columns, rows int)
	cursor  bool
	browser bool

	alone  bool     // nobody can type
	wantQR bool     // the QR code belongs here
	qr     []string // the one that stands there
	height int      // in lines, to draw over it
	last   linkState

	welcomed bool         // it was said which account is linked
	listed   bool         // the chats
	picked   []int        // of them
	every    bool         // all are picked, and new ones
	on       map[int]bool // which chats were shared when the list was last read
	gone     func()       // ends the command for choosing chats once nobody can type any more
	sure     *linkOrder   // waits for a yes
}

// greet comes before anything that the linker has to say.
func (f *linkFront) greet() {
	terminal.print("\nsaidinchat\n\n")
	terminal.print("%s\n\n", sendingSwitch())
	if f.browser {
		terminal.print("Your browser opens to link WhatsApp. If it doesn't, press Enter and link here instead.\nLeave this terminal open.\n")
	}
}

// run goes on until over is closed. opened says whether the browser could open the page.
func (f *linkFront) run(opened <-chan error, over <-chan struct{}) {
	if f.alone = f.lines == nil; !f.browser && f.board.now().Step != stepChoose {
		f.introduce()
	}
	for {
		state, changed := f.board.next()
		f.show(state)
		select {
		case line, open := <-f.lines:
			if open {
				f.typed(line)
			} else if f.lines = nil; f.gone != nil {
				f.gone()
			} else if choosing := state.Step == stepChoose; choosing || state.Step == stepLinked || state.Step == stepChosen {
				f.alone = true
				if choosing && !f.browser {
					f.showChoose(state, linkState{})
				}
			} else if !f.browser {
				f.leftAlone()
			}
		case err := <-opened:
			if opened = nil; err != nil && f.browser {
				if f.browser = false; state.Step == stepChoose {
					f.last = linkState{} // so that the list is shown here
				} else {
					f.introduce()
				}
			}
		case <-changed:
		case <-over:
			return
		}
	}
}

func (f *linkFront) introduce() {
	terminal.print("saidinchat is unofficial, so there's some risk to your account.\nDon't link a number you can't afford to lose.\n\n")
	if again := f.board.now().Again; again != nil && again.Ending != "" {
		terminal.print("Your stored messages stay (%s). Link the number ending in %s again.\n\n", counted(again.Messages, "message"), again.Ending)
	} else if again != nil {
		terminal.print("Your stored messages stay (%s). Link the same number again.\n\n", counted(again.Messages, "message"))
	}
	if f.alone {
		f.leftAlone()
	} else {
		f.ask()
	}
}

func (f *linkFront) ask() {
	terminal.print("Your phone number with the country code, or just Enter for a QR code: ")
}

// leftAlone is for a bridge that nobody can type to. A QR code is all it can offer.
func (f *linkFront) leftAlone() {
	f.alone, f.wantQR = true, true
	f.order(linkOrder{do: "scan"})
}

func (f *linkFront) order(order linkOrder) error {
	err := f.do(context.Background(), order)
	if err == nil {
		f.last = linkState{} // the same problem as before may be there already, and has to be said again
	}
	return err
}

func (f *linkFront) typed(line string) {
	if f.height > 0 {
		f.height++ // Enter moved the cursor
	}
	state := f.board.now()
	switch line = strings.TrimSpace(line); {
	case (state.Step == stepLinked || state.Step == stepChoose) && state.CanUnlink && strings.EqualFold(line, "unlink"):
		f.browser, f.wantQR = false, true
		if f.order(linkOrder{do: "unlink"}) == nil {
			terminal.print("Unlinking...\n")
		}
		return
	case state.Step == stepChoose:
		f.typedChoice(line, state)
		return
	case state.Step == stepLinked && line == "" && f.browser:
		f.browser = false
		f.connect(state.Commands)
		return
	case state.Step == stepLinking || state.Step == stepLinked || state.Step == stepChosen || state.Step == stepProblem && !state.Problem.Retry:
		return
	}
	if f.browser {
		f.browser = false
		terminal.print("\n")
		f.introduce()
		return
	}
	var help advice
	switch {
	case line != "":
		if err := f.order(linkOrder{do: "phone", number: line}); errors.As(err, &help) {
			terminal.print("%s\n\n", help)
			f.ask()
		} else if err == nil {
			terminal.print("Asking WhatsApp for a code...\n")
		}
	case state.Step == stepExpired || state.Step == stepProblem || state.Step == stepOther:
		f.wantQR = true
		f.order(linkOrder{do: "retry"})
	case state.Step != stepPhone || state.Code != "": // not while the code is on its way: Enter may have been pressed twice
		f.wantQR = true
		f.order(linkOrder{do: "scan"})
	}
}

// show prints what is new.
func (f *linkFront) show(state linkState) {
	last := f.last
	f.last = state
	switch state.Step {
	case stepLinked:
		f.showLinked(state, last)
		return
	case stepChoose:
		terminal.progress("")
		f.showChoose(state, last)
		return
	case stepChosen:
		return
	}
	f.welcomed, f.listed, f.picked, f.every, f.sure = false, false, nil, false, nil
	if last.Step == stepLinked {
		terminal.progress("")
	}
	if f.browser {
		return
	}
	if state.Step == stepScan && f.wantQR {
		if state.Problem != nil && !reflect.DeepEqual(state.Problem, last.Problem) {
			f.erase()
			terminal.print("%s\n", state.Problem.Text)
		}
		f.draw(state.QR)
		return
	}
	if state.Step != last.Step || state.Step != stepScan {
		f.erase()
	}
	if state.Step == stepPhone && state.Code != "" && state.Code != last.Code {
		terminal.print("\nOn your phone, open WhatsApp > Linked devices > Link a device > Link with phone number instead.\n"+
			"Type this code there. No text message comes with it.\n\n    %s\n\nPress Enter for a QR code instead.\n", state.Code)
	}
	if state.Step == last.Step && reflect.DeepEqual(state.Problem, last.Problem) {
		return
	}
	switch state.Step {
	case stepExpired:
		f.stopped("The code has run out.", "Press Enter for a new code.")
	case stepProblem:
		if state.Problem.Retry { // the bridge ends otherwise, and says why
			f.stopped(state.Problem.Text, "Press Enter to try again.")
		}
	case stepOther:
		f.stopped(fmt.Sprintf("The stored messages belong to the number ending in %s, and this was the one ending in %s. Nothing was linked.\n"+
			"To use that number instead, stop the bridge, rename the folder %s and start again.",
			state.Again.Ending, state.Account.Ending, state.Store), "Press Enter to try again.")
	case stepLinking:
		terminal.print("Your phone has agreed. Waiting for WhatsApp to connect...\n")
	default:
		if state.Problem != nil {
			terminal.print("%s\n", state.Problem.Text)
		}
	}
}

func (f *linkFront) stopped(what, next string) {
	if f.alone {
		f.giveUp(ending{1, what + " Start the bridge again to get a new QR code", 0})
		return
	}
	terminal.print("\n%s %s\n", what, next)
}

// welcome says once which account is linked.
func (f *linkFront) welcome(state linkState) {
	if f.welcomed {
		return
	}
	f.welcomed = true
	f.erase()
	terminal.print("\nLinked, number ending in %s.\n", state.Account.Ending)
	if state.CanUnlink && !f.alone {
		terminal.print("If that is the wrong account, type unlink and press Enter.\n")
	}
}

func (f *linkFront) showLinked(state, last linkState) {
	if last.Step != stepLinked {
		f.welcome(state)
		if state.Shared != nil {
			terminal.print("\n%s\n", canRead(state.Shared))
		}
		f.listed, f.picked, f.every, f.sure = false, nil, false, nil
		if f.browser && state.Commands != nil && !f.alone {
			terminal.print("The page has the command for your agent. Press Enter to see it here.\n")
		}
		terminal.print("\n")
		if !f.browser {
			f.connect(state.Commands)
		}
	}
	if state.Agent != last.Agent && !f.browser {
		terminal.print("%s is connected.\n", state.Agent)
	}
	if state.Messages != nil && *state.Messages > 0 {
		terminal.progress(counted(*state.ChatCount, "chat") + ", " + counted(*state.Messages, "message") + " so far. Leave this running.")
	}
}

// connect says how to connect an agent.
func (f *linkFront) connect(commands *agentCommands) {
	if commands == nil {
		return
	}
	shell := "a second terminal"
	if commands.Shell != "" {
		shell = commands.Shell
	}
	terminal.print("To connect your agent, run this in %s:\n\n%s\n\nFor Codex, the last line is:\n\n%s\n\n",
		shell, commands.Claude, commands.Codex[strings.LastIndex(commands.Codex, "\n")+1:])
}

// quietZone is the light frame that a phone needs around a code, in modules.
const quietZone = 4

// draw puts the QR code where the one before was. It asks again if the window is too small.
func (f *linkFront) draw(code []string) {
	if slices.Equal(code, f.qr) {
		return
	}
	lines := append([]string{"Scan this in WhatsApp > Linked devices > Link a device:"}, drawQR(code, f.cursor)...)
	width, height := len(code)+2*quietZone, len(lines)+2
	if columns, rows := f.size(); !f.alone && columns > 0 && (columns < width || rows < height) {
		f.erase()
		f.wantQR = false
		terminal.print("\nThis window is too small for the QR code. It has %d columns and %d rows, and the code needs %d by %d.\n"+
			"Make the window larger and press Enter. Or link with your number.\n\n", columns, rows, width, height)
		f.ask()
		return
	}
	f.erase()
	terminal.print("%s\n", strings.Join(lines, "\n"))
	f.qr, f.height = code, len(lines)
}

// erase takes the QR code away. Without a cursor to move, it stays.
func (f *linkFront) erase() {
	if f.height > 0 && f.cursor {
		terminal.print("\x1b[%dA\r\x1b[J", f.height)
	}
	f.qr, f.height = nil, 0
}

// drawQR fits two rows of modules into one line. With colours the code is dark on light in
// every terminal; without them it counts on a dark background.
func drawQR(code []string, colours bool) (lines []string) {
	dark := func(x, y int) bool {
		x, y = x-quietZone, y-quietZone
		return y >= 0 && y < len(code) && x >= 0 && x < len(code[y]) && code[y][x] == '1'
	}
	size := len(code) + 2*quietZone
	for y := 0; y < size; y += 2 {
		var line strings.Builder
		for x := range size {
			upper, lower := dark(x, y), dark(x, y+1)
			if !colours {
				upper, lower = !upper, !lower
			}
			switch {
			case upper && lower:
				line.WriteString("█")
			case upper:
				line.WriteString("▀")
			case lower:
				line.WriteString("▄")
			default:
				line.WriteString(" ")
			}
		}
		if colours {
			lines = append(lines, "\x1b[38;5;16;48;5;231m"+line.String()+"\x1b[0m")
		} else {
			lines = append(lines, line.String())
		}
	}
	return lines
}

// typedLines reads what is typed until one of the others is closed.
func typedLines(in *os.File, shown, over <-chan struct{}) <-chan string {
	lines, done := make(chan string), make(chan struct{})
	go func() {
		select {
		case <-shown:
		case <-over:
		}
		close(done)
	}()
	go func() {
		defer close(lines)
		reader := bufio.NewReader(in)
		for reader.Buffered() > 0 || inputWaits(in, done) {
			line, err := reader.ReadString('\n')
			if err != nil {
				return
			}
			select {
			case lines <- line:
			case <-done:
				return
			}
		}
	}()
	return lines
}

// linkInteractively puts the page and the terminal in front of a linker. It returns the exit
// code of the bridge.
func linkInteractively(l *linker) int {
	typing, cursor := isTerminal(os.Stdin), movesCursor(os.Stdout)
	terminal.start(cursor)
	defer terminal.finish()
	front := &linkFront{board: l.board, do: l.do, chats: l.picks, giveUp: func(end ending) { tell(l.trouble, end) }, cursor: cursor,
		size: func() (int, int) { return windowSize(os.Stdout) }}
	if typing {
		front.lines = typedLines(os.Stdin, l.shown, l.over)
	}
	opened := make(chan error, 1)
	if command := browserCommand(runtime.GOOS, os.Getenv, exec.LookPath, typing); command != nil {
		if newAddress, end, err := servePage(l.board, l.do, l.picks); err != nil {
			l.logger.Warnf("Cannot show the page for linking: %v", err)
		} else {
			front.browser, l.closePage = true, end
			go func() { opened <- openBrowser(command, newAddress()) }()
		}
	}
	atOnce := front.browser
	front.greet()
	var showing sync.WaitGroup
	showing.Go(func() { front.run(opened, l.over) })
	code := l.run(atOnce)
	showing.Wait()
	return code
}
