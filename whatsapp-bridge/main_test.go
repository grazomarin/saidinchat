package main

import (
	"bytes"
	"compress/zlib"
	"context"
	"crypto/aes"
	"crypto/cipher"
	"crypto/hkdf"
	"crypto/sha256"
	"database/sql"
	"encoding/binary"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"sync/atomic"
	"testing"
	"testing/iotest"
	"time"
	"unicode"
	"unicode/utf8"

	"go.mau.fi/whatsmeow"
	"go.mau.fi/whatsmeow/appstate"
	waBinary "go.mau.fi/whatsmeow/binary"
	waProto "go.mau.fi/whatsmeow/binary/proto"
	"go.mau.fi/whatsmeow/proto/waAdv"
	"go.mau.fi/whatsmeow/proto/waCommon"
	"go.mau.fi/whatsmeow/proto/waE2E"
	"go.mau.fi/whatsmeow/proto/waHistorySync"
	"go.mau.fi/whatsmeow/proto/waWeb"
	waStore "go.mau.fi/whatsmeow/store"
	"go.mau.fi/whatsmeow/store/sqlstore"
	"go.mau.fi/whatsmeow/types"
	"go.mau.fi/whatsmeow/types/events"
	waLog "go.mau.fi/whatsmeow/util/log"
	"google.golang.org/protobuf/proto"
)

// The bridge itself, for tests that start it as a program of its own.
func TestMain(m *testing.M) {
	if os.Getenv("BRIDGE_TEST_RUN") != "" {
		main()
		os.Exit(0)
	}
	// The settings of whoever runs the tests. With WHATSAPP_STORE among them, the
	// tests would log out the real account and write into its messages.
	for _, setting := range os.Environ() {
		if name, _, _ := strings.Cut(setting, "="); strings.HasPrefix(name, "WHATSAPP_") {
			os.Unsetenv(name)
		}
	}
	os.Exit(m.Run())
}

func TestTheTestsIgnoreTheOwnersSettings(t *testing.T) {
	program, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	real := t.TempDir()
	cmd := exec.Command(program, "-test.run=^(TestStoreMessageKeepsTranscription|TestLogoutForgetsTheSession)$")
	cmd.Env = append(os.Environ(), "WHATSAPP_STORE="+real, "WHATSAPP_READ_ONLY=1")
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Errorf("the tests fail with these settings: %v\n%s", err, out)
	}
	if left, err := os.ReadDir(real); err != nil || len(left) != 0 {
		t.Errorf("the tests wrote to the real store: %v, %v", left, err)
	}
}

// messages.transcription is added and written by the MCP server
// (transcribe.py), not by the bridge.
func TestStoreMessageKeepsTranscription(t *testing.T) {
	t.Chdir(t.TempDir())
	store, err := NewMessageStore()
	if err != nil {
		t.Fatalf("NewMessageStore: %v", err)
	}
	defer store.Close()
	if _, err := store.db.Exec("ALTER TABLE messages ADD COLUMN transcription TEXT"); err != nil {
		t.Fatalf("add transcription column: %v", err)
	}

	ts := time.Unix(1_700_000_000, 0)
	chat := "14155550001@s.whatsapp.net"
	if err := store.StoreChat(chat, "c", ts); err != nil {
		t.Fatalf("StoreChat: %v", err)
	}
	put := func(url string) {
		t.Helper()
		if err := store.StoreMessage("ID1", chat, "14155550001", "", ts, false,
			"audio", "ID1_audio.ogg", url, "/v/p", nil, nil, nil, 10); err != nil {
			t.Fatalf("StoreMessage: %v", err)
		}
	}

	put("https://a")
	if _, err := store.db.Exec("UPDATE messages SET transcription = 'salam' WHERE id = 'ID1'"); err != nil {
		t.Fatalf("set transcription: %v", err)
	}
	put("https://b")

	var transcription sql.NullString
	var url string
	if err := store.db.QueryRow("SELECT transcription, url FROM messages WHERE id = 'ID1'").
		Scan(&transcription, &url); err != nil {
		t.Fatalf("read back: %v", err)
	}
	if transcription.String != "salam" {
		t.Errorf("transcription = %q after re-store, want %q", transcription.String, "salam")
	}
	if url != "https://b" {
		t.Errorf("url = %q after re-store, want the refreshed %q", url, "https://b")
	}
}

// bareUser must strip everything from '@' onward so the history-sync sender
// column matches the live path's bare user (msg.Info.Sender.User).
func TestBareUser(t *testing.T) {
	cases := []struct{ in, want string }{
		{"14155550001@s.whatsapp.net", "14155550001"},
		{"100000000000002@lid", "100000000000002"},
		{"12345@g.us", "12345"},
		{"14155550001", "14155550001"}, // already bare
		{"", ""},
		{"@only", ""},
	}
	for _, c := range cases {
		if got := bareUser(c.in); got != c.want {
			t.Errorf("bareUser(%q) = %q, want %q", c.in, got, c.want)
		}
	}
}

func TestSanitizeFilenameComponent(t *testing.T) {
	cases := []struct{ in, want string }{
		{"ABC123", "ABC123"},
		{"a-b_c", "a-b_c"},
		{"a/b", "a_b"},
		{"a:b", "a_b"},
		{"a.b", "a_b"},
		{"3EB0F/../x", "3EB0F____x"},
		{"", ""},
	}
	for _, c := range cases {
		if got := sanitizeFilenameComponent(c.in); got != c.want {
			t.Errorf("sanitizeFilenameComponent(%q) = %q, want %q", c.in, got, c.want)
		}
	}
}

func TestUniqueMediaFilename(t *testing.T) {
	cases := []struct{ id, filename, want string }{
		{"3EB0ABC", "image_20260704_120000.jpg", "3EB0ABC_image_20260704_120000.jpg"},
		{"A/B", "video_x.mp4", "A_B_video_x.mp4"},
		{"", "image_x.jpg", "image_x.jpg"}, // no id -> unchanged
		{"ID", "", ""},                     // no filename -> unchanged
	}
	for _, c := range cases {
		if got := uniqueMediaFilename(c.id, c.filename); got != c.want {
			t.Errorf("uniqueMediaFilename(%q, %q) = %q, want %q", c.id, c.filename, got, c.want)
		}
	}

	// Core property (H3): two distinct message IDs sharing the same base
	// filename (the same-second collision case) must yield distinct filenames.
	base := "image_20260704_120000.jpg"
	if a, b := uniqueMediaFilename("MSGA", base), uniqueMediaFilename("MSGB", base); a == b {
		t.Errorf("expected distinct filenames for distinct ids, both = %q", a)
	}
}

// The sender of a document chooses its file name.
func TestUniqueMediaFilenameStaysInTheChatFolder(t *testing.T) {
	long := strings.Repeat("ş", 300) + ".pdf"
	cases := []struct{ in, want string }{
		{"report.pdf", "ID1_report.pdf"},
		{"Müqavilə (son).pdf", "ID1_Müqavilə (son).pdf"},
		{"../../../../.ssh/authorized_keys", "ID1_authorized_keys"},
		{"/../../evil.sh", "ID1_evil.sh"},
		{`..\..\Startup\evil.bat`, "ID1_evil.bat"},
		{"a:b?.pdf", "ID1_a_b_.pdf"},
		{"line\nbreak\x00.pdf", "ID1_line_break_.pdf"},
		{"trailing. . ", "ID1_trailing"},
		{"..", "ID1_file"},
		{"dir/", "ID1_file"},
	}
	for _, c := range cases {
		if got := uniqueMediaFilename("ID1", c.in); got != c.want {
			t.Errorf("uniqueMediaFilename(%q) = %q, want %q", c.in, got, c.want)
		}
	}
	got := uniqueMediaFilename("ID1", long)
	if len(got) > 200 || !strings.HasSuffix(got, "ş.pdf") || !utf8.ValidString(got) {
		t.Errorf("long name became %d bytes ending %q", len(got), got[max(0, len(got)-12):])
	}
}

func TestMediaPathStaysInTheChatFolder(t *testing.T) {
	want := filepath.Join("store", "15550001@s.whatsapp.net", "authorized_keys")
	if got := mediaPath("15550001@s.whatsapp.net", "ID1_../../../.ssh/authorized_keys"); got != want {
		t.Errorf("got %q, want %q", got, want)
	}
	for _, jid := range []string{"../../x", `..\..\x`, "/etc"} {
		if dir := filepath.Dir(mediaPath(jid, "a.pdf")); filepath.Dir(dir) != "store" {
			t.Errorf("chat %q is filed in %q, want a folder directly under store", jid, dir)
		}
	}
	// Files already on disk keep their names.
	if got, want := mediaPath("1:2@lid", "ID1_a: b?.pdf"), filepath.Join("store", "1_2@lid", "ID1_a: b?.pdf"); got != want {
		t.Errorf("got %q, want %q", got, want)
	}
}

// latestValidTimestamp underpins H2b: the chat's last_message_time is the max
// valid timestamp across the whole conversation, ignoring zero values, and does
// not depend on the position of the newest element.
func TestLatestValidTimestamp(t *testing.T) {
	var zero time.Time
	t1 := time.Unix(1_600_000_000, 0)
	t2 := time.Unix(1_700_000_000, 0)
	t3 := time.Unix(1_650_000_000, 0)

	cases := []struct {
		name string
		in   []time.Time
		want time.Time
	}{
		{"empty", nil, zero},
		{"all zero", []time.Time{zero, zero}, zero},
		{"single", []time.Time{t1}, t1},
		{"max not first", []time.Time{t1, t2, t3}, t2},
		{"zeros ignored", []time.Time{zero, t3, zero, t1}, t3},
	}
	for _, c := range cases {
		if got := latestValidTimestamp(c.in); !got.Equal(c.want) {
			t.Errorf("%s: latestValidTimestamp(%v) = %v, want %v", c.name, c.in, got, c.want)
		}
	}
}

// buildRetryMessageInfo reconstructs the types.MessageInfo that
// SendMediaRetryReceipt needs from the stored columns. For a group the stored
// bare sender must become the participant JID (user@s.whatsapp.net) while Chat
// stays the @g.us JID; for a 1:1 the peer JID is enough. A group row with no
// stored sender, or an empty message ID, is an error.
func TestBuildRetryMessageInfo(t *testing.T) {
	ts := time.Unix(1_700_000_000, 0)

	// 1:1 chat: Chat is the peer, IsGroup false.
	info, err := buildRetryMessageInfo("3EB0ABC", "14155550001@s.whatsapp.net", "14155550001", false, ts)
	if err != nil {
		t.Fatalf("1:1: unexpected error: %v", err)
	}
	if info.ID != "3EB0ABC" || !info.Timestamp.Equal(ts) {
		t.Errorf("1:1: ID/Timestamp = %q/%v, want 3EB0ABC/%v", info.ID, info.Timestamp, ts)
	}
	if info.IsGroup {
		t.Errorf("1:1: IsGroup = true, want false")
	}
	if info.Chat.User != "14155550001" || info.Chat.Server != types.DefaultUserServer {
		t.Errorf("1:1: Chat = %s, want 14155550001@%s", info.Chat, types.DefaultUserServer)
	}

	// Group chat: Chat is @g.us, Sender is the participant on the user server.
	info, err = buildRetryMessageInfo("3EB0DEF", "120363000000000000@g.us", "14155550002", false, ts)
	if err != nil {
		t.Fatalf("group: unexpected error: %v", err)
	}
	if !info.IsGroup {
		t.Errorf("group: IsGroup = false, want true")
	}
	if info.Chat.Server != types.GroupServer {
		t.Errorf("group: Chat.Server = %q, want %q", info.Chat.Server, types.GroupServer)
	}
	if info.Sender.User != "14155550002" || info.Sender.Server != types.DefaultUserServer {
		t.Errorf("group: Sender = %s, want 14155550002@%s", info.Sender, types.DefaultUserServer)
	}

	// Error: group message with no stored sender can't form a participant.
	if _, err := buildRetryMessageInfo("3EB0GHI", "120363000000000000@g.us", "", false, ts); err == nil {
		t.Errorf("group with empty sender: expected error, got nil")
	}

	// Error: empty message ID.
	if _, err := buildRetryMessageInfo("", "14155550001@s.whatsapp.net", "14155550001", false, ts); err == nil {
		t.Errorf("empty message ID: expected error, got nil")
	}

	// Error: malformed chat JID (too many dots in the user part).
	if _, err := buildRetryMessageInfo("3EB0JKL", "a.b.c@s.whatsapp.net", "x", false, ts); err == nil {
		t.Errorf("malformed chat JID: expected error, got nil")
	}
}

func TestFatalExit(t *testing.T) {
	cases := []struct {
		name string
		evt  interface{}
		code int
	}{
		{"rejected as outdated", &events.ClientOutdated{}, exitOutdated},
		{"logged out", &events.LoggedOut{}, exitNeedsLink},
		{"replaced by a second copy", &events.StreamReplaced{}, 1},
		{"unknown refusal", &events.ConnectFailure{Reason: 400}, 1},
		{"banned for a while", &events.TemporaryBan{Code: 101, Expire: time.Hour}, 1},
		{"login token not renewed", &events.CATRefreshError{Error: errors.New("test")}, 1},
		{"ordinary event", &events.Connected{}, 0},
		{"connection lost, whatsmeow reconnects", &events.Disconnected{}, 0},
	}
	for _, c := range cases {
		code, reason, _ := fatalExit(c.evt)
		if code != c.code {
			t.Errorf("%s: code = %d, want %d", c.name, code, c.code)
		}
		if (code != 0) != (reason != "") {
			t.Errorf("%s: reason %q does not match code %d", c.name, reason, code)
		}
	}
}

// update.sh is for Linux and macOS only, so the message names the page for all systems.
func TestAnOutdatedBuildPointsToTheUpdateSection(t *testing.T) {
	const page = "docs/keep-it-running.md"
	if _, reason, _ := fatalExit(&events.ClientOutdated{}); !strings.Contains(reason, page) || !strings.Contains(reason, "Update") {
		t.Errorf("reason %q does not name the Update section of %s", reason, page)
	}
	text, err := os.ReadFile(filepath.Join("..", filepath.FromSlash(page)))
	if err != nil || !strings.Contains(string(text), "\n## Update") {
		t.Errorf("%s has no Update section (%v)", page, err)
	}
}

// A service manager restarts the bridge at once, which must not become a stream
// of refused logins.
func TestFatalExitWaitsBeforeARestart(t *testing.T) {
	for _, c := range []struct {
		evt  interface{}
		wait time.Duration
	}{
		{&events.LoggedOut{}, 0},
		{&events.StreamReplaced{}, 0},
		{&events.ConnectFailure{Reason: 400}, time.Minute},
		{&events.TemporaryBan{Code: 101, Expire: 3 * time.Hour}, 3 * time.Hour},
		{&events.TemporaryBan{Code: 101}, time.Hour},
	} {
		if _, _, wait := fatalExit(c.evt); wait != c.wait {
			t.Errorf("%T: waits %v, want %v", c.evt, wait, c.wait)
		}
	}
	until := time.Now().Add(3 * time.Hour).Format("2006-01-02 15:04")
	if _, reason, _ := fatalExit(&events.TemporaryBan{Code: 101, Expire: 3 * time.Hour}); !strings.Contains(reason, until) {
		t.Errorf("reason %q does not say until when (%s)", reason, until)
	}
}

func TestListenAddrIsLoopback(t *testing.T) {
	host, port, err := net.SplitHostPort(listenAddr(8090))
	if err != nil {
		t.Fatalf("listenAddr(8090): %v", err)
	}
	if ip := net.ParseIP(host); ip == nil || !ip.IsLoopback() {
		t.Errorf("host = %q, want a loopback address", host)
	}
	if port != "8090" {
		t.Errorf("port = %q, want 8090", port)
	}
}

type fakeConn struct{ connected, loggedIn bool }

func (f fakeConn) IsConnected() bool { return f.connected }
func (f fakeConn) IsLoggedIn() bool  { return f.loggedIn }

func TestStatusHandler(t *testing.T) {
	rec := httptest.NewRecorder()
	statusHandler(fakeConn{connected: true, loggedIn: false})(rec, httptest.NewRequest("GET", "/api/status", nil))
	got := strings.TrimSpace(rec.Body.String())
	if want := `{"connected":true,"logged_in":false}`; got != want {
		t.Errorf("body = %s, want %s", got, want)
	}
}

// A web page can reach a loopback port: browsers send cross-site POSTs without
// asking first, and a hostile domain can resolve to 127.0.0.1.
func TestRESTHandlerRefusesBrowsersAndForeignHosts(t *testing.T) {
	handler := restHandler(newTestClient(t), newTestStore(t), testToken)
	send := `{"recipient":"15550100","message":"hi"}`

	serve := func(method, path, body, host string, header map[string]string) int {
		r := httptest.NewRequest(method, path, strings.NewReader(body))
		r.Host = host
		r.Header.Set("Authorization", "Bearer "+testToken)
		for k, v := range header {
			r.Header.Set(k, v)
		}
		w := httptest.NewRecorder()
		handler.ServeHTTP(w, r)
		return w.Code
	}

	for _, path := range []string{"/api/send", "/api/download", "/api/media-retry", "/api/resync-history", "/api/status"} {
		for _, origin := range []string{"https://evil.example", "http://localhost:3000", "null", ""} {
			got := serve(http.MethodPost, path, send, "127.0.0.1:8090", map[string]string{"Origin": origin, "Content-Type": "text/plain"})
			if got != http.StatusForbidden {
				t.Errorf("POST %s with Origin %q = %d, want 403", path, origin, got)
			}
		}
		for _, host := range []string{"evil.example", "evil.example:8090", "localhost.evil.example:8090", "127.0.0.1.evil.example", ""} {
			if got := serve(http.MethodPost, path, send, host, nil); got != http.StatusForbidden {
				t.Errorf("POST %s with Host %q = %d, want 403", path, host, got)
			}
		}
	}

	for _, host := range []string{"localhost:8090", "127.0.0.1:8090", "localhost", "127.0.0.1", "LOCALHOST:8090"} {
		if got := serve(http.MethodGet, "/api/status", "", host, nil); got != http.StatusOK {
			t.Errorf("GET /api/status with Host %q = %d, want 200", host, got)
		}
		// 500 is "Not connected to WhatsApp": the request got through to the sender.
		if got := serve(http.MethodPost, "/api/send", send, host, nil); got != http.StatusInternalServerError {
			t.Errorf("POST /api/send with Host %q = %d, want 500", host, got)
		}
	}
}

const testToken = "test-token"

func postTo(t *testing.T, handler http.Handler, path, body string) (int, string) {
	t.Helper()
	r := httptest.NewRequest(http.MethodPost, path, strings.NewReader(body))
	r.Host = "127.0.0.1:8090"
	r.Header.Set("Authorization", "Bearer "+testToken)
	w := httptest.NewRecorder()
	handler.ServeHTTP(w, r)
	return w.Code, w.Body.String()
}

func TestReadOnlyRefusesToSend(t *testing.T) {
	send := `{"recipient":"15550100","message":"hi"}`
	for setting, want := range map[string]int{
		"1": http.StatusForbidden, "true": http.StatusForbidden, "anything": http.StatusForbidden,
		"": http.StatusInternalServerError, "0": http.StatusInternalServerError, "False": http.StatusInternalServerError,
	} {
		t.Setenv("WHATSAPP_READ_ONLY", setting)
		code, body := postTo(t, restHandler(newTestClient(t), newTestStore(t), testToken), "/api/send", send)
		if code != want {
			t.Errorf("WHATSAPP_READ_ONLY=%q: %d %s, want %d", setting, code, body, want)
		}
	}
}

func TestStoreFolderIsPrivateAndCanBeMoved(t *testing.T) {
	t.Chdir(t.TempDir())
	if err := os.Mkdir("store", 0o755); err != nil { // as older versions made it
		t.Fatal(err)
	}
	// Characters that mean something in a SQLite address.
	name := "my #1 store? 100%"
	if runtime.GOOS == "windows" { // which allows no "?" in a name
		name = "my #1 store 100%"
	}
	moved := filepath.Join(t.TempDir(), name)
	for _, setting := range []string{"", moved} {
		t.Setenv("WHATSAPP_STORE", setting)
		dir := "store"
		if setting != "" {
			dir = setting
		}
		store, err := NewMessageStore()
		if err != nil {
			t.Fatalf("NewMessageStore in %q: %v", dir, err)
		}
		if err := store.StoreChat("15550001@s.whatsapp.net", "Test Contact", sentAt); err != nil {
			t.Errorf("StoreChat in %q: %v", dir, err)
		}
		store.Close()
		info, err := os.Stat(filepath.Join(dir, "messages.db"))
		if err != nil || info.Size() == 0 {
			t.Errorf("no database in %q: %v", dir, err)
		}
		if got := filepath.Dir(filepath.Dir(mediaPath("1@lid", "a.ogg"))); got != dir {
			t.Errorf("media goes to %q, want %q", got, dir)
		}
		if folder, err := os.Stat(dir); err != nil {
			t.Error(err)
		} else if mode := folder.Mode().Perm(); runtime.GOOS != "windows" && mode != 0o700 {
			t.Errorf("%q has mode %o, want 700: it holds private messages", dir, mode)
		}
	}
}

// Stores written before the driver changed must stay readable, and new rows must
// look the same to the MCP server, which compares the times as text and instants.
func TestTimesKeepTheirStoredForm(t *testing.T) {
	store := newTestStore(t)
	zone := time.FixedZone("", 4*60*60)
	at := time.Date(2026, 7, 1, 9, 0, 0, 0, zone)
	if err := store.StoreChat("c@lid", "Test", at); err != nil {
		t.Fatal(err)
	}
	if err := store.StoreMessage("NEW", "c@lid", "1", "hi", at, true, "", "", "", "", nil, nil, nil, 0); err != nil {
		t.Fatal(err)
	}
	for _, old := range []struct{ id, at string }{
		{"OLD1", "2026-07-01 09:00:00+04:00"},
		{"OLD2", "2026-07-01 05:00:00+00:00"},
		{"OLD3", "2026-07-01 09:00:00.25+04:00"},
	} {
		if _, err := store.db.Exec("INSERT INTO messages (id, chat_jid, sender, content, timestamp, is_from_me, media_type, filename) VALUES (?, 'c@lid', '1', 'x', CAST(? AS TEXT), 1, '', '')", old.id, old.at); err != nil {
			t.Fatal(err)
		}
	}
	for table, column := range map[string]string{"chats": "last_message_time", "messages": "timestamp"} {
		var text string
		if err := store.db.QueryRow("SELECT CAST(" + column + " AS TEXT) FROM " + table + " ORDER BY rowid LIMIT 1").Scan(&text); err != nil {
			t.Fatal(err)
		}
		if want := "2026-07-01 09:00:00+04:00"; text != want {
			t.Errorf("%s.%s is stored as %q, want %q", table, column, text, want)
		}
	}
	messages, err := store.GetMessages("c@lid", 10)
	if err != nil || len(messages) != 4 {
		t.Fatalf("%d messages, %v, want 4", len(messages), err)
	}
	for _, m := range messages {
		if d := m.Time.Sub(at); d < 0 || d > time.Second || !m.IsFromMe {
			t.Errorf("read back as %v (from me %v), want %v", m.Time, m.IsFromMe, at)
		}
	}
	if chats, err := store.GetChats(); err != nil || !chats["c@lid"].Equal(at) {
		t.Errorf("GetChats = %v, %v", chats, err)
	}
}

// Messages arrive while downloads finish and the MCP server saves transcripts.
func TestWritesWaitForEachOther(t *testing.T) {
	store := newTestStore(t)
	if err := store.StoreChat("c@lid", "Test", sentAt); err != nil {
		t.Fatal(err)
	}
	errs := make(chan error, 200)
	for i := range 200 {
		go func() {
			errs <- store.StoreMessage(strconv.Itoa(i), "c@lid", "1", "hi", sentAt, false, "", "", "", "", nil, nil, nil, 0)
		}()
	}
	for range 200 {
		if err := <-errs; err != nil {
			t.Fatal(err)
		}
	}
	// The foreign key is what keeps a message from being stored without its chat.
	if err := store.StoreMessage("X", "nobody@lid", "1", "hi", sentAt, false, "", "", "", "", nil, nil, nil, 0); err == nil {
		t.Error("a message without a chat was stored: foreign keys are off")
	}
}

func TestRESTPort(t *testing.T) {
	for setting, want := range map[string]int{"": 8090, "18090": 18090} {
		t.Setenv("WHATSAPP_BRIDGE_PORT", setting)
		if got, err := restPort(); err != nil || got != want {
			t.Errorf("WHATSAPP_BRIDGE_PORT=%q: %d, %v, want %d", setting, got, err, want)
		}
	}
	for _, setting := range []string{"http", "0", "70000", "-1"} {
		t.Setenv("WHATSAPP_BRIDGE_PORT", setting)
		if _, err := restPort(); err == nil {
			t.Errorf("WHATSAPP_BRIDGE_PORT=%q was accepted", setting)
		}
	}
}

type fakeSender struct {
	resp whatsmeow.SendResponse
	err  error
}

func (f fakeSender) SendMessage(context.Context, types.JID, *waProto.Message, ...whatsmeow.SendRequestExtra) (whatsmeow.SendResponse, error) {
	return f.resp, f.err
}

func newTestStore(t *testing.T) *MessageStore {
	t.Helper()
	t.Chdir(t.TempDir())
	store, err := NewMessageStore()
	if err != nil {
		t.Fatalf("NewMessageStore: %v", err)
	}
	t.Cleanup(func() { store.Close() })
	return store
}

// whatsmeow rewrites a phone-number recipient to its LID and reports the chat it
// really used in SendResponse.Chat; incoming messages for that conversation are
// stored under the LID too.
var (
	sentToPN   = types.NewJID("14155550001", types.DefaultUserServer)
	sentChat   = types.NewJID("100000000000001", types.HiddenUserServer)
	sentByMe   = types.NewJID("100000000000099", types.HiddenUserServer)
	sentAt     = time.Unix(1_800_000_000, 0)
	noChatName = func(jid types.JID) string { return jid.User }
	noTwin     = func(context.Context, types.JID) (types.JID, error) { return types.EmptyJID, nil }
)

func sentResponse(id string, ts time.Time) whatsmeow.SendResponse {
	return whatsmeow.SendResponse{ID: id, Timestamp: ts, Chat: sentChat, Sender: sentByMe}
}

func TestDeliverMessageRecordsSentText(t *testing.T) {
	store := newTestStore(t)
	msg := &waProto.Message{Conversation: proto.String("synthetic line one\nsynthetic line two")}

	ok, reply := deliverMessage(fakeSender{resp: sentResponse("3EB0SENTTEXT", sentAt)}, store,
		sentToPN, sentToPN.String(), msg, func(types.JID) string { return "Synthetic Contact" }, noTwin, waLog.Noop)
	if want := "Message sent to 14155550001@s.whatsapp.net (saved in chat 100000000000001@lid as 3EB0SENTTEXT)"; !ok || reply != want {
		t.Fatalf("deliverMessage = %v, %q", ok, reply)
	}

	var chatJID, sender, content string
	var ts time.Time
	var fromMe bool
	err := store.db.QueryRow("SELECT chat_jid, sender, content, timestamp, is_from_me FROM messages WHERE id = '3EB0SENTTEXT'").
		Scan(&chatJID, &sender, &content, &ts, &fromMe)
	if err != nil {
		t.Fatalf("sent message not in history: %v", err)
	}
	if chatJID != sentChat.String() || sender != sentByMe.User || content != msg.GetConversation() ||
		!ts.Equal(sentAt) || !fromMe {
		t.Errorf("stored (%s, %s, %q, %v, from_me=%v), want (%s, %s, %q, %v, true)",
			chatJID, sender, content, ts, fromMe, sentChat, sentByMe.User, msg.GetConversation(), sentAt)
	}

	var name string
	var last time.Time
	if err := store.db.QueryRow("SELECT name, last_message_time FROM chats WHERE jid = ?", sentChat.String()).
		Scan(&name, &last); err != nil {
		t.Fatalf("chat row: %v", err)
	}
	if name != "Synthetic Contact" || !last.Equal(sentAt) {
		t.Errorf("chat = (%q, %v), want (Synthetic Contact, %v)", name, last, sentAt)
	}
}

func TestDeliverMessageRecordsSentMedia(t *testing.T) {
	store := newTestStore(t)
	msg := &waProto.Message{AudioMessage: &waProto.AudioMessage{
		URL:        proto.String("https://example.invalid/a.enc"),
		DirectPath: proto.String("/v/synthetic"),
		MediaKey:   []byte("synthetic-key"),
		FileLength: proto.Uint64(1234),
	}}

	if ok, reply := deliverMessage(fakeSender{resp: sentResponse("3EB0SENTAUDIO", sentAt)}, store,
		sentChat, sentChat.String(), msg, noChatName, noTwin, waLog.Noop); !ok {
		t.Fatalf("deliverMessage failed: %s", reply)
	}

	var mediaType, filename, directPath string
	var length uint64
	if err := store.db.QueryRow("SELECT media_type, filename, direct_path, file_length FROM messages WHERE id = '3EB0SENTAUDIO'").
		Scan(&mediaType, &filename, &directPath, &length); err != nil {
		t.Fatalf("sent audio not in history: %v", err)
	}
	if mediaType != "audio" || !strings.HasPrefix(filename, "3EB0SENTAUDIO_") || directPath != "/v/synthetic" || length != 1234 {
		t.Errorf("stored (%s, %s, %s, %d)", mediaType, filename, directPath, length)
	}
}

// SendResponse.Timestamp comes from the server's ack and is zero when the ack
// carries none; a zero time would sort the message before everything else.
func TestDeliverMessageWithoutServerTimestampUsesNow(t *testing.T) {
	store := newTestStore(t)
	before := time.Now().Add(-time.Second)
	if ok, reply := deliverMessage(fakeSender{resp: sentResponse("3EB0NOTS", time.Time{})}, store,
		sentChat, sentChat.String(), &waProto.Message{Conversation: proto.String("x")}, noChatName, noTwin, waLog.Noop); !ok {
		t.Fatalf("deliverMessage failed: %s", reply)
	}
	var ts time.Time
	if err := store.db.QueryRow("SELECT timestamp FROM messages WHERE id = '3EB0NOTS'").Scan(&ts); err != nil {
		t.Fatalf("read back: %v", err)
	}
	if ts.Before(before) || ts.After(time.Now().Add(time.Second)) {
		t.Errorf("timestamp = %v, want about now", ts)
	}
	if ts.Nanosecond() != 0 {
		t.Errorf("timestamp = %v, want whole seconds like every other stored row", ts)
	}
}

// The message is already delivered when the write fails, so the reply must stay
// a success (a failure invites a resend) and say what was lost.
func TestDeliverMessageReportsStoreFailure(t *testing.T) {
	store := newTestStore(t)
	store.db.Close()

	ok, reply := deliverMessage(fakeSender{resp: sentResponse("3EB0LOST", sentAt)}, store,
		sentChat, sentChat.String(), &waProto.Message{Conversation: proto.String("x")}, noChatName, noTwin, waLog.Noop)
	if !ok {
		t.Errorf("success = false after a delivered send")
	}
	if !strings.Contains(reply, "not saved to the local history") {
		t.Errorf("reply = %q, want it to say the message was not saved", reply)
	}
}

func TestDeliverMessageSendFailureStoresNothing(t *testing.T) {
	store := newTestStore(t)
	ok, reply := deliverMessage(fakeSender{err: errors.New("synthetic failure")}, store,
		sentChat, sentChat.String(), &waProto.Message{Conversation: proto.String("x")}, noChatName, noTwin, waLog.Noop)
	if ok || !strings.HasPrefix(reply, "Error sending message") {
		t.Errorf("deliverMessage = %v, %q, want a failure", ok, reply)
	}
	var n int
	if err := store.db.QueryRow("SELECT COUNT(*) FROM messages").Scan(&n); err != nil || n != 0 {
		t.Errorf("messages = %d (err %v), want 0", n, err)
	}
}

// An on-demand history request returns messages from before its anchor, so a
// gap is filled by anchoring on the stored message just after it.
func TestHistoryAnchor(t *testing.T) {
	store := newTestStore(t)
	chat := sentChat.String()
	if err := store.StoreChat(chat, "c", sentAt); err != nil {
		t.Fatalf("StoreChat: %v", err)
	}
	put := func(id string, ts time.Time, fromMe bool) {
		t.Helper()
		if err := store.StoreMessage(id, chat, "1", "x", ts, fromMe, "", "", "", "", nil, nil, nil, 0); err != nil {
			t.Fatalf("StoreMessage: %v", err)
		}
	}
	put("OLDEST", sentAt.Add(-time.Hour), false)
	put("AFTERGAP", sentAt, true)

	info, err := historyAnchor(store, chat, "AFTERGAP")
	if err != nil {
		t.Fatalf("historyAnchor: %v", err)
	}
	if info.ID != "AFTERGAP" || info.Chat != sentChat || !info.IsFromMe || !info.Timestamp.Equal(sentAt) {
		t.Errorf("anchor = %+v, want AFTERGAP in %s, from me, at %v", info, chat, sentAt)
	}

	if info, err = historyAnchor(store, "", ""); err != nil || info.ID != "OLDEST" {
		t.Errorf("no anchor given: got %q, %v; want the oldest stored message", info.ID, err)
	}

	if _, err := historyAnchor(store, chat, "MISSING"); err == nil {
		t.Errorf("unknown anchor: expected an error")
	}
}

type fakeLIDs map[types.JID]types.JID

func (f fakeLIDs) GetLIDForPN(_ context.Context, pn types.JID) (types.JID, error) {
	return f[pn], nil
}

// Live messages for a contact arrive under their LID; history sync may name the
// same conversation by phone number, which would split it into a second chat.
func TestHistorySyncChat(t *testing.T) {
	unmapped := types.NewJID("14155550002", types.DefaultUserServer)
	group := types.NewJID("120363000000000000", types.GroupServer)
	lids := fakeLIDs{sentToPN: sentChat}
	cases := []struct{ in, want types.JID }{
		{sentToPN, sentChat},
		{unmapped, unmapped},
		{sentChat, sentChat},
		{group, group},
	}
	for _, c := range cases {
		if got := historySyncChat(context.Background(), lids, c.in); got != c.want {
			t.Errorf("historySyncChat(%s) = %s, want %s", c.in, got, c.want)
		}
	}
}

// extractMediaInfo names media after the current time, so a re-delivered
// message would otherwise point at a file that was never written.
func TestStoreMessageKeepsMediaFilename(t *testing.T) {
	store := newTestStore(t)
	chat := sentChat.String()
	if err := store.StoreChat(chat, "c", sentAt); err != nil {
		t.Fatalf("StoreChat: %v", err)
	}
	for _, name := range []string{"ID1_audio_first.ogg", "ID1_audio_second.ogg"} {
		if err := store.StoreMessage("ID1", chat, "1", "", sentAt, false, "audio", name, "u", "/p", nil, nil, nil, 1); err != nil {
			t.Fatalf("StoreMessage: %v", err)
		}
	}
	var filename string
	if err := store.db.QueryRow("SELECT filename FROM messages WHERE id = 'ID1'").Scan(&filename); err != nil {
		t.Fatalf("read back: %v", err)
	}
	if filename != "ID1_audio_first.ogg" {
		t.Errorf("filename = %q after re-store, want the original ID1_audio_first.ogg", filename)
	}
}

type fakeContacts map[types.JID]types.ContactInfo

func (f fakeContacts) GetContact(_ context.Context, jid types.JID) (types.ContactInfo, error) {
	return f[jid], nil
}

type fakePNs map[types.JID]types.JID

func (f fakePNs) GetPNForLID(_ context.Context, lid types.JID) (types.JID, error) {
	return f[lid], nil
}

func (f fakePNs) GetLIDForPN(_ context.Context, pn types.JID) (types.JID, error) {
	for lid, p := range f {
		if p == pn {
			return lid, nil
		}
	}
	return types.JID{}, nil
}

// WhatsApp keeps address-book names under the phone number and push names
// (the name people set themselves, shown with "~") under whichever id it saw.
var (
	lidA = types.NewJID("100000000000011", types.HiddenUserServer)
	pnA  = types.NewJID("14155550011", types.DefaultUserServer)
	lidB = types.NewJID("100000000000012", types.HiddenUserServer)
	lidC = types.NewJID("100000000000013", types.HiddenUserServer)
	pnC  = types.NewJID("14155550013", types.DefaultUserServer)
	lidD = types.NewJID("100000000000014", types.HiddenUserServer)
	lidE = types.NewJID("100000000000015", types.HiddenUserServer)
	pnE  = types.NewJID("14155550015", types.DefaultUserServer)
	lidF = types.NewJID("100000000000016", types.HiddenUserServer)
	lidG = types.NewJID("100000000000017", types.HiddenUserServer) // in no contact store

	names = fakeContacts{
		pnA:  {Found: true, FullName: "Synthetic Alpha"},
		lidB: {Found: true, PushName: "Beta"},
		lidC: {Found: true, PushName: "Gamma"},
		pnC:  {Found: true, FullName: "Synthetic Gamma"},
		lidD: {Found: true, BusinessName: "Delta Shop", PushName: "Delta"},
		lidE: {Found: true, PushName: "Echo"},
		lidF: {Found: true, PushName: "~Fox"},
	}
	pns = fakePNs{lidA: pnA, lidC: pnC, lidE: pnE}
)

func TestContactName(t *testing.T) {
	cases := []struct {
		jid  types.JID
		want string
	}{
		{lidA, "Synthetic Alpha"},
		{lidB, "~Beta"},
		{lidC, "Synthetic Gamma"},
		{lidD, "~Delta Shop"}, // a business picks its own name too
		{pnA, "Synthetic Alpha"},
		{pnE, "~Echo"}, // push name kept under the LID only
		{lidF, "~Fox"}, // already marked by its owner
		{types.NewJID("100000000000019", types.HiddenUserServer), ""},
	}
	for _, c := range cases {
		if got := contactName(context.Background(), names, pns, c.jid); got != c.want {
			t.Errorf("contactName(%s) = %q, want %q", c.jid, got, c.want)
		}
	}
}

func TestRefreshChatNames(t *testing.T) {
	store := newTestStore(t)
	group := types.NewJID("120363000000000001", types.GroupServer)
	unknown := types.NewJID("100000000000019", types.HiddenUserServer)
	start := map[types.JID]string{
		lidA:    lidA.User,     // placeholder: the bare number
		lidC:    "~Gamma",      // a push name, now in the address book
		lidB:    "Kept Name",   // a real name stays
		lidD:    "Delta Shop",  // a business name stored unmarked by an earlier version
		lidE:    sentByMe.User, // named after my own id by an old fallback
		lidG:    sentByMe.User, // the same, with no name known at all
		group:   group.User,    // groups are named elsewhere
		unknown: unknown.User,  // nothing better known
	}
	for jid, name := range start {
		if err := store.StoreChat(jid.String(), name, sentAt); err != nil {
			t.Fatalf("StoreChat: %v", err)
		}
	}

	n, err := refreshChatNames(context.Background(), store, names, pns)
	if err != nil {
		t.Fatalf("refreshChatNames: %v", err)
	}
	want := map[types.JID]string{lidA: "Synthetic Alpha", lidC: "Synthetic Gamma", lidB: "Kept Name",
		lidD: "~Delta Shop", lidE: "~Echo", lidG: lidG.User, group: group.User, unknown: unknown.User}
	for jid, w := range want {
		var got string
		if err := store.db.QueryRow("SELECT name FROM chats WHERE jid = ?", jid.String()).Scan(&got); err != nil {
			t.Fatalf("read %s: %v", jid, err)
		}
		if got != w {
			t.Errorf("name of %s = %q, want %q", jid, got, w)
		}
	}
	if n != 5 {
		t.Errorf("renamed %d chats, want 5", n)
	}
}

func TestExtractTextContentReadsCaptions(t *testing.T) {
	cases := []struct {
		name string
		msg  *waProto.Message
		want string
	}{
		{"text", &waProto.Message{Conversation: proto.String("t")}, "t"},
		{"extended text", &waProto.Message{ExtendedTextMessage: &waProto.ExtendedTextMessage{Text: proto.String("e")}}, "e"},
		{"image", &waProto.Message{ImageMessage: &waProto.ImageMessage{Caption: proto.String("i")}}, "i"},
		{"video", &waProto.Message{VideoMessage: &waProto.VideoMessage{Caption: proto.String("v")}}, "v"},
		{"document", &waProto.Message{DocumentMessage: &waProto.DocumentMessage{Caption: proto.String("d")}}, "d"},
		{"document with caption", &waProto.Message{DocumentWithCaptionMessage: &waProto.FutureProofMessage{
			Message: &waProto.Message{DocumentMessage: &waProto.DocumentMessage{Caption: proto.String("w")}}}}, "w"},
		{"voice note", &waProto.Message{AudioMessage: &waProto.AudioMessage{}}, ""},
	}
	for _, c := range cases {
		if got := extractTextContent(c.msg); got != c.want {
			t.Errorf("%s: extractTextContent = %q, want %q", c.name, got, c.want)
		}
	}
}

// Stored times carry the offset of the zone the bridge ran in. Compared as text,
// 09:00+04:00 (05:00 UTC) would win over 00:01-07:00 (07:01 UTC).
func TestStoreChatKeepsLaterTimeAcrossOffsets(t *testing.T) {
	store := newTestStore(t)
	chat := sentChat.String()
	later := time.Date(2026, 12, 8, 0, 1, 26, 0, time.FixedZone("", -7*3600))
	earlier := time.Date(2026, 12, 8, 9, 0, 0, 0, time.FixedZone("", 4*3600))
	for _, ts := range []time.Time{later, earlier} {
		if err := store.StoreChat(chat, "c", ts); err != nil {
			t.Fatalf("StoreChat: %v", err)
		}
	}
	var got time.Time
	if err := store.db.QueryRow("SELECT last_message_time FROM chats WHERE jid = ?", chat).Scan(&got); err != nil {
		t.Fatalf("read back: %v", err)
	}
	if !got.Equal(later) {
		t.Errorf("last_message_time = %v, want the later %v", got, later)
	}
}

func TestExtractMediaInfoUnwrapsCaptionedDocument(t *testing.T) {
	msg := &waProto.Message{DocumentWithCaptionMessage: &waProto.FutureProofMessage{Message: &waProto.Message{
		DocumentMessage: &waProto.DocumentMessage{FileName: proto.String("f.pdf"), DirectPath: proto.String("/v/d")}}}}
	if mediaType, filename, _, directPath, _, _, _, _ := extractMediaInfo(msg); mediaType != "document" || filename != "f.pdf" || directPath != "/v/d" {
		t.Errorf("extractMediaInfo = (%q, %q, %q), want (document, f.pdf, /v/d)", mediaType, filename, directPath)
	}
}

// A real client on a throwaway session store, never connected.
func newTestClient(t *testing.T) *whatsmeow.Client {
	t.Helper()
	ctx := context.Background()
	container, err := sqlstore.New(ctx, "sqlite", "file:"+filepath.ToSlash(filepath.Join(t.TempDir(), "wa.db"))+"?_foreign_keys=on", waLog.Noop)
	if err != nil {
		t.Fatalf("sqlstore.New: %v", err)
	}
	t.Cleanup(func() { container.Close() })
	device := container.NewDevice()
	own := types.NewJID("14155550099", types.DefaultUserServer)
	device.ID = &own
	device.LID = sentByMe
	device.Account = &waAdv.ADVSignedDeviceIdentity{Details: []byte{}, AccountSignature: make([]byte, 64), AccountSignatureKey: make([]byte, 32), DeviceSignature: make([]byte, 64)}
	if err := container.PutDevice(ctx, device); err != nil {
		t.Fatalf("PutDevice: %v", err)
	}
	if err := device.LIDs.PutLIDMapping(ctx, sentChat, sentToPN); err != nil {
		t.Fatalf("PutLIDMapping: %v", err)
	}
	return whatsmeow.NewClient(device, waLog.Noop)
}

func TestHistorySyncFilesUnderLIDWithCaptions(t *testing.T) {
	store := newTestStore(t)
	client := newTestClient(t)
	item := func(id string, fromMe bool, m *waProto.Message) *waHistorySync.HistorySyncMsg {
		return &waHistorySync.HistorySyncMsg{Message: &waWeb.WebMessageInfo{
			Key:              &waCommon.MessageKey{RemoteJID: proto.String(sentToPN.String()), FromMe: proto.Bool(fromMe), ID: proto.String(id)},
			Message:          m,
			MessageTimestamp: proto.Uint64(uint64(sentAt.Unix())),
		}}
	}
	doc := &waProto.Message{DocumentWithCaptionMessage: &waProto.FutureProofMessage{Message: &waProto.Message{
		DocumentMessage: &waProto.DocumentMessage{Caption: proto.String("synthetic caption"), FileName: proto.String("f.pdf"),
			URL: proto.String("https://example.invalid/d"), DirectPath: proto.String("/v/d"), FileLength: proto.Uint64(5)}}}}

	handleHistorySync(client, store, &events.HistorySync{Data: &waHistorySync.HistorySync{
		SyncType: waHistorySync.HistorySync_ON_DEMAND.Enum(),
		Conversations: []*waHistorySync.Conversation{{
			ID:       proto.String(sentToPN.String()),
			Messages: []*waHistorySync.HistorySyncMsg{item("HDOC", false, doc), item("HMINE", true, &waProto.Message{Conversation: proto.String("mine")})},
		}},
	}}, waLog.Noop)

	var chatJID, content, mediaType, directPath string
	if err := store.db.QueryRow("SELECT chat_jid, content, media_type, direct_path FROM messages WHERE id = 'HDOC'").
		Scan(&chatJID, &content, &mediaType, &directPath); err != nil {
		t.Fatalf("captioned document not stored: %v", err)
	}
	if chatJID != sentChat.String() || content != "synthetic caption" || mediaType != "document" || directPath != "/v/d" {
		t.Errorf("document stored as (%s, %q, %q, %q)", chatJID, content, mediaType, directPath)
	}

	var sender string
	if err := store.db.QueryRow("SELECT chat_jid, sender FROM messages WHERE id = 'HMINE'").Scan(&chatJID, &sender); err != nil {
		t.Fatalf("my message not stored: %v", err)
	}
	if chatJID != sentChat.String() || sender != sentByMe.User {
		t.Errorf("my message stored as (%s, sender %s), want (%s, %s)", chatJID, sender, sentChat, sentByMe.User)
	}
}

// A service manager keeps the output for months, outside the private store folder.
func TestLogsHoldNoMessageText(t *testing.T) {
	client, store := newTestClient(t), newTestStore(t)
	t.Setenv("WHATSAPP_EAGER_DOWNLOAD", "false")
	said := captureStdout(t, func() {
		logger := waLog.Stdout("Client", "DEBUG", false)
		handleMessage(client, store, &events.Message{
			Info: types.MessageInfo{ID: "LIVE1", Timestamp: sentAt,
				MessageSource: types.MessageSource{Chat: sentChat, Sender: sentChat}},
			Message: &waProto.Message{Conversation: proto.String("secret live text")},
		}, logger)
		handleMessage(client, store, &events.Message{
			Info: types.MessageInfo{ID: "LIVE2", Timestamp: sentAt,
				MessageSource: types.MessageSource{Chat: sentChat, Sender: sentChat}},
			Message: &waProto.Message{ImageMessage: &waProto.ImageMessage{Caption: proto.String("secret caption")}},
		}, logger)
		handleHistorySync(client, store, &events.HistorySync{Data: &waHistorySync.HistorySync{
			SyncType: waHistorySync.HistorySync_RECENT.Enum(),
			Conversations: []*waHistorySync.Conversation{{
				ID: proto.String(sentChat.String()),
				Messages: []*waHistorySync.HistorySyncMsg{{Message: &waWeb.WebMessageInfo{
					Key:              &waCommon.MessageKey{ID: proto.String("OLD1"), RemoteJID: proto.String(sentChat.String())},
					MessageTimestamp: proto.Uint64(uint64(sentAt.Unix())),
					Message:          &waProto.Message{Conversation: proto.String("secret old text")},
				}}},
			}},
		}}, logger)
		postTo(t, restHandler(client, store, testToken), "/api/send", `{"recipient":"15550100","message":"secret reply"}`)
	})
	var stored int
	if err := store.db.QueryRow("SELECT COUNT(*) FROM messages").Scan(&stored); err != nil || stored != 3 {
		t.Fatalf("%d messages stored (%v), want 3", stored, err)
	}
	if said == "" {
		t.Fatal("nothing was logged")
	}
	for _, line := range strings.Split(said, "\n") {
		if strings.Contains(line, "secret") {
			t.Errorf("message text in the log: %s", line)
		}
	}
}

func TestDecodeResyncRequest(t *testing.T) {
	cases := []struct {
		body string
		ok   bool
	}{
		{"", true},
		{`{"count": 5}`, true},
		{`{"chat_jid": "1@lid", "message_id": "M"}`, true},
		{`{"chat_jid": "1@lid", "message_id": "M", "request_chat_jid": "2@s.whatsapp.net"}`, true},
		{`{"chat_jid": "1@lid"}`, false},
		{`{"message_id": "M"}`, false},
		{`{"request_chat_jid": "2@s.whatsapp.net"}`, false},
		{`{"count": `, false},
	}
	for _, c := range cases {
		_, err := decodeResyncRequest(httptest.NewRequest("POST", "/api/resync-history", strings.NewReader(c.body)))
		if (err == nil) != c.ok {
			t.Errorf("body %q: err = %v, want ok=%v", c.body, err, c.ok)
		}
	}
}

func TestDeliverMessageRecordsSentCaption(t *testing.T) {
	store := newTestStore(t)
	msg := &waProto.Message{ImageMessage: &waProto.ImageMessage{Caption: proto.String("synthetic caption"), DirectPath: proto.String("/v/i")}}
	if ok, reply := deliverMessage(fakeSender{resp: sentResponse("3EB0SENTIMAGE", sentAt)}, store,
		sentChat, sentChat.String(), msg, noChatName, noTwin, waLog.Noop); !ok {
		t.Fatalf("deliverMessage failed: %s", reply)
	}
	var content, mediaType string
	if err := store.db.QueryRow("SELECT content, media_type FROM messages WHERE id = '3EB0SENTIMAGE'").Scan(&content, &mediaType); err != nil {
		t.Fatalf("sent image not in history: %v", err)
	}
	if content != "synthetic caption" || mediaType != "image" {
		t.Errorf("stored (%q, %q), want (synthetic caption, image)", content, mediaType)
	}
}

// The name a send gives its chat comes from the same lookup as received
// messages, run here against a real client's contact store.
func TestSentChatName(t *testing.T) {
	store := newTestStore(t)
	client := newTestClient(t)
	ctx := context.Background()
	// sqlstore takes (first, full), whatever the interface's parameter names say.
	if err := client.Store.Contacts.PutContactName(ctx, sentToPN, "Synthetic", "Synthetic Contact"); err != nil {
		t.Fatalf("PutContactName: %v", err)
	}
	named := types.NewJID("100000000000021", types.HiddenUserServer)
	if err := store.StoreChat(named.String(), "Kept Name", sentAt); err != nil {
		t.Fatalf("StoreChat: %v", err)
	}
	unknown := types.NewJID("100000000000022", types.HiddenUserServer)

	chatName := sentChatName(client, store)
	for jid, want := range map[types.JID]string{
		named:    "Kept Name",         // an existing name stays
		sentChat: "Synthetic Contact", // a new chat is named from the address book, through the LID's number
		unknown:  unknown.User,        // nothing known: the bare number
	} {
		if got := chatName(jid); got != want {
			t.Errorf("chatName(%s) = %q, want %q", jid, got, want)
		}
	}
}

// A one-to-one chat is never named after the sender of its first message,
// which may be me; a name left that way gives way to the chat's own number.
func TestGetChatNameIgnoresSender(t *testing.T) {
	store := newTestStore(t)
	client := newTestClient(t)
	fresh := types.NewJID("100000000000023", types.HiddenUserServer)
	if got := GetChatName(client, store, fresh, fresh.String(), nil, sentByMe.User); got != fresh.User {
		t.Errorf("new chat named %q, want %q", got, fresh.User)
	}
	old := types.NewJID("100000000000024", types.HiddenUserServer)
	if err := store.StoreChat(old.String(), sentByMe.User, sentAt); err != nil {
		t.Fatalf("StoreChat: %v", err)
	}
	if got := GetChatName(client, store, old, old.String(), nil, ""); got != old.User {
		t.Errorf("chat named after me kept %q, want %q", got, old.User)
	}
}

var (
	testGroup = types.NewJID("120363000000000001", types.GroupServer)
	memberA   = types.NewJID("100000000000002", types.HiddenUserServer)
	memberB   = types.NewJID("100000000000003", types.HiddenUserServer)
	memberBPN = types.NewJID("15550003", types.DefaultUserServer)
)

func text(s string) *waProto.Message { return &waProto.Message{Conversation: proto.String(s)} }

func wrapped(m *waProto.Message) *waProto.FutureProofMessage {
	return &waProto.FutureProofMessage{Message: m}
}

func editOf(id string, m *waProto.Message) *waProto.Message {
	return &waProto.Message{EditedMessage: wrapped(&waProto.Message{ProtocolMessage: &waProto.ProtocolMessage{
		Type: waProto.ProtocolMessage_MESSAGE_EDIT.Enum(), Key: &waCommon.MessageKey{ID: proto.String(id)}, EditedMessage: m}})}
}

func revokeOf(id string, author types.JID) *waProto.Message {
	return &waProto.Message{ProtocolMessage: &waProto.ProtocolMessage{Type: waProto.ProtocolMessage_REVOKE.Enum(),
		Key: &waCommon.MessageKey{ID: proto.String(id), Participant: proto.String(author.String())}}}
}

// liveEvent is a message as whatsmeow hands it over when it arrives.
func liveEvent(id string, chat, sender types.JID, m *waProto.Message) *events.Message {
	evt := &events.Message{RawMessage: m, Info: types.MessageInfo{ID: id, Timestamp: sentAt,
		MessageSource: types.MessageSource{Chat: chat, Sender: sender, IsGroup: chat.Server == types.GroupServer}}}
	return evt.UnwrapRaw()
}

// historyItem is a message as the phone sends it in a history sync. Phones put
// the author of a group message in either of two places; author is the outer one.
func historyItem(id string, author types.JID, m *waProto.Message) *waHistorySync.HistorySyncMsg {
	item := &waWeb.WebMessageInfo{
		Key:              &waCommon.MessageKey{ID: proto.String(id), FromMe: proto.Bool(false)},
		Message:          m,
		MessageTimestamp: proto.Uint64(uint64(sentAt.Unix())),
	}
	if !author.IsEmpty() {
		item.Participant = proto.String(author.String())
	}
	return &waHistorySync.HistorySyncMsg{Message: item}
}

func syncHistory(client *whatsmeow.Client, store *MessageStore, chat types.JID, items ...*waHistorySync.HistorySyncMsg) {
	handleHistorySync(client, store, &events.HistorySync{Data: &waHistorySync.HistorySync{
		SyncType:      waHistorySync.HistorySync_RECENT.Enum(),
		Progress:      proto.Uint32(40),
		Conversations: []*waHistorySync.Conversation{{ID: proto.String(chat.String()), Messages: items}},
	}}, waLog.Noop)
}

// storedMessage is "sender|content|media type|status", or "" when there is no such row.
func storedMessage(t *testing.T, store *MessageStore, id string) string {
	t.Helper()
	var row string
	err := store.db.QueryRow(`SELECT sender || '|' || content || '|' || media_type || '|' || COALESCE(status, '')
		FROM messages WHERE id = ?`, id).Scan(&row)
	if err != nil && err != sql.ErrNoRows {
		t.Fatal(err)
	}
	return row
}

func wantStored(t *testing.T, store *MessageStore, id, want string) {
	t.Helper()
	if got := storedMessage(t, store, id); got != want {
		t.Errorf("%s is stored as %q, want %q", id, got, want)
	}
}

func captureStdout(t *testing.T, do func()) string {
	t.Helper()
	out, err := os.Create(filepath.Join(t.TempDir(), "out"))
	if err != nil {
		t.Fatal(err)
	}
	defer out.Close()
	stdout := os.Stdout
	os.Stdout = out
	defer func() { os.Stdout = stdout }()
	do()
	said, err := os.ReadFile(out.Name())
	if err != nil {
		t.Fatal(err)
	}
	return string(said)
}

func TestHistoryIsReadLikeLiveMessages(t *testing.T) {
	store, client := newTestStore(t), newTestClient(t)
	syncHistory(client, store, sentChat,
		historyItem("PLAIN", types.EmptyJID, text("plain")),
		historyItem("DISAPPEARING", types.EmptyJID, &waProto.Message{EphemeralMessage: wrapped(text("in a disappearing chat"))}),
		historyItem("EDIT", types.EmptyJID, editOf("ORIGINAL", text("edited text"))),
		historyItem("BAREEDIT", types.EmptyJID, editOf("OTHER", text("edited too")).EditedMessage.Message),
		historyItem("SYSTEM", types.EmptyJID, nil),
	)
	author := memberA
	author.Device = 7
	inKey := historyItem("INKEY", types.EmptyJID, text("author in the key"))
	inKey.Message.Key.Participant = proto.String(author.String())
	syncHistory(client, store, testGroup, historyItem("OUTER", author, text("author outside the key")), inKey,
		historyItem("NOBODY", types.EmptyJID, text("no author at all")))

	wantStored(t, store, "PLAIN", sentChat.User+"|plain||")
	wantStored(t, store, "DISAPPEARING", sentChat.User+"|in a disappearing chat||")
	wantStored(t, store, "ORIGINAL", sentChat.User+"|edited text||edited")
	wantStored(t, store, "OTHER", sentChat.User+"|edited too||edited")
	wantStored(t, store, "SYSTEM", "")
	wantStored(t, store, "OUTER", memberA.User+"|author outside the key||")
	wantStored(t, store, "INKEY", memberA.User+"|author in the key||")
	wantStored(t, store, "NOBODY", testGroup.User+"|no author at all||")

	// Rows without an author, as older versions left many, are repaired later.
	syncHistory(client, store, testGroup, historyItem("NOBODY", memberB, text("no author at all")))
	wantStored(t, store, "NOBODY", memberB.User+"|no author at all||")
	syncHistory(client, store, testGroup, historyItem("NOBODY", types.EmptyJID, text("no author at all")))
	wantStored(t, store, "NOBODY", memberB.User+"|no author at all||")
}

// WhatsApp may tell an account its LID only after the first history has arrived.
func TestMyHistoryIsKeptBeforeMyLIDIsKnown(t *testing.T) {
	store, client := newTestStore(t), newTestClient(t)
	client.Store.LID = types.EmptyJID
	mine := historyItem("MINE", types.EmptyJID, text("mine"))
	mine.Message.Key.FromMe = proto.Bool(true)
	syncHistory(client, store, sentChat, mine)
	wantStored(t, store, "MINE", client.Store.ID.User+"|mine||")
}

func TestEditsAndDeletionsMarkTheStoredMessage(t *testing.T) {
	t.Setenv("WHATSAPP_EAGER_DOWNLOAD", "false")
	client := newTestClient(t)
	if err := client.Store.LIDs.PutLIDMapping(context.Background(), memberB, memberBPN); err != nil {
		t.Fatal(err)
	}
	original := text("meet at 5")
	adminRevoke := func(id string, author types.JID) *events.Message {
		evt := liveEvent("R", testGroup, memberA, revokeOf(id, author))
		evt.Info.Edit = types.EditAttributeAdminRevoke
		return evt
	}
	resync := func(store *MessageStore) {
		syncHistory(client, store, testGroup, historyItem("M", memberB, original))
	}
	live := func(sender types.JID, m *waProto.Message) func(*MessageStore) {
		return func(store *MessageStore) {
			handleMessage(client, store, liveEvent("E", testGroup, sender, m), waLog.Noop)
		}
	}
	cases := []struct {
		name  string
		steps []func(*MessageStore)
		want  string
	}{
		{"untouched", nil, "meet at 5||"},
		{"edit", []func(*MessageStore){live(memberB, editOf("M", text("meet at 7")))}, "meet at 7||edited"},
		{"edit under the sender's phone number", []func(*MessageStore){live(memberBPN, editOf("M", text("meet at 7")))}, "meet at 7||edited"},
		{"edit by someone else", []func(*MessageStore){live(memberA, editOf("M", text("meet at 7")))}, "meet at 5||"},
		{"second edit", []func(*MessageStore){live(memberB, editOf("M", text("meet at 7"))), live(memberB, editOf("M", text("meet at 8")))}, "meet at 8||edited"},
		{"edit, then the original again", []func(*MessageStore){live(memberB, editOf("M", text("meet at 7"))), resync}, "meet at 7||edited"},
		{"deletion", []func(*MessageStore){live(memberB, revokeOf("M", memberB))}, "meet at 5||deleted"},
		{"deletion by someone else", []func(*MessageStore){live(memberA, revokeOf("M", memberB))}, "meet at 5||"},
		{"deletion by an admin", []func(*MessageStore){func(s *MessageStore) { handleMessage(client, s, adminRevoke("M", memberB), waLog.Noop) }}, "meet at 5||deleted"},
		{"an admin deletes another message with this id", []func(*MessageStore){func(s *MessageStore) { handleMessage(client, s, adminRevoke("M", memberA), waLog.Noop) }}, "meet at 5||"},
		{"deletion, then the original again", []func(*MessageStore){live(memberB, revokeOf("M", memberB)), resync}, "meet at 5||deleted"},
		{"deletion, then an edit", []func(*MessageStore){live(memberB, revokeOf("M", memberB)), live(memberB, editOf("M", text("meet at 7")))}, "meet at 5||deleted"},
		{"edit, then deletion", []func(*MessageStore){live(memberB, editOf("M", text("meet at 7"))), live(memberB, revokeOf("M", memberB))}, "meet at 7||deleted"},
		{"reaction", []func(*MessageStore){live(memberB, &waProto.Message{ReactionMessage: &waProto.ReactionMessage{Text: proto.String("+1")}})}, "meet at 5||"},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			store := newTestStore(t)
			handleMessage(client, store, liveEvent("M", testGroup, memberB, original), waLog.Noop)
			for _, step := range c.steps {
				step(store)
			}
			wantStored(t, store, "M", memberB.User+"|"+c.want)
			wantStored(t, store, "E", "") // the edit or deletion is no message of its own
			var at time.Time
			if err := store.db.QueryRow("SELECT timestamp FROM messages WHERE id = 'M'").Scan(&at); err != nil || !at.Equal(sentAt) {
				t.Errorf("time = %v, %v, want %v", at, err, sentAt)
			}
		})
	}
}

// While a history is on its way, its messages can already be edited or deleted.
func TestEditsAndDeletionsCanComeBeforeTheMessage(t *testing.T) {
	client := newTestClient(t)
	if err := client.Store.LIDs.PutLIDMapping(context.Background(), memberB, memberBPN); err != nil {
		t.Fatal(err)
	}
	by := func(sender types.JID, m *waProto.Message) *events.Message {
		return liveEvent("E", testGroup, sender, m)
	}
	byAdmin := func(author types.JID) *events.Message {
		evt := by(memberA, revokeOf("M", author))
		evt.Info.Edit = types.EditAttributeAdminRevoke
		return evt
	}
	edit, deletion := editOf("M", text("meet at 7")), revokeOf("M", memberB)
	for _, c := range []struct {
		name   string
		before []*events.Message
		want   string
	}{
		{"edit", []*events.Message{by(memberB, edit)}, memberB.User + "|meet at 7||edited"},
		{"edit under the sender's phone number", []*events.Message{by(memberBPN, edit)}, memberBPN.User + "|meet at 7||edited"},
		{"deletion", []*events.Message{by(memberB, deletion)}, memberB.User + "|meet at 5||deleted"},
		{"deletion under the sender's phone number", []*events.Message{by(memberBPN, deletion)}, memberB.User + "|meet at 5||deleted"},
		{"deletion by someone else", []*events.Message{by(memberA, deletion)}, memberB.User + "|meet at 5||"},
		{"deletion by an admin", []*events.Message{byAdmin(memberB)}, memberB.User + "|meet at 5||deleted"},
		{"an admin deletes another message with this id", []*events.Message{byAdmin(memberA)}, memberB.User + "|meet at 5||"},
		{"deletion by someone else, then by the sender", []*events.Message{by(memberA, deletion), by(memberB, deletion)}, memberB.User + "|meet at 5||deleted"},
		{"edit, then deletion", []*events.Message{by(memberB, edit), by(memberB, deletion)}, memberB.User + "|meet at 7||deleted"},
		{"deletion, then edit", []*events.Message{by(memberB, deletion), by(memberB, edit)}, memberB.User + "|meet at 7||deleted"},
	} {
		for from, arrive := range map[string]func(*MessageStore){
			"live": func(store *MessageStore) {
				handleMessage(client, store, liveEvent("M", testGroup, memberB, text("meet at 5")), waLog.Noop)
			},
			"history": func(store *MessageStore) {
				syncHistory(client, store, testGroup, historyItem("M", memberB, text("meet at 5")))
			},
		} {
			t.Run(c.name+", "+from, func(t *testing.T) {
				store := newTestStore(t)
				for _, evt := range c.before {
					if err := handleMessage(client, store, evt, waLog.Noop); err != nil {
						t.Error(err)
					}
				}
				arrive(store)
				wantStored(t, store, "M", c.want)
				arrive(store)
				wantStored(t, store, "M", c.want)
				var other int
				if err := store.db.QueryRow("SELECT COUNT(*) FROM messages WHERE id != 'M'").Scan(&other); err != nil || other != 0 {
					t.Errorf("%d rows for the edits and deletions, %v", other, err)
				}
			})
		}
	}
}

func TestEditKeepsMediaAndTime(t *testing.T) {
	t.Setenv("WHATSAPP_EAGER_DOWNLOAD", "false")
	store, client := newTestStore(t), newTestClient(t)
	handleMessage(client, store, liveEvent("IMG", sentChat, sentChat, &waProto.Message{ImageMessage: &waProto.ImageMessage{
		Caption: proto.String("befor"), DirectPath: proto.String("/v/i"), MediaKey: []byte("key"), FileLength: proto.Uint64(5)}}), waLog.Noop)
	edit := liveEvent("E", sentChat, sentChat, editOf("IMG", &waProto.Message{ImageMessage: &waProto.ImageMessage{Caption: proto.String("before")}}))
	edit.Info.Timestamp = sentAt.Add(time.Minute)
	handleMessage(client, store, edit, waLog.Noop)

	wantStored(t, store, "IMG", sentChat.User+"|before|image|edited")
	var path string
	var at time.Time
	if err := store.db.QueryRow("SELECT direct_path, timestamp FROM messages WHERE id = 'IMG'").Scan(&path, &at); err != nil || path != "/v/i" || !at.Equal(sentAt) {
		t.Errorf("after the edit: path %q, time %v, %v", path, at, err)
	}

	// The original came before this device was linked.
	handleMessage(client, store, liveEvent("E2", sentChat, sentChat, editOf("NEVERSEEN", text("the only version here"))), waLog.Noop)
	wantStored(t, store, "NEVERSEEN", sentChat.User+"|the only version here||edited")
}

// WhatsApp also sends edits encrypted with a key that came with the original.
func TestEncryptedEdit(t *testing.T) {
	key := &waCommon.MessageKey{ID: proto.String("M"), RemoteJID: proto.String(sentChat.String()), FromMe: proto.Bool(true)}
	list := types.NewJID("1700000001", types.BroadcastServer)
	bare, inProtocol := text("meet at 7"), &waProto.Message{ProtocolMessage: &waProto.ProtocolMessage{
		Type: waProto.ProtocolMessage_MESSAGE_EDIT.Enum(), Key: key, EditedMessage: text("meet at 7")}}
	for name, c := range map[string]struct {
		chat    types.JID
		content *waProto.Message
	}{
		"bare":                     {sentChat, bare},
		"wrapped":                  {sentChat, inProtocol},
		"through a broadcast list": {list, bare},
	} {
		store, client := newTestStore(t), newTestClient(t)
		handleMessage(client, store, liveEvent("M", c.chat, sentChat, text("meet at 5")), waLog.Noop)
		secret, iv := make([]byte, 32), make([]byte, 12)
		if err := client.Store.MsgSecrets.PutMessageSecret(context.Background(), c.chat, sentChat, "M", secret); err != nil {
			t.Fatal(err)
		}
		plain, err := proto.Marshal(c.content)
		if err != nil {
			t.Fatal(err)
		}
		editKey, err := hkdf.Key(sha256.New, secret, nil, "M"+sentChat.String()+sentChat.String()+"Message Edit", 32)
		if err != nil {
			t.Fatal(err)
		}
		block, _ := aes.NewCipher(editKey)
		gcm, _ := cipher.NewGCM(block)
		handleMessage(client, store, liveEvent("E", c.chat, sentChat, &waProto.Message{SecretEncryptedMessage: &waProto.SecretEncryptedMessage{
			TargetMessageKey: key, SecretEncType: waE2E.SecretEncryptedMessage_MESSAGE_EDIT.Enum(),
			EncIV: iv, EncPayload: gcm.Seal(nil, iv, plain, nil)}}), waLog.Noop)
		if got, want := storedMessage(t, store, "M"), sentChat.User+"|meet at 7||edited"; got != want {
			t.Errorf("%s: stored as %q, want %q", name, got, want)
		}
	}
}

// Whoever sends a message chooses its id.
func TestAnotherSenderCannotReplaceAMessage(t *testing.T) {
	t.Setenv("WHATSAPP_EAGER_DOWNLOAD", "false")
	store, client := newTestStore(t), newTestClient(t)
	mine := liveEvent("MINE", testGroup, sentByMe, text("I never agreed to that"))
	mine.Info.IsFromMe = true
	handleMessage(client, store, mine, waLog.Noop)
	handleMessage(client, store, liveEvent("THEIRS", testGroup, memberA, text("I will pay you on Friday")), waLog.Noop)
	for _, id := range []string{"MINE", "THEIRS"} {
		handleMessage(client, store, liveEvent(id, testGroup, memberB, text("hi")), waLog.Noop)
		handleMessage(client, store, liveEvent("E", testGroup, memberB, editOf(id, text("hi"))), waLog.Noop)
		syncHistory(client, store, testGroup, historyItem(id, memberB, text("hi")))
	}
	wantStored(t, store, "MINE", sentByMe.User+"|I never agreed to that||")
	wantStored(t, store, "THEIRS", memberA.User+"|I will pay you on Friday||")

	// The same person again, under the other id: the newer media address is taken.
	if err := client.Store.LIDs.PutLIDMapping(context.Background(), memberB, memberBPN); err != nil {
		t.Fatal(err)
	}
	photo := func(path string) *waProto.Message {
		return &waProto.Message{ImageMessage: &waProto.ImageMessage{DirectPath: proto.String(path)}}
	}
	handleMessage(client, store, liveEvent("PHOTO", testGroup, memberBPN, photo("/v/old")), waLog.Noop)
	syncHistory(client, store, testGroup, historyItem("PHOTO", memberB, photo("/v/new")))
	var path string
	if err := store.db.QueryRow("SELECT direct_path FROM messages WHERE id = 'PHOTO'").Scan(&path); err != nil || path != "/v/new" {
		t.Errorf("direct path = %q, %v, want the newer /v/new", path, err)
	}
}

// A second copy of a message by the same person, whose id the bridge cannot
// always tell: the older copy is refreshed instead of refused.
func TestTheSamePersonUnderAnotherID(t *testing.T) {
	t.Setenv("WHATSAPP_EAGER_DOWNLOAD", "false")
	store, client := newTestStore(t), newTestClient(t)
	photo := func(path, key string) *waProto.Message {
		return &waProto.Message{ImageMessage: &waProto.ImageMessage{DirectPath: proto.String(path), MediaKey: []byte(key), FileSHA256: []byte("sum")}}
	}
	wantPath := func(id, want string) {
		t.Helper()
		var path string
		if err := store.db.QueryRow("SELECT direct_path FROM messages WHERE id = ?", id).Scan(&path); err != nil || path != want {
			t.Errorf("%s: direct path = %q, %v, want %q", id, path, err, want)
		}
	}

	// My other id is not known to be mine.
	mine := liveEvent("MINE", testGroup, sentByMe, photo("/v/old", "key"))
	mine.Info.IsFromMe = true
	handleMessage(client, store, mine, waLog.Noop)
	again := historyItem("MINE", types.EmptyJID, photo("/v/new", "key"))
	again.Message.Key.FromMe = proto.Bool(true)
	syncHistory(client, store, testGroup, again)
	wantPath("MINE", "/v/new")
	edit := historyItem("E", types.EmptyJID, editOf("MINE", photo("", "key")))
	edit.Message.Message.EditedMessage.Message.ProtocolMessage.EditedMessage.ImageMessage.Caption = proto.String("my caption")
	edit.Message.Key.FromMe = proto.Bool(true)
	syncHistory(client, store, testGroup, edit)
	wantStored(t, store, "MINE", sentByMe.User+"|my caption|image|edited")

	// Nobody has said yet that these two ids are one person, but it is the same file.
	handleMessage(client, store, liveEvent("FILE", testGroup, memberB, photo("/v/old", "key")), waLog.Noop)
	syncHistory(client, store, testGroup, historyItem("FILE", memberBPN, photo("/v/new", "key")))
	wantPath("FILE", "/v/new")
	wantStored(t, store, "FILE", memberB.User+"||image|")
	handleMessage(client, store, liveEvent("FILE", testGroup, memberA, photo("/v/other", "other")), waLog.Noop)
	wantPath("FILE", "/v/new")
}

// Older versions also wrote the server or the device into the sender column.
func TestOlderSendersAreShortened(t *testing.T) {
	store, client := newTestStore(t), newTestClient(t)
	for id, sender := range map[string]string{"SERVER": memberA.String(), "DEVICE": memberA.User + ":12", "BOTH": memberA.User + ":12@lid"} {
		handleMessage(client, store, liveEvent(id, testGroup, memberA, text("old")), waLog.Noop)
		if _, err := store.db.Exec("UPDATE messages SET sender = ? WHERE id = ?", sender, id); err != nil {
			t.Fatal(err)
		}
	}
	store.Close()
	store, err := NewMessageStore()
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()
	for _, id := range []string{"SERVER", "DEVICE", "BOTH"} {
		wantStored(t, store, id, memberA.User+"|old||")
	}
}

// Rows that older versions left without an author, under the group's own id.
func TestEditsAndDeletionsOfMessagesWithoutAnAuthor(t *testing.T) {
	t.Setenv("WHATSAPP_EAGER_DOWNLOAD", "false")
	store, client := newTestStore(t), newTestClient(t)
	photo := func(caption, path string) *waProto.Message {
		return &waProto.Message{ImageMessage: &waProto.ImageMessage{Caption: proto.String(caption), DirectPath: proto.String(path)}}
	}
	syncHistory(client, store, testGroup, historyItem("EDITED", types.EmptyJID, photo("befor", "/v/good")),
		historyItem("DELETED", types.EmptyJID, text("gone")))
	handleMessage(client, store, liveEvent("E", testGroup, memberA, editOf("EDITED", photo("before", ""))), waLog.Noop)
	handleMessage(client, store, liveEvent("R", testGroup, memberA, revokeOf("DELETED", memberA)), waLog.Noop)

	wantStored(t, store, "EDITED", memberA.User+"|before|image|edited")
	wantStored(t, store, "DELETED", memberA.User+"|gone||deleted")
	var path string
	if err := store.db.QueryRow("SELECT direct_path FROM messages WHERE id = 'EDITED'").Scan(&path); err != nil || path != "/v/good" {
		t.Errorf("after the edit the direct path is %q, %v", path, err)
	}
}

func TestMessagesWithoutTextLeaveAPlaceholder(t *testing.T) {
	t.Setenv("WHATSAPP_EAGER_DOWNLOAD", "false")
	store, client := newTestStore(t), newTestClient(t)
	poll := &waProto.PollCreationMessage{Name: proto.String("Lunch?")}
	cases := map[string]struct {
		msg  *waProto.Message
		want string
	}{
		"LOCATION": {&waProto.Message{LocationMessage: &waProto.LocationMessage{Name: proto.String("Cafe"), Address: proto.String("1 Test Street")}}, "[location: Cafe]|"},
		"ADDRESS":  {&waProto.Message{LocationMessage: &waProto.LocationMessage{Address: proto.String("1 Test Street")}}, "[location: 1 Test Street]|"},
		"PIN":      {&waProto.Message{LocationMessage: &waProto.LocationMessage{DegreesLatitude: proto.Float64(40.4), DegreesLongitude: proto.Float64(-49.123456)}}, "[location: 40.40000, -49.12346]|"},
		"LIVE":     {&waProto.Message{LiveLocationMessage: &waProto.LiveLocationMessage{Caption: proto.String("on my way")}}, "[live location: on my way]|"},
		"LIVEBARE": {&waProto.Message{LiveLocationMessage: &waProto.LiveLocationMessage{}}, "[live location]|"},
		"CONTACT":  {&waProto.Message{ContactMessage: &waProto.ContactMessage{DisplayName: proto.String("Test Plumber"), Vcard: proto.String("BEGIN:VCARD")}}, "[contact: Test Plumber]|"},
		"CONTACTS": {&waProto.Message{ContactsArrayMessage: &waProto.ContactsArrayMessage{Contacts: []*waProto.ContactMessage{{DisplayName: proto.String("Test A")}, {DisplayName: proto.String("Test B")}}}}, "[contacts: Test A, Test B]|"},
		"POLL1":    {&waProto.Message{PollCreationMessage: poll}, "[poll: Lunch?]|"},
		"POLL2":    {&waProto.Message{PollCreationMessageV2: poll}, "[poll: Lunch?]|"},
		"POLL3":    {&waProto.Message{PollCreationMessageV3: poll}, "[poll: Lunch?]|"},
		"POLL4":    {&waProto.Message{PollCreationMessageV4: wrapped(&waProto.Message{PollCreationMessage: poll})}, "[poll: Lunch?]|"},
		"POLL5":    {&waProto.Message{PollCreationMessageV5: poll}, "[poll: Lunch?]|"},
		"POLL6":    {&waProto.Message{PollCreationMessageV6: poll}, "[poll: Lunch?]|"},
		"EVENT":    {&waProto.Message{EventMessage: &waProto.EventMessage{Name: proto.String("Party")}}, "[event: Party]|"},
		"INVITE":   {&waProto.Message{GroupInviteMessage: &waProto.GroupInviteMessage{GroupName: proto.String("Test Group")}}, "[group invite: Test Group]|"},
		"BUTTONS":  {&waProto.Message{ButtonsMessage: &waProto.ButtonsMessage{ContentText: proto.String("Your code is 000")}}, "[message with buttons: Your code is 000]|"},
		"TEMPLATE": {&waProto.Message{TemplateMessage: &waProto.TemplateMessage{HydratedTemplate: &waProto.TemplateMessage_HydratedFourRowTemplate{HydratedContentText: proto.String("Your order shipped")}}}, "[message with buttons: Your order shipped]|"},
		"TEMPLFMT": {&waProto.Message{TemplateMessage: &waProto.TemplateMessage{Format: &waProto.TemplateMessage_HydratedFourRowTemplate_{HydratedFourRowTemplate: &waProto.TemplateMessage_HydratedFourRowTemplate{HydratedContentText: proto.String("Your order shipped")}}}}, "[message with buttons: Your order shipped]|"},
		"INTERACT": {&waProto.Message{InteractiveMessage: &waProto.InteractiveMessage{Body: &waProto.InteractiveMessage_Body{Text: proto.String("Your booking")}}}, "[message with buttons: Your booking]|"},
		"TEMPLINT": {&waProto.Message{TemplateMessage: &waProto.TemplateMessage{Format: &waProto.TemplateMessage_InteractiveMessageTemplate{InteractiveMessageTemplate: &waProto.InteractiveMessage{Body: &waProto.InteractiveMessage_Body{Text: proto.String("Your booking")}}}}}, "[message with buttons: Your booking]|"},
		"LIST":     {&waProto.Message{ListMessage: &waProto.ListMessage{Title: proto.String("Menu"), Description: proto.String("Pick one")}}, "[message with buttons: Pick one]|"},
		"PRODUCT":  {&waProto.Message{ProductMessage: &waProto.ProductMessage{Product: &waProto.ProductMessage_ProductSnapshot{Title: proto.String("Blue mug")}}}, "[product: Blue mug]|"},
		"ORDER":    {&waProto.Message{OrderMessage: &waProto.OrderMessage{OrderTitle: proto.String("Two mugs")}}, "[order: Two mugs]|"},
		"INVOICE":  {&waProto.Message{InvoiceMessage: &waProto.InvoiceMessage{Note: proto.String("For the mugs")}}, "[invoice: For the mugs]|"},
		"REQUEST":  {&waProto.Message{RequestPaymentMessage: &waProto.RequestPaymentMessage{NoteMessage: text("Lunch")}}, "[payment request: Lunch]|"},
		"PAYMENT":  {&waProto.Message{SendPaymentMessage: &waProto.SendPaymentMessage{NoteMessage: text("Lunch")}}, "[payment: Lunch]|"},
		"STICKERS": {&waProto.Message{StickerPackMessage: &waE2E.StickerPackMessage{Name: proto.String("Cats")}}, "[sticker pack: Cats]|"},
		"CALL":     {&waProto.Message{CallLogMesssage: &waProto.CallLogMessage{}}, "[call]|"},
		"PLANNED":  {&waProto.Message{ScheduledCallCreationMessage: &waProto.ScheduledCallCreationMessage{Title: proto.String("Standup")}}, "[planned call: Standup]|"},
		"BUSINESS": {&waProto.Message{HighlyStructuredMessage: &waProto.HighlyStructuredMessage{}}, "[business message]|"},
		"AIANSWER": {&waProto.Message{RichResponseMessage: &waE2E.AIRichResponseMessage{}}, "[AI answer]|"},
		"TAPPED":   {&waProto.Message{ButtonsResponseMessage: &waProto.ButtonsResponseMessage{Response: &waProto.ButtonsResponseMessage_SelectedDisplayText{SelectedDisplayText: "Yes"}}}, "[chose: Yes]|"},
		"TAPTEMPL": {&waProto.Message{TemplateButtonReplyMessage: &waProto.TemplateButtonReplyMessage{SelectedDisplayText: proto.String("Yes")}}, "[chose: Yes]|"},
		"PICKED":   {&waProto.Message{ListResponseMessage: &waProto.ListResponseMessage{Title: proto.String("Tuesday")}}, "[chose: Tuesday]|"},
		"ANSWERED": {&waProto.Message{InteractiveResponseMessage: &waProto.InteractiveResponseMessage{Body: &waProto.InteractiveResponseMessage_Body{Text: proto.String("Booked")}}}, "[chose: Booked]|"},
		"ROUND":    {&waProto.Message{PtvMessage: &waProto.VideoMessage{DirectPath: proto.String("/v/x"), FileLength: proto.Uint64(9)}}, "|video"},
	}
	for id, c := range cases {
		handleMessage(client, store, liveEvent(id, sentChat, sentChat, c.msg), waLog.Noop)
		wantStored(t, store, id, sentChat.User+"|"+c.want+"|")
	}
	handleMessage(client, store, liveEvent("REACTION", sentChat, sentChat, &waProto.Message{ReactionMessage: &waProto.ReactionMessage{Text: proto.String("+1")}}), waLog.Noop)
	wantStored(t, store, "REACTION", "")
}

func TestGroupNamesFollowTheGroup(t *testing.T) {
	store, client := newTestStore(t), newTestClient(t)
	jid := testGroup.String()
	if err := store.StoreChat(jid, "Group "+testGroup.User, sentAt); err != nil {
		t.Fatal(err)
	}
	conversation := &waHistorySync.Conversation{ID: proto.String(jid), Name: proto.String("Test Family")}
	if got := GetChatName(client, store, testGroup, jid, conversation, ""); got != "Test Family" {
		t.Errorf("a group stored without its name is still called %q", got)
	}
	if got := GetChatName(client, store, testGroup, jid, nil, ""); got != "Group "+testGroup.User {
		t.Errorf("name = %q while WhatsApp cannot be asked, want the placeholder", got)
	}
}

// A busy group without a name would otherwise ask WhatsApp once per message.
func TestGroupNamesAreAskedForOncePerHour(t *testing.T) {
	store := newTestStore(t)
	asked, answer := 0, ""
	name := func(at time.Time) string {
		return store.groupName(testGroup, at, func() string { asked++; return answer })
	}
	for minute := range 59 {
		if got := name(sentAt.Add(time.Duration(minute) * time.Minute)); got != "" {
			t.Errorf("name = %q, want none", got)
		}
	}
	if asked != 1 {
		t.Errorf("asked %d times within an hour, want once", asked)
	}
	answer = "Test Family"
	if got := name(sentAt.Add(61 * time.Minute)); got != "Test Family" || asked != 2 {
		t.Errorf("an hour later: name = %q after %d questions, want the new one", got, asked)
	}
}

func TestPrintedNamesHaveNoControlCharacters(t *testing.T) {
	t.Setenv("WHATSAPP_EAGER_DOWNLOAD", "false")
	store, client := newTestStore(t), newTestClient(t)
	const evil = "\x1b]52;c;ZXZpbA==\x07\u009b2J\r\n"
	if _, _, err := client.Store.Contacts.PutPushName(context.Background(), sentChat, "Test"+evil+"Name"); err != nil {
		t.Fatal(err)
	}
	said := captureStdout(t, func() {
		logger := safeLogger{waLog.Stdout("Client", "INFO", false)}
		logger.Sub("Lib").Warnf("Test node %s", "\x1b[2J\u009b2J") // as whatsmeow prints what it does not know
		handleMessage(client, store, liveEvent("A"+evil, sentChat, sentChat, text("x")), logger)
		handleMessage(client, store, liveEvent("B", sentChat, sentChat, text("x")), logger)
		conversation := &waHistorySync.Conversation{Name: proto.String("Test" + evil + "Group")}
		GetChatName(client, store, testGroup, testGroup.String(), conversation, "")
		postTo(t, restHandler(client, store, testToken), "/api/send", `{"recipient":"15550100\u001b[2J","media_path":"/tmp/\u001b[2J"}`)
	})
	if !strings.Contains(said, "Test") {
		t.Fatalf("the names were not printed: %q", said)
	}
	for _, line := range strings.Split(said, "\n") {
		if strings.ContainsFunc(line, unicode.IsControl) || strings.HasPrefix(line, "Name") || strings.HasPrefix(line, "Group") {
			t.Errorf("control characters in the output: %q", line)
		}
	}
}

// The sender declares the size; SQLite holds no number above 2^63-1.
func TestImpossibleSizeDoesNotLoseTheMessage(t *testing.T) {
	store, client := newTestStore(t), newTestClient(t)
	handleMessage(client, store, liveEvent("HUGE", sentChat, sentChat, &waProto.Message{DocumentMessage: &waProto.DocumentMessage{
		FileName: proto.String("a.pdf"), Caption: proto.String("the caption"), FileLength: proto.Uint64(1 << 63)}}), waLog.Noop)
	wantStored(t, store, "HUGE", sentChat.User+"|the caption|document|")
}

func TestCutOffOggDoesNotCrash(t *testing.T) {
	page := func(sequence byte, granule uint16, payload []byte) []byte {
		header := make([]byte, 27)
		copy(header, "OggS")
		binary.LittleEndian.PutUint16(header[6:], granule)
		header[18], header[26] = sequence, 1
		return append(append(header, byte(len(payload))), payload...)
	}
	head := append([]byte("OpusHead\x01\x01\x38\x01\x80\xbb\x00\x00\x00\x00\x00"), make([]byte, 5)...)
	file := append(page(0, 0, head), page(1, 48000, make([]byte, 200))...)
	for length := 4; length <= len(file); length++ {
		if _, _, err := analyzeOggOpus(file[:length:length]); err != nil {
			t.Errorf("cut to %d bytes: %v", length, err)
		}
	}
}

func TestHistorySyncReportsProgress(t *testing.T) {
	store, client := newTestStore(t), newTestClient(t)
	said := captureStdout(t, func() {
		syncHistory(client, store, sentChat, historyItem("H1", types.EmptyJID, text("a")), historyItem("H2", types.EmptyJID, text("b")),
			historyItem("H3", types.EmptyJID, &waProto.Message{ReactionMessage: &waProto.ReactionMessage{Text: proto.String("+1")}}))
	})
	if want := "History sync: 2 messages from 1 chat stored, 40% done"; !strings.Contains(said, want) {
		t.Errorf("no line %q in %q", want, said)
	}
}

func TestAPINeedsTheToken(t *testing.T) {
	client, store := newTestClient(t), newTestStore(t)
	token, err := apiToken()
	if err != nil || len(token) != 64 {
		t.Fatalf("apiToken = %d characters, %v, want 64", len(token), err)
	}
	path := filepath.Join("store", "api-token")
	kept, err := os.ReadFile(path)
	if err != nil || string(kept) != token {
		t.Errorf("the file holds %q, %v, want the token", kept, err)
	}
	if err := os.Chmod(path, 0o644); err != nil {
		t.Fatal(err)
	}
	if again, err := apiToken(); err != nil || again != token {
		t.Errorf("the token changed on the next start: %v", err)
	}
	if info, err := os.Stat(path); err != nil || runtime.GOOS != "windows" && info.Mode().Perm() != 0o600 {
		t.Errorf("mode of %s: %v, %v, want 600", path, info.Mode(), err)
	}

	handler := restHandler(client, store, token)
	for _, endpoint := range []string{"/api/status", "/api/send", "/api/download", "/api/media-retry", "/api/resync-history", "/"} {
		for _, header := range []string{"", "Bearer", "Bearer ", token, "Bearer " + token[:63], "Bearer " + token + "0", "Basic " + token} {
			r := httptest.NewRequest(http.MethodPost, endpoint, strings.NewReader("{}"))
			r.Host = "127.0.0.1:8090"
			if header != "" {
				r.Header.Set("Authorization", header)
			}
			w := httptest.NewRecorder()
			handler.ServeHTTP(w, r)
			if w.Code != http.StatusUnauthorized || !strings.Contains(w.Body.String(), "api-token") {
				t.Errorf("%s with Authorization %q: %d %q, want 401 naming the file", endpoint, header, w.Code, w.Body)
			}
		}
	}
	r := httptest.NewRequest(http.MethodGet, "/api/status", nil)
	r.Host = "127.0.0.1:8090"
	r.Header.Set("Authorization", "Bearer "+token)
	w := httptest.NewRecorder()
	if handler.ServeHTTP(w, r); w.Code != http.StatusOK {
		t.Errorf("with the token: %d, want 200", w.Code)
	}

	big := `{"recipient":"15550100","message":"` + strings.Repeat("a", 1<<20) + `"}`
	if code, _ := postTo(t, restHandler(client, store, testToken), "/api/send", big); code != http.StatusBadRequest {
		t.Errorf("a body over 1 MB: %d, want 400", code)
	}
}

func TestFilesOfTheStoreCannotBeSent(t *testing.T) {
	newTestStore(t)
	outside := t.TempDir()
	secret := filepath.Join("store", "whatsapp.db")
	photo := filepath.Join("store", "15550001@s.whatsapp.net", "photo.jpg")
	other := filepath.Join(outside, "notes.txt")
	if err := os.MkdirAll(filepath.Dir(photo), 0o700); err != nil {
		t.Fatal(err)
	}
	for _, path := range []string{secret, photo, other} {
		if err := os.WriteFile(path, []byte("synthetic"), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	absolute := func(path string) string {
		path, err := filepath.Abs(path)
		if err != nil {
			t.Fatal(err)
		}
		return path
	}
	refused := []string{secret, absolute(secret), absolute(filepath.Dir(photo)) + "/../whatsapp.db", filepath.Join("store", "messages.db")}
	allowed := []string{photo, absolute(photo), other}
	link := filepath.Join(outside, "link.jpg")
	if os.Symlink(absolute(secret), link) == nil {
		refused = append(refused, link)
	}
	folder := filepath.Join(outside, "folder")
	if os.Symlink(absolute("store"), folder) == nil {
		refused = append(refused, filepath.Join(folder, "whatsapp.db"))
		allowed = append(allowed, filepath.Join(folder, "15550001@s.whatsapp.net", "photo.jpg"))
	}
	twin := filepath.Join(outside, "twin.jpg")
	if os.Link(secret, twin) == nil {
		refused = append(refused, twin)
	}
	for _, path := range refused {
		if data, err := readFileToSend(path); err == nil || len(data) > 0 {
			t.Errorf("%s would be sent", path)
		}
	}
	for _, path := range allowed {
		if data, err := readFileToSend(path); err != nil || string(data) != "synthetic" {
			t.Errorf("%s: %q, %v, want its content", path, data, err)
		}
	}
	if _, err := readFileToSend(filepath.Join(outside, "missing")); err == nil {
		t.Error("a missing file was read")
	}
}

func TestDocumentsKeepNameAndType(t *testing.T) {
	for path, want := range map[string][2]string{
		"/tmp/test/offer.pdf":               {"offer.pdf", "application/pdf"},
		`C:\Users\test\Documents\offer.PDF`: {"offer.PDF", "application/pdf"},
		"report.unknown-kind":               {"report.unknown-kind", "application/octet-stream"},
		"/tmp/README":                       {"README", "application/octet-stream"},
	} {
		doc := documentToSend(path, "caption", whatsmeow.UploadResponse{FileLength: 5})
		if doc.GetFileName() != want[0] || doc.GetTitle() != want[0] || doc.GetMimetype() != want[1] || doc.GetCaption() != "caption" || doc.GetFileLength() != 5 {
			t.Errorf("%s is sent as %v, want name and title %q, type %q", path, doc, want[0], want[1])
		}
	}
}

func TestDownloadsStopAtTheByteLimit(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/chunked" {
			w.(http.Flusher).Flush() // no Content-Length
		}
		w.Write(make([]byte, 5000))
	}))
	defer server.Close()
	client := mediaHTTPClient(http.DefaultTransport)
	fetch := func(ctx context.Context, path string) (int, error) {
		r, err := http.NewRequestWithContext(ctx, http.MethodGet, server.URL+path, nil)
		if err != nil {
			t.Fatal(err)
		}
		resp, err := client.Do(r)
		if err != nil {
			t.Fatal(err)
		}
		defer resp.Body.Close()
		data, err := io.ReadAll(resp.Body)
		return len(data), err
	}
	for _, path := range []string{"/", "/chunked"} {
		var tooLarge *http.MaxBytesError
		if n, err := fetch(withByteLimit(context.Background(), 1000), path); n > 1000 || !errors.As(err, &tooLarge) {
			t.Errorf("%s: read %d bytes, %v, want at most 1000 and an error", path, n, err)
		}
		if n, err := fetch(withByteLimit(context.Background(), 5000), path); n != 5000 || err != nil {
			t.Errorf("%s: read %d bytes, %v, want all 5000", path, n, err)
		}
		if n, err := fetch(context.Background(), path); n != 5000 || err != nil {
			t.Errorf("%s, asked for by the user: read %d bytes, %v, want all 5000", path, n, err)
		}
	}
}

// A server that falls silent would hold up everything behind the download.
func TestSilentDownloadsEnd(t *testing.T) {
	usual := mediaSilence
	defer func() { mediaSilence = usual }()
	mediaSilence = 300 * time.Millisecond
	gone := make(chan struct{})
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/silent":
			<-gone
		case "/half":
			w.Write([]byte("half"))
			w.(http.Flusher).Flush()
			<-gone
		case "/slow":
			for range 5 {
				w.Write([]byte("part "))
				w.(http.Flusher).Flush()
				time.Sleep(mediaSilence / 3)
			}
		case "/upload":
			io.Copy(io.Discard, r.Body)
			time.Sleep(2 * mediaSilence)
			w.Write([]byte("stored"))
		}
	}))
	defer server.Close()
	defer close(gone)
	client := mediaHTTPClient(http.DefaultTransport)
	for _, c := range []struct{ method, path, body, want string }{
		{http.MethodGet, "/silent", "", ""},
		{http.MethodGet, "/half", "", ""},
		{http.MethodDelete, "/silent", "", ""},
		{http.MethodGet, "/slow", "", "part part part part part "},
		{http.MethodPost, "/upload", "a file", "stored"}, // the server may take its time with a large one
	} {
		var body io.Reader
		if c.body != "" {
			body = strings.NewReader(c.body)
		}
		// So that a request without an end of its own fails the test instead of blocking it.
		ctx, cancel := context.WithTimeout(context.Background(), 20*mediaSilence)
		r, err := http.NewRequestWithContext(ctx, c.method, server.URL+c.path, body)
		if err != nil {
			t.Fatal(err)
		}
		var got []byte
		resp, err := client.Do(r)
		if err == nil {
			got, err = io.ReadAll(resp.Body)
			resp.Body.Close()
		}
		if ctx.Err() != nil {
			t.Errorf("%s %s does not end", c.method, c.path)
		} else if c.want == "" && err == nil || c.want != "" && (err != nil || string(got) != c.want) {
			t.Errorf("%s %s: read %q, %v, want %q", c.method, c.path, got, err, c.want)
		}
		cancel()
	}
}

// fakeMedia stands in for WhatsApp's media server.
type fakeMedia struct {
	now, most, done atomic.Int32
	release         chan struct{}
	limit           atomic.Int64
	err             error
}

func (f *fakeMedia) Download(ctx context.Context, _ whatsmeow.DownloadableMessage) ([]byte, error) {
	f.limit.Store(byteLimit(ctx))
	for now := f.now.Add(1); ; {
		most := f.most.Load()
		if now <= most || f.most.CompareAndSwap(most, now) {
			break
		}
	}
	<-f.release
	f.now.Add(-1)
	f.done.Add(1)
	return []byte("synthetic"), f.err
}

func storeTestFile(t *testing.T, store *MessageStore, id string) {
	t.Helper()
	if err := store.StoreChat(sentChat.String(), "c", sentAt); err != nil {
		t.Fatal(err)
	}
	if err := store.StoreMessage(id, sentChat.String(), sentChat.User, "", sentAt, false, "document", id+"_a.pdf", "", "/v/p",
		[]byte("k"), []byte("h"), []byte("e"), 9); err != nil {
		t.Fatal(err)
	}
}

func TestAutomaticDownloadsAreLimited(t *testing.T) {
	t.Setenv("WHATSAPP_EAGER_MAX_MB", "7")
	store := newTestStore(t)
	media := &fakeMedia{release: make(chan struct{})}
	for i := range 20 {
		id := "M" + strconv.Itoa(i)
		storeTestFile(t, store, id)
		downloadAutomatically(media, store, id, sentChat.String(), waLog.Noop) // must not block
	}
	time.Sleep(200 * time.Millisecond)
	if n := media.now.Load(); n != 3 {
		t.Errorf("%d downloads run at once, want 3", n)
	}
	close(media.release)
	for deadline := time.Now().Add(10 * time.Second); media.done.Load() < 20 && time.Now().Before(deadline); {
		time.Sleep(10 * time.Millisecond)
	}
	if done, most := media.done.Load(), media.most.Load(); done != 20 || most > 3 {
		t.Errorf("%d of 20 files fetched, up to %d at once", done, most)
	}
	if got := media.limit.Load(); got != 7<<20 {
		t.Errorf("an automatic download may take %d bytes, want 7 MB", got)
	}
	for len(automaticDownloads) > 0 { // the last ones are still writing
		time.Sleep(10 * time.Millisecond)
	}
}

func TestWhatIsDownloadedAutomatically(t *testing.T) {
	image := func(size uint64, viewOnce bool) *waProto.Message {
		return &waProto.Message{ImageMessage: &waProto.ImageMessage{FileLength: proto.Uint64(size), ViewOnce: proto.Bool(viewOnce)}}
	}
	channel := types.NewJID("120363000000000009", types.NewsletterServer)
	for _, c := range []struct {
		name string
		evt  *events.Message
		size uint64
		want bool
	}{
		{"photo", liveEvent("A", sentChat, sentChat, image(9, false)), 9, true},
		{"no file", liveEvent("A", sentChat, sentChat, text("x")), 0, false},
		{"too large", liveEvent("A", sentChat, sentChat, image(200<<20, false)), 200 << 20, false},
		{"view once", liveEvent("A", sentChat, sentChat, image(9, true)), 9, false},
		{"view once, wrapped", liveEvent("A", sentChat, sentChat, &waProto.Message{ViewOnceMessageV2: wrapped(image(9, false))}), 9, false},
		{"view-once voice note", liveEvent("A", sentChat, sentChat, &waProto.Message{AudioMessage: &waProto.AudioMessage{ViewOnce: proto.Bool(true)}}), 9, false},
		{"channel", liveEvent("A", channel, channel, image(9, false)), 9, false},
	} {
		if got := wantsAutomaticDownload(c.evt, c.size); got != c.want {
			t.Errorf("%s: %v, want %v", c.name, got, c.want)
		}
	}
	t.Setenv("WHATSAPP_EAGER_DOWNLOAD", "false")
	if wantsAutomaticDownload(liveEvent("A", sentChat, sentChat, image(9, false)), 9) {
		t.Error("downloads although WHATSAPP_EAGER_DOWNLOAD is false")
	}
}

// A file that exists counts as downloaded, so half of one must never be left.
func TestOnlyWholeFilesAreKept(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "a.ogg")
	diskFull := errors.New("disk full")
	if err := saveWhole(path, io.MultiReader(strings.NewReader("half"), iotest.ErrReader(diskFull))); !errors.Is(err, diskFull) {
		t.Errorf("err = %v, want %v", err, diskFull)
	}
	if left, _ := os.ReadDir(dir); len(left) != 0 {
		t.Errorf("a failed download left %v", left)
	}
	if err := saveWhole(path, strings.NewReader("whole")); err != nil {
		t.Fatal(err)
	}
	data, err := os.ReadFile(path)
	if left, _ := os.ReadDir(dir); err != nil || string(data) != "whole" || len(left) != 1 {
		t.Errorf("saved %q, %v, folder %v", data, err, left)
	}

	store := newTestStore(t)
	storeTestFile(t, store, "DOC")
	media := &fakeMedia{release: make(chan struct{})}
	close(media.release)
	ok, _, _, path, err := downloadMedia(context.Background(), media, store, "DOC", sentChat.String())
	if data, _ := os.ReadFile(path); !ok || err != nil || string(data) != "synthetic" {
		t.Errorf("downloadMedia = %v, %v, file %q", ok, err, data)
	}
	if got := media.limit.Load(); got != 2<<30 {
		t.Errorf("a download the user asked for may take %d bytes, want 2 GB", got)
	}
}

func TestGroupRenameIsStored(t *testing.T) {
	store, client := newTestStore(t), newTestClient(t)
	if err := store.StoreChat(testGroup.String(), "Old Name", sentAt); err != nil {
		t.Fatal(err)
	}
	handle := eventHandler(client, store, nil, waLog.Noop, make(chan struct{}, 1), make(chan ending, 1))
	handle(&events.GroupInfo{JID: testGroup, Topic: &types.GroupTopic{Topic: "x"}})
	handle(&events.GroupInfo{JID: testGroup, Name: &types.GroupName{Name: "New Name"}})
	if got := GetChatName(client, store, testGroup, testGroup.String(), nil, ""); got != "New Name" {
		t.Errorf("after a rename the group is called %q", got)
	}
}

// Without this the next start finds the dead session, is logged out again and
// never shows a QR code. whatsmeow deletes it too, but only after telling us.
func TestLogoutForgetsTheSession(t *testing.T) {
	ctx := context.Background()
	store, client := newTestStore(t), newTestClient(t)
	container, err := openSession(waLog.Noop)
	if err != nil {
		t.Fatal(err)
	}
	defer container.Close()
	device := container.NewDevice()
	device.ID, device.LID, device.Account = client.Store.ID, client.Store.LID, client.Store.Account
	if err := container.PutDevice(ctx, device); err != nil {
		t.Fatal(err)
	}
	endings := make(chan ending, 1)
	eventHandler(client, store, container, waLog.Noop, make(chan struct{}, 1), endings)(&events.LoggedOut{})
	if code := waitForEnd(waLog.Noop, client, nil, nil, endings, nil, nil); code != exitNeedsLink {
		t.Errorf("exit code %d, want %d", code, exitNeedsLink)
	}
	if next, err := container.GetFirstDevice(ctx); err != nil || next.ID != nil {
		t.Errorf("the next start finds session %v, %v, want none", next.ID, err)
	}
}

type fakeLink struct{ gone bool }

func (f *fakeLink) Disconnect() { f.gone = true }

func TestWaitForEnd(t *testing.T) {
	usual := connectTimeout
	defer func() { connectTimeout = usual }()
	soon := 30 * time.Millisecond
	cases := []struct {
		name      string
		connected bool
		ending    *ending
		stop      bool
		timeout   time.Duration
		want      int
		says      string
	}{
		{name: "linked, connected, Ctrl+C", connected: true, stop: true, want: 0, says: "connected!"},
		{name: "linked, never connected", timeout: soon, want: 1, says: "did not answer"},
		{name: "logged out", ending: &ending{code: 3, reason: "test reason"}, want: 3, says: "test reason"},
		{name: "refused, after a wait", ending: &ending{code: 1, reason: "test reason", wait: soon}, timeout: soon / 3, want: 1, says: "test reason"},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			connectTimeout = 10 * time.Second
			if c.timeout > 0 {
				connectTimeout = c.timeout
			}
			connected, endings, stop := make(chan struct{}, 1), make(chan ending, 1), make(chan os.Signal, 1)
			offline := make(chan struct{}, 1)
			if c.connected {
				connected <- struct{}{}
			}
			if c.ending != nil {
				endings <- *c.ending
			}
			start, got, link := time.Now(), -1, &fakeLink{}
			said := captureStdout(t, func() {
				got = waitForEnd(waLog.Stdout("Client", "INFO", false), link, offline, connected, endings, stop, func() {
					os.Stdout.WriteString("connected!")
					if c.stop {
						stop <- os.Interrupt
					}
				})
			})
			if got != c.want || !strings.Contains(said, c.says) {
				t.Errorf("exit code %d, want %d; said %q, want %q", got, c.want, said, c.says)
			}
			if c.ending != nil && time.Since(start) < c.ending.wait {
				t.Errorf("left after %v, want to wait %v", time.Since(start), c.ending.wait)
			}
			if c.ending != nil && c.ending.wait > 0 && !link.gone {
				t.Error("stayed online while waiting")
			}
			if took := time.Since(start); took > 5*time.Second {
				t.Errorf("took %v", took)
			}
		})
	}
}

// After linking, thousands of chats can get their names at the first connection.
func TestCtrlCDoesNotWaitForTheNamesOfChats(t *testing.T) {
	connected, stop, left := make(chan struct{}, 1), make(chan os.Signal, 1), make(chan int, 1)
	renaming, renamed := make(chan struct{}), make(chan struct{})
	defer close(renamed)
	connected <- struct{}{}
	go func() {
		left <- waitForEnd(waLog.Noop, &fakeLink{}, nil, connected, nil, stop, func() {
			close(renaming)
			<-renamed
		})
	}()
	<-renaming
	stop <- os.Interrupt
	select {
	case code := <-left:
		if code != 0 {
			t.Errorf("exit code %d", code)
		}
	case <-time.After(5 * time.Second):
		t.Error("still there")
	}

	store := newTestStore(t)
	if err := store.StoreChat(sentToPN.String(), sentToPN.User, sentAt); err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	contacts := fakeContacts{sentToPN: {FullName: "Synthetic Contact"}}
	if n, err := refreshChatNames(ctx, store, contacts, fakePNs{}); n != 0 || err == nil {
		t.Errorf("after Ctrl+C: renamed %d, %v", n, err)
	}
}

func TestAConnectedBridgeStays(t *testing.T) {
	usual := connectTimeout
	defer func() { connectTimeout = usual }()
	connectTimeout = 200 * time.Millisecond
	connected, stop := make(chan struct{}, 1), make(chan os.Signal, 1)
	connected <- struct{}{}
	time.AfterFunc(3*connectTimeout, func() { stop <- os.Interrupt })
	if code := waitForEnd(waLog.Noop, &fakeLink{}, nil, connected, nil, stop, nil); code != 0 {
		t.Errorf("exit code %d, want to stay until Ctrl+C", code)
	}
}

// Whatever starts the bridge again after exit code 1 would connect during the ban.
func TestABanIsNotCutShort(t *testing.T) {
	const ban = time.Second
	for _, c := range []struct {
		name string
		next ending
		want int
		stay bool
	}{
		{"the disk is full", ending{1, "cannot save", ban / 10}, 1, true},
		{"the REST API fails", ending{1, "no API", 0}, 1, true},
		{"a longer ban", ending{1, "banned for longer", 2 * ban}, 1, true},
		{"logged out", ending{exitNeedsLink, "logged out", 0}, exitNeedsLink, false}, // not started again
	} {
		t.Run(c.name, func(t *testing.T) {
			endings := make(chan ending, 4)
			endings <- ending{1, "banned", ban}
			go func() {
				time.Sleep(ban / 20)
				endings <- c.next
			}()
			start, code := time.Now(), 0
			said := captureStdout(t, func() {
				code = waitForEnd(waLog.Stdout("Client", "INFO", false), &fakeLink{}, nil, nil, endings, nil, nil)
			})
			if took := time.Since(start); code != c.want || (took >= max(ban, c.next.wait)) != c.stay {
				t.Errorf("exit code %d after %v", code, took)
			}
			if !strings.Contains(said, c.next.reason) {
				t.Errorf("%q is not in the output: %s", c.next.reason, said)
			}
		})
	}
}

// bridgeProgram is the program on its own store. Its only way out is a proxy that does
// not exist, so it cannot reach WhatsApp.
func bridgeProgram(t *testing.T, env ...string) *exec.Cmd {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), time.Minute)
	t.Cleanup(cancel)
	cmd := exec.CommandContext(ctx, os.Args[0])
	cmd.Dir = t.TempDir()
	const nowhere = "http://127.0.0.1:1"
	cmd.Env = append(os.Environ(), "BRIDGE_TEST_RUN=1", "WHATSAPP_STORE="+filepath.Join(cmd.Dir, "store"), "WHATSAPP_BRIDGE_PORT="+freePort(t),
		"HTTPS_PROXY="+nowhere, "HTTP_PROXY="+nowhere, "NO_PROXY=", "https_proxy="+nowhere, "http_proxy="+nowhere, "no_proxy=")
	cmd.Env = append(cmd.Env, env...)
	return cmd
}

func startBridge(t *testing.T, env ...string) (int, string) {
	t.Helper()
	cmd := bridgeProgram(t, env...)
	out, err := cmd.CombinedOutput()
	if cmd.ProcessState == nil {
		t.Fatalf("cannot start the bridge: %v", err)
	}
	return cmd.ProcessState.ExitCode(), string(out)
}

func freePort(t *testing.T) string {
	t.Helper()
	listener, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer listener.Close()
	_, port, _ := net.SplitHostPort(listener.Addr().String())
	return port
}

// linkedStore makes a store folder with the login of a device that WhatsApp never saw.
func linkedStore(t *testing.T) string {
	t.Helper()
	dir := t.TempDir()
	t.Setenv("WHATSAPP_STORE", dir)
	container, err := openSession(waLog.Noop)
	if err != nil {
		t.Fatal(err)
	}
	defer container.Close()
	account := newTestClient(t).Store
	device := container.NewDevice()
	device.ID, device.LID, device.Account = account.ID, account.LID, account.Account
	if err := container.PutDevice(context.Background(), device); err != nil {
		t.Fatal(err)
	}
	return dir
}

func TestFailedStartsSayWhyAndDoNotLookLikeSuccess(t *testing.T) {
	taken, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer taken.Close()
	_, takenPort, _ := net.SplitHostPort(taken.Addr().String())

	linked := linkedStore(t)
	notAFolder := filepath.Join(t.TempDir(), "file")
	if err := os.WriteFile(notAFolder, nil, 0o600); err != nil {
		t.Fatal(err)
	}

	for _, c := range []struct {
		name string
		env  []string
		want int
		says string
	}{
		{"port taken", []string{"WHATSAPP_BRIDGE_PORT=" + takenPort}, 1, "WHATSAPP_BRIDGE_PORT"},
		{"port taken, linked", []string{"WHATSAPP_BRIDGE_PORT=" + takenPort, "WHATSAPP_STORE=" + linked}, 1, "WHATSAPP_BRIDGE_PORT"},
		{"store not absolute", []string{"WHATSAPP_STORE=my-store"}, 1, "WHATSAPP_STORE"},
		{"store not a folder", []string{"WHATSAPP_STORE=" + notAFolder}, 1, "store"},
		{"not linked, no terminal", nil, exitNeedsLink, "in a terminal to link it"},
	} {
		if code, out := startBridge(t, c.env...); code != c.want || !strings.Contains(out, c.says) {
			t.Errorf("%s: exit code %d, want %d, and %q in the output:\n%s", c.name, code, c.want, c.says, out)
		}
	}
}

func TestUpdateScript(t *testing.T) {
	bash, err := exec.LookPath("bash")
	if err != nil || runtime.GOOS == "windows" {
		t.Skip("needs bash")
	}
	script, err := os.ReadFile("update.sh")
	if err != nil {
		t.Fatal(err)
	}
	const goStub = `case "$1" in
env) ;;
build) echo new > "$3" ;;
test) exit ${TESTS:-0} ;;
get) echo changed > go.mod ;;
esac
`
	for _, c := range []struct {
		name, systemctl, tests string
		ok                     bool
		says, program          string
	}{
		{"no systemd", "", "0", true, "start it again", "new"},
		{"no such unit", "exit 1", "0", true, "start it again", "new"},
		{"service", `echo "$@" >> calls`, "0", true, "restarted", "new"},
		{"tests fail", "exit 1", "1", false, "restored", "old"},
	} {
		t.Run(c.name, func(t *testing.T) {
			dir, bin := t.TempDir(), t.TempDir()
			write := func(path, content string) {
				if err := os.WriteFile(path, []byte(content), 0o755); err != nil {
					t.Fatal(err)
				}
			}
			for name, content := range map[string]string{"update.sh": string(script), "go.mod": "old\n", "go.sum": "old\n", "whatsapp-bridge": "old\n"} {
				write(filepath.Join(dir, name), content)
			}
			write(filepath.Join(bin, "go"), "#!"+bash+"\n"+goStub)
			for _, tool := range []string{"dirname", "cp", "mv", "rm"} { // not the real systemctl
				path, err := exec.LookPath(tool)
				if err != nil {
					t.Skip(err)
				}
				if err := os.Symlink(path, filepath.Join(bin, tool)); err != nil {
					t.Fatal(err)
				}
			}
			if c.systemctl != "" {
				write(filepath.Join(bin, "systemctl"), "#!"+bash+"\n"+c.systemctl+"\n")
			}
			cmd := exec.Command(bash, filepath.Join(dir, "update.sh"))
			cmd.Env = []string{"PATH=" + bin, "TESTS=" + c.tests}
			out, err := cmd.CombinedOutput()
			if (err == nil) != c.ok || !strings.Contains(string(out), c.says) {
				t.Errorf("%v, want success %v, and %q in: %s", err, c.ok, c.says, out)
			}
			if program, _ := os.ReadFile(filepath.Join(dir, "whatsapp-bridge")); strings.TrimSpace(string(program)) != c.program {
				t.Errorf("the program is the %s one, want the %s one", program, c.program)
			}
			if calls, _ := os.ReadFile(filepath.Join(dir, "calls")); c.name == "service" && !strings.Contains(string(calls), "--user restart whatsapp-bridge.service") {
				t.Errorf("the service was not restarted: %s", calls)
			}
		})
	}
}

func TestOlderDatabasesGetTheNewColumns(t *testing.T) {
	store := newTestStore(t)
	storeTestFile(t, store, "OLD")
	for _, column := range []string{"status", "direct_path"} {
		if _, err := store.db.Exec("ALTER TABLE messages DROP COLUMN " + column); err != nil {
			t.Fatal(err)
		}
	}
	store.Close()

	for range 2 { // and the start after that
		store, err := NewMessageStore()
		if err != nil {
			t.Fatal(err)
		}
		defer store.Close()
		wantStored(t, store, "OLD", sentChat.User+"||document|")
	}
	store, err := NewMessageStore()
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()
	if found, err := store.MarkDeleted("OLD", sentChat.String(), sentChat.User); !found || err != nil {
		t.Errorf("MarkDeleted = %v, %v", found, err)
	}
	wantStored(t, store, "OLD", sentChat.User+"||document|deleted")
}

// The MCP server looks for the last message of every chat it lists. Without an index
// SQLite reads all messages for each of them.
func TestMessagesAreIndexedByChat(t *testing.T) {
	store := newTestStore(t)
	if _, err := store.db.Exec("DROP INDEX IF EXISTS messages_by_chat"); err != nil { // as in an older database
		t.Fatal(err)
	}
	store.Close()
	store, err := NewMessageStore()
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()
	var id, parent, unused int
	var plan string
	if err := store.db.QueryRow("EXPLAIN QUERY PLAN SELECT MAX(timestamp) FROM messages WHERE chat_jid = 'x'").Scan(&id, &parent, &unused, &plan); err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(plan, "SEARCH messages USING INDEX") {
		t.Errorf("SQLite plans to %s", plan)
	}
}

func TestLoggerKeepsLinesButNoControlCharacters(t *testing.T) {
	said := captureStdout(t, func() {
		safeLogger{waLog.Stdout("Client", "INFO", false)}.Errorf("panic: %s\n%s", "\x1b[2Jboom", "main.go:1\n\tmain.go:2")
	})
	if _, text, _ := strings.Cut(said, "] "); text != "panic: [2Jboom\nmain.go:1\n    main.go:2\n" {
		t.Errorf("logged %q", text)
	}
}

// wantReadable fails if any stored text is not valid UTF-8: Python cannot read such
// a row, and one of them stops every search.
func wantReadable(t *testing.T, store *MessageStore) {
	t.Helper()
	for table, columns := range map[string][]string{
		"chats":    {"jid", "name"},
		"messages": {"id", "chat_jid", "sender", "content", "media_type", "filename", "url", "direct_path", "status"},
	} {
		for _, column := range columns {
			rows, err := store.db.Query("SELECT COALESCE(" + column + ", '') FROM " + table)
			if err != nil {
				t.Fatal(err)
			}
			for rows.Next() {
				var text string
				if err := rows.Scan(&text); err != nil {
					t.Fatal(err)
				}
				if !utf8.ValidString(text) {
					t.Errorf("%s.%s holds %q", table, column, text)
				}
			}
			rows.Close()
		}
	}
}

// Whoever sends a message can cut it in the middle of a character, by accident or
// on purpose, and nothing on the way checks it.
func TestCutOffTextIsStoredReadable(t *testing.T) {
	t.Setenv("WHATSAPP_EAGER_DOWNLOAD", "false")
	store, client := newTestStore(t), newTestClient(t)
	const cut, whole = "See you \xf0\x9f", "See you \uFFFD"
	file := func(name string) *waProto.Message {
		return &waProto.Message{DocumentMessage: &waProto.DocumentMessage{Caption: proto.String(cut), FileName: proto.String(name),
			URL: proto.String("https://example.invalid/\xf0\x9f"), DirectPath: proto.String("/v/\xf0\x9f")}}
	}

	handleMessage(client, store, liveEvent("LIVE", sentChat, sentChat, text(cut)), waLog.Noop)
	handleMessage(client, store, liveEvent("FILE", sentChat, sentChat, file("a\xf0\x9f.pdf")), waLog.Noop)
	handleMessage(client, store, liveEvent("EDITED", sentChat, sentChat, text("before")), waLog.Noop)
	handleMessage(client, store, liveEvent("E1", sentChat, sentChat, editOf("EDITED", text(cut))), waLog.Noop)
	handleMessage(client, store, liveEvent("E2", sentChat, sentChat, editOf("NEVER SEEN \xf0\x9f", text(cut))), waLog.Noop)
	handleMessage(client, store, liveEvent("E3", sentChat, sentChat, revokeOf("NEVER SEEN \xf0\x9f", sentChat)), waLog.Noop)
	syncHistory(client, store, sentChat, historyItem("OLD", types.EmptyJID, text(cut)), historyItem("OLDFILE", types.EmptyJID, file("b\xf0\x9f.pdf")))
	if ok, said := deliverMessage(fakeSender{resp: sentResponse("SENT", sentAt)}, store, sentToPN, "1", text(cut), noChatName, noTwin, waLog.Noop); !ok {
		t.Fatal(said)
	}
	wantStored(t, store, "LIVE", sentChat.User+"|"+whole+"||")
	wantStored(t, store, "FILE", sentChat.User+"|"+whole+"|document|")
	wantStored(t, store, "EDITED", sentChat.User+"|"+whole+"||edited")
	wantStored(t, store, "NEVER SEEN \uFFFD", sentChat.User+"|"+whole+"||deleted")
	wantStored(t, store, "OLD", sentChat.User+"|"+whole+"||")
	wantStored(t, store, "OLDFILE", sentChat.User+"|"+whole+"|document|")
	wantStored(t, store, "SENT", sentByMe.User+"|"+whole+"||")
	wantReadable(t, store)

	// The names of people and groups come from others, too.
	if _, _, err := client.Store.Contacts.PutPushName(context.Background(), memberA, "Nora \xf0\x9f"); err != nil {
		t.Fatal(err)
	}
	handleMessage(client, store, liveEvent("NAMED", memberA, memberA, text("hi")), waLog.Noop)
	if err := store.StoreChat(testGroup.String(), "Group \xf0\x9f", sentAt); err != nil {
		t.Fatal(err)
	}
	wantReadable(t, store)
	if err := store.RenameChat(testGroup.String(), "New name \xf0\x9f"); err != nil {
		t.Fatal(err)
	}
	if err := store.StoreChat(sentChat.String(), sentChat.User, sentAt); err != nil {
		t.Fatal(err)
	}
	if _, _, err := client.Store.Contacts.PutPushName(context.Background(), sentChat, "Omar \xf0\x9f"); err != nil {
		t.Fatal(err)
	}
	if n, err := refreshChatNames(context.Background(), store, client.Store.Contacts, client.Store.LIDs); n == 0 || err != nil {
		t.Fatalf("refreshChatNames = %d, %v", n, err)
	}
	wantReadable(t, store)
}

// fillDisk leaves the database as if the disk were full, until makeRoom is called.
func fillDisk(t *testing.T, store *MessageStore) (makeRoom func()) {
	t.Helper()
	limit := func(pages int) {
		t.Helper()
		if _, err := store.db.Exec("PRAGMA max_page_count = " + strconv.Itoa(pages)); err != nil {
			t.Fatal(err)
		}
	}
	var pages int
	if err := store.db.QueryRow("PRAGMA page_count").Scan(&pages); err != nil {
		t.Fatal(err)
	}
	limit(pages)
	return func() { limit(1 << 30) }
}

// WhatsApp sends a message again only if it was never confirmed, and whatsmeow
// confirms it as soon as the handler has returned true.
func TestAMessageThatCannotBeSavedIsNotConfirmed(t *testing.T) {
	store, client := newTestStore(t), newTestClient(t)
	endings := make(chan ending, 4)
	handle := eventHandler(client, store, nil, waLog.Noop, make(chan struct{}, 1), endings)
	long := liveEvent("LONG", sentChat, sentChat, text(strings.Repeat("long ", 20_000)))
	if !handle(liveEvent("FIRST", sentChat, sentChat, text("first"))) {
		t.Error("a stored message is not confirmed")
	}

	// What concerns one message only must not stop the others.
	secret := &waProto.Message{SecretEncryptedMessage: &waE2E.SecretEncryptedMessage{
		SecretEncType: waE2E.SecretEncryptedMessage_MESSAGE_EDIT.Enum(), TargetMessageKey: &waCommon.MessageKey{ID: proto.String("GONE")}}}
	for _, m := range []*waProto.Message{secret, {ReactionMessage: &waProto.ReactionMessage{Text: proto.String("+1")}}, revokeOf("GONE", sentChat)} {
		if !handle(liveEvent("OTHER", sentChat, sentChat, m)) {
			t.Errorf("not confirmed: %v", m)
		}
	}
	if !handle(liveEvent("FIRST", sentChat, memberA, text("the id of someone else's message"))) {
		t.Error("a message with a taken id is not confirmed")
	}
	if len(endings) != 0 {
		t.Fatalf("the bridge stops: %v", <-endings)
	}

	makeRoom := fillDisk(t, store)
	if handle(long) {
		t.Error("a message was confirmed although the disk is full")
	}
	if len(endings) != 1 {
		t.Fatal("the bridge goes on although the disk is full")
	}
	if end := <-endings; end.code != 1 || end.wait != time.Minute || !strings.Contains(end.reason, "cannot save messages") || !strings.Contains(end.reason, "full") {
		t.Errorf("ending %+v", end)
	}
	makeRoom()
	if !handle(long) {
		t.Error("not confirmed after there is room again")
	}
	if !strings.Contains(storedMessage(t, store, "LONG"), "long long") {
		t.Error("the message is still missing")
	}

	if _, err := store.db.Exec("PRAGMA query_only = ON"); err != nil {
		t.Fatal(err)
	}
	for name, evt := range map[string]any{
		"edit":     liveEvent("E", sentChat, sentChat, editOf("LONG", text("short"))),
		"deletion": liveEvent("D", sentChat, sentChat, revokeOf("LONG", sentChat)),
		"new chat": liveEvent("N", memberA, memberA, text("x")),
		"new name": &events.GroupInfo{JID: testGroup, Name: &types.GroupName{Name: "New Name"}},
	} {
		if handle(evt) || len(endings) != 1 {
			t.Errorf("%s: confirmed, or no reason to stop", name)
		} else {
			<-endings
		}
	}
}

// The MCP server reads names from whatsapp.db, and whatsmeow reads and writes it all the time.
func TestReadingTheLoginHoldsUpNoMessage(t *testing.T) {
	t.Chdir(t.TempDir())
	if err := os.Mkdir("store", 0o700); err != nil {
		t.Fatal(err)
	}
	container, err := openSession(waLog.Noop)
	if err != nil {
		t.Fatal(err)
	}
	defer container.Close()
	reader, err := sql.Open("sqlite", storeDSN("whatsapp.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer reader.Close()
	rows, err := reader.Query("SELECT name FROM sqlite_master")
	if err != nil || !rows.Next() {
		t.Fatal(err)
	}
	defer rows.Close()

	lid, number := types.NewJID("99990001", types.HiddenUserServer), types.NewJID("15550001", types.DefaultUserServer)
	if err := container.LIDMap.PutLIDMapping(context.Background(), lid, number); err != nil {
		t.Errorf("not saved while someone reads: %v", err)
	}
}

// When whatsapp.db takes no writes, whatsmeow cannot read messages and only logs it.
func TestALoginDatabaseWithoutRoomStopsTheBridge(t *testing.T) {
	ctx := context.Background()
	db, err := sql.Open("sqlite", "file:"+filepath.ToSlash(filepath.Join(t.TempDir(), "wa.db"))+"?_foreign_keys=on")
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	db.SetMaxOpenConns(1)
	container := sqlstore.NewWithDB(db, "sqlite", waLog.Noop)
	if err := container.Upgrade(ctx); err != nil {
		t.Fatal(err)
	}
	client, endings := whatsmeow.NewClient(container.NewDevice(), waLog.Noop), make(chan ending, 4)
	store := newTestStore(t)
	var handle whatsmeow.EventHandlerWithSuccessStatus
	register := func(handler whatsmeow.EventHandlerWithSuccessStatus) uint32 {
		handle = handler
		return 1
	}
	listen(client, register, store, container, waLog.Noop, make(chan struct{}, 1), endings)
	if !client.EnableDecryptedEventBuffer {
		t.Error("whatsmeow cannot read a message a second time")
	}
	if !client.SynchronousAck {
		t.Error("whatsmeow confirms a channel post before it is stored")
	}
	if !client.ManualHistorySyncDownload {
		t.Error("whatsmeow deletes a history from the server whether it is stored or not")
	}

	// As in linking: the device gets its stores, and then the handler hears of it.
	account := newTestClient(t).Store
	device := client.Store
	device.ID, device.LID, device.Account = account.ID, account.LID, account.Account
	if err := container.PutDevice(ctx, device); err != nil {
		t.Fatal(err)
	}
	handle(&events.PairSuccess{})

	read := func(hash byte, failure error) error {
		if buffered, err := device.EventBuffer.GetBufferedEvent(ctx, [32]byte{hash}); err != nil || buffered != nil {
			return err
		}
		return device.EventBuffer.DoDecryptionTxn(ctx, func(ctx context.Context) error {
			if err := device.Sessions.PutSession(ctx, "15550001:0", []byte("key")); err != nil {
				return err
			}
			if failure != nil {
				return failure
			}
			return device.EventBuffer.PutBufferedEvent(ctx, [32]byte{hash}, []byte("text"), sentAt)
		})
	}
	if err := read(1, nil); err != nil {
		t.Fatal(err)
	}
	unreadable := errors.New("bad key")
	if err := read(2, unreadable); err != unreadable {
		t.Errorf("err = %v, want %v", err, unreadable)
	}
	if len(endings) != 0 {
		t.Fatalf("the bridge stops: %v", <-endings)
	}

	if _, err := db.Exec("PRAGMA query_only = ON"); err != nil {
		t.Fatal(err)
	}
	// For this error whatsmeow does not confirm the message and does not ask for a new copy.
	if err := read(3, nil); !errors.Is(err, whatsmeow.ErrEventBufferDB) {
		t.Errorf("err = %v, want %v", err, whatsmeow.ErrEventBufferDB)
	}
	if len(endings) != 1 {
		t.Fatal("the bridge stays although it can read no messages")
	}
	if end := <-endings; end.code != 1 || !strings.Contains(end.reason, "cannot save messages") || strings.Contains(end.reason, "15550001") {
		t.Errorf("ending %+v", end)
	}

	// Before it reads a message, whatsmeow looks for the text from an earlier attempt.
	if _, err := db.Exec("PRAGMA query_only = OFF; ALTER TABLE whatsmeow_event_buffer RENAME TO gone"); err != nil {
		t.Fatal(err)
	}
	if err := read(4, nil); !errors.Is(err, whatsmeow.ErrEventBufferDB) || len(endings) != 1 {
		t.Fatalf("err = %v, %d endings", err, len(endings))
	}
	<-endings
	if _, err := db.Exec("ALTER TABLE gone RENAME TO whatsmeow_event_buffer"); err != nil {
		t.Fatal(err)
	}

	// What the handler says about messages.db has to reach whatsmeow as well.
	if _, err := store.db.Exec("PRAGMA query_only = ON"); err != nil {
		t.Fatal(err)
	}
	if handle(liveEvent("M", sentChat, sentChat, text("x"))) || len(endings) != 1 {
		t.Fatalf("confirmed a message that is not stored, or %d endings", len(endings))
	}
	<-endings

	// A logout deletes the device. That has its own ending.
	if err := container.DeleteDevice(ctx, device); err != nil {
		t.Fatal(err)
	}
	if err := read(5, nil); err == nil || len(endings) != 0 {
		t.Errorf("after a logout: err = %v, %d endings", err, len(endings))
	}
}

// whatsmeow writes names and keys while it reads messages.
func TestLoginDatabaseWritersWaitForEachOther(t *testing.T) {
	newTestStore(t)
	ctx := context.Background()
	container, err := openSession(waLog.Noop)
	if err != nil {
		t.Fatal(err)
	}
	defer container.Close()
	account := newTestClient(t).Store
	device := container.NewDevice()
	device.ID, device.LID, device.Account = account.ID, account.LID, account.Account
	if err := container.PutDevice(ctx, device); err != nil {
		t.Fatal(err)
	}
	const writers, times = 6, 10
	errs := make(chan error, writers)
	for writer := range writers {
		go func() {
			address := strconv.Itoa(writer) + ":0"
			var err error
			for i := 0; i < times && err == nil; i++ {
				err = device.EventBuffer.DoDecryptionTxn(ctx, func(ctx context.Context) error {
					if _, err := device.Sessions.GetSession(ctx, address); err != nil {
						return err
					}
					return device.Sessions.PutSession(ctx, address, []byte{byte(i)})
				})
			}
			errs <- err
		}()
	}
	for range writers {
		if err := <-errs; err != nil {
			t.Error(err)
		}
	}
}

// announced is how the phone tells its linked devices that a history is ready.
func announced(t *testing.T, id string, history *waHistorySync.HistorySync) *events.Message {
	t.Helper()
	data, err := proto.Marshal(history)
	if err != nil {
		t.Fatal(err)
	}
	var packed bytes.Buffer
	writer := zlib.NewWriter(&packed)
	writer.Write(data)
	writer.Close()
	evt := liveEvent(id, sentByMe, sentByMe, &waProto.Message{ProtocolMessage: &waProto.ProtocolMessage{
		Type:                    waProto.ProtocolMessage_HISTORY_SYNC_NOTIFICATION.Enum(),
		HistorySyncNotification: &waE2E.HistorySyncNotification{InitialHistBootstrapInlinePayload: packed.Bytes()},
	}})
	evt.Info.IsFromMe = true
	return evt
}

func pendingHistories(t *testing.T, store *MessageStore) (n int) {
	t.Helper()
	if err := store.db.QueryRow("SELECT COUNT(*) FROM pending_history").Scan(&n); err != nil {
		t.Fatal(err)
	}
	return n
}

func waitUntil(t *testing.T, what string, done func() bool) {
	t.Helper()
	for start := time.Now(); !done(); time.Sleep(5 * time.Millisecond) {
		if time.Since(start) > 10*time.Second {
			t.Fatalf("waited in vain: %s", what)
		}
	}
}

// After linking, the phone sends chats, its address book and the names that people chose for
// themselves in any order. No chat may keep a number for a name until the next start.
func TestNamesThatComeAfterTheChats(t *testing.T) {
	store, client := newTestStore(t), newTestClient(t)
	handle := eventHandler(client, store, nil, waLog.Noop, make(chan struct{}, 1), make(chan ending, 4))
	history := func(id string, chat types.JID) *waHistorySync.Conversation {
		return &waHistorySync.Conversation{ID: proto.String(chat.String()), Messages: []*waHistorySync.HistorySyncMsg{historyItem(id, types.EmptyJID, text("hi"))}}
	}
	named := func(chat types.JID, want string) func() bool {
		return func() bool {
			var name string
			store.db.QueryRow("SELECT name FROM chats WHERE jid = ?", chat.String()).Scan(&name)
			return name == want
		}
	}
	handle(announced(t, "CHATS", &waHistorySync.HistorySync{SyncType: waHistorySync.HistorySync_INITIAL_BOOTSTRAP.Enum(),
		Conversations: []*waHistorySync.Conversation{history("OLD1", sentChat), history("OLD2", memberA)}}))
	waitUntil(t, "the chats without names", func() bool { return named(sentChat, sentChat.User)() && named(memberA, memberA.User)() })

	if err := client.Store.Contacts.PutAllContactNames(context.Background(), []waStore.ContactEntry{{JID: sentChat, FullName: "Nora Example"}}); err != nil {
		t.Fatal(err)
	}
	handle(&events.AppStateSyncComplete{Name: appstate.WAPatchCriticalUnblockLow})
	waitUntil(t, "the name from the address book", named(sentChat, "Nora Example"))

	handle(announced(t, "NAMES", &waHistorySync.HistorySync{SyncType: waHistorySync.HistorySync_PUSH_NAME.Enum(),
		Pushnames: []*waHistorySync.Pushname{{ID: proto.String(memberA.String()), Pushname: proto.String("Omar")}}}))
	waitUntil(t, "the name somebody chose", named(memberA, "~Omar"))
}

// WhatsApp announces a history once. What is cut short, by a full disk or by Ctrl+C
// right after linking, has to go on at the next start.
func TestHistoryIsKeptUntilAllOfItIsStored(t *testing.T) {
	store, client := newTestStore(t), newTestClient(t)
	endings := make(chan ending, 4)
	start := func() func(any) bool {
		return eventHandler(client, store, nil, waLog.Noop, make(chan struct{}, 1), endings)
	}
	history := func(messages ...*waHistorySync.HistorySyncMsg) *waHistorySync.HistorySync {
		return &waHistorySync.HistorySync{SyncType: waHistorySync.HistorySync_RECENT.Enum(),
			Conversations: []*waHistorySync.Conversation{{ID: proto.String(sentChat.String()), Messages: messages}}}
	}
	none := func() bool { return pendingHistories(t, store) == 0 }

	handle := start()
	if !handle(announced(t, "A1", history(historyItem("OLD1", types.EmptyJID, text("first"))))) {
		t.Error("a history that is noted is not confirmed")
	}
	waitUntil(t, "the first history", none)
	wantStored(t, store, "OLD1", sentChat.User+"|first||")

	foreign := announced(t, "A2", history(historyItem("FAKE", types.EmptyJID, text("made up"))))
	foreign.Info.IsFromMe = false
	if !handle(foreign) || !none() {
		t.Error("took a history from someone else")
	}

	makeRoom := fillDisk(t, store)
	if !handle(announced(t, "A3", history(historyItem("LONG", types.EmptyJID, text(strings.Repeat("long ", 20_000)))))) {
		t.Fatal("no room for the announcement either")
	}
	waitUntil(t, "a reason to stop", func() bool { return len(endings) > 0 })
	if end := <-endings; end.code != 1 || !strings.Contains(end.reason, "full") {
		t.Errorf("ending %+v", end)
	}
	if none() || storedMessage(t, store, "LONG") != "" {
		t.Error("a history that was not stored is forgotten")
	}
	makeRoom()
	start()(&events.Connected{})
	waitUntil(t, "the history after a restart", none)
	if storedMessage(t, store, "LONG") == "" {
		t.Error("the history is still missing")
	}

	if _, err := store.db.Exec("PRAGMA query_only = ON"); err != nil {
		t.Fatal(err)
	}
	if handle(announced(t, "A4", history())) {
		t.Error("confirmed an announcement that was not noted")
	}
}

// Such a history would fail again at every start and hold up those behind it.
func TestAnUnreadableHistoryIsGivenUp(t *testing.T) {
	store, client := newTestStore(t), newTestClient(t)
	damaged := &waE2E.HistorySyncNotification{InitialHistBootstrapInlinePayload: []byte("not zlib")}
	good := announced(t, "", &waHistorySync.HistorySync{SyncType: waHistorySync.HistorySync_RECENT.Enum(),
		Conversations: []*waHistorySync.Conversation{{ID: proto.String(sentChat.String()),
			Messages: []*waHistorySync.HistorySyncMsg{historyItem("OLD1", types.EmptyJID, text("first"))}}},
	}).Message.GetProtocolMessage().GetHistorySyncNotification()
	announce := func(id string, history *waE2E.HistorySyncNotification) {
		t.Helper()
		if err := store.AnnounceHistory(id, history); err != nil {
			t.Fatal(err)
		}
	}
	announce("A1", damaged)
	announce("A2", good)
	if err := importHistories(client, client, store, waLog.Noop); err != nil || pendingHistories(t, store) != 0 {
		t.Errorf("%v, %d histories left", err, pendingHistories(t, store))
	}
	wantStored(t, store, "OLD1", sentChat.User+"|first||")

	announce("A3", good)
	if err := importHistories(nil, nil, store, waLog.Noop); err != nil || pendingHistories(t, store) != 0 { // panics without a client
		t.Errorf("after a panic: %v, %d histories left", err, pendingHistories(t, store))
	}
}

// On the phone such a message is in the chat with the person who sent it.
func TestBroadcastListMessagesAreInTheChatWithTheSender(t *testing.T) {
	store, client := newTestStore(t), newTestClient(t)
	list := types.NewJID("1700000001", types.BroadcastServer)
	through := func(id string, sender types.JID, m *waProto.Message) *events.Message {
		evt := liveEvent(id, list, sender, m)
		evt.Info.IsGroup = true // as whatsmeow has it
		return evt
	}
	device := memberA
	device.Device = 7
	handleMessage(client, store, through("LID", device, text("sale today")), waLog.Noop)
	handleMessage(client, store, through("PN", sentToPN, text("no lesson today")), waLog.Noop)
	handleMessage(client, store, through("EDIT", device, editOf("LID", text("sale tomorrow"))), waLog.Noop)
	mine := through("MINE", sentByMe, text("to my own list"))
	mine.Info.IsFromMe = true
	handleMessage(client, store, mine, waLog.Noop)
	handleMessage(client, store, liveEvent("STATUS", types.StatusBroadcastJID, memberA, text("a status")), waLog.Noop)

	wantStored(t, store, "LID", memberA.User+"|sale tomorrow||edited")
	wantStored(t, store, "STATUS", "")
	for id, want := range map[string]types.JID{"LID": memberA, "PN": sentChat, "MINE": list} {
		var chat string
		if err := store.db.QueryRow("SELECT chat_jid FROM messages WHERE id = ?", id).Scan(&chat); err != nil || chat != want.String() {
			t.Errorf("%s is in chat %q (%v), want %s", id, chat, err, want)
		}
	}
	var chats int
	if err := store.db.QueryRow("SELECT COUNT(*) FROM chats").Scan(&chats); err != nil || chats != 3 {
		t.Errorf("%d chats (%v), want 3", chats, err)
	}
}

func TestSettingsShareTheirWordsForOff(t *testing.T) {
	for value, want := range map[string]struct{ download, readOnly bool }{
		"":      {true, false},
		"  ":    {true, false},
		"0":     {false, false},
		"false": {false, false},
		"no":    {false, false},
		"off":   {false, false},
		" OFF ": {false, false},
		"1":     {true, true},
		"on":    {true, true},
		"yes":   {true, true},
	} {
		t.Setenv("WHATSAPP_EAGER_DOWNLOAD", value)
		t.Setenv("WHATSAPP_READ_ONLY", value)
		if got := eagerDownloadEnabled(); got != want.download {
			t.Errorf("WHATSAPP_EAGER_DOWNLOAD=%q: %v", value, got)
		}
		if got := readOnly(); got != want.readOnly {
			t.Errorf("WHATSAPP_READ_ONLY=%q: %v", value, got)
		}
	}
}

// At login the bridge may start before the Wi-Fi is there, and on macOS and Windows
// nothing starts it a second time.
func TestALinkedBridgeWaitsForTheNetwork(t *testing.T) {
	t.Run("the first attempt hangs", func(t *testing.T) { stopWhileConnecting(t, 0) })
	t.Run("the second attempt hangs", func(t *testing.T) { stopWhileConnecting(t, 1) })
}

// stopWhileConnecting has so many attempts fail at once. The next one hangs, like in a network
// that drops everything, and must not hold up Ctrl+C.
func stopWhileConnecting(t *testing.T, fail int) {
	dir := linkedStore(t)
	proxy, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer proxy.Close()
	hanging := make(chan net.Conn, 1)
	go func() {
		for range fail {
			if conn, err := proxy.Accept(); err == nil {
				conn.Close()
			}
		}
		if conn, err := proxy.Accept(); err == nil {
			hanging <- conn
		}
	}()
	cmd := bridgeProgram(t, "WHATSAPP_STORE="+dir, "HTTPS_PROXY=http://"+proxy.Addr().String(), "https_proxy=http://"+proxy.Addr().String())
	var out bytes.Buffer
	cmd.Stdout, cmd.Stderr = &out, &out
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	ended := make(chan struct{})
	go func() {
		cmd.Wait()
		close(ended)
	}()
	select {
	case conn := <-hanging:
		defer conn.Close()
	case <-ended:
		t.Fatalf("the bridge gave up with exit code %d:\n%s", cmd.ProcessState.ExitCode(), out.String())
	}
	if err := cmd.Process.Signal(os.Interrupt); err != nil { // Windows cannot send it
		cmd.Process.Kill()
		<-ended
		return
	}
	select {
	case <-ended:
	case <-time.After(10 * time.Second):
		cmd.Process.Kill()
		<-ended
		t.Error("Ctrl+C had to wait for the network")
	}
	said := out.String()
	if code := cmd.ProcessState.ExitCode(); code != 0 || strings.Contains(said, "ERROR") != (fail > 0) || !strings.Contains(said, "Disconnecting...") || strings.Contains(said, "Connected to WhatsApp") {
		t.Errorf("exit code %d after Ctrl+C:\n%s", code, said)
	}
}

func TestTheTimeToAnswerBeginsWithTheNetwork(t *testing.T) {
	usual := connectTimeout
	defer func() { connectTimeout = usual }()
	connectTimeout = time.Second
	client, offline := newTestClient(t), make(chan struct{}, 1)
	keepTrying(client, offline)
	const failures = 3
	pause := connectTimeout / 2
	go func() {
		for range failures {
			client.AutoReconnectErrors = 500 // which would be a pause of 17 minutes
			if !client.AutoReconnectHook(errors.New("no network")) || client.AutoReconnectErrors > 15 {
				t.Errorf("gives up, or waits too long: %d errors", client.AutoReconnectErrors)
			}
			time.Sleep(pause)
		}
	}()
	start := time.Now()
	code := waitForEnd(waLog.Noop, client, offline, nil, nil, nil, nil)
	if took := time.Since(start); code != 1 || took < failures*pause {
		t.Errorf("exit code %d after %v", code, took)
	}
}

// The first history can name chats by phone number and bring the hidden ids beside them.
// Filed too early, a chat stays under the number, beside the one with the live messages.
func TestHistoryUsesTheIdsItBrings(t *testing.T) {
	store, client := newTestStore(t), newTestClient(t)
	const people = 300
	history := &waHistorySync.HistorySync{SyncType: waHistorySync.HistorySync_INITIAL_BOOTSTRAP.Enum()}
	for i := range people {
		number := types.NewJID(strconv.Itoa(15550100+i), types.DefaultUserServer).String()
		history.PhoneNumberToLidMappings = append(history.PhoneNumberToLidMappings, &waHistorySync.PhoneNumberToLIDMapping{
			PnJID: proto.String(number), LidJID: proto.String(types.NewJID(strconv.Itoa(200000000000000+i), types.HiddenUserServer).String())})
		history.Conversations = append(history.Conversations, &waHistorySync.Conversation{ID: proto.String(number),
			Messages: []*waHistorySync.HistorySyncMsg{historyItem("OLD"+strconv.Itoa(i), types.EmptyJID, text("5 Main St"))}})
	}
	if err := store.AnnounceHistory("A", announced(t, "A", history).Message.GetProtocolMessage().GetHistorySyncNotification()); err != nil {
		t.Fatal(err)
	}
	if err := importHistories(client, client, store, waLog.Noop); err != nil {
		t.Fatal(err)
	}
	var hidden int
	if err := store.db.QueryRow("SELECT COUNT(*) FROM messages WHERE chat_jid LIKE '%@lid'").Scan(&hidden); err != nil || hidden != people {
		t.Errorf("%d of %d chats are under the hidden id (%v)", hidden, people, err)
	}
	handleMessage(client, store, liveEvent("E", types.NewJID("200000000000000", types.HiddenUserServer), types.NewJID("200000000000000", types.HiddenUserServer),
		editOf("OLD0", text("7 Main St"))), waLog.Noop)
	wantStored(t, store, "OLD0", "200000000000000|7 Main St||edited")
}

// A setting that never reached the bridge would otherwise go unnoticed.
func TestTheStartSaysWhetherSendingIsOn(t *testing.T) {
	for value, want := range map[string]string{"": "Sending is on", "0": "Sending is on", "1": "Sending is off"} {
		if _, said := startBridge(t, "WHATSAPP_READ_ONLY="+value); strings.Count(said, "Sending is") != 1 || !strings.Contains(said, want) {
			t.Errorf("WHATSAPP_READ_ONLY=%q: %q is not in the output:\n%s", value, want, said)
		}
	}
}

// Names and numbers say who talks to whom, and a service manager keeps this output
// outside the store.
func TestLogsNameNobody(t *testing.T) {
	store, client := newTestStore(t), newTestClient(t)
	client.Log = safeLogger{waLog.Stdout("Client", "INFO", false)}
	if err := client.Store.Contacts.PutContactName(context.Background(), sentChat, "Divorce", "Divorce Lawyer"); err != nil {
		t.Fatal(err)
	}
	media := &fakeMedia{release: make(chan struct{})}
	close(media.release)
	said := captureStdout(t, func() {
		client.Log.Infof("Migrated 1 sessions from %s_1 to %s_1", sentToPN.User, sentChat.User) // as whatsmeow does
		client.Log.Warnf("Error decrypting message 3EB01234567890 from %s", sentToPN)
		// It prints a whole message when handling it takes long or is cut short.
		message := &waBinary.Node{Tag: "message", Attrs: waBinary.Attrs{"from": sentChat, "id": "SLOW", "notify": "Divorce\nDivorce"},
			Content: []waBinary.Node{{Tag: "enc", Content: []byte("Divorce")}}}
		client.Log.Warnf("Node handling took %s for %s", 6*time.Second, message)
		client.Log.Warnf("Closing handler queue loop in the middle of handling %s", &waBinary.Node{Tag: "notification", Attrs: waBinary.Attrs{"from": testGroup},
			Content: []waBinary.Node{{Tag: "subject", Attrs: waBinary.Attrs{"subject": "Divorce Lawyers"}}}})
		for _, id := range []string{"NEW", "KNOWN"} {
			handleMessage(client, store, liveEvent(id, sentChat, sentChat, text("x")), client.Log)
			handleMessage(client, store, liveEvent("G"+id, testGroup, memberA, text("x")), client.Log)
		}
		conversation := &waHistorySync.Conversation{Name: proto.String("Divorce Group")}
		GetChatName(client, store, types.NewJID("120363000000000002", types.GroupServer), "120363000000000002@g.us", conversation, "")
		syncHistory(client, store, sentToPN, historyItem("OLD", types.EmptyJID, text("x")))
		storeTestFile(t, store, "DOC")
		if _, _, _, _, err := downloadMedia(context.Background(), media, store, "DOC", sentChat.String()); err != nil {
			t.Error(err)
		}
		storeTestFile(t, store, "AUTO")
		downloadAutomatically(media, store, "AUTO", sentChat.String(), client.Log)
		waitUntil(t, "the download", func() bool { _, err := os.Stat(mediaPath(sentChat.String(), "AUTO_a.pdf")); return err == nil })
		api := restHandler(client, store, testToken)
		postTo(t, api, "/api/send", `{"recipient":"14155550001","message":"x"}`)
		postTo(t, api, "/api/send", `{"recipient":"14155550001","media_path":"/store/14155550001@s.whatsapp.net/a.pdf"}`)
	})
	for _, line := range strings.Split(said, "\n") {
		for _, who := range []string{"Divorce", sentChat.User, sentToPN.User, memberA.User, testGroup.User, "120363000000000002"} {
			if strings.Contains(line, who) {
				t.Errorf("%s is in the output: %s", who, line)
			}
		}
	}
	for _, id := range []string{"NEW", "GKNOWN", "DOC", "3EB01234567890", "Node handling took 6s for <message …", "in the middle of handling <notification …"} {
		if !strings.Contains(said, id) {
			t.Errorf("%s is not in the output:\n%s", id, said)
		}
	}
}

// historyFile notes a history that has to be fetched from the media server, and returns
// what is there.
func historyFile(t *testing.T, store *MessageStore, id string, messages ...*waHistorySync.HistorySyncMsg) []byte {
	t.Helper()
	history := announced(t, id, &waHistorySync.HistorySync{SyncType: waHistorySync.HistorySync_RECENT.Enum(),
		Conversations: []*waHistorySync.Conversation{{ID: proto.String(sentChat.String()), Messages: messages}},
	}).Message.GetProtocolMessage().GetHistorySyncNotification()
	file := history.InitialHistBootstrapInlinePayload
	history.InitialHistBootstrapInlinePayload = nil
	history.DirectPath = proto.String("/v/" + id)
	history.MediaKey, history.FileEncSHA256, history.FileSHA256 = make([]byte, 32), make([]byte, 32), make([]byte, 32)
	if err := store.AnnounceHistory(id, history); err != nil {
		t.Fatal(err)
	}
	return file
}

// historyServer answers for WhatsApp's media server.
type historyServer func(path string) ([]byte, error)

func (s historyServer) Download(_ context.Context, history whatsmeow.DownloadableMessage) ([]byte, error) {
	return s(history.GetDirectPath())
}

func rows(t *testing.T, store *MessageStore, query string, args ...any) (list []string) {
	t.Helper()
	found, err := store.db.Query(query, args...)
	if err != nil {
		t.Fatal(err)
	}
	defer found.Close()
	for found.Next() {
		var row string
		if err := found.Scan(&row); err != nil {
			t.Fatal(err)
		}
		list = append(list, row)
	}
	return list
}

// WhatsApp may address a person by phone number although their hidden id is known.
func TestAPersonHasOneChatUnderBothIDs(t *testing.T) {
	t.Setenv("WHATSAPP_EAGER_DOWNLOAD", "true")
	store, client := newTestStore(t), newTestClient(t)
	const all = "SELECT id || ' ' || chat_jid || ' ' || content || ' ' || COALESCE(status, '') FROM messages ORDER BY id, chat_jid"
	want := func(want ...string) {
		t.Helper()
		if got := rows(t, store, all); strings.Join(got, "\n") != strings.Join(want, "\n") {
			t.Errorf("stored:\n%s\nwant:\n%s", strings.Join(got, "\n"), strings.Join(want, "\n"))
		}
	}
	fromMe := func(evt *events.Message) *events.Message {
		evt.Info.IsFromMe = true
		return evt
	}
	hidden, number := sentChat.String(), sentToPN.String()
	handleMessage(client, store, liveEvent("A", sentToPN, sentToPN, text("one")), waLog.Noop)
	handleMessage(client, store, fromMe(liveEvent("B", sentToPN, sentByMe, text("two"))), waLog.Noop)
	syncHistory(client, store, sentToPN, historyItem("A", types.EmptyJID, text("one")))
	want("A "+hidden+" one ", "B "+hidden+" two ")
	handleMessage(client, store, liveEvent("E", sentToPN, sentToPN, editOf("A", text("three"))), waLog.Noop)
	handleMessage(client, store, fromMe(liveEvent("D", sentToPN, sentByMe, revokeOf("B", sentByMe))), waLog.Noop)
	want("A "+hidden+" three edited", "B "+hidden+" two deleted")

	// Earlier versions filed such messages under the number.
	for _, table := range []string{"messages", "chats"} {
		if _, err := store.db.Exec("DELETE FROM " + table); err != nil {
			t.Fatal(err)
		}
	}
	if err := store.StoreChat(number, "c", sentAt); err != nil {
		t.Fatal(err)
	}
	for _, id := range []string{"A", "B", "C"} {
		if err := store.StoreMessage(id, number, sentToPN.User, "old "+id, sentAt, false, "document", id+".pdf", "", "/v/"+id, make([]byte, 32), []byte("h"), []byte("e"), 9); err != nil {
			t.Fatal(err)
		}
	}
	document := &waProto.Message{DocumentMessage: &waProto.DocumentMessage{Caption: proto.String("old C"), FileName: proto.String("C.pdf"), DirectPath: proto.String("/v/new"),
		MediaKey: make([]byte, 32), FileSHA256: []byte("h"), FileEncSHA256: []byte("e"), FileLength: proto.Uint64(9)}}
	handleMessage(client, store, liveEvent("E", sentChat, sentChat, editOf("A", text("new A"))), waLog.Noop)
	handleMessage(client, store, liveEvent("D", sentToPN, sentToPN, revokeOf("B", sentToPN)), waLog.Noop)
	syncHistory(client, store, sentChat, historyItem("A", types.EmptyJID, text("old A")))
	want("A "+number+" new A edited", "B "+number+" old B deleted", "C "+number+" old C ")
	said := make(chan string, 1)
	handleMessage(client, store, liveEvent("C", sentChat, sentChat, document), spoken{waLog.Noop, said})
	want("A "+number+" new A edited", "B "+number+" old B deleted", "C "+number+" old C ")
	if warning := <-said; !strings.Contains(warning, "not connected") && !strings.Contains(warning, "websocket") {
		t.Errorf("the automatic download did not find the message: %s", warning)
	}

	// They also stored the copy from a history a second time.
	storeTestFile(t, store, "C")
	for _, chat := range []types.JID{sentChat, sentToPN} {
		if got := storedChat(client, store, "C", chat); got != chat {
			t.Errorf("the message asked for is in %s, got the one in %s", chat, got)
		}
	}
	if _, err := store.db.Exec("DELETE FROM messages WHERE chat_jid = ?", hidden); err != nil {
		t.Fatal(err)
	}

	// The phone answers with the id it uses itself.
	for _, chat := range []types.JID{sentChat, sentToPN} {
		handleMediaRetry(client, store, &events.MediaRetry{MessageID: "C", ChatID: chat, Error: &events.MediaRetryError{Code: 2}}, spoken{waLog.Noop, said})
		if warning := <-said; strings.Contains(warning, "unknown message") {
			t.Errorf("answer for %s: %s", chat, warning)
		}
	}
}

// spoken passes warnings on.
type spoken struct {
	waLog.Logger
	said chan<- string
}

func (s spoken) Warnf(msg string, args ...any) { s.said <- fmt.Sprintf(msg, args...) }

// WhatsApp announces a history once, so it may only be forgotten when it can never come.
func TestOnlyAHistoryThatCanNeverComeIsGivenUp(t *testing.T) {
	status := func(code int) error { return whatsmeow.DownloadHTTPError{Response: &http.Response{StatusCode: code}} }
	for _, c := range []struct {
		answer error
		kept   bool
	}{
		{io.ErrUnexpectedEOF, true},
		{&net.OpError{Op: "read", Err: errors.New("connection reset by peer")}, true},
		{errors.New("stream error: stream ID 1; INTERNAL_ERROR"), true},
		{context.DeadlineExceeded, true},
		{status(429), true},
		{status(500), true},
		{status(503), true},
		{whatsmeow.ErrNotConnected, true},
		{whatsmeow.ErrIQTimedOut, true},
		{&whatsmeow.DisconnectedError{Action: "info query"}, true},
		{&whatsmeow.IQError{Code: 503, Text: "service-unavailable"}, true},
		{status(403), false},
		{status(404), false},
		{status(410), false},
		{whatsmeow.ErrInvalidMediaHMAC, false},
		{whatsmeow.ErrInvalidMediaSHA256, false},
		{whatsmeow.ErrInvalidMediaEncSHA256, false},
	} {
		store, client := newTestStore(t), newTestClient(t)
		file := historyFile(t, store, "A", historyItem("OLD1", types.EmptyJID, text("first")))
		answer := fmt.Errorf("failed to download media from last host: %w", c.answer)
		err := importHistories(client, historyServer(func(string) ([]byte, error) { return nil, answer }), store, waLog.Noop)
		if kept := pendingHistories(t, store) == 1; kept != c.kept || (err != nil) != c.kept || errors.Is(err, errNotSaved) {
			t.Errorf("%v: kept %v, want %v; err = %v", c.answer, kept, c.kept, err)
		}
		if !c.kept {
			continue
		}
		if err := importHistories(client, historyServer(func(string) ([]byte, error) { return file, nil }), store, waLog.Noop); err != nil || pendingHistories(t, store) != 0 {
			t.Errorf("%v, then the file: err = %v", c.answer, err)
		}
		wantStored(t, store, "OLD1", sentChat.User+"|first||")
	}

	store, client := newTestStore(t), newTestClient(t)
	historyFile(t, store, "DAMAGED")
	for id, history := range map[string]*waE2E.HistorySyncNotification{
		"NOWHERE":  {},
		"NO PATH":  {DirectPath: proto.String("v/history"), FileEncSHA256: make([]byte, 32)},
		"NO CHECK": {DirectPath: proto.String("/v/history"), FileEncSHA256: make([]byte, 5)},
	} {
		if err := store.AnnounceHistory(id, history); err != nil {
			t.Fatal(err)
		}
	}
	var asked []string
	err := importHistories(client, historyServer(func(path string) ([]byte, error) {
		asked = append(asked, path)
		return []byte("not zlib"), nil
	}), store, waLog.Noop)
	if err != nil || pendingHistories(t, store) != 0 || len(asked) != 1 {
		t.Errorf("err = %v, %d histories left, asked for %q", err, pendingHistories(t, store), asked)
	}
}

// warnings counts what is logged as a warning.
type warnings struct {
	waLog.Logger
	n *atomic.Int32
}

func (w warnings) Warnf(string, ...any) { w.n.Add(1) }

// The connection may stay up for days, and then nothing else would bring the history.
func TestAHistoryIsTriedAgainWithoutANewConnection(t *testing.T) {
	store, client := newTestStore(t), newTestClient(t) // not connected, so every download fails
	historyFile(t, store, "A")
	usual := historyPause
	historyPause = 10 * time.Millisecond
	var failures atomic.Int32
	handle := eventHandler(client, store, nil, warnings{waLog.Noop, &failures}, make(chan struct{}, 1), make(chan ending, 4))
	historyPause = usual
	handle(&events.Connected{})
	waitUntil(t, "the third attempt", func() bool { return failures.Load() >= 3 })
	if n := pendingHistories(t, store); n != 1 {
		t.Errorf("%d histories are left, want 1", n)
	}
}

func TestAFailedHistoryDoesNotHoldUpTheOthers(t *testing.T) {
	store, client := newTestStore(t), newTestClient(t)
	files := map[string][]byte{}
	announce := func(id string) {
		t.Helper()
		files["/v/"+id] = historyFile(t, store, id, historyItem("OLD"+id, types.EmptyJID, text("in "+id)))
	}
	var asked []string
	broken := "/v/A"
	media := historyServer(func(path string) ([]byte, error) {
		asked = append(asked, path)
		if path == broken {
			return nil, io.ErrUnexpectedEOF
		}
		return files[path], nil
	})
	announce("A")
	announce("B")
	announce("C")
	if err := importHistories(client, media, store, waLog.Noop); !errors.Is(err, io.ErrUnexpectedEOF) || pendingHistories(t, store) != 1 {
		t.Errorf("err = %v, %d histories left", err, pendingHistories(t, store))
	}
	wantStored(t, store, "OLDB", sentChat.User+"|in B||")
	wantStored(t, store, "OLDC", sentChat.User+"|in C||")

	announce("D")
	broken = ""
	if err := importHistories(client, media, store, waLog.Noop); err != nil || pendingHistories(t, store) != 0 {
		t.Errorf("err = %v, %d histories left", err, pendingHistories(t, store))
	}
	wantStored(t, store, "OLDA", sentChat.User+"|in A||")
	if want := "/v/A /v/B /v/C /v/A /v/D"; strings.Join(asked, " ") != want {
		t.Errorf("asked for %v, want %s", asked, want)
	}

	// A history that a full disk cuts short is not the last one to be lost.
	announce("E")
	announce("F")
	if _, err := store.db.Exec("PRAGMA query_only = ON"); err != nil {
		t.Fatal(err)
	}
	asked = nil
	if err := importHistories(client, media, store, waLog.Noop); !errors.Is(err, errNotSaved) || len(asked) != 1 {
		t.Errorf("err = %v after asking for %v", err, asked)
	}
}

// Every new connection asks for the histories, also while one of them is taking its time.
func TestImportsDoNotPileUp(t *testing.T) {
	store, client := newTestStore(t), newTestClient(t) // not connected, so every download fails
	historyFile(t, store, "A")
	var failures atomic.Int32
	handle := eventHandler(client, store, nil, warnings{waLog.Noop, &failures}, make(chan struct{}, 1), make(chan ending, 4))
	busy, err := store.db.Conn(context.Background()) // the only one, so the first import waits
	if err != nil {
		t.Fatal(err)
	}
	for range 20 {
		handle(&events.Connected{})
		time.Sleep(5 * time.Millisecond)
	}
	busy.Close()
	waitUntil(t, "the import", func() bool { return failures.Load() > 0 })
	time.Sleep(200 * time.Millisecond)
	if n := failures.Load(); n > 2 {
		t.Errorf("%d imports, want the one that was running and one for all that came since", n)
	}
}
