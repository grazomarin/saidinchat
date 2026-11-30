package main

import (
	"database/sql"
	"net"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"go.mau.fi/whatsmeow/types"
	"go.mau.fi/whatsmeow/types/events"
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
		{"15550001000042@lid", "15550001000042"},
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
