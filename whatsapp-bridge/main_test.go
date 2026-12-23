package main

import (
	"context"
	"database/sql"
	"errors"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"testing"
	"time"
	"unicode/utf8"

	"go.mau.fi/whatsmeow"
	waProto "go.mau.fi/whatsmeow/binary/proto"
	"go.mau.fi/whatsmeow/proto/waAdv"
	"go.mau.fi/whatsmeow/proto/waCommon"
	"go.mau.fi/whatsmeow/proto/waHistorySync"
	"go.mau.fi/whatsmeow/proto/waWeb"
	"go.mau.fi/whatsmeow/store/sqlstore"
	"go.mau.fi/whatsmeow/types"
	"go.mau.fi/whatsmeow/types/events"
	waLog "go.mau.fi/whatsmeow/util/log"
	"google.golang.org/protobuf/proto"
)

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
		{"ordinary event", &events.Connected{}, 0},
	}
	for _, c := range cases {
		code, reason := fatalExit(c.evt)
		if code != c.code {
			t.Errorf("%s: code = %d, want %d", c.name, code, c.code)
		}
		if (code != 0) != (reason != "") {
			t.Errorf("%s: reason %q does not match code %d", c.name, reason, code)
		}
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
	handler := restHandler(newTestClient(t), newTestStore(t))
	send := `{"recipient":"15550100","message":"hi"}`

	serve := func(method, path, body, host string, header map[string]string) int {
		r := httptest.NewRequest(method, path, strings.NewReader(body))
		r.Host = host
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

func postTo(t *testing.T, handler http.Handler, path, body string) (int, string) {
	t.Helper()
	r := httptest.NewRequest(http.MethodPost, path, strings.NewReader(body))
	r.Host = "127.0.0.1:8090"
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
		code, body := postTo(t, restHandler(newTestClient(t), newTestStore(t)), "/api/send", send)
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
	moved := filepath.Join(t.TempDir(), "my #1 store? 100%")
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
)

func sentResponse(id string, ts time.Time) whatsmeow.SendResponse {
	return whatsmeow.SendResponse{ID: id, Timestamp: ts, Chat: sentChat, Sender: sentByMe}
}

func TestDeliverMessageRecordsSentText(t *testing.T) {
	store := newTestStore(t)
	msg := &waProto.Message{Conversation: proto.String("synthetic line one\nsynthetic line two")}

	ok, reply := deliverMessage(fakeSender{resp: sentResponse("3EB0SENTTEXT", sentAt)}, store,
		sentToPN, sentToPN.String(), msg, func(types.JID) string { return "Synthetic Contact" }, waLog.Noop)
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
		sentChat, sentChat.String(), msg, noChatName, waLog.Noop); !ok {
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
		sentChat, sentChat.String(), &waProto.Message{Conversation: proto.String("x")}, noChatName, waLog.Noop); !ok {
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
		sentChat, sentChat.String(), &waProto.Message{Conversation: proto.String("x")}, noChatName, waLog.Noop)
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
		sentChat, sentChat.String(), &waProto.Message{Conversation: proto.String("x")}, noChatName, waLog.Noop)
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
	out, err := os.Create(filepath.Join(t.TempDir(), "out"))
	if err != nil {
		t.Fatal(err)
	}
	stdout := os.Stdout
	os.Stdout = out
	defer func() { os.Stdout = stdout }()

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
	postTo(t, restHandler(client, store), "/api/send", `{"recipient":"15550100","message":"secret reply"}`)

	os.Stdout = stdout
	var stored int
	if err := store.db.QueryRow("SELECT COUNT(*) FROM messages").Scan(&stored); err != nil || stored != 3 {
		t.Fatalf("%d messages stored (%v), want 3", stored, err)
	}
	said, err := os.ReadFile(out.Name())
	if err != nil || len(said) == 0 {
		t.Fatalf("nothing was logged: %v", err)
	}
	for _, line := range strings.Split(string(said), "\n") {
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
		sentChat, sentChat.String(), msg, noChatName, waLog.Noop); !ok {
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
	if got := GetChatName(client, store, fresh, fresh.String(), nil, sentByMe.User, waLog.Noop); got != fresh.User {
		t.Errorf("new chat named %q, want %q", got, fresh.User)
	}
	old := types.NewJID("100000000000024", types.HiddenUserServer)
	if err := store.StoreChat(old.String(), sentByMe.User, sentAt); err != nil {
		t.Fatalf("StoreChat: %v", err)
	}
	if got := GetChatName(client, store, old, old.String(), nil, "", waLog.Noop); got != old.User {
		t.Errorf("chat named after me kept %q, want %q", got, old.User)
	}
}
