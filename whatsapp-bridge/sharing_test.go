package main

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"net/http"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"go.mau.fi/whatsmeow"
	"go.mau.fi/whatsmeow/proto/waE2E"
	"go.mau.fi/whatsmeow/types"
	waLog "go.mau.fi/whatsmeow/util/log"
)

var (
	clientChat = types.NewJID("100000000000002", types.HiddenUserServer) // of somebody whose chat is shared
	familyChat = types.NewJID("100000000000003", types.HiddenUserServer)
	teamChat   = types.NewJID("120363000000000001", types.GroupServer)
)

func receive(t *testing.T, client *whatsmeow.Client, store *MessageStore, id string, chat types.JID, m *waE2E.Message) {
	t.Helper()
	evt := liveEvent(id, chat, clientChat, m)
	if err := handleMessage(client, store, evt, waLog.Noop); err != nil {
		t.Fatal(err)
	}
}

func share(t *testing.T, store *MessageStore, chats ...types.JID) {
	t.Helper()
	var ids []string
	for _, chat := range chats {
		ids = append(ids, chat.String())
	}
	if err := store.share(false, ids); err != nil {
		t.Fatal(err)
	}
}

func countRows(t *testing.T, store *MessageStore, query string, args ...any) (n int) {
	t.Helper()
	if err := store.db.QueryRow(query, args...).Scan(&n); err != nil {
		t.Fatal(err)
	}
	return n
}

func TestOnlyMessagesOfSharedChatsAreKept(t *testing.T) {
	store, client := newTestStore(t), newTestClient(t)
	if err := store.decideLater(); err != nil {
		t.Fatal(err)
	}
	receive(t, client, store, "BEFORE", clientChat, text("the page should be blue"))
	receive(t, client, store, "SECRET", familyChat, text("see you at the doctor"))
	if storedMessage(t, store, "BEFORE") == "" || storedMessage(t, store, "SECRET") == "" {
		t.Fatal("what arrives before the choice has to be there to choose from")
	}

	share(t, store, clientChat)
	receive(t, client, store, "MORE", clientChat, text("or green"))
	receive(t, client, store, "SECRET2", familyChat, text("at five"))
	syncHistory(client, store, familyChat, historyItem("SECRET3", types.EmptyJID, text("last year")))
	syncHistory(client, store, clientChat, historyItem("OLD", types.EmptyJID, text("hello")))
	receive(t, client, store, "NEW", teamChat, text("a new group"))
	for _, id := range []string{"BEFORE", "MORE", "OLD"} {
		if storedMessage(t, store, id) == "" {
			t.Errorf("%s of the shared chat is missing", id)
		}
	}
	if n := countRows(t, store, "SELECT COUNT(*) FROM messages"); n != 3 {
		t.Errorf("%d messages are stored, want those 3", n)
	}
	// The chats themselves stay, so that somebody can add them later.
	if n := countRows(t, store, "SELECT COUNT(*) FROM chats"); n != 3 {
		t.Errorf("%d chats are known, want 3", n)
	}

	revoke := &waE2E.Message{ProtocolMessage: &waE2E.ProtocolMessage{Type: waE2E.ProtocolMessage_REVOKE.Enum(), Key: client.BuildMessageKey(familyChat, clientChat, "SECRET2")}}
	receive(t, client, store, "GONE", familyChat, revoke)
	if n := countRows(t, store, "SELECT COUNT(*) FROM pending_deletions"); n != 0 {
		t.Error("a deletion in a chat that is not shared is noted")
	}

	// It holds after a restart.
	store.Close()
	again, err := NewMessageStore()
	if err != nil {
		t.Fatal(err)
	}
	defer again.Close()
	receive(t, client, again, "SECRET4", familyChat, text("tomorrow"))
	receive(t, client, again, "LATER", clientChat, text("thanks"))
	if storedMessage(t, again, "SECRET4") != "" || storedMessage(t, again, "LATER") == "" {
		t.Error("the choice is forgotten after a restart")
	}
}

// What was not chosen has to be gone from the disk, not only from the tables.
func TestChoosingWipesTheRest(t *testing.T) {
	store, client := newTestStore(t), newTestClient(t)
	if err := store.decideLater(); err != nil {
		t.Fatal(err)
	}
	for i := range 50 {
		receive(t, client, store, fmt.Sprintf("S%d", i), familyChat, text("quetzalcoatlus "+strings.Repeat("x", 200)))
	}
	receive(t, client, store, "C", clientChat, text("pterodactyl"))
	for _, chat := range []types.JID{familyChat, clientChat} {
		if err := os.MkdirAll(filepath.Dir(mediaPath(chat.String(), "note.ogg")), 0o700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(mediaPath(chat.String(), "note.ogg"), []byte("sound"), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	share(t, store, clientChat)
	if _, err := os.Stat(filepath.Dir(mediaPath(familyChat.String(), "x"))); !os.IsNotExist(err) {
		t.Errorf("the files of a chat that is not shared are still there: %v", err)
	}
	if _, err := os.Stat(mediaPath(clientChat.String(), "note.ogg")); err != nil {
		t.Errorf("the files of the shared chat: %v", err)
	}
	found := map[string]bool{}
	for _, name := range []string{"messages.db", "messages.db-wal"} {
		content, err := os.ReadFile(filepath.Join(storeDir(), name))
		if err != nil && !os.IsNotExist(err) {
			t.Fatal(err)
		}
		for _, word := range []string{"quetzalcoatlus", "pterodactyl"} {
			found[word] = found[word] || bytes.Contains(content, []byte(word))
		}
	}
	if found["quetzalcoatlus"] || !found["pterodactyl"] {
		t.Errorf("found in the files: %v", found)
	}
}

// A file name of a chat must never lead out of the store.
func TestChoosingDeletesOnlyFoldersOfChats(t *testing.T) {
	store := newTestStore(t)
	for _, name := range []string{"..", ".", "", "odd"} {
		if err := store.StoreChat(name, "x", sentAt); err != nil {
			t.Fatal(err)
		}
	}
	if err := os.MkdirAll(filepath.Join(storeDir(), "odd"), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile("beside", nil, 0o600); err != nil {
		t.Fatal(err)
	}
	share(t, store)
	for _, path := range []string{"beside", filepath.Join(storeDir(), "messages.db"), filepath.Join(storeDir(), "odd")} {
		if _, err := os.Stat(path); err != nil {
			t.Error(err)
		}
	}
}

func TestStoresOfEarlierVersionsShareEverything(t *testing.T) {
	store, client := newTestStore(t), newTestClient(t)
	receive(t, client, store, "OLD", familyChat, text("x"))
	if err := store.decideLater(); err != nil {
		t.Fatal(err)
	}
	if mode := store.sharing.mode; mode != shareAll {
		t.Errorf("a store with messages of an earlier version has the mode %q", mode)
	}
	receive(t, client, store, "NEW", clientChat, text("x"))
	if storedMessage(t, store, "NEW") == "" {
		t.Error("it does not take new chats any more")
	}

	share(t, store, clientChat)
	if err := store.decideLater(); err != nil { // the same account is linked again
		t.Fatal(err)
	}
	if mode := store.sharing.mode; mode != shareChosen {
		t.Errorf("linking again gives up the choice: %q", mode)
	}
}

// The next account must not get the choice of the one before.
func TestAnotherAccountChoosesAnew(t *testing.T) {
	store := newTestStore(t)
	for i, account := range []string{myPhone.User, otherPhone.User} {
		if err := errors.Join(store.BelongsTo(account), store.decideLater()); err != nil {
			t.Fatal(err)
		}
		if store.sharing.mode != shareAsking {
			t.Errorf("account %d gets the mode %q", i, store.sharing.mode)
		}
		if err := store.StoreChat(clientChat.String(), "Nora", sentAt); err != nil {
			t.Fatal(err)
		}
		share(t, store, clientChat)
	}
}

// People have two ids. Somebody who was chosen under one of them may write under the other.
func TestASharedChatIsKnownUnderBothIDs(t *testing.T) {
	store, client := newTestStore(t), newTestClient(t)
	if err := store.decideLater(); err != nil {
		t.Fatal(err)
	}
	if err := store.StoreChat(sentToPN.String(), "Nora", sentAt); err != nil {
		t.Fatal(err)
	}
	share(t, store, sentToPN)
	receive(t, client, store, "M", sentChat, text("x"))
	if storedMessage(t, store, "M") == "" {
		t.Fatal("a message under the other id is lost")
	}
	if n := countRows(t, store, "SELECT COUNT(*) FROM chats WHERE shared"); n != 2 {
		t.Errorf("%d chats are marked as shared, and the MCP server shows only those", n)
	}
	_, chats, err := store.chatsToShare(client.Store.LIDs)
	if err != nil || len(chats) != 1 || !chats[0].Shared || chats[0].Messages != 1 || len(chats[0].JIDs) != 2 {
		t.Errorf("one person is listed as %+v, %v", chats, err)
	}
}

func TestTheListToChooseFrom(t *testing.T) {
	store, client := newTestStore(t), newTestClient(t)
	if err := store.decideLater(); err != nil {
		t.Fatal(err)
	}
	for i, chat := range []struct {
		jid  types.JID
		name string
	}{
		{teamChat, "Frontend team"}, {sentChat, sentChat.User}, {clientChat, "~Nora\x1b[2J"}, {familyChat, familyChat.User},
		{types.NewJID("120363000000000002", types.GroupServer), "Group 120363000000000002"},
	} {
		if err := store.StoreChat(chat.jid.String(), chat.name, sentAt.Add(-time.Duration(i)*time.Hour)); err != nil {
			t.Fatal(err)
		}
	}
	mode, chats, err := store.chatsToShare(client.Store.LIDs)
	if err != nil || mode != shareAsking {
		t.Fatal(mode, err)
	}
	var names []string
	for _, chat := range chats {
		names = append(names, chat.Name)
		if chat.Shared {
			t.Errorf("%q is chosen before anybody has chosen", chat.Name)
		}
	}
	want := []string{"Frontend team", "+14155550001", "~Nora[2J", "Unknown number", "Group without a name"}
	if !slices.Equal(names, want) {
		t.Errorf("listed as %q, want %q", names, want)
	}
	if !chats[0].Group || chats[1].Group || !chats[0].Last.Equal(sentAt) {
		t.Errorf("the first two: %+v", chats[:2])
	}
}

// Whoever adds a chat wants what has just been said in it, which was not kept.
func TestAChatThatIsAddedLaterAsksThePhoneForItsMessages(t *testing.T) {
	store, client := newTestStore(t), newTestClient(t)
	if err := store.decideLater(); err != nil {
		t.Fatal(err)
	}
	receive(t, client, store, "FIRST", teamChat, text("x"))
	receive(t, client, store, "OTHER", familyChat, text("x"))
	receive(t, client, store, "C", clientChat, text("x"))
	share(t, store, clientChat)
	var asked []string
	ask := func() {
		t.Helper()
		asked = nil
		err := catchUp(context.Background(), client, store, func(_ context.Context, m *waE2E.Message) error {
			request := m.GetProtocolMessage().GetPeerDataOperationRequestMessage()
			for _, one := range request.GetPlaceholderMessageResendRequest() {
				asked = append(asked, fmt.Sprintf("%s in %s by %s", one.GetMessageKey().GetID(), one.GetMessageKey().GetRemoteJID(), one.GetMessageKey().GetParticipant()))
			}
			if older := request.GetHistorySyncOnDemandRequest(); older != nil {
				asked = append(asked, fmt.Sprintf("%d before %s in %s", older.GetOnDemandMsgCount(), older.GetOldestMsgID(), older.GetChatJID()))
			}
			return nil
		})
		if err != nil {
			t.Fatal(err)
		}
	}
	if ask(); len(asked) != 0 {
		t.Errorf("the first choice asks for %q", asked)
	}
	live := liveEvent("SECOND", teamChat, clientChat, text("y"))
	live.Info.Timestamp = sentAt.Add(time.Minute)
	if err := handleMessage(client, store, live, waLog.Noop); err != nil {
		t.Fatal(err)
	}
	share(t, store, clientChat, teamChat)
	want := []string{"SECOND in " + teamChat.String() + " by " + clientChat.String(), "50 before SECOND in " + teamChat.String()}
	if ask(); !slices.Equal(asked, want) {
		t.Errorf("asked for %q, want %q", asked, want)
	}
	if ask(); len(asked) != 0 {
		t.Errorf("asked twice: %q", asked)
	}

	// The messages that the first choice deleted come back the same way.
	share(t, store, clientChat, teamChat, familyChat)
	if ask(); len(asked) != 2 || asked[0] != "OTHER in "+familyChat.String()+" by " {
		t.Errorf("asked for %q", asked)
	}

	// Without a connection, the request waits for the next one.
	share(t, store, clientChat)
	share(t, store, clientChat, teamChat)
	offline := errors.New("not connected")
	if err := catchUp(context.Background(), client, store, func(context.Context, *waE2E.Message) error { return offline }); !errors.Is(err, offline) {
		t.Errorf("catchUp: %v", err)
	}
	if ask(); len(asked) != 2 {
		t.Errorf("asked for %q after the failure", asked)
	}
}

func TestSharingEverythingAgain(t *testing.T) {
	store, client := newTestStore(t), newTestClient(t)
	if err := store.decideLater(); err != nil {
		t.Fatal(err)
	}
	receive(t, client, store, "F", familyChat, text("x"))
	share(t, store)
	if err := store.share(true, nil); err != nil {
		t.Fatal(err)
	}
	receive(t, client, store, "NEW", teamChat, text("x"))
	if storedMessage(t, store, "NEW") == "" || countRows(t, store, "SELECT COUNT(*) FROM chats WHERE catch_up") != 1 {
		t.Error("everything is shared, but new chats are not kept or the old one is not asked for")
	}
}

func TestSharingOverTheAPI(t *testing.T) {
	store, client := newTestStore(t), newTestClient(t)
	api := restHandler(client, store, testToken)
	if err := store.decideLater(); err != nil {
		t.Fatal(err)
	}
	receive(t, client, store, "M", familyChat, text("x"))
	receive(t, client, store, "C", clientChat, text("x"))
	if code, body := postTo(t, api, "/api/send", `{"recipient":"15550100","message":"x"}`); code != http.StatusForbidden || !strings.Contains(body, "No chats are shared yet") {
		t.Errorf("sending before the choice: %d %s", code, body)
	}
	if code, body := postTo(t, api, "/api/sharing", `{"jids":["`+clientChat.String()+`"]}`); code != http.StatusOK {
		t.Fatalf("choosing: %d %s", code, body)
	}
	if storedMessage(t, store, "M") != "" || storedMessage(t, store, "C") == "" {
		t.Error("the choice has no effect")
	}
	for _, recipient := range []string{familyChat.String(), "15550100"} {
		if ok, said := sendWhatsAppMessage(client, store, recipient, "x", ""); ok || !strings.Contains(said, "not shared") {
			t.Errorf("sending to %s, which is not shared: %s", recipient, said)
		}
	}
	if _, said := sendWhatsAppMessage(client, store, clientChat.String(), "x", ""); said != "Not connected to WhatsApp" {
		t.Errorf("sending to the shared chat: %s", said)
	}
}

// The computer may go off after the choice is saved and before the files are gone.
func TestFilesThatWereLeftGoAtTheNextStart(t *testing.T) {
	store := newTestStore(t)
	for _, chat := range []types.JID{clientChat, familyChat} {
		if err := store.StoreChat(chat.String(), "x", sentAt); err != nil {
			t.Fatal(err)
		}
	}
	share(t, store, clientChat)
	store.Close()
	for _, chat := range []types.JID{clientChat, familyChat} {
		path := mediaPath(chat.String(), "photo.jpg")
		if err := errors.Join(os.MkdirAll(filepath.Dir(path), 0o700), os.WriteFile(path, []byte("x"), 0o600)); err != nil {
			t.Fatal(err)
		}
	}
	again, err := NewMessageStore()
	if err != nil {
		t.Fatal(err)
	}
	defer again.Close()
	if _, err := os.Stat(mediaPath(familyChat.String(), "photo.jpg")); !os.IsNotExist(err) {
		t.Error("the photo of a chat that is not shared is still there")
	}
	if _, err := os.Stat(mediaPath(clientChat.String(), "photo.jpg")); err != nil {
		t.Error("the photo of a shared chat is gone")
	}
}
