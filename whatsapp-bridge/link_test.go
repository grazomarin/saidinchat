package main

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"go.mau.fi/whatsmeow/proto/waAdv"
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
}

// Installations from before get their owner with the next start.
func TestTheStoreRemembersWhoseMessagesItHolds(t *testing.T) {
	store := newTestStore(t)
	wantOwner(t, store, "")
	client := newTestClient(t)
	handle := eventHandler(client, store, nil, waLog.Noop, make(chan struct{}, 1), make(chan ending, 1))
	handle(&events.Connected{})
	waitUntil(t, "the owner", func() bool { owner, _ := store.Owner(); return owner != "" })
	wantOwner(t, store, client.Store.ID.User)

	// Nothing is stored yet, so another account may still take the store over.
	handle(&events.PairSuccess{ID: otherPhone})
	wantOwner(t, store, otherPhone.User)
	handle(liveEvent("M", sentChat, sentChat, text("x")))
	handle(&events.PairSuccess{ID: myPhone})
	wantOwner(t, store, otherPhone.User)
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

func quoteJSON(text string) string {
	quoted, _ := json.Marshal(text)
	return string(quoted)
}
