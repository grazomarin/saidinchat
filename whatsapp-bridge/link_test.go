package main

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"net"
	"net/http"
	"net/http/httptest"
	"net/netip"
	"os"
	"os/exec"
	"path"
	"path/filepath"
	"regexp"
	"runtime"
	"slices"
	"strconv"
	"strings"
	"sync"
	"testing"
	"testing/synctest"
	"time"

	"google.golang.org/protobuf/proto"
	"rsc.io/qr"

	"go.mau.fi/whatsmeow"
	waProto "go.mau.fi/whatsmeow/binary/proto"
	"go.mau.fi/whatsmeow/proto/waAdv"
	"go.mau.fi/whatsmeow/proto/waCompanionReg"
	"go.mau.fi/whatsmeow/proto/waE2E"
	waStore "go.mau.fi/whatsmeow/store"
	"go.mau.fi/whatsmeow/store/sqlstore"
	"go.mau.fi/whatsmeow/types"
	"go.mau.fi/whatsmeow/types/events"
	waLog "go.mau.fi/whatsmeow/util/log"
)

var (
	myPhone    = types.JID{User: "15550102890", Device: 7, Server: types.DefaultUserServer}
	otherPhone = types.JID{User: "15550101111", Device: 3, Server: types.DefaultUserServer}
)

func newTestSession(t *testing.T) *sqlstore.Container {
	t.Helper()
	session, err := openSession(waLog.Noop)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { session.Close() })
	return session
}

// saveLogin stores the login of a device, as whatsmeow does at the end of a pairing.
func saveLogin(t *testing.T, session *sqlstore.Container, id types.JID) {
	t.Helper()
	device := session.NewDevice()
	device.ID, device.LID = &id, types.NewJID("1"+id.User, types.HiddenUserServer)
	device.Account = &waAdv.ADVSignedDeviceIdentity{Details: []byte{}, AccountSignature: make([]byte, 64), AccountSignatureKey: make([]byte, 32), DeviceSignature: make([]byte, 64)}
	if err := device.Save(context.Background()); err != nil {
		t.Fatal(err)
	}
}

func logins(t *testing.T, session *sqlstore.Container) (list []string) {
	t.Helper()
	devices, err := session.GetAllDevices(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	for _, device := range devices {
		list = append(list, device.ID.String())
	}
	return list
}

func wantOwner(t *testing.T, store *MessageStore, want string) {
	t.Helper()
	if owner, err := store.Owner(); err != nil || owner != want {
		t.Errorf("the owner is %q (%v), want %q", owner, err, want)
	}
}

// The first login in the store may already be a newer one.
func TestALogoutForgetsOnlyItsOwnLogin(t *testing.T) {
	store, session := newTestStore(t), newTestSession(t)
	saveLogin(t, session, myPhone)
	client := newTestClient(t) // of another login, whose logout comes late
	endings := make(chan ending, 1)
	eventHandler(client, store, session, waLog.Noop, make(chan struct{}, 1), endings)(&events.LoggedOut{})
	if left := logins(t, session); len(left) != 1 || left[0] != myPhone.String() {
		t.Errorf("logins left: %v, want %v", left, myPhone)
	}
	if len(endings) != 1 {
		t.Error("the bridge goes on without a login")
	}

	// A client that was linked while it ran belongs to the login it got then.
	fresh := newTestClient(t)
	fresh.Store.ID = nil
	handle := eventHandler(fresh, store, session, waLog.Noop, make(chan struct{}, 1), endings)
	handle(&events.PairSuccess{ID: myPhone})
	handle(&events.LoggedOut{})
	if left := logins(t, session); len(left) != 0 {
		t.Errorf("logins left: %v, want none", left)
	}

	// The history that is just being stored waits for the next link.
	if store.life.Err() == nil {
		t.Error("an import goes on without a login")
	}
	if store.begin() {
		t.Error("something new may use the store")
	}
}

// Installations from before get their owner with the next start.
func TestTheStoreRemembersWhoseMessagesItHolds(t *testing.T) {
	store := newTestStore(t)
	wantOwner(t, store, "")
	handle := eventHandler(newTestClient(t), store, nil, waLog.Noop, make(chan struct{}, 1), make(chan ending, 1))
	handle(&events.PairSuccess{ID: myPhone})
	wantOwner(t, store, myPhone.User)

	// Nothing is stored yet, so another account may still take the store over. What was only
	// announced to the one before is not for the new one.
	if err := store.AnnounceHistory("H", &waE2E.HistorySyncNotification{}); err != nil {
		t.Fatal(err)
	}
	if err := store.StoreChat(sentChat.String(), "Nora (bike shop)", sentAt); err != nil {
		t.Fatal(err)
	}
	handle(&events.PairSuccess{ID: myPhone})
	if pendingHistories(t, store) != 1 {
		t.Error("the same account lost its history")
	}
	handle(&events.PairSuccess{ID: otherPhone})
	wantOwner(t, store, otherPhone.User)
	if _, chats, _, err := store.overview(map[string]int{}); err != nil || chats != 0 || pendingHistories(t, store) != 0 {
		t.Errorf("%d chats and %d parts of the history belong to another account (%v)", chats, pendingHistories(t, store), err)
	}
	handle(liveEvent("M", sentChat, sentChat, text("x")))
	handle(&events.PairSuccess{ID: myPhone})
	wantOwner(t, store, otherPhone.User)
	wantStored(t, store, "M", sentChat.User+"|x||")
}

// Earlier versions did not note the owner. The start does it, before WhatsApp can end the login.
func TestTheStartNotesWhoseMessagesTheseAre(t *testing.T) {
	dir := linkedStore(t)
	cmd := bridgeProgram(t, "WHATSAPP_STORE="+dir)
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	defer func() { cmd.Process.Kill(); cmd.Wait() }()
	session := newTestSession(t)
	want := strings.FieldsFunc(logins(t, session)[0], func(r rune) bool { return r == ':' || r == '@' })[0]
	waitUntil(t, "the owner", func() bool {
		db, err := sql.Open("sqlite", storeDSN("messages.db"))
		if err != nil {
			t.Fatal(err)
		}
		defer db.Close()
		var owner string
		db.QueryRow("SELECT account FROM owner").Scan(&owner)
		return owner == want
	})

	// A second one on another port would mix two accounts.
	if code, said := startBridge(t, "WHATSAPP_STORE="+dir); code != 1 || !strings.Contains(said, "Another bridge already uses the store folder") {
		t.Errorf("exit code %d: %s", code, said)
	}
}

// The messages that the account itself has sent say whose a store is that has no login any more.
func TestTheOwnerOfAnOldStoreIsFound(t *testing.T) {
	hidden := types.NewJID("1"+myPhone.User, types.HiddenUserServer)
	for _, c := range []struct {
		name    string
		senders []string // of the messages sent by the account itself
		want    string
	}{
		{"hidden id", []string{hidden.User}, myPhone.User},
		{"both ids", []string{hidden.User, myPhone.User}, myPhone.User},
		{"somebody unknown", []string{"100000000000077"}, ""},
		{"two people", []string{hidden.User, sentToPN.User}, ""},
		{"nothing sent", nil, ""},
	} {
		t.Run(c.name, func(t *testing.T) {
			store, session := newTestStore(t), newTestSession(t)
			ctx := context.Background()
			for lid, phone := range map[types.JID]types.JID{hidden: myPhone.ToNonAD(), sentChat: sentToPN} {
				if err := session.LIDMap.PutLIDMapping(ctx, lid, phone); err != nil {
					t.Fatal(err)
				}
			}
			storeOldMessages(t, "")(store)
			for i, sender := range c.senders {
				if err := store.StoreMessage(fmt.Sprint(i), sentChat.String(), sender, "x", sentAt, true, "", "", "", "", nil, nil, nil, 0); err != nil {
					t.Fatal(err)
				}
			}
			if got, err := author(store, session); err != nil || got != c.want {
				t.Errorf("%q, %v, want %q", got, err, c.want)
			}
		})
	}
}

func TestAStoreThatEndsWaitsForWhatStillUsesIt(t *testing.T) {
	store := newTestStore(t)
	if !store.begin() {
		t.Fatal("a new store takes no work")
	}
	ended := make(chan struct{})
	go func() {
		store.finish()
		close(ended)
	}()
	<-store.life.Done() // so that a download that runs is cut short
	select {
	case <-ended:
		t.Error("did not wait")
	case <-time.After(50 * time.Millisecond):
	}
	if store.begin() {
		t.Error("takes new work although it ends")
	}
	store.done()
	<-ended

	// What comes too late may write no file into the folder, which may belong to someone else by now.
	media := &fakeMedia{release: make(chan struct{})}
	close(media.release)
	storeTestFile(t, store, "LATE")
	downloadAutomatically(media, store, "LATE", sentChat.String(), waLog.Noop)
	api := restHandler(newTestClient(t), store, testToken)
	if code, _ := postTo(t, api, "/api/download", `{"message_id":"LATE","chat_jid":"`+sentChat.String()+`"}`); code != http.StatusServiceUnavailable {
		t.Errorf("a download is answered with %d", code)
	}
	time.Sleep(50 * time.Millisecond)
	if _, err := os.Stat(filepath.Dir(mediaPath(sentChat.String(), "x"))); err == nil {
		t.Error("a folder was made after the end")
	}
	request := httptest.NewRequest(http.MethodGet, "http://127.0.0.1:8090/api/status", nil)
	request.Header.Set("Authorization", "Bearer "+testToken)
	answer := httptest.NewRecorder()
	if api.ServeHTTP(answer, request); answer.Code != http.StatusOK {
		t.Errorf("the status is answered with %d", answer.Code)
	}
}

// After a logout the store still has its chats, while the bridge waits to be linked again.
func TestNobodyChoosesChatsWithoutALink(t *testing.T) {
	store, client := newTestStore(t), newTestClient(t)
	receive(t, client, store, "C", clientChat, text("x"))
	api := restHandler(newTestClientIn(t), store, testToken)
	for _, path := range []string{"/api/sharing", "/api/sharing/page"} {
		if code, said := postTo(t, api, path, `{"all":true,"add":["+4915550110004"]}`); code != http.StatusServiceUnavailable || !strings.Contains(said, "not linked") {
			t.Errorf("%s: %d %s", path, code, said)
		}
	}
}

func TestTheAgentSaysItsName(t *testing.T) {
	api := restHandler(newTestClient(t), newTestStore(t), testToken)
	t.Cleanup(func() { lastAgent.Store(nil) })
	for name, want := range map[string]string{
		"claude-code":              "Claude Code",
		"codex-mcp-client":         "Codex",
		"codex_cli_rs":             "Codex",
		"claude-ai":                "Claude Desktop",
		"cursor-vscode":            "Cursor",
		"cursor":                   "Cursor",
		"my-own-agent":             "my-own-agent",
		" \x1b[31mred\nline ":      "[31mredline",
		strings.Repeat("ä", 50):    strings.Repeat("ä", 40),
		"<img src=x onerror=1> hm": "<img src=x onerror=1> hm",
	} {
		body := `{"name": ` + quoteJSON(name) + `}`
		if code, answer := postTo(t, api, "/api/agent", body); code != http.StatusOK {
			t.Fatalf("%q: %d %s", name, code, answer)
		}
		if got := lastAgent.Load(); got == nil || *got != want {
			t.Errorf("%q is shown as %v, want %q", name, got, want)
		}
	}
	before := lastAgent.Load()
	for _, body := range []string{`{}`, `{"name": "\u0007 "}`, `no json`} {
		if code, _ := postTo(t, api, "/api/agent", body); code != http.StatusBadRequest {
			t.Errorf("%s is answered with %d", body, code)
		}
	}
	if lastAgent.Load() != before {
		t.Error("a request without a name changed the name")
	}
	request := httptest.NewRequest(http.MethodPost, "http://127.0.0.1:8090/api/agent", strings.NewReader(`{"name":"x"}`))
	answer := httptest.NewRecorder()
	if api.ServeHTTP(answer, request); answer.Code != http.StatusUnauthorized {
		t.Errorf("without the token: %d", answer.Code)
	}
}

// While the terminal shows how to link, routine lines stay away, and a warning does not tear
// the line that is updated in place.
func TestTheTerminalIsQuietWhileLinking(t *testing.T) {
	logger := safeLogger{consoleLogger{waLog.Stdout("Client", "INFO", false)}}
	t.Cleanup(func() { terminal = console{} })
	said := captureStdout(t, func() {
		logger.Infof("usual %d", 1)
		say("[now] usual 2\n")
		terminal.start(true)
		logger.Infof("hidden 1")
		logger.Sub("Socket").Infof("hidden 2")
		say("hidden 3\n")
		terminal.print("Shown\n")
		terminal.progress("42 chats")
		logger.Sub("Socket").Warnf("a warning")
		terminal.progress("43 chats")
		terminal.finish()
		say("usual 3\n")
	})
	if strings.Contains(said, "hidden") || strings.Count(said, "usual") != 3 {
		t.Errorf("said %q", said)
	}
	const clear = "\r\x1b[K"
	if !strings.Contains(said, "Shown\n"+clear+"42 chats"+clear) || !strings.Contains(said, "a warning\n"+clear+"42 chats"+clear+"43 chats\nusual 3") {
		t.Errorf("said %q", said)
	}

	// Without a cursor to move, a line now and then has to do.
	terminal = console{}
	said = captureStdout(t, func() {
		terminal.start(false)
		terminal.progress("1 chat")
		terminal.progress("2 chats")
		terminal.shown = time.Now().Add(-11 * time.Second)
		terminal.progress("3 chats")
		terminal.finish()
	})
	if said != "1 chat\n3 chats\n" {
		t.Errorf("said %q", said)
	}
}

// WhatsApp often hangs up first, for example right after a phone has agreed.
func TestWhatNobodyHasToKnowIsNotWorthAWarning(t *testing.T) {
	said := captureStdout(t, func() {
		logger := safeLogger{consoleLogger{waLog.Stdout("Client", "INFO", false)}}.Sub("Socket")
		logger.Warnf("Error sending close to websocket: %v", errors.New("failed to close WebSocket: EOF"))
		logger.Warnf("Missing response in item #%d of response to %s", 1, "ID")
		logger.Warnf("Something else: %v", errors.New("synthetic"))
	})
	if strings.Contains(said, "websocket") || strings.Contains(said, "Missing") || !strings.Contains(said, "Something else: synthetic") {
		t.Errorf("said %q", said)
	}
}

func TestNothingComesAfterTheLastLine(t *testing.T) {
	said := captureStdout(t, func() {
		defer func() { terminal = console{} }()
		terminal.start(true)
		terminal.progress("2 chats so far")
		terminal.last("Disconnecting...\n")
		terminal.progress("3 chats so far")
		terminal.finish()
	})
	if said != clearLine+"2 chats so far\nDisconnecting...\n" {
		t.Errorf("said %q", said)
	}

	// Whoever starts anew sees the line again.
	said = captureStdout(t, func() {
		defer func() { terminal = console{} }()
		terminal.last("Disconnecting...\n")
		terminal.start(true)
		terminal.progress("1 chat so far")
	})
	if !strings.HasSuffix(said, "1 chat so far") {
		t.Errorf("said %q", said)
	}
}

func quoteJSON(text string) string {
	quoted, _ := json.Marshal(text)
	return string(quoted)
}

// ask sends a request the way the page does, as if it had come over the network.
func (p *linkPage) ask(method, path, body string, header ...string) *httptest.ResponseRecorder {
	r := httptest.NewRequest(method, "http://"+p.address+path, strings.NewReader(body))
	for i := 0; i < len(header); i += 2 {
		if header[i] == "Host" {
			r.Host = header[i+1]
		} else {
			r.Header.Set(header[i], header[i+1])
		}
	}
	w := httptest.NewRecorder()
	p.ServeHTTP(w, r)
	return w
}

func newTestPage(do func(context.Context, linkOrder) error) *linkPage {
	return newLinkPage("127.0.0.1:4567", newLinkBoard(), do, func() pickList { return pickList{} })
}

// open is what a page does first.
func (p *linkPage) open(t *testing.T) (session string) {
	t.Helper()
	address := p.newAddress()
	key, ok := strings.CutPrefix(address, "http://"+p.address+"/#")
	if !ok || len(key) != 64 {
		t.Fatalf("the address is %q", address)
	}
	answer := p.ask("POST", "/session", "", "X-Link-Key", key)
	var got struct{ Session string }
	if err := json.Unmarshal(answer.Body.Bytes(), &got); answer.Code != http.StatusOK || err != nil || len(got.Session) != 64 {
		t.Fatalf("%d %s", answer.Code, answer.Body)
	}
	return got.Session
}

func TestThePageIsServedSafely(t *testing.T) {
	page := newTestPage(nil)
	first, second := page.ask("GET", "/", ""), page.ask("GET", "/", "", "Sec-Fetch-Site", "none")
	if first.Code != http.StatusOK || second.Code != http.StatusOK {
		t.Fatalf("%d, %d", first.Code, second.Code)
	}
	nonceOf := func(answer *httptest.ResponseRecorder) string {
		policy := answer.Header().Get("Content-Security-Policy")
		_, rest, _ := strings.Cut(policy, "script-src 'nonce-")
		nonce, _, _ := strings.Cut(rest, "'")
		want := "default-src 'none'; script-src 'nonce-" + nonce + "'; style-src 'nonce-" + nonce + "'; font-src 'self'; img-src data:; " +
			"connect-src 'self'; frame-ancestors 'none'; base-uri 'none'; form-action 'none'"
		if policy != want || len(nonce) < 32 {
			t.Errorf("the policy is %q", policy)
		}
		if body := answer.Body.String(); strings.Contains(body, "__NONCE__") || !strings.Contains(body, `nonce="`+nonce+`"`) {
			t.Error("the page does not carry the nonce of its policy")
		}
		return nonce
	}
	if nonceOf(first) == nonceOf(second) {
		t.Error("a nonce was used twice")
	}
	// Who only changes the chats must not see for a moment how to link.
	page.board.step(stepChoose, nil)
	if body := page.ask("GET", "/", "").Body.String(); !strings.Contains(body, `data-step="choose"`) || !strings.Contains(first.Body.String(), `data-step="starting"`) {
		t.Error("the page does not know where it starts")
	}
	for name, want := range map[string]string{
		"Content-Type": "text/html; charset=utf-8", "Referrer-Policy": "no-referrer",
		"Cache-Control": "no-store", "X-Content-Type-Options": "nosniff", "Access-Control-Allow-Origin": "",
	} {
		if got := first.Header().Get(name); got != want {
			t.Errorf("%s: %q, want %q", name, got, want)
		}
	}
}

// The policy lets nothing run that has no nonce, so a tag without one would fail silently.
func TestThePageFitsItsPolicy(t *testing.T) {
	html, err := pageFiles.ReadFile("page/index.html")
	if err != nil {
		t.Fatal(err)
	}
	for _, tag := range regexp.MustCompile(`(?i)<(script|style)\b[^>]*>`).FindAllString(string(html), -1) {
		if !strings.Contains(tag, `nonce="__NONCE__"`) {
			t.Errorf("no nonce in %s", tag)
		}
	}
	for what, pattern := range map[string]string{
		"a style attribute":   `(?i)<[a-z][^>]*\sstyle\s*=`,
		"a handler attribute": `(?i)<[a-z][^>]*\son[a-z]+\s*=`,
		"something loaded":    `(?i)(src|href)\s*=\s*["']?(https?:)?//[^"']*\.(js|css|png|jpg|svg|woff2?)`,
	} {
		if found := regexp.MustCompile(pattern).FindString(string(html)); found != "" {
			t.Errorf("%s, which the policy blocks: %s", what, found)
		}
	}
	for _, font := range regexp.MustCompile(`[\w-]+\.woff2`).FindAllString(string(html), -1) {
		if answer := newTestPage(nil).ask("GET", "/"+font, ""); answer.Code != http.StatusOK {
			t.Errorf("%s is not there", font)
		}
	}
}

func TestFontsOfThePage(t *testing.T) {
	page := newTestPage(nil)
	fonts, err := fs.Glob(pageFiles, "page/*.woff2")
	if err != nil || len(fonts) == 0 {
		t.Fatal("no fonts", err)
	}
	for _, font := range fonts {
		answer := page.ask("GET", "/"+path.Base(font), "", "Sec-Fetch-Site", "same-origin")
		if answer.Code != http.StatusOK || answer.Header().Get("Content-Type") != "font/woff2" || !strings.HasPrefix(answer.Body.String(), "wOF2") {
			t.Errorf("%s: %d %s", font, answer.Code, answer.Header())
		}
		if answer.Header().Get("Cache-Control") != "private, max-age=86400" {
			t.Errorf("%s: %s", font, answer.Header().Get("Cache-Control"))
		}
	}
	for _, name := range []string{"/other.woff2", "/index.html", "/page/index.html", "/..%2fmain.go", "/%2e%2e/main.go.woff2", "/a/" + path.Base(fonts[0]), "/favicon.ico", "/link.go"} {
		if answer := page.ask("GET", name, ""); answer.Code != http.StatusNotFound {
			t.Errorf("%s: %d", name, answer.Code)
		}
	}
}

// Every other page in the browser and every program of other users can reach the port.
func TestOnlyThePageReachesItsServer(t *testing.T) {
	did := 0
	page := newTestPage(func(context.Context, linkOrder) error { did++; return nil })
	session := page.open(t)
	font, _ := fs.Glob(pageFiles, "page/*.woff2")
	requests := []struct{ method, path, body string }{
		{"GET", "/", ""}, {"GET", "/" + path.Base(font[0]), ""}, {"GET", "/state", ""}, {"POST", "/do", `{"do":"retry"}`}}
	for _, r := range requests {
		for _, c := range []struct {
			header []string
			want   int
		}{
			{nil, http.StatusOK},
			{[]string{"Origin", "http://127.0.0.1:4567", "Sec-Fetch-Site", "same-origin"}, http.StatusOK},
			{[]string{"Host", "localhost:4567"}, http.StatusForbidden},
			{[]string{"Host", "127.0.0.1"}, http.StatusForbidden},
			{[]string{"Host", "127.0.0.1:4568"}, http.StatusForbidden},
			{[]string{"Host", "rebound.example:4567"}, http.StatusForbidden},
			{[]string{"Origin", "http://localhost:4567"}, http.StatusForbidden},
			{[]string{"Origin", "https://127.0.0.1:4567"}, http.StatusForbidden},
			{[]string{"Origin", "http://127.0.0.1:8090"}, http.StatusForbidden},
			{[]string{"Origin", "null"}, http.StatusForbidden},
			{[]string{"Origin", ""}, http.StatusForbidden},
			{[]string{"Sec-Fetch-Site", "cross-site"}, http.StatusForbidden},
			{[]string{"Sec-Fetch-Site", "same-site"}, http.StatusForbidden},
		} {
			answer := page.ask(r.method, r.path, r.body, append(c.header, "X-Link-Session", session)...)
			if answer.Code != c.want {
				t.Errorf("%s with %q: %d, want %d", r.path, c.header, answer.Code, c.want)
			}
			if answer.Header().Get("Access-Control-Allow-Origin") != "" {
				t.Errorf("%s invites other pages", r.path)
			}
		}
		for _, wrong := range []string{"", "x", strings.Repeat("0", 64), session[:63]} {
			if r.path != "/state" && r.path != "/do" {
				continue
			}
			if answer := page.ask(r.method, r.path, r.body, "X-Link-Session", wrong); answer.Code != http.StatusForbidden {
				t.Errorf("%s with session %q: %d", r.path, wrong, answer.Code)
			}
		}
	}
	if did != 2 {
		t.Errorf("%d orders came through, want 2", did)
	}
	for _, r := range []struct{ method, path string }{{"POST", "/"}, {"POST", "/state"}, {"GET", "/do"}, {"GET", "/session"}} {
		if answer := page.ask(r.method, r.path, "", "X-Link-Session", session); answer.Code != http.StatusMethodNotAllowed {
			t.Errorf("%s %s: %d", r.method, r.path, answer.Code)
		}
	}
}

// Every user of the computer can see the key in the arguments of the program that opens the browser.
func TestThePageIsForItsOwnUserOnly(t *testing.T) {
	const table = `  sl  local_address rem_address   st tx_queue rx_queue tr tm->when retrnsmt   uid  timeout inode
   0: 0100007F:1F9A 00000000:0000 0A 00000000:00000000 00:00000000 00000000  1000        0 54321 1 0000000000000000 100 0 0 10 0
   1: 0100007F:C35A 0100007F:1F9A 01 00000000:00000000 02:000A7A5C 00000000  1001        0 54322 2 0000000000000000 20 4 30 10 -1
   2: 0100007F:1F9A 0100007F:C35A 01 00000000:00000000 00:00000000 00000000  1000        0 54323 1 0000000000000000 20 4 30 10 -1
`
	const wide = `   3: 0000000000000000FFFF00000100007F:C35B 0000000000000000FFFF00000100007F:1F9A 01 00000000:00000000 00:00000000 00000000  1002        0 1 1 0 20 4 30 10 -1
`
	server := netip.MustParseAddrPort("127.0.0.1:8090")
	for port, want := range map[uint16]int{0xC35A: 1001, 0xC35B: 1002, 0xC35C: -1} {
		user, found := userOfConnection(table+wide, netip.AddrPortFrom(server.Addr(), port), server)
		if found != (want >= 0) || found && user != want {
			t.Errorf("port %d: user %d, %v, want %d", port, user, found, want)
		}
	}

	listener, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer listener.Close()
	client, err := net.Dial("tcp", listener.Addr().String())
	if err != nil {
		t.Fatal(err)
	}
	defer client.Close()
	if fromAnotherUser(client.LocalAddr().String(), listener.Addr().String()) {
		t.Error("my own browser is kept out")
	}
	if runtime.GOOS == "linux" {
		lines, _ := os.ReadFile("/proc/net/tcp")
		from, to := netip.MustParseAddrPort(client.LocalAddr().String()), netip.MustParseAddrPort(listener.Addr().String())
		if user, found := userOfConnection(string(lines), from, to); !found || user != os.Getuid() {
			t.Errorf("user %d, %v, want %d", user, found, os.Getuid())
		}
	}
}

func TestAKeyOpensOnePage(t *testing.T) {
	page := newTestPage(nil)
	key := strings.TrimPrefix(page.newAddress(), "http://127.0.0.1:4567/#")
	for _, wrong := range []string{"", "x", strings.Repeat("0", 64), key[:63], strings.ToUpper(key) + " "} {
		if answer := page.ask("POST", "/session", "", "X-Link-Key", wrong); answer.Code != http.StatusForbidden {
			t.Errorf("key %q: %d", wrong, answer.Code)
		}
	}
	if answer := page.ask("POST", "/session", "", "X-Link-Key", key); answer.Code != http.StatusOK {
		t.Fatalf("the key itself: %d", answer.Code)
	}
	if answer := page.ask("POST", "/session", "", "X-Link-Key", key); answer.Code != http.StatusForbidden {
		t.Errorf("the same key again: %d", answer.Code)
	}
	one, two := page.open(t), page.open(t)
	if one == two {
		t.Error("two pages share a session")
	}
	for _, session := range []string{one, two} {
		if answer := page.ask("GET", "/state", "", "X-Link-Session", session); answer.Code != http.StatusOK {
			t.Errorf("one of two pages gets %d", answer.Code)
		}
	}
}

func TestOrdersOfThePage(t *testing.T) {
	var got []linkOrder
	var answer error
	page := newTestPage(func(_ context.Context, o linkOrder) error { got = append(got, o); return answer })
	session := page.open(t)
	send := func(body string) (int, string) {
		w := page.ask("POST", "/do", body, "X-Link-Session", session)
		return w.Code, strings.TrimSpace(w.Body.String())
	}
	if code, body := send(`{"do":"phone","number":"+1 555 010 2890"}`); code != http.StatusOK || body != "{}" {
		t.Errorf("%d %s", code, body)
	}
	if len(got) != 1 || got[0].do != "phone" || got[0].number != "+1 555 010 2890" {
		t.Errorf("got %+v", got)
	}
	answer = errNotNow
	if code, _ := send(`{"do":"unlink"}`); code != http.StatusConflict {
		t.Errorf("not now: %d", code)
	}
	answer = advice("Start with the <country> code.")
	if code, body := send(`{"do":"phone","number":"0"}`); code != http.StatusBadRequest || body != `{"error":"Start with the <country> code."}` {
		t.Errorf("%d %s", code, body)
	}
	got = nil
	if code, _ := send(`no json`); code != http.StatusBadRequest {
		t.Errorf("no json: %d", code)
	}
	if code, _ := send(`{"do":"retry","number":"` + strings.Repeat("1", 300_000) + `"}`); code != http.StatusRequestEntityTooLarge {
		t.Errorf("too long: %d", code)
	}
	if len(got) != 0 {
		t.Errorf("came through: %+v", got)
	}
}

func TestThePageWaitsForNews(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		page := newTestPage(nil)
		page.board.step(stepScan, func(s *linkState) { s.QR = []string{"10", "01"} })
		session := page.open(t)
		get := func(ctx context.Context, query string) (state linkState, took time.Duration) {
			start := time.Now()
			r := httptest.NewRequestWithContext(ctx, "GET", "http://"+page.address+"/state"+query, nil)
			r.Header.Set("X-Link-Session", session)
			w := httptest.NewRecorder()
			page.ServeHTTP(w, r)
			if err := json.Unmarshal(w.Body.Bytes(), &state); err != nil && ctx.Err() == nil {
				t.Errorf("%v in %s", err, w.Body)
			}
			return state, time.Since(start)
		}
		state, took := get(t.Context(), "")
		if state.Step != stepScan || state.Version == 0 || len(state.QR) != 2 || took != 0 {
			t.Errorf("%+v after %v", state, took)
		}
		old := "?after=" + strconv.Itoa(state.Version)
		if again, took := get(t.Context(), old); again.Version != state.Version || took != 20*time.Second {
			t.Errorf("version %d after %v", again.Version, took)
		}
		if _, took := get(t.Context(), "?after=999"); took != 0 {
			t.Errorf("a version that does not exist: waited %v", took)
		}
		time.AfterFunc(3*time.Second, func() { page.board.step(stepLinking, nil) })
		if next, took := get(t.Context(), old); next.Step != stepLinking || next.QR != nil || next.Version <= state.Version || took != 3*time.Second {
			t.Errorf("%+v after %v", next, took)
		}

		// Whether somebody looks at the page.
		if page.board.watched() {
			t.Error("a page that never said it is visible counts as looked at")
		}
		ctx, leave := context.WithCancel(t.Context())
		now := "?seen=1&after=" + strconv.Itoa(page.board.now().Version)
		go get(ctx, now)
		time.Sleep(15 * time.Second)
		if !page.board.watched() {
			t.Error("not looked at although a visible page waits")
		}
		leave() // the tab is closed
		time.Sleep(29 * time.Second)
		if !page.board.watched() {
			t.Error("forgotten after 29 seconds")
		}
		time.Sleep(2 * time.Second)
		if page.board.watched() {
			t.Error("still looked at after 31 seconds")
		}
		if quiet := page.board.unasked(); quiet != 31*time.Second {
			t.Errorf("nobody has asked for %v", quiet)
		}

		// The last state still reaches a page that waits.
		time.AfterFunc(time.Second, page.board.release)
		if last, took := get(t.Context(), "?after="+strconv.Itoa(page.board.now().Version)); last.Step != stepLinking || took != time.Second {
			t.Errorf("%+v after %v", last, took)
		}
	})
}

func TestTheStateSaysOnlyWhatIsKnown(t *testing.T) {
	board := newLinkBoard()
	board.step(stepScan, func(s *linkState) { s.QR = []string{"1"} })
	got, err := json.Marshal(board.now())
	if want := `{"v":` + strconv.Itoa(board.now().Version) + `,"step":"scan","qr":["1"],"read_only":false,"can_unlink":false,"by_number":false,"settled":false}`; err != nil || string(got) != want {
		t.Errorf("%s\nwant %s", got, want)
	}
	version := board.now().Version
	board.change(func(s *linkState) { s.QR = []string{"1"} })
	if board.now().Version != version {
		t.Error("a new version without news")
	}
}

func TestQRCodeAsRows(t *testing.T) {
	const text = "https://wa.me/settings/linked_devices#synthetic"
	rows, err := qrRows(text)
	if err != nil {
		t.Fatal(err)
	}
	code, err := qr.Encode(text, qr.L)
	if err != nil {
		t.Fatal(err)
	}
	if len(rows) != code.Size {
		t.Fatalf("%d rows, want %d", len(rows), code.Size)
	}
	for y, row := range rows {
		if len(row) != code.Size {
			t.Fatalf("row %d has %d modules", y, len(row))
		}
		for x := range row {
			if (row[x] == '1') != code.Black(x, y) {
				t.Fatalf("module %d in row %d is wrong", x, y)
			}
		}
	}
	if !strings.HasPrefix(rows[0], "1111111") {
		t.Error("there is a quiet zone")
	}
}

func TestPhoneNumbersAreCleaned(t *testing.T) {
	for typed, want := range map[string]string{
		"+1 555 010-2890":                         "15550102890",
		"0049 (30) 1234.5678":                     "493012345678",
		"  15550102890\r":                         "15550102890",
		"\u202a+994\u00a050\u2011123 45 67\u202c": "994501234567", // copied from a contact
		"+44 (0)20 7946 0958":                     "442079460958",
		"0044 (0) 20 7946 0958":                   "442079460958",
		"12345678":                                "12345678",
		"123456789012345":                         "123456789012345",
	} {
		if got, err := cleanNumber(typed); err != nil || got != want {
			t.Errorf("%q: %q, %v, want %q", typed, got, err, want)
		}
	}
	for typed, says := range map[string]string{
		"":                 "country code",
		"1234567":          "7 digits",
		"1234567890123456": "16 digits",
		"030 1234 5678":    "country code",
		"000123456789":     "country code",
		"my number":        "digits",
		"+1 555 CALL ME":   "digits",
	} {
		got, err := cleanNumber(typed)
		var help advice
		if !errors.As(err, &help) || !strings.Contains(string(help), says) || got != "" {
			t.Errorf("%q: %q, %v, want help about %q", typed, got, err, says)
		}
	}
}

func TestNameOfTheDeviceIsOneThatWhatsAppAccepts(t *testing.T) {
	for goos, want := range map[string]string{"linux": "Chrome (Linux)", "darwin": "Chrome (macOS)", "windows": "Chrome (Windows)", "freebsd": "Chrome (Linux)"} {
		if got := deviceName(goos); got != want {
			t.Errorf("%s: %q, want %q", goos, got, want)
		}
	}
}

// Under Linked devices, the phone shows what a new device calls itself.
func TestThePhoneListsTheBridgeByItsName(t *testing.T) {
	newTestStore(t)
	var says waCompanionReg.DeviceProps
	if err := proto.Unmarshal(newTestSession(t).NewDevice().GetClientPayload().GetDevicePairingData().GetDeviceProps(), &says); err != nil {
		t.Fatal(err)
	}
	if says.GetOs() != "saidinchat" || says.GetPlatformType() != waCompanionReg.DeviceProps_UNKNOWN {
		t.Errorf("the phone shows %q with the icon of %v", says.GetOs(), says.GetPlatformType())
	}
}

func TestCommandsForTheAgent(t *testing.T) {
	none := agentSettings{}
	all := agentSettings{{"WHATSAPP_READ_ONLY", "1"}, {"WHATSAPP_STORE", "/data/my store"}, {"WHATSAPP_BRIDGE_PORT", "9000"}}
	for _, c := range []struct {
		goos, server, uv string
		settings         agentSettings
		want             agentCommands
	}{
		{"linux", "/home/alex/saidinchat/whatsapp-mcp-server", "/usr/bin/uv", none, agentCommands{
			Claude: "cd /home/alex/saidinchat/whatsapp-mcp-server\nuv sync\nclaude mcp add -s user whatsapp -- uv --directory \"$PWD\" run main.py",
			Codex:  "cd /home/alex/saidinchat/whatsapp-mcp-server\nuv sync\ncodex mcp add whatsapp -- uv --directory \"$PWD\" run main.py",
			Other: `"whatsapp": {
  "command": "/usr/bin/uv",
  "args": [
    "--directory",
    "/home/alex/saidinchat/whatsapp-mcp-server",
    "run",
    "main.py"
  ]
}`,
		}},
		{"darwin", "/Users/alex/Alex's $code & more/whatsapp-mcp-server", "uv", all, agentCommands{
			Claude: `cd '/Users/alex/Alex'\''s $code & more/whatsapp-mcp-server'` + "\nuv sync\n" +
				`claude mcp add -s user whatsapp --env WHATSAPP_READ_ONLY=1 --env 'WHATSAPP_STORE=/data/my store' --env WHATSAPP_BRIDGE_PORT=9000 -- uv --directory "$PWD" run main.py`,
			Codex: `cd '/Users/alex/Alex'\''s $code & more/whatsapp-mcp-server'` + "\nuv sync\n" +
				`codex mcp add whatsapp --env WHATSAPP_READ_ONLY=1 --env 'WHATSAPP_STORE=/data/my store' --env WHATSAPP_BRIDGE_PORT=9000 -- uv --directory "$PWD" run main.py`,
			Other: `"whatsapp": {
  "command": "uv",
  "args": [
    "--directory",
    "/Users/alex/Alex's $code & more/whatsapp-mcp-server",
    "run",
    "main.py"
  ],
  "env": {
    "WHATSAPP_BRIDGE_PORT": "9000",
    "WHATSAPP_READ_ONLY": "1",
    "WHATSAPP_STORE": "/data/my store"
  }
}`,
		}},
	} {
		if got := commandsFor(c.goos, c.server, c.uv, c.settings); got != c.want {
			t.Errorf("%s:\n%s\n%s\n%s\nwant\n%s\n%s\n%s", c.server, got.Claude, got.Codex, got.Other, c.want.Claude, c.want.Codex, c.want.Other)
		}
	}
	for path, want := range map[string]string{
		`C:\saidinchat\whatsapp-mcp-server`: `cd C:\saidinchat\whatsapp-mcp-server`,
		`C:\Users\Alex O'Neil\$x`:           `cd 'C:\Users\Alex O''Neil\$x'`,
		`C:\it’s`:                           `cd 'C:\it’’s'`, // PowerShell takes this for a quote, too
		`C:\code [old]\server`:              `cd -LiteralPath 'C:\code [old]\server'`,
	} {
		first, _, _ := strings.Cut(commandsFor("windows", path, "uv", none).Claude, "\n")
		if first != want {
			t.Errorf("%s: %s, want %s", path, first, want)
		}
	}
}

// The commands are for people to paste, so the shell itself has the last word.
func TestAShellReadsTheCommandsAsMeant(t *testing.T) {
	sh, err := exec.LookPath("sh")
	if err != nil || runtime.GOOS == "windows" {
		t.Skip("no sh")
	}
	server := filepath.Join(t.TempDir(), "Alex's $HOME `id` \"x\" & (more)", "whatsapp-mcp-server")
	if err := os.MkdirAll(server, 0o700); err != nil {
		t.Skip(err)
	}
	store := "/data/it's $HOME"
	for name, command := range map[string]string{
		"claude": commandsFor("linux", server, "uv", agentSettings{{"WHATSAPP_STORE", store}}).Claude,
		"codex":  commandsFor("linux", server, "uv", agentSettings{{"WHATSAPP_STORE", store}}).Codex,
	} {
		script := "uv() { :; }\n" + name + "() { printf '%s\\n' \"$@\"; }\n" + command
		out, err := exec.Command(sh, "-c", script).CombinedOutput()
		if err != nil {
			t.Fatalf("%v: %s", err, out)
		}
		args := strings.Split(strings.TrimSpace(string(out)), "\n")
		real, _ := filepath.EvalSymlinks(server)
		if !slices.Contains(args, "WHATSAPP_STORE="+store) || !(slices.Contains(args, server) || slices.Contains(args, real)) || args[len(args)-1] != "main.py" {
			t.Errorf("%s gets %q", name, args)
		}
	}
}

func TestTheServerFolderIsFound(t *testing.T) {
	root := t.TempDir()
	bridge, server := filepath.Join(root, "whatsapp-bridge"), filepath.Join(root, "whatsapp-mcp-server")
	for _, dir := range []string{bridge, server} {
		if err := os.Mkdir(dir, 0o700); err != nil {
			t.Fatal(err)
		}
	}
	if got := serverFolder(bridge); got != "" {
		t.Errorf("found %q without main.py", got)
	}
	if err := os.WriteFile(filepath.Join(server, "main.py"), nil, 0o600); err != nil {
		t.Fatal(err)
	}
	if got := serverFolder(t.TempDir(), bridge); got != server {
		t.Errorf("found %q, want %q", got, server)
	}
}

// Both halves have to agree on these settings.
func TestSettingsForTheAgent(t *testing.T) {
	root := t.TempDir()
	server := filepath.Join(root, "whatsapp-mcp-server")
	usual := filepath.Join(root, "whatsapp-bridge")
	for _, dir := range []string{server, filepath.Join(usual, "store")} {
		if err := os.MkdirAll(dir, 0o700); err != nil {
			t.Fatal(err)
		}
	}
	t.Chdir(usual)
	if got := settingsForAgent(server, 8090); len(got) != 0 {
		t.Errorf("settings %v, want none", got)
	}
	elsewhere := t.TempDir()
	t.Chdir(elsewhere) // the store is in the folder the bridge was started in
	elsewhere, _ = os.Getwd()
	if err := os.Mkdir("store", 0o700); err != nil {
		t.Fatal(err)
	}
	if got, want := settingsForAgent(server, 8090), (agentSettings{{"WHATSAPP_STORE", filepath.Join(elsewhere, "store")}}); !slices.Equal(got, want) {
		t.Errorf("settings %v, want %v", got, want)
	}
	mine := t.TempDir()
	t.Setenv("WHATSAPP_STORE", mine)
	t.Setenv("WHATSAPP_READ_ONLY", "yes")
	t.Setenv("WHATSAPP_BRIDGE_PORT", "9000")
	if got, want := settingsForAgent(server, 9000), (agentSettings{{"WHATSAPP_READ_ONLY", "1"}, {"WHATSAPP_STORE", mine}, {"WHATSAPP_BRIDGE_PORT", "9000"}}); !slices.Equal(got, want) {
		t.Errorf("settings %v, want %v", got, want)
	}
}

func TestWhenABrowserOpens(t *testing.T) {
	for _, c := range []struct {
		name, goos string
		env        map[string]string
		programs   string
		noTerminal bool
		want       string
	}{
		{name: "Linux with X", goos: "linux", env: map[string]string{"DISPLAY": ":0"}, programs: "xdg-open", want: "xdg-open"},
		{name: "Linux with Wayland", goos: "linux", env: map[string]string{"WAYLAND_DISPLAY": "wayland-0"}, programs: "xdg-open", want: "xdg-open"},
		{name: "a server", goos: "linux", programs: "xdg-open"},
		{name: "no xdg-open", goos: "linux", env: map[string]string{"DISPLAY": ":0"}},
		{name: "macOS", goos: "darwin", programs: "open", want: "open"},
		{name: "Windows", goos: "windows", programs: "rundll32", want: "rundll32 url.dll,FileProtocolHandler"},
		{name: "WSL", goos: "linux", env: map[string]string{"WSL_DISTRO_NAME": "Ubuntu", "DISPLAY": ":0"}, programs: "xdg-open wslview", want: "wslview"},
		{name: "WSL without wslview", goos: "linux", env: map[string]string{"WSL_INTEROP": "/run/x", "DISPLAY": ":0"}, programs: "xdg-open"},
		{name: "asked for the terminal", goos: "darwin", env: map[string]string{"WHATSAPP_LINK": "terminal"}, programs: "open"},
		{name: "asked for it in capitals", goos: "darwin", env: map[string]string{"WHATSAPP_LINK": " Terminal "}, programs: "open"},
		{name: "SSH", goos: "darwin", env: map[string]string{"SSH_CONNECTION": "x"}, programs: "open"},
		{name: "SSH client", goos: "linux", env: map[string]string{"DISPLAY": "localhost:10", "SSH_CLIENT": "x"}, programs: "xdg-open"},
		{name: "SSH terminal", goos: "windows", env: map[string]string{"SSH_TTY": "x"}, programs: "rundll32"},
		{name: "a pipe", goos: "darwin", programs: "open", noTerminal: true},
	} {
		getenv := func(name string) string { return c.env[name] }
		find := func(program string) (string, error) {
			if slices.Contains(strings.Fields(c.programs), program) {
				return "/bin/" + program, nil
			}
			return "", exec.ErrNotFound
		}
		if got := strings.Join(browserCommand(c.goos, getenv, find, !c.noTerminal), " "); got != c.want {
			t.Errorf("%s: %q, want %q", c.name, got, c.want)
		}
	}
}

func TestOpeningTheBrowser(t *testing.T) {
	sh, err := exec.LookPath("sh")
	if err != nil || runtime.GOOS == "windows" {
		t.Skip("no sh")
	}
	usual := browserPause
	browserPause = 300 * time.Millisecond
	t.Cleanup(func() { browserPause = usual })
	seen := filepath.Join(t.TempDir(), "seen")
	script := func(text string) []string { return []string{sh, "-c", text, "sh"} }
	if err := openBrowser(script(`echo noise; echo noise >&2; printf %s "$1" > `+seen), "http://127.0.0.1:1/#key"); err != nil {
		t.Error(err)
	}
	if got, _ := os.ReadFile(seen); string(got) != "http://127.0.0.1:1/#key" {
		t.Errorf("the browser gets %q", got)
	}
	if err := openBrowser(script("exit 3"), "x"); err == nil {
		t.Error("a failure goes unnoticed")
	}
	if err := openBrowser([]string{filepath.Join(t.TempDir(), "gone")}, "x"); err == nil {
		t.Error("a missing program goes unnoticed")
	}
	start := time.Now()
	if err := openBrowser(script("sleep 2"), "x"); err != nil || time.Since(start) > 1500*time.Millisecond {
		t.Errorf("%v after %v, want to go on without waiting for the browser", err, time.Since(start))
	}
}

// linkTest runs a linker in a bubble with its own clock. WhatsApp is what the test says it is.
type linkTest struct {
	*testing.T
	*linker
	stop  chan os.Signal
	ended chan int
	said  *os.File

	mu        sync.Mutex
	clients   []*whatsmeow.Client
	offline   error // what connecting ends with
	codes     int   // how many a new connection gets, 0 for none
	numbers   []string
	phoneErr  error
	logoutErr error
	loggedOut []*whatsmeow.Client
	pageEnded time.Time
}

func (lt *linkTest) client(i int) *whatsmeow.Client {
	lt.Helper()
	lt.mu.Lock()
	defer lt.mu.Unlock()
	if i < 0 {
		i += len(lt.clients)
	}
	if i < 0 || i >= len(lt.clients) {
		lt.Fatalf("there are %d attempts, want number %d", len(lt.clients), i)
	}
	return lt.clients[i]
}

func (lt *linkTest) attempts() int {
	lt.mu.Lock()
	defer lt.mu.Unlock()
	return len(lt.clients)
}

// pageEnd is when the page's server ended, zero if it goes on.
func (lt *linkTest) pageEnd() time.Time {
	lt.mu.Lock()
	defer lt.mu.Unlock()
	return lt.pageEnded
}

func (lt *linkTest) set(edit func()) {
	lt.mu.Lock()
	defer lt.mu.Unlock()
	edit()
}

// sendEvent is what comes from WhatsApp, once everybody has dealt with what came before.
func sendEvent(client *whatsmeow.Client, evt any) {
	synctest.Wait()
	client.DangerousInternals().DispatchEvent(evt)
}

func codesFrom(client *whatsmeow.Client, n int) *events.QR {
	evt := &events.QR{}
	for i := range n {
		// About as long as real ones, which decides how large the picture is.
		evt.Codes = append(evt.Codes, fmt.Sprintf("https://wa.me/settings/linked_devices#%p-%d%s", client, i, strings.Repeat("aB3+", 49)))
	}
	return evt
}

// agree does what whatsmeow does once a phone has scanned or typed the code.
func (lt *linkTest) agree(client *whatsmeow.Client, id types.JID) (admitted bool) {
	lt.Helper()
	if !client.PrePairCallback(id, "android", "") {
		client.Disconnect()
		sendEvent(client, &events.PairError{ID: id, Error: whatsmeow.ErrPairRejectedLocally})
		return false
	}
	lt.save(client, id)
	sendEvent(client, &events.PairSuccess{ID: id})
	return true
}

func (lt *linkTest) save(client *whatsmeow.Client, id types.JID) {
	lt.Helper()
	client.Store.ID, client.Store.LID = &id, types.NewJID("1"+id.User, types.HiddenUserServer)
	client.Store.Account = &waAdv.ADVSignedDeviceIdentity{Details: []byte{}, AccountSignature: make([]byte, 64), AccountSignatureKey: make([]byte, 32), DeviceSignature: make([]byte, 64)}
	if err := client.Store.Save(context.Background()); err != nil {
		lt.Error(err)
	}
}

// link goes all the way.
func (lt *linkTest) link(id types.JID) *whatsmeow.Client {
	lt.Helper()
	client := lt.client(-1)
	if !lt.agree(client, id) {
		lt.Fatalf("%s is refused", id)
	}
	lt.want(stepLinking)
	sendEvent(client, &events.Connected{})
	lt.shareAll()
	return client
}

// shareAll is for tests that are about something else than choosing chats.
func (lt *linkTest) shareAll() linkState {
	lt.Helper()
	synctest.Wait()
	if state := lt.board.now(); state.Step == stepLinked {
		return state // the store has messages from before
	}
	lt.want(stepChoose)
	if err := lt.do(context.Background(), linkOrder{do: "share", all: true}); err != nil {
		lt.Fatal(err)
	}
	return lt.want(stepLinked)
}

// want waits until nothing moves any more and checks the step.
func (lt *linkTest) want(step string) linkState {
	lt.Helper()
	synctest.Wait()
	state := lt.board.now()
	if state.Step != step {
		lt.Fatalf("the step is %q, want %q: %+v %+v", state.Step, step, state, state.Problem)
	}
	return state
}

func (lt *linkTest) order(do string, number ...string) error {
	return lt.do(context.Background(), linkOrder{do: do, number: strings.Join(number, "")})
}

// look has somebody look at the page until the returned function is called.
func (lt *linkTest) lookAtIt() (leave func()) {
	ctx, cancel := context.WithCancel(context.Background())
	var asking sync.WaitGroup
	asking.Go(func() {
		for version := 0; ctx.Err() == nil; {
			state := lt.board.wait(ctx, version, true)
			lt.board.deliver(state.Version)
			version = state.Version
			select {
			case <-lt.over:
				return
			case <-time.After(time.Millisecond):
			}
		}
	})
	return func() { cancel(); asking.Wait() }
}

func (lt *linkTest) status() string {
	lt.Helper()
	request := httptest.NewRequest(http.MethodGet, "http://127.0.0.1:8090/api/status", nil)
	request.Header.Set("Authorization", "Bearer "+testToken)
	answer := httptest.NewRecorder()
	lt.api.ServeHTTP(answer, request)
	return strings.TrimSpace(answer.Body.String())
}

func (lt *linkTest) output() string {
	lt.Helper()
	said, err := os.ReadFile(lt.said.Name())
	if err != nil {
		lt.Fatal(err)
	}
	return string(said)
}

// inLinkTest runs test beside a linker with a page. prepare may fill the store first. At the
// end Ctrl+C has to end the bridge, unless it has ended, and no goroutine may be left: the
// bubble waits for them all.
func inLinkTest(t *testing.T, atOnce bool, prepare func(*MessageStore), test func(*linkTest)) (code int, said string) {
	t.Helper()
	t.Chdir(t.TempDir())
	out, err := os.Create(filepath.Join(t.TempDir(), "out"))
	if err != nil {
		t.Fatal(err)
	}
	defer out.Close()
	stdout := os.Stdout
	os.Stdout = out
	defer func() { os.Stdout, terminal = stdout, console{} }()
	terminal.start(true)
	synctest.Test(t, func(t *testing.T) {
		store, err := NewMessageStore()
		if err != nil {
			t.Fatal(err)
		}
		if prepare != nil {
			prepare(store)
		}
		session, err := openSession(waLog.Noop)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := apiToken(); err != nil {
			t.Fatal(err)
		}
		lt := &linkTest{T: t, stop: make(chan os.Signal, 1), ended: make(chan int, 1), codes: 6, said: out}
		logger := safeLogger{consoleLogger{waLog.Stdout("Client", "INFO", false)}}
		if lt.linker, err = newLinker(logger, testToken, &currentAPI{}, lt.stop, make(chan ending, 4), store, session); err != nil {
			t.Fatal(err)
		}
		lt.closePage = func() { lt.set(func() { lt.pageEnded = time.Now() }) }
		lt.connect = func(_ context.Context, client *whatsmeow.Client) error {
			var codes int
			var err error
			lt.set(func() { lt.clients, codes, err = append(lt.clients, client), lt.codes, lt.offline })
			if err == nil && codes > 0 {
				client.DangerousInternals().DispatchEvent(codesFrom(client, codes))
			}
			return err
		}
		lt.pairPhone = func(_ context.Context, _ *whatsmeow.Client, number string) (code string, err error) {
			lt.set(func() {
				lt.numbers = append(lt.numbers, number)
				code, err = fmt.Sprintf("CODE-%04d", len(lt.numbers)), lt.phoneErr
			})
			return code, err
		}
		lt.logout = func(_ context.Context, client *whatsmeow.Client) (err error) {
			lt.set(func() { lt.loggedOut, err = append(lt.loggedOut, client), lt.logoutErr })
			if err != nil {
				return err
			}
			client.Disconnect()
			return client.Store.Delete(context.Background())
		}
		go func() { lt.ended <- lt.run(atOnce) }()
		defer func() {
			lt.stop <- os.Interrupt
			code = <-lt.ended
			said = lt.output()
		}()
		test(lt)
	})
	program, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	folders := strings.NewReplacer(filepath.Dir(filepath.Dir(program)), "", os.TempDir(), "", filepath.Dir(storeDir()), "", "store-other-account-2000", "") // their names can have long numbers
	for _, line := range strings.Split(folders.Replace(said), "\n") {
		if phoneNumber.MatchString(line) || strings.Contains(line, "Nora") || strings.Contains(line, "Alex") {
			t.Errorf("somebody is named in the output: %s", line)
		}
	}
	return code, said
}

func storeOldMessages(t *testing.T, owner string) func(*MessageStore) {
	return func(store *MessageStore) {
		if err := store.StoreChat(sentChat.String(), "Nora (bike shop)", sentAt); err != nil {
			t.Fatal(err)
		}
		if err := store.StoreMessage("OLD", sentChat.String(), sentChat.User, "x", sentAt, false, "", "", "", "", nil, nil, nil, 0); err != nil {
			t.Fatal(err)
		}
		if owner != "" {
			if err := store.BelongsTo(owner); err != nil {
				t.Fatal(err)
			}
		}
	}
}

func TestLinkingFromTheFirstCodeToTheChats(t *testing.T) {
	t.Cleanup(func() { lastAgent.Store(nil) })
	lastAgent.Store(nil)
	code, said := inLinkTest(t, true, nil, func(lt *linkTest) {
		state := lt.want(stepScan)
		if want, _ := qrRows(codesFrom(lt.client(0), 1).Codes[0]); !slices.Equal(state.QR, want) || state.Again != nil || state.CanUnlink {
			lt.Errorf("%+v", state)
		}
		time.Sleep(61 * time.Second)
		if want, _ := qrRows(codesFrom(lt.client(0), 2).Codes[1]); !slices.Equal(lt.want(stepScan).QR, want) {
			lt.Error("the second code does not follow after a minute")
		}
		if status := lt.status(); status != `{"connected":false,"logged_in":false}` {
			lt.Errorf("the API says %s while linking", status)
		}

		client := lt.client(0)
		if !lt.agree(client, myPhone) {
			lt.Fatal("refused")
		}
		state = lt.want(stepLinking)
		if state.Account == nil || state.Account.Ending != "2890" || state.QR != nil {
			lt.Errorf("%+v", state)
		}
		wantOwner(lt.T, lt.store, myPhone.User)
		client.Store.PushName = "Alex\x1b"
		if err := client.Store.Save(context.Background()); err != nil {
			lt.Fatal(err)
		}
		sendEvent(client, &events.Connected{})
		state = lt.shareAll()
		if *state.Account != (linkAccount{"Alex", "2890"}) || *state.Messages != 0 || *state.ChatCount != 0 || !state.CanUnlink {
			lt.Errorf("%+v %+v", state, state.Account)
		}

		people := types.JID{Server: types.GroupServer}
		for i := range 12 {
			people.User = strconv.Itoa(i + 100)
			name := "Group with Nora " + people.User
			if i == 11 {
				name = "Group 120363000000000001" // stands in for a name
			}
			if err := lt.store.StoreChat(people.String(), name, sentAt.Add(time.Duration(i)*time.Minute)); err != nil {
				lt.Fatal(err)
			}
		}
		nora := liveEvent("N1", testGroup, memberA, &waProto.Message{AudioMessage: &waProto.AudioMessage{}})
		nora.Info.Timestamp = sentAt.Add(time.Hour)
		if err := lt.store.StoreChat(testGroup.String(), "Nora (bike shop)", nora.Info.Timestamp); err != nil {
			lt.Fatal(err)
		}
		sendEvent(client, nora)
		sendEvent(client, liveEvent("N2", testGroup, memberA, text("secret")))
		if got := lt.want(stepLinked); *got.Messages != 0 {
			lt.Error("counted again right away")
		}
		time.Sleep(time.Second)
		state = lt.want(stepLinked)
		if *state.Messages != 2 || *state.ChatCount != 13 || len(state.Chats) != 9 {
			lt.Fatalf("%d messages, %d chats, %+v", *state.Messages, *state.ChatCount, state.Chats)
		}
		if first := state.Chats[0]; first.Name != "Nora (bike shop)" || first.Messages != 2 || first.Voice != 1 {
			lt.Errorf("the newest chat is %+v", first)
		}
		if state.Chats[1].Name != "Group with Nora 110" {
			lt.Errorf("then comes %+v", state.Chats[1])
		}
		id := state.Chats[1].ID
		sendEvent(client, liveEvent("G", types.JID{User: "110", Server: types.GroupServer}, memberA, text("x")))
		if err := lt.store.StoreChat("110@g.us", "Group with Nora 110", sentAt.Add(2*time.Hour)); err != nil {
			lt.Fatal(err)
		}
		agent := "Claude Code"
		lastAgent.Store(&agent)
		time.Sleep(time.Second)
		state = lt.want(stepLinked)
		if state.Chats[0].ID != id || state.Chats[0].Messages != 1 || state.Agent != "Claude Code" {
			lt.Errorf("%+v, agent %q", state.Chats[0], state.Agent)
		}
		version := state.Version
		time.Sleep(10 * time.Second)
		if got := lt.want(stepLinked).Version; got != version {
			lt.Error("new versions without news")
		}
	})
	if code != 0 || strings.Contains(said, "secret") {
		t.Errorf("exit code %d, said %q", code, said)
	}
}

// What an old attempt still says must not touch the login of a new one.
func TestAnOldAttemptCannotTouchTheNewLogin(t *testing.T) {
	inLinkTest(t, true, nil, func(lt *linkTest) {
		lt.want(stepScan)
		first := lt.client(0)
		if err := lt.order("phone", "+1 555 010 2890"); err != nil {
			lt.Fatal(err)
		}
		lt.want(stepPhone)
		if err := lt.order("scan"); err != nil {
			lt.Fatal(err)
		}
		lt.want(stepScan)
		second, third := lt.client(1), lt.client(2)
		if lt.attempts() != 3 || first == second || second == third || first.Store == third.Store {
			lt.Fatal("the attempts share something")
		}
		for i, old := range []*whatsmeow.Client{first, second} {
			if old.PrePairCallback(myPhone, "", "") {
				lt.Errorf("attempt %d can still finish a pairing", i)
			}
			sendEvent(old, &events.PairError{Error: errors.New("late")})
			sendEvent(old, codesFrom(old, 6))
		}
		lt.want(stepScan)

		lt.link(myPhone)
		lt.save(first, otherPhone) // even if it had got that far
		for _, old := range []*whatsmeow.Client{first, second} {
			for _, evt := range []any{&events.LoggedOut{}, &events.ClientOutdated{}, &events.TemporaryBan{Expire: time.Hour}, &events.PairSuccess{ID: otherPhone},
				&events.Connected{}, &events.Disconnected{}, liveEvent("LATE", sentChat, sentChat, text("x"))} {
				sendEvent(old, evt)
			}
		}
		time.Sleep(5 * time.Second)
		lt.want(stepLinked)
		if left := logins(lt.T, lt.session); !slices.Contains(left, myPhone.String()) {
			lt.Errorf("logins left: %v", left)
		}
		wantStored(lt.T, lt.store, "LATE", "")
		wantOwner(lt.T, lt.store, myPhone.User)
	})
}

// However an attempt ends, a phone that agrees afterwards must not get a login into the store.
func TestAnAttemptThatIsOverFinishesNoPairing(t *testing.T) {
	inLinkTest(t, true, nil, func(lt *linkTest) {
		for _, how := range []string{"codes ran out", "connection lost", "refused", "passkey"} {
			lt.want(stepScan)
			client := lt.client(-1)
			switch how {
			case "codes ran out":
				time.Sleep(161 * time.Second)
				lt.want(stepExpired)
			case "connection lost":
				sendEvent(client, &events.Disconnected{})
				lt.want(stepProblem)
			case "refused":
				sendEvent(client, &events.ConnectFailure{Reason: events.ConnectFailureGeneric})
				lt.want(stepProblem)
			case "passkey":
				sendEvent(client, &events.PairPasskeyRequest{})
				lt.want(stepProblem)
			}
			if client.PrePairCallback(myPhone, "", "") {
				lt.Errorf("%s: a pairing can still be finished", how)
			}
			if err := lt.order("retry"); err != nil {
				lt.Fatal(err)
			}
		}
	})

	// The other way round: once a phone has agreed, nothing may take the attempt away.
	inLinkTest(t, true, nil, func(lt *linkTest) {
		lt.want(stepScan)
		client := lt.client(0)
		if !client.PrePairCallback(myPhone, "", "") {
			lt.Fatal("refused")
		}
		sendEvent(client, &events.ConnectFailure{Reason: events.ConnectFailureGeneric})
		lt.want(stepScan)
		lt.save(client, myPhone)
		sendEvent(client, &events.PairSuccess{ID: myPhone})
		lt.want(stepLinking)
	})
}

func TestCtrlCDoesNotWaitForTheLogout(t *testing.T) {
	code, said := inLinkTest(t, true, nil, func(lt *linkTest) {
		lt.want(stepScan)
		lt.link(otherPhone)
		lt.logout = func(ctx context.Context, _ *whatsmeow.Client) error { <-ctx.Done(); return ctx.Err() }
		if err := lt.order("unlink"); err != nil {
			lt.Fatal(err)
		}
		synctest.Wait()
		start := time.Now()
		lt.stop <- os.Interrupt
		code := <-lt.ended
		if took := time.Since(start); took > 2*time.Second {
			lt.Errorf("took %v", took)
		}
		if folders, _ := filepath.Glob("store-other-account-*/messages.db"); len(folders) != 1 {
			lt.Errorf("the messages are in %v", folders)
		}
		lt.ended <- code
	})
	if code != 0 || !strings.Contains(said, "did not confirm the logout") {
		t.Errorf("exit code %d, said %q", code, said)
	}
}

func TestCodesThatRanOutAreNotALostConnection(t *testing.T) {
	inLinkTest(t, true, nil, func(lt *linkTest) {
		time.Sleep(159 * time.Second)
		lt.want(stepScan)
		time.Sleep(2 * time.Second)
		lt.want(stepExpired) // nobody looks at the page
		if lt.attempts() != 1 {
			lt.Errorf("%d attempts", lt.attempts())
		}
		time.Sleep(time.Hour)
		lt.want(stepExpired)
		if err := lt.order("scan"); err != nil {
			lt.Error(err)
		}
		lt.want(stepScan)

		// WhatsApp hangs up when the last code has run out, and may be a little ahead.
		time.Sleep(157 * time.Second)
		sendEvent(lt.client(1), &events.Disconnected{})
		lt.want(stepExpired)
		if err := lt.order("retry"); err != nil {
			lt.Error(err)
		}

		// Lost before there was a code at all.
		lt.want(stepScan)
		lt.set(func() { lt.codes = 0 })
		if err := lt.order("phone", "15550102890"); err != nil {
			lt.Fatal(err)
		}
		lt.want(stepPhone)
		sendEvent(lt.client(-1), &events.Disconnected{})
		lt.want(stepProblem)
		lt.set(func() { lt.codes = 6 })
		if err := lt.order("scan"); err != nil {
			lt.Error(err)
		}

		for i, wait := range []time.Duration{time.Second, 58 * time.Second, 78 * time.Second, 150 * time.Second} {
			lt.want(stepScan)
			time.Sleep(wait)
			sendEvent(lt.client(-1), &events.Disconnected{})
			if state := lt.want(stepProblem); !state.Problem.Retry || !strings.Contains(state.Problem.Text, "internet connection") {
				lt.Errorf("%d: %+v", i, state.Problem)
			}
			if err := lt.order("retry"); err != nil {
				lt.Error(err)
			}
		}
	})
}

func TestCodesAreRenewedOnceAndOnlyWhileSomebodyLooks(t *testing.T) {
	inLinkTest(t, true, nil, func(lt *linkTest) {
		leave := lt.lookAtIt()
		time.Sleep(161 * time.Second)
		lt.want(stepScan)
		if lt.attempts() != 2 {
			lt.Fatalf("%d attempts after the first codes ran out, want 2", lt.attempts())
		}
		time.Sleep(161 * time.Second)
		lt.want(stepExpired)
		time.Sleep(time.Hour)
		lt.want(stepExpired)
		if lt.attempts() != 2 {
			lt.Fatalf("%d attempts, want 2", lt.attempts())
		}

		// Whoever asks for a code gets the whole of it again.
		if err := lt.order("retry"); err != nil {
			lt.Fatal(err)
		}
		time.Sleep(161 * time.Second)
		lt.want(stepScan)
		time.Sleep(120 * time.Second)
		leave()
		time.Sleep(41 * time.Second)
		lt.want(stepExpired)
		if err := lt.order("retry"); err != nil {
			lt.Fatal(err)
		}
		time.Sleep(161 * time.Second) // nobody has looked for more than 30 seconds
		lt.want(stepExpired)
		if lt.attempts() != 5 {
			lt.Errorf("%d attempts, want 5", lt.attempts())
		}
	})
}

func TestALostConnectionIsTriedAgainWhileSomebodyLooks(t *testing.T) {
	_, said := inLinkTest(t, true, nil, func(lt *linkTest) {
		lt.want(stepScan)
		lt.set(func() { lt.offline = errors.New("no such host") })
		sendEvent(lt.client(0), &events.Disconnected{})
		lt.want(stepProblem)
		time.Sleep(time.Hour)
		if lt.want(stepProblem); lt.attempts() != 1 {
			lt.Errorf("%d attempts although nobody looks", lt.attempts())
		}
		leave := lt.lookAtIt()
		time.Sleep(10*time.Second + time.Millisecond)
		before, version := lt.attempts(), lt.want(stepProblem).Version
		time.Sleep(30 * time.Second)
		if got := lt.attempts() - before; got != 3 {
			lt.Errorf("%d attempts in 30 seconds, want 3", got)
		}
		if got := lt.want(stepProblem).Version; got != version {
			lt.Error("the page flickers while the network is gone")
		}
		lt.set(func() { lt.offline = nil })
		time.Sleep(10 * time.Second)
		lt.want(stepScan)

		// WhatsApp takes the connection and says nothing.
		lt.set(func() { lt.codes = 0 })
		if err := lt.order("phone", "15550102890"); err != nil {
			lt.Fatal(err)
		}
		lt.want(stepPhone)
		time.Sleep(61 * time.Second)
		lt.want(stepProblem)
		leave()
	})
	if strings.Count(said, "no such host") != 1 {
		t.Errorf("said %q", said)
	}
}

// A ban, a refusal and an old version get worse, not better, with more attempts.
func TestWhatEndsAnAttempt(t *testing.T) {
	item := func(event string) any { return whatsmeow.QRChannelItem{Event: event} }
	for _, c := range []struct {
		name  string
		evt   any
		says  string
		stays string // the step, if the attempt goes on
	}{
		{name: "phone too old", evt: &events.QRScannedWithoutMultidevice{}, says: "Update WhatsApp on the phone", stays: stepScan},
		{name: "pairing failed", evt: &events.PairError{Error: errors.New("synthetic reason")}, says: "synthetic reason"},
		{name: "passkey asked for", evt: &events.PairPasskeyRequest{}, says: "passkey"},
		{name: "passkey to confirm", evt: &events.PairPasskeyConfirmation{}, says: "passkey"},
		{name: "passkey failed", evt: &events.PairPasskeyError{Error: errors.New("synthetic reason")}, says: "synthetic reason"},
		{name: "refused", evt: &events.ConnectFailure{Reason: events.ConnectFailureGeneric, Message: "synthetic"}, says: "refused the connection"},
		{name: "refused as logged out", evt: &events.LoggedOut{Reason: events.ConnectFailureLoggedOut}, says: "refused the connection"},
		{name: "unexpected", evt: &events.Connected{}, says: "without a reason"},
		{name: "new kind of event", evt: item("brand-new"), says: "brand-new"},
	} {
		t.Run(c.name, func(t *testing.T) {
			inLinkTest(t, true, nil, func(lt *linkTest) {
				lt.want(stepScan)
				if strange, ok := c.evt.(whatsmeow.QRChannelItem); ok {
					tr := &try{linker: lt.linker, a: &attempt{client: newTestClientIn(lt.T), cancel: func() {}}}
					tr.hear(strange, true)
				} else {
					sendEvent(lt.client(0), c.evt)
				}
				step := stepProblem
				if c.stays != "" {
					step = c.stays
				}
				state := lt.want(step)
				if state.Problem == nil || !strings.Contains(state.Problem.Text, c.says) || state.Problem.Retry != (step == stepProblem) {
					lt.Fatalf("%+v", state.Problem)
				}
				if step != stepProblem || c.name == "new kind of event" { // that one came past the attempt
					return
				}
				leave := lt.lookAtIt()
				defer leave()
				time.Sleep(time.Hour)
				lt.want(stepProblem)
				if lt.attempts() != 1 {
					lt.Errorf("%d attempts without being asked", lt.attempts())
				}
				if err := lt.order("retry"); err != nil {
					lt.Error(err)
				}
				lt.want(stepScan)
			})
		})
	}
}

func newTestClientIn(t *testing.T) *whatsmeow.Client {
	return whatsmeow.NewClient(&waStore.Device{}, nil)
}

// The page hears first why the bridge ends, but it cannot hold it up for long.
func TestThePageHearsWhyTheBridgeEnds(t *testing.T) {
	for _, c := range []struct {
		name string
		evt  any
		want int
		says string
		wait time.Duration
	}{
		{"outdated", &events.ClientOutdated{}, exitOutdated, "outdated", 0},
		{"banned", &events.TemporaryBan{Expire: 5 * time.Hour}, 1, "banned", 5 * time.Hour},
	} {
		for _, linked := range []bool{false, true} {
			t.Run(fmt.Sprint(c.name, ", linked ", linked), func(t *testing.T) {
				var early bool
				_, said := inLinkTest(t, true, nil, func(lt *linkTest) {
					lt.want(stepScan)
					client := lt.client(0)
					if linked {
						lt.link(myPhone)
					}
					leave := lt.lookAtIt()
					defer leave()
					start := time.Now()
					sendEvent(client, c.evt)
					state := lt.want(stepProblem)
					if state.Problem.Retry || !strings.Contains(state.Problem.Text, c.says) {
						lt.Errorf("%+v", state.Problem)
					}
					for _, do := range []string{"retry", "scan", "phone", "unlink"} {
						if err := lt.order(do, "15550102890"); err == nil {
							lt.Errorf("%s is possible", do)
						}
					}
					code := <-lt.ended
					took := time.Since(start)
					if early = took < c.wait; code != c.want || early || took > c.wait+time.Second {
						lt.Errorf("exit code %d after %v", code, took)
					}
					if lt.attempts() != 1 {
						lt.Errorf("%d attempts", lt.attempts())
					}
					lt.ended <- code
				})
				if strings.Count(said, c.says) != 1 {
					t.Errorf("said %q", said)
				}
			})
		}
	}

	// Whoever looks at the page may have closed the lid.
	inLinkTest(t, true, nil, func(lt *linkTest) {
		lt.want(stepScan)
		ctx, cancel := context.WithCancel(context.Background())
		go lt.board.wait(ctx, lt.board.now().Version, true) // gets it, but never says so
		synctest.Wait()
		start := time.Now()
		sendEvent(lt.client(0), &events.ClientOutdated{})
		code := <-lt.ended
		if took := time.Since(start); took < 3*time.Second || took > 4*time.Second || code != exitOutdated {
			lt.Errorf("exit code %d after %v", code, took)
		}
		cancel()
		lt.ended <- code
	})
}

// A full disk while the chats arrive, and WhatsApp that never lets the new device in.
func TestEndingsAfterLinking(t *testing.T) {
	inLinkTest(t, true, nil, func(lt *linkTest) {
		lt.want(stepScan)
		client := lt.link(myPhone)
		if _, err := lt.store.db.Exec("PRAGMA query_only = ON"); err != nil {
			lt.Fatal(err)
		}
		if !client.DangerousInternals().DispatchEvent(liveEvent("M", sentChat, sentChat, text("x"))) {
			lt.Error("a message that is not stored is confirmed")
		}
		if state := lt.want(stepProblem); !strings.Contains(state.Problem.Text, "cannot save messages") {
			lt.Errorf("%+v", state.Problem)
		}
		if code := <-lt.ended; code != 1 {
			lt.Errorf("exit code %d", code)
		}
		lt.ended <- 1
	})
	inLinkTest(t, true, nil, func(lt *linkTest) {
		lt.want(stepScan)
		lt.agree(lt.client(0), myPhone)
		lt.want(stepLinking)
		leave := lt.lookAtIt()
		defer leave()
		if state := lt.want(stepLinking); state.Problem != nil {
			lt.Errorf("%+v", state.Problem)
		}
		time.Sleep(11 * time.Second)
		if lt.attempts() != 2 || lt.client(0) != lt.client(1) {
			lt.Error("the login is saved, but nothing connects with it")
		}
		if state := lt.want(stepLinking); state.Problem == nil || !strings.Contains(state.Problem.Text, "internet connection") {
			lt.Errorf("nothing says why it takes so long: %+v", state.Problem)
		}
		if code := <-lt.ended; code != 1 {
			lt.Errorf("exit code %d", code)
		}
		if state := lt.want(stepProblem); !strings.Contains(state.Problem.Text, "did not answer") {
			lt.Errorf("%+v", state.Problem)
		}
		lt.ended <- 1
	})
}

// On Windows a file cannot be moved while somebody has it open.
func TestPutAsideWaitsForAFileThatIsStillOpen(t *testing.T) {
	t.Chdir(t.TempDir())
	if err := os.Mkdir("store", 0o700); err != nil {
		t.Fatal(err)
	}
	open, err := os.Create("store/whatsapp.db")
	if err != nil {
		t.Fatal(err)
	}
	time.AfterFunc(300*time.Millisecond, func() { open.Close() })
	folder, err := putAside(nil)
	if _, missing := os.Stat(filepath.Join(folder, "whatsapp.db")); err != nil || missing != nil {
		t.Errorf("%q: %v, %v", folder, err, missing)
	}
}

func TestAStoreTakesNoOtherAccount(t *testing.T) {
	inLinkTest(t, true, storeOldMessages(t, myPhone.User), func(lt *linkTest) {
		state := lt.want(stepScan)
		if state.Again == nil || *state.Again != (linkAgain{1, "2890"}) {
			lt.Errorf("%+v", state.Again)
		}
		if lt.agree(lt.client(0), otherPhone) {
			lt.Error("another account is let in")
		}
		state = lt.want(stepOther)
		if state.Account == nil || state.Account.Ending != "1111" || state.Again.Ending != "2890" || state.Problem != nil {
			lt.Errorf("%+v", state)
		}
		if left := logins(lt.T, lt.session); len(left) != 0 {
			lt.Errorf("a login was stored: %v", left)
		}
		leave := lt.lookAtIt()
		time.Sleep(time.Hour)
		leave()
		if lt.want(stepOther); lt.attempts() != 1 {
			lt.Error("tried again without being asked")
		}
		if err := lt.order("retry"); err != nil {
			lt.Fatal(err)
		}
		lt.want(stepScan)
		lt.link(types.JID{User: myPhone.User, Device: 12, Server: myPhone.Server})
		if state := lt.want(stepLinked); state.CanUnlink || *state.Messages != 1 {
			lt.Errorf("%+v", state)
		}
		if err := lt.order("unlink"); !errors.Is(err, errNotNow) {
			lt.Errorf("unlinking a store with older messages: %v", err)
		}
		if lt.want(stepLinked); len(lt.loggedOut) != 0 {
			lt.Error("logged out")
		}
		wantStored(lt.T, lt.store, "OLD", sentChat.User+"|x||")
	})

	// Earlier versions did not note whose messages they stored.
	inLinkTest(t, true, storeOldMessages(t, ""), func(lt *linkTest) {
		if state := lt.want(stepScan); *state.Again != (linkAgain{Messages: 1}) {
			lt.Errorf("%+v", state.Again)
		}
		lt.link(otherPhone)
		wantOwner(lt.T, lt.store, otherPhone.User)
		if lt.want(stepLinked).CanUnlink {
			lt.Error("messages from before could be moved away")
		}
	})
}

func TestUnlinkingTheWrongAccount(t *testing.T) {
	for _, reached := range []bool{true, false} {
		t.Run(fmt.Sprint("WhatsApp hears of it ", reached), func(t *testing.T) {
			_, said := inLinkTest(t, true, func(*MessageStore) {
				for _, name := range []string{"store/notes@home", "store/15550199@s.whatsapp.net"} { // from before
					if err := os.MkdirAll(name, 0o700); err != nil {
						t.Fatal(err)
					}
				}
				if err := os.WriteFile("store/messages.db.bak", []byte("mine"), 0o600); err != nil {
					t.Fatal(err)
				}
			}, func(lt *linkTest) {
				token, _ := os.ReadFile("store/api-token")
				lt.want(stepScan)
				first := lt.link(otherPhone)
				sendEvent(first, liveEvent("THEIRS", sentChat, sentChat, text("not mine")))
				media := mediaPath(sentChat.String(), "a.jpg")
				if err := os.MkdirAll(filepath.Dir(media), 0o700); err != nil {
					lt.Fatal(err)
				}
				if err := os.WriteFile(media, []byte("picture"), 0o600); err != nil {
					lt.Fatal(err)
				}
				taken := filepath.Join(".", "store-other-account-"+time.Now().Format("20060102-150405"))
				if err := os.Mkdir(taken, 0o700); err != nil { // never overwritten
					lt.Fatal(err)
				}
				if !reached {
					lt.set(func() { lt.logoutErr = errors.New("no answer") })
				}
				if err := lt.order("unlink"); err != nil {
					lt.Fatal(err)
				}
				state := lt.want(stepScan)
				if lt.attempts() != 2 || state.CanUnlink || state.Messages != nil || state.Account != nil || state.Chats != nil || state.Again != nil {
					lt.Errorf("%d attempts, %+v", lt.attempts(), state)
				}
				if state.Problem == nil || !strings.Contains(state.Problem.Text, taken+"-2. ") && !strings.HasSuffix(state.Problem.Text, taken+"-2.") {
					lt.Errorf("where did the messages go? %+v", state.Problem)
				}
				if noted := state.Problem != nil && strings.Contains(state.Problem.Text, "Linked devices"); noted == reached {
					lt.Errorf("%+v", state.Problem)
				}
				if status := lt.status(); status != `{"connected":false,"logged_in":false}` {
					lt.Errorf("the API says %s", status)
				}
				if len(lt.loggedOut) != 1 || lt.loggedOut[0] != first {
					lt.Error("not logged out")
				}

				moved := taken + "-2"
				for name, want := range map[string]bool{"messages.db": true, "whatsapp.db": true, sentChat.String() + "/a.jpg": true,
					"api-token": false, "messages.db.bak": false, "notes@home": false, "15550199@s.whatsapp.net": false} {
					_, err := os.Stat(filepath.Join(moved, name))
					if (err == nil) != want {
						lt.Errorf("%s was moved: %v, want %v", name, err == nil, want)
					}
				}
				for _, name := range []string{"messages.db.bak", "notes@home", "15550199@s.whatsapp.net"} {
					if _, err := os.Stat(filepath.Join("store", name)); err != nil {
						lt.Error(err)
					}
				}
				if left, _ := os.ReadDir(taken); len(left) != 0 {
					lt.Errorf("something was put into the folder that was there: %v", left)
				}
				if info, err := os.Stat(moved); err != nil || runtime.GOOS != "windows" && info.Mode().Perm() != 0o700 {
					lt.Errorf("%v, %v", info, err)
				}
				if now, _ := os.ReadFile("store/api-token"); string(now) != string(token) {
					lt.Error("the MCP server would have to read a new token")
				}
				old, err := sql.Open("sqlite", "file:"+filepath.ToSlash(filepath.Join(moved, "messages.db")))
				if err != nil {
					lt.Fatal(err)
				}
				defer old.Close()
				var kept int
				if err := old.QueryRow("SELECT COUNT(*) FROM messages WHERE id = 'THEIRS'").Scan(&kept); err != nil || kept != 1 {
					lt.Errorf("their messages are gone: %d, %v", kept, err)
				}

				// The right account finds an empty store.
				lt.link(myPhone)
				if state := lt.want(stepLinked); *state.Messages != 0 || !state.CanUnlink || state.Problem != nil {
					lt.Errorf("%+v", state)
				}
				wantOwner(lt.T, lt.store, myPhone.User)
				if left := logins(lt.T, lt.session); len(left) != 1 || left[0] != myPhone.String() {
					lt.Errorf("logins: %v", left)
				}
				sendEvent(first, &events.LoggedOut{})
				sendEvent(first, liveEvent("LATE", sentChat, sentChat, text("x")))
				lt.want(stepLinked)
				wantStored(lt.T, lt.store, "LATE", "")
				sendEvent(lt.client(-1), liveEvent("MINE", sentChat, sentChat, text("mine")))
				wantStored(lt.T, lt.store, "MINE", sentChat.User+"|mine||")
			})
			if !strings.Contains(said, "store-other-account-") {
				t.Errorf("the output does not say where the messages are: %q", said)
			}
		})
	}
}

// Without a place for the messages of the other account, the new ones must not join them.
func TestUnlinkingWaitsForAPlaceForTheMessages(t *testing.T) {
	if runtime.GOOS == "windows" || os.Getuid() == 0 {
		t.Skip("needs a folder that cannot be written to")
	}
	// Beside the store there may be no place, such as with a disk of its own.
	inLinkTest(t, true, nil, func(lt *linkTest) {
		lt.want(stepScan)
		sendEvent(lt.link(otherPhone), liveEvent("THEIRS", sentChat, sentChat, text("not mine")))
		if err := os.Chmod(".", 0o500); err != nil {
			lt.Fatal(err)
		}
		if err := lt.order("unlink"); err != nil {
			lt.Fatal(err)
		}
		state := lt.want(stepScan)
		folders, _ := filepath.Glob("store/store-other-account-*/messages.db")
		if len(folders) != 1 || state.Problem == nil || !strings.Contains(state.Problem.Text, filepath.Dir(folders[0])) {
			lt.Errorf("the messages are in %v: %+v", folders, state.Problem)
		}
		if err := os.Chmod(".", 0o700); err != nil {
			lt.Fatal(err)
		}
	})
	inLinkTest(t, true, nil, func(lt *linkTest) {
		lt.want(stepScan)
		sendEvent(lt.link(otherPhone), liveEvent("THEIRS", sentChat, sentChat, text("not mine")))
		if err := os.Chmod("store", 0o500); err != nil {
			lt.Fatal(err)
		}
		err := lt.order("unlink")
		state := lt.want(stepProblem)
		if err != nil || !state.Problem.Retry || !strings.Contains(state.Problem.Text, "could not be moved") || lt.attempts() != 1 {
			lt.Errorf("%v, %+v, %d attempts", err, state.Problem, lt.attempts())
		}
		if status := lt.status(); status != `{"connected":false,"logged_in":false}` {
			lt.Errorf("the API says %s", status)
		}
		lt.order("retry")
		lt.want(stepProblem)
		if err := os.Chmod("store", 0o700); err != nil {
			lt.Fatal(err)
		}
		if err := lt.order("retry"); err != nil {
			lt.Fatal(err)
		}
		lt.want(stepScan)
		wantStored(lt.T, lt.store, "THEIRS", "")
		if folders, _ := filepath.Glob("store-other-account-*/messages.db"); len(folders) != 1 {
			lt.Errorf("the messages are in %v", folders)
		}
	})
}

func TestLinkingByNumber(t *testing.T) {
	inLinkTest(t, true, nil, func(lt *linkTest) {
		lt.want(stepScan)
		time.Sleep(100 * time.Second)
		var help advice
		if err := lt.order("phone", "030 1234"); !errors.As(err, &help) || lt.attempts() != 1 {
			lt.Errorf("%v, %d attempts", err, lt.attempts())
		}
		lt.want(stepScan)
		if err := lt.order("phone", "+1 (555) 010-2890"); err != nil {
			lt.Fatal(err)
		}
		state := lt.want(stepPhone)
		if state.Code != "CODE-0001" || !state.ByNumber || state.QR != nil || lt.attempts() != 2 || lt.numbers[0] != "15550102890" {
			lt.Errorf("%+v, %d attempts for %v", state, lt.attempts(), lt.numbers)
		}
		time.Sleep(159 * time.Second) // it has all of its time
		if state := lt.want(stepPhone); state.Code != "CODE-0001" || len(lt.numbers) != 1 {
			lt.Errorf("%+v, asked %d times", state, len(lt.numbers))
		}
		time.Sleep(2 * time.Second)
		if !lt.want(stepExpired).ByNumber {
			lt.Error("the page goes away from the number")
		}
		if err := lt.order("retry"); err != nil {
			lt.Fatal(err)
		}
		if state := lt.want(stepPhone); state.Code != "CODE-0002" || lt.numbers[1] != lt.numbers[0] {
			lt.Errorf("%+v for %v", state, lt.numbers)
		}
		if err := lt.order("scan"); err != nil {
			lt.Fatal(err)
		}
		if state := lt.want(stepScan); state.Code != "" || state.QR == nil || state.ByNumber {
			lt.Errorf("%+v", state)
		}
		if err := lt.order("scan"); err != nil || lt.attempts() != 4 {
			lt.Errorf("asked for the QR code twice: %v, %d attempts, want 4", err, lt.attempts())
		}

		for _, c := range []struct {
			err   error
			says  string
			again string
		}{
			{whatsmeow.ErrIQBadRequest, "Check the number", stepScan}, // the same number would fail again
			{whatsmeow.ErrIQRateOverLimit, "Wait a while", stepScan},
			{whatsmeow.ErrIQTimedOut, "internet connection", stepPhone},
			{whatsmeow.ErrIQServiceUnavailable, "internet connection", stepPhone},
		} {
			lt.set(func() { lt.phoneErr = fmt.Errorf("synthetic: %w", c.err) })
			if err := lt.order("phone", "15550102890"); err != nil {
				lt.Fatal(err)
			}
			if state := lt.want(stepProblem); !strings.Contains(state.Problem.Text, c.says) || !state.Problem.Retry || !state.ByNumber {
				lt.Errorf("%v: %+v", c.err, state)
			}
			lt.set(func() { lt.phoneErr = nil })
			if err := lt.order("retry"); err != nil {
				lt.Fatal(err)
			}
			if state := lt.want(c.again); state.ByNumber != (c.again == stepPhone) {
				lt.Errorf("%v: %+v", c.err, state)
			}
		}
		lt.link(myPhone)
	})
}

func TestOrdersThatAreImpossibleRightNow(t *testing.T) {
	inLinkTest(t, true, nil, func(lt *linkTest) {
		lt.want(stepScan)
		for _, do := range []string{"retry", "unlink", "", "quit"} {
			if err := lt.order(do); !errors.Is(err, errNotNow) {
				lt.Errorf("%q while a code is shown: %v", do, err)
			}
		}
		// The phone has just agreed, and whatsmeow is saving the login.
		client := lt.client(0)
		if !client.PrePairCallback(myPhone, "", "") {
			lt.Fatal("refused")
		}
		for _, do := range []string{"phone", "scan", "retry"} {
			err := lt.order(do, "15550102890")
			if do != "scan" && !errors.Is(err, errNotNow) || lt.attempts() != 1 {
				lt.Errorf("%q while pairing: %v, %d attempts", do, err, lt.attempts())
			}
		}
		time.Sleep(161 * time.Second) // the codes run out just then
		lt.save(client, myPhone)
		sendEvent(client, &events.PairSuccess{ID: myPhone})
		lt.want(stepLinking)
		for _, do := range []string{"phone", "scan", "retry", "unlink"} {
			if err := lt.order(do, "15550102890"); !errors.Is(err, errNotNow) {
				lt.Errorf("%q after the phone has agreed: %v", do, err)
			}
		}
		sendEvent(client, &events.Connected{})
		lt.shareAll()
		for _, do := range []string{"phone", "scan", "retry", ""} {
			if err := lt.order(do, "15550102890"); !errors.Is(err, errNotNow) {
				lt.Errorf("%q when linked: %v", do, err)
			}
		}
	})
}

func TestWhenThePageEnds(t *testing.T) {
	arrive := func(lt *linkTest, client *whatsmeow.Client) {
		syncHistory(client, lt.store, sentChat, historyItem("H"+strconv.Itoa(int(lt.store.histories.Load())), types.EmptyJID, text("a")))
	}
	inLinkTest(t, true, nil, func(lt *linkTest) {
		lt.want(stepScan)
		leave := lt.lookAtIt()
		client := lt.link(myPhone)
		arrive(lt, client)
		time.Sleep(59 * time.Second)
		if lt.want(stepLinked).Settled {
			lt.Error("more of the history may come")
		}
		time.Sleep(3 * time.Second)
		if !lt.want(stepLinked).Settled {
			lt.Error("the page still waits for more")
		}
		time.Sleep(10 * time.Minute)
		if !lt.pageEnd().IsZero() {
			lt.Fatal("the page ended although somebody looks at it")
		}
		leave()
		left := time.Now()
		time.Sleep(59 * time.Second)
		if !lt.pageEnd().IsZero() {
			lt.Error("the page ended too early")
		}
		time.Sleep(3 * time.Second)
		if took := lt.pageEnd().Sub(left); took < 59*time.Second || took > 62*time.Second {
			lt.Errorf("the page ended %v after the last question", took)
		}
		if !lt.want(stepLinked).Over {
			lt.Error("the page would say that the bridge has stopped")
		}
		if !strings.Contains(lt.output(), "keeps running") {
			lt.Errorf("said %q", lt.output())
		}
		sendEvent(client, liveEvent("AFTER", sentChat, sentChat, text("x")))
		wantStored(lt.T, lt.store, "AFTER", sentChat.User+"|x||")
		if !strings.Contains(lt.output(), "AFTER") {
			lt.Error("the usual lines do not come back")
		}
	})
	inLinkTest(t, true, nil, func(lt *linkTest) { // without any history
		lt.want(stepScan)
		leave := lt.lookAtIt()
		lt.link(myPhone)
		leave()
		time.Sleep(62 * time.Second)
		if lt.pageEnd().IsZero() {
			lt.Error("the page goes on although nobody looks at it")
		}
	})
	inLinkTest(t, true, nil, func(lt *linkTest) {
		lt.want(stepScan)
		defer lt.lookAtIt()()
		client := lt.link(myPhone)
		arrive(lt, client)
		linked := time.Now()
		time.Sleep(119 * time.Minute)
		if !lt.pageEnd().IsZero() {
			lt.Error("the page ended too early")
		}
		time.Sleep(2 * time.Minute)
		if took := lt.pageEnd().Sub(linked); took < 2*time.Hour || took > 2*time.Hour+2*time.Second {
			lt.Errorf("the page ended after %v", took)
		}
		sendEvent(client, liveEvent("AFTER", sentChat, sentChat, text("x")))
		wantStored(lt.T, lt.store, "AFTER", sentChat.User+"|x||") // and the bridge goes on
	})
}

// The API belongs to the client that was linked, not to one that waits for a phone.
func TestTheAPIFollowsTheLinkedClient(t *testing.T) {
	inLinkTest(t, true, nil, func(lt *linkTest) {
		lt.want(stepScan)
		idle := lt.api.handler.Load()
		if code, body := postTo(lt.T, lt.api, "/api/send", `{"recipient":"15550100","message":"x"}`); code != http.StatusInternalServerError || !strings.Contains(body, "Not connected") {
			lt.Errorf("sending while linking: %d %s", code, body)
		}
		lt.agree(lt.client(0), myPhone)
		if lt.want(stepLinking); lt.api.handler.Load() != idle {
			lt.Error("the API changed before WhatsApp connected")
		}
		sendEvent(lt.client(0), &events.Connected{})
		if lt.shareAll(); lt.api.handler.Load() == idle {
			lt.Error("the API still answers for nobody")
		}
	})
}

// A real server, with a real request that waits while it ends.
func TestThePageServerEndsAfterTheLastAnswer(t *testing.T) {
	board := newLinkBoard()
	newAddress, end, err := servePage(board, func(context.Context, linkOrder) error { return nil }, func() pickList { return pickList{} })
	if err != nil {
		t.Fatal(err)
	}
	address, key, _ := strings.Cut(newAddress(), "/#")
	if !regexp.MustCompile(`^http://127\.0\.0\.1:\d+$`).MatchString(address) {
		t.Fatalf("the address is %s", address)
	}
	transport := &http.Transport{}
	defer transport.CloseIdleConnections()
	client := &http.Client{Transport: transport, Timeout: 10 * time.Second}
	send := func(method, path string, header ...string) (int, string) {
		request, _ := http.NewRequest(method, address+path, nil)
		request.Header.Set(header[0], header[1])
		answer, err := client.Do(request)
		if err != nil {
			return 0, err.Error()
		}
		defer answer.Body.Close()
		body, _ := io.ReadAll(answer.Body)
		return answer.StatusCode, string(body)
	}
	code, body := send("POST", "/session", "X-Link-Key", key)
	var got struct{ Session string }
	if json.Unmarshal([]byte(body), &got); code != http.StatusOK || got.Session == "" {
		t.Fatalf("%d %s", code, body)
	}
	last := make(chan string, 1)
	go func() {
		_, body := send("GET", "/state?seen=1&after="+strconv.Itoa(board.now().Version), "X-Link-Session", got.Session)
		last <- body
	}()
	waitUntil(t, "the request", board.watched)
	start := time.Now()
	end()
	end() // once is enough
	if body := <-last; !strings.Contains(body, `"step":"starting"`) {
		t.Errorf("the request that waited gets %q", body)
	}
	if took := time.Since(start); took > 2*time.Second {
		t.Errorf("took %v", took)
	}
	if code, body := send("GET", "/", "X", "y"); code != 0 {
		t.Errorf("still there: %d %s", code, body)
	}
}

// linkByTerminal puts the terminal in front of a linker. type_ types a line.
func (lt *linkTest) front(browser bool, columns, rows int) (typeLine func(string), opened chan error, over func()) {
	lines, opened, done := make(chan string), make(chan error, 1), make(chan struct{})
	front := &linkFront{board: lt.board, do: lt.do, chats: lt.picks, lines: lines, browser: browser, cursor: true,
		giveUp: func(end ending) { tell(lt.trouble, end) }, size: func() (int, int) { return columns, rows }}
	if columns < 0 {
		front.lines = nil
	}
	front.greet()
	go func() { front.run(opened, lt.over); close(done) }()
	synctest.Wait()
	return func(line string) { lines <- line + "\n"; synctest.Wait() }, opened, func() { <-done }
}

// since returns what was said since the last call.
func (lt *linkTest) since(mark *int) string {
	lt.Helper()
	synctest.Wait()
	said := lt.output()
	news := said[*mark:]
	*mark = len(said)
	return news
}

func wantSaid(t *testing.T, said string, want ...string) {
	t.Helper()
	for _, want := range want {
		if !strings.Contains(said, want) {
			t.Errorf("%q is not in the output:\n%s", want, said)
		}
	}
}

func TestLinkingInTheTerminal(t *testing.T) {
	_, said := inLinkTest(t, false, storeOldMessages(t, myPhone.User), func(lt *linkTest) {
		lt.closePage = nil
		mark := 0
		typeLine, _, over := lt.front(false, 80, 50)
		wantSaid(lt.T, lt.since(&mark), "\nsaidinchat\n\nSending is on (WHATSAPP_READ_ONLY=1 turns it off)\n\nsaidinchat is unofficial, so there's some risk to your account.\nDon't link a number you can't afford to lose.\n",
			"Your stored messages stay (1 message). Link the number ending in 2890 again.", "just Enter for a QR code: ")
		time.Sleep(10 * time.Minute)
		if lt.attempts() != 0 {
			lt.Error("codes run out while nobody has asked for one")
		}
		typeLine("12")
		if said := lt.since(&mark); !strings.Contains(said, "8 to 15 digits") || !strings.Contains(said, "just Enter for a QR code: ") || lt.attempts() != 0 {
			lt.Errorf("said %q", said)
		}
		typeLine("+1 555 010 2890")
		wantSaid(lt.T, lt.since(&mark), "Link with phone number instead", "No text message", "    CODE-0001\n", "Press Enter for a QR code instead.\n")
		time.Sleep(161 * time.Second)
		wantSaid(lt.T, lt.since(&mark), "The code has run out. Press Enter for a new code.\n")
		typeLine("")
		wantSaid(lt.T, lt.since(&mark), "    CODE-0002\n")
		lt.set(func() { lt.offline = errors.New("no such host") })
		sendEvent(lt.client(-1), &events.Disconnected{})
		wantSaid(lt.T, lt.since(&mark), "no connection to WhatsApp", "Press Enter to try again.")
		lt.set(func() { lt.offline = nil })
		typeLine("")
		lt.want(stepPhone)
		lt.agree(lt.client(-1), otherPhone)
		wantSaid(lt.T, lt.since(&mark), "belong to the number ending in 2890, and this was the one ending in 1111", "rename the folder "+lt.want(stepOther).Store)

		typeLine("") // now a QR code
		lt.want(stepScan)
		said := lt.since(&mark)
		code, _ := qrRows(codesFrom(lt.client(-1), 1).Codes[0])
		picture := drawQR(code, true)
		wantSaid(lt.T, said, "Scan this in WhatsApp > Linked devices > Link a device:\n"+strings.Join(picture, "\n")+"\n")
		time.Sleep(61 * time.Second)
		next, _ := qrRows(codesFrom(lt.client(-1), 2).Codes[1])
		up := fmt.Sprintf("\x1b[%dA\r\x1b[J", len(picture)+1)
		wantSaid(lt.T, lt.since(&mark), up+"Scan this in WhatsApp > Linked devices > Link a device:\n"+strings.Join(drawQR(next, true), "\n")+"\n")
		typeLine("") // moves the cursor
		time.Sleep(20 * time.Second)
		wantSaid(lt.T, lt.since(&mark), fmt.Sprintf("\x1b[%dA\r\x1b[J", len(picture)+2)+"Scan this")

		lt.agree(lt.client(-1), myPhone)
		wantSaid(lt.T, lt.since(&mark), up+"Your phone has agreed")
		sendEvent(lt.client(-1), &events.Connected{})
		wantSaid(lt.T, lt.since(&mark), "\nLinked, number ending in 2890.\n", clearLine+"1 chat, 1 message so far")
		sendEvent(lt.client(-1), liveEvent("M", sentChat, sentChat, text("x")))
		time.Sleep(time.Second)
		if said := lt.since(&mark); said != clearLine+"1 chat, 2 messages so far. Leave this running." {
			lt.Errorf("said %q", said)
		}
		syncHistory(lt.client(-1), lt.store, sentChat, historyItem("H", types.EmptyJID, text("a")))
		time.Sleep(59 * time.Second)
		if said := lt.since(&mark); strings.Contains(said, "keeps running") {
			lt.Error("the terminal goes back to the usual too early")
		}
		time.Sleep(5 * time.Second)
		wantSaid(lt.T, lt.since(&mark), "\nThe bridge keeps running and receives new messages. Press Ctrl+C to stop it.\n")
		lt.stop <- os.Interrupt
		over()
	})
	if strings.Contains(said, "INFO") {
		t.Errorf("lines of the library tear it apart: %q", said)
	}
}

// Without a page, too, there is a way back from a link with the wrong account.
func TestUnlinkingInTheTerminal(t *testing.T) {
	inLinkTest(t, false, nil, func(lt *linkTest) {
		lt.closePage = nil
		mark := 0
		typeLine, _, over := lt.front(false, 80, 50)
		typeLine("15550101111")
		lt.want(stepPhone)
		typeLine("") // the QR code instead
		lt.want(stepScan)
		wantSaid(lt.T, lt.since(&mark), "Scan this in WhatsApp")
		lt.link(otherPhone)
		wantSaid(lt.T, lt.since(&mark), "\nLinked, number ending in 1111.\nIf that is the wrong account, type unlink and press Enter.\n")
		typeLine("something else")
		lt.want(stepLinked)
		typeLine("Unlink")
		lt.want(stepScan)
		wantSaid(lt.T, lt.since(&mark), "Unlinking...", "What came with the other account is now in ", "Scan this in WhatsApp")
		lt.link(myPhone)
		wantOwner(lt.T, lt.store, myPhone.User)
		lt.stop <- os.Interrupt
		over()
	})
}

// whatsmeow connects with the new login while the end of the pairing is still being noted.
func TestALogoutWhileAPhoneAgrees(t *testing.T) {
	inLinkTest(t, true, nil, func(lt *linkTest) {
		lt.want(stepScan)
		client := lt.client(0)
		if !client.PrePairCallback(myPhone, "android", "") {
			lt.Fatal("refused")
		}
		lt.save(client, myPhone)
		go client.DangerousInternals().DispatchEvent(&events.LoggedOut{Reason: events.ConnectFailureLoggedOut, OnConnect: true})
		synctest.Wait()
		client.DangerousInternals().DispatchEvent(&events.PairSuccess{ID: myPhone})
		if code := <-lt.ended; code != exitNeedsLink {
			lt.Errorf("exit code %d, want %d", code, exitNeedsLink)
		}
		if state := lt.want(stepProblem); state.Problem.Retry || !strings.Contains(state.Problem.Text, "logged") {
			lt.Errorf("%+v", state.Problem)
		}
		lt.ended <- exitNeedsLink
	})
}

// A login can be stored although the pairing fails right after it, for example on a full disk.
func TestALoginThatDidNotWorkIsForgotten(t *testing.T) {
	inLinkTest(t, true, nil, func(lt *linkTest) {
		lt.want(stepScan)
		client := lt.client(0)
		client.PrePairCallback(myPhone, "android", "")
		lt.save(client, myPhone)
		sendEvent(client, &events.PairError{ID: myPhone, Error: errors.New("disk full")})
		lt.want(stepProblem)
		if left := logins(lt.T, lt.session); len(left) != 0 {
			lt.Errorf("logins: %v", left)
		}
		saveLogin(lt.T, lt.session, otherPhone) // it could not even be deleted
		lt.order("retry")
		lt.want(stepScan)
		lt.link(myPhone)
		if left := logins(lt.T, lt.session); len(left) != 1 || left[0] != myPhone.String() {
			lt.Errorf("logins: %v", left)
		}
	})
}

// An agent may be sending a large file at that moment.
func TestUnlinkingDoesNotWaitForWhatHangs(t *testing.T) {
	inLinkTest(t, true, nil, func(lt *linkTest) {
		lt.want(stepScan)
		lt.link(otherPhone)
		store := lt.store
		if !store.begin() {
			lt.Fatal("the store has ended")
		}
		go func() {
			defer store.done()
			deliverMessage(hangingSender{}, store, sentToPN, "1", text("x"), noChatName, noTwin, waLog.Noop)
		}()
		if err := lt.order("unlink"); err != nil {
			lt.Fatal(err)
		}
		time.Sleep(time.Second)
		lt.want(stepScan)

		lt.link(otherPhone)
		store = lt.store
		store.begin() // and something that never ends
		start := time.Now()
		lt.order("unlink")
		for lt.board.now().Step != stepScan && time.Since(start) < time.Minute {
			time.Sleep(time.Second)
		}
		if took := time.Since(start); took > 12*time.Second {
			lt.Errorf("took %v", took)
		}
	})
}

type hangingSender struct{}

func (hangingSender) SendMessage(ctx context.Context, _ types.JID, _ *waProto.Message, _ ...whatsmeow.SendRequestExtra) (whatsmeow.SendResponse, error) {
	<-ctx.Done()
	return whatsmeow.SendResponse{}, ctx.Err()
}

func TestAWindowThatIsTooSmallForTheCode(t *testing.T) {
	inLinkTest(t, false, nil, func(lt *linkTest) {
		lt.closePage = nil
		mark := 0
		typeLine, _, over := lt.front(false, 80, 24)
		lt.since(&mark)
		typeLine("")
		state := lt.want(stepScan)
		width := len(state.QR) + 8
		said := lt.since(&mark)
		wantSaid(lt.T, said, "80 columns and 24 rows", fmt.Sprintf("needs %d by %d", width, (width+1)/2+3), "needs 65 by 36", "just Enter for a QR code: ")
		if strings.Contains(said, "█") {
			lt.Error("drawn all the same")
		}
		time.Sleep(61 * time.Second)
		if said := lt.since(&mark); said != "" {
			lt.Errorf("said %q with the next code", said)
		}
		typeLine("15550102890")
		wantSaid(lt.T, lt.since(&mark), "CODE-0001")
		lt.stop <- os.Interrupt
		over()
	})
}

func TestTheBrowserAndTheTerminal(t *testing.T) {
	// The usual way needs nothing in the terminal.
	inLinkTest(t, true, nil, func(lt *linkTest) {
		mark := 0
		typeLine, opened, over := lt.front(true, 80, 50)
		opened <- nil
		if said := lt.since(&mark); said != "\nsaidinchat\n\nSending is on (WHATSAPP_READ_ONLY=1 turns it off)\n\nYour browser opens to link WhatsApp. If it doesn't, press Enter and link here instead.\nLeave this terminal open.\n" {
			lt.Errorf("said %q", said)
		}
		lt.lookAtIt()()
		sendEvent(lt.client(0), &events.Disconnected{})
		lt.want(stepProblem)
		lt.order("retry")
		lt.want(stepScan)
		if said := lt.since(&mark); strings.Contains(said, "Enter") {
			lt.Errorf("said %q", said)
		}
		commands := commandsFor("linux", "/srv/whatsapp-mcp-server", "uv", nil)
		lt.board.change(func(s *linkState) { s.Commands = &commands })
		lt.link(myPhone)
		if said := lt.since(&mark); said != "\nLinked, number ending in 2890.\nIf that is the wrong account, type unlink and press Enter.\n"+
			"Choose on the page which chats your agent can read. Press Enter to do it here instead.\n\n"+
			"The page has the command for your agent. Press Enter to see it here.\n\n" {
			lt.Errorf("said %q", said)
		}
		typeLine("")
		wantSaid(lt.T, lt.since(&mark), "To connect your agent, run this in a second terminal:\n\ncd ", "claude mcp add", "codex mcp add")
		lt.stop <- os.Interrupt
		over()
	})
	// The browser cannot start, or Enter.
	for _, fails := range []bool{true, false} {
		inLinkTest(t, true, nil, func(lt *linkTest) {
			mark := 0
			typeLine, opened, over := lt.front(true, 80, 50)
			lt.since(&mark)
			if fails {
				opened <- errors.New("no browser")
			} else {
				opened <- nil
				typeLine("")
			}
			wantSaid(lt.T, lt.since(&mark), "saidinchat is unofficial", "just Enter for a QR code: ")
			typeLine("")
			wantSaid(lt.T, lt.since(&mark), "Scan this in WhatsApp")
			if lt.attempts() != 1 {
				lt.Errorf("%d attempts, want the one with the code on the page", lt.attempts())
			}
			lt.stop <- os.Interrupt
			over()
		})
	}
}

// Somebody runs the bridge in a terminal but gives it no input. It shows a QR code and ends.
func TestATerminalWithoutInput(t *testing.T) {
	_, said := inLinkTest(t, false, nil, func(lt *linkTest) {
		lt.closePage = nil
		_, _, over := lt.front(false, -1, 0)
		lt.want(stepScan)
		time.Sleep(161 * time.Second)
		if code := <-lt.ended; code != 1 {
			lt.Errorf("exit code %d", code)
		}
		over()
		lt.ended <- 1
	})
	wantSaid(t, said, "Scan this in WhatsApp", "The code has run out. Start the bridge again to get a new QR code")
	if strings.Contains(said, "Enter") {
		t.Errorf("asks for a key: %q", said)
	}
}

func TestDrawnCodesCanBeRead(t *testing.T) {
	code, err := qrRows("https://wa.me/settings/linked_devices#synthetic")
	if err != nil {
		t.Fatal(err)
	}
	for _, colours := range []bool{true, false} {
		lines := drawQR(code, colours)
		size := len(code) + 2*quietZone
		if len(lines) != (size+1)/2 {
			t.Fatalf("%d lines", len(lines))
		}
		for y := range size {
			line := strings.TrimSuffix(strings.TrimPrefix(lines[y/2], "\x1b[38;5;16;48;5;231m"), "\x1b[0m")
			marks := []rune(line)
			if len(marks) != size {
				t.Fatalf("%d columns, want %d", len(marks), size)
			}
			for x, mark := range marks {
				full := mark == '█' || mark == '▀' && y%2 == 0 || mark == '▄' && y%2 == 1
				dark := full == colours
				inside := x >= quietZone && x < size-quietZone && y >= quietZone && y < size-quietZone
				if want := inside && code[y-quietZone][x-quietZone] == '1'; dark != want {
					t.Fatalf("colours %v: module %d, %d is dark: %v", colours, x, y, dark)
				}
			}
		}
	}
}

type countedTxns struct {
	waStore.EventBuffer
	n int
}

func (c *countedTxns) DoDecryptionTxn(ctx context.Context, fn func(context.Context) error) error {
	c.n++
	return c.EventBuffer.DoDecryptionTxn(ctx, fn)
}

// Between the scan and the first chat, whatsmeow stores 812 keys. One by one that took up to 20
// seconds on a busy disk.
func TestTheFirstKeysAreStoredAtOnce(t *testing.T) {
	device := newTestClient(t).Store
	counted := &countedTxns{EventBuffer: device.EventBuffer}
	device.EventBuffer = counted
	watchSession(device, make(chan ending, 1))
	keys, err := device.PreKeys.GetOrGenPreKeys(context.Background(), 812)
	if err != nil || len(keys) != 812 || counted.n != 1 {
		t.Fatalf("%d keys in %d transactions, %v", len(keys), counted.n, err)
	}
	if err := device.PreKeys.MarkPreKeysAsUploaded(context.Background(), keys[811].KeyID); err != nil {
		t.Fatal(err)
	}
	if n, err := device.PreKeys.UploadedPreKeyCount(context.Background()); n != 812 || err != nil {
		t.Errorf("%d keys are stored, %v", n, err)
	}
	// Later ones may meet a message that needs a key, too, and each would wait for the other.
	if keys, err := device.PreKeys.GetOrGenPreKeys(context.Background(), whatsmeow.WantedPreKeyCount); err != nil || len(keys) != whatsmeow.WantedPreKeyCount || counted.n != 1 {
		t.Errorf("%d keys in %d transactions, %v", len(keys), counted.n-1, err)
	}
}

// Without a network the next failure can be there before the terminal has looked at the state in
// between. The person has asked for something, so the terminal has to say it again.
func TestTheTerminalSaysTheSameProblemAgain(t *testing.T) {
	fail := func(s *linkState) { s.Problem = &linkProblem{Text: "There is no connection.", Retry: true} }
	for _, typed := range []string{"+1 555 010 2890", ""} {
		board := newLinkBoard()
		front := &linkFront{board: board, lines: make(chan string), size: func() (int, int) { return 100, 50 }, do: func(context.Context, linkOrder) error {
			board.step(stepPhone, nil)
			board.step(stepProblem, fail)
			return nil
		}}
		said := captureStdout(t, func() {
			board.step(stepProblem, fail)
			front.show(board.now())
			front.typed(typed)
			front.show(board.now())
			front.show(board.now())
		})
		if n := strings.Count(said, "There is no connection. Press Enter to try again."); n != 2 {
			t.Errorf("%q: said %d times:\n%s", typed, n, said)
		}
	}
}
