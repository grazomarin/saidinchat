package main

import (
	"bytes"
	"cmp"
	"context"
	"crypto/sha256"
	"database/sql"
	"errors"
	"fmt"
	"net/http"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"

	"go.mau.fi/whatsmeow"
	"go.mau.fi/whatsmeow/proto/waE2E"
	"go.mau.fi/whatsmeow/types"
	waLog "go.mau.fi/whatsmeow/util/log"
	"google.golang.org/protobuf/proto"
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

// noPairs knows of nobody which phone number and hidden id belong together.
type noPairs struct{}

func (noPairs) GetPNForLID(context.Context, types.JID) (types.JID, error) { return types.EmptyJID, nil }
func (noPairs) GetLIDForPN(context.Context, types.JID) (types.JID, error) { return types.EmptyJID, nil }

func share(t *testing.T, store *MessageStore, chats ...types.JID) {
	t.Helper()
	choice := sharingChoice{Seen: map[string]bool{}}
	_, list, err := store.chatsToShare(noPairs{})
	if err != nil {
		t.Fatal(err)
	}
	for _, chat := range list {
		for _, jid := range chat.JIDs {
			choice.Seen[jid] = chat.Shared
		}
	}
	for _, chat := range chats {
		choice.JIDs = append(choice.JIDs, chat.String())
	}
	if left, err := store.share(choice, noTwin); err != nil || left {
		t.Fatal(left, err)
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
	for _, name := range []string{"..", ".", "", "odd", clientChat.String()} {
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
	share(t, store, clientChat)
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

// The phone sends what came before a message, and not the message itself. So the newest one from
// before a chat was added comes only when there is a newer one to ask with.
func TestTheNewestMessageComesWithTheNextOne(t *testing.T) {
	store, client := newTestStore(t), newTestClient(t)
	receive(t, client, store, "C", clientChat, text("x"))
	receive(t, client, store, "MISSING", familyChat, text("x"))
	share(t, store, clientChat)
	share(t, store, clientChat, familyChat)
	asked := func() (requests []string) {
		t.Helper()
		if err := catchUp(t.Context(), client, store, func(_ context.Context, m *waE2E.Message) error {
			request := m.GetProtocolMessage().GetPeerDataOperationRequestMessage()
			requests = append(requests, cmp.Or(request.GetHistorySyncOnDemandRequest().GetOldestMsgID(), "itself"))
			return nil
		}); err != nil {
			t.Fatal(err)
		}
		return requests
	}
	arrives := func(id string, minutes int, m *waE2E.Message) {
		t.Helper()
		live := liveEvent(id, familyChat, familyChat, m)
		live.Info.Timestamp = sentAt.Add(time.Duration(minutes) * time.Minute)
		if err := handleMessage(client, store, live, waLog.Noop); err != nil {
			t.Fatal(err)
		}
	}
	if got := asked(); !slices.Equal(got, []string{"itself", "MISSING"}) {
		t.Fatalf("after the choice: %q", got)
	}
	arrives("REACTION", 1, &waE2E.Message{ReactionMessage: &waE2E.ReactionMessage{Text: proto.String("x")}})
	if got := asked(); len(got) != 0 {
		t.Errorf("a reaction cannot be asked with: %q", got)
	}
	arrives("NEXT", 2, text("y"))
	if got := asked(); !slices.Equal(got, []string{"NEXT"}) {
		t.Errorf("after the next message: %q", got)
	}
	arrives("LATER", 3, text("z"))
	if got := asked(); len(got) != 0 {
		t.Errorf("asked again: %q", got)
	}

	// It is not missing if the phone has sent it.
	share(t, store, clientChat)
	share(t, store, clientChat, familyChat)
	if got := asked(); !slices.Equal(got, []string{"itself", "LATER"}) {
		t.Fatalf("added again: %q", got)
	}
	arrives("LATER", 3, text("z"))
	arrives("LAST", 4, text("z"))
	if got := asked(); len(got) != 0 {
		t.Errorf("nothing is missing: %q", got)
	}

	// The bridge can send the next one, too, and one can come while the phone is asked.
	share(t, store, clientChat)
	share(t, store, clientChat, familyChat)
	if err := catchUp(t.Context(), client, store, func(_ context.Context, m *waE2E.Message) error {
		if m.GetProtocolMessage().GetPeerDataOperationRequestMessage().GetHistorySyncOnDemandRequest() != nil {
			ok, said := deliverMessage(fakeSender{resp: whatsmeow.SendResponse{ID: "SENT", Chat: familyChat, Sender: sentByMe, Timestamp: sentAt.Add(time.Hour)}},
				store, familyChat, "x", text("y"), noChatName, noTwin, waLog.Noop)
			if !ok {
				t.Error(said)
			}
		}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	if got := asked(); !slices.Equal(got, []string{"SENT"}) {
		t.Errorf("after a message of mine: %q", got)
	}

	// Somebody may take the chat out just when a message has come.
	share(t, store, clientChat, familyChat)
	share(t, store, clientChat)
	if gap, err := store.closeGap(familyChat, noTwin, "X", familyChat.String(), false); gap || err != nil {
		t.Errorf("asks for a chat that is not shared: %v, %v", gap, err)
	}
}

func TestSharingEverythingAgain(t *testing.T) {
	store, client := newTestStore(t), newTestClient(t)
	if err := store.decideLater(); err != nil {
		t.Fatal(err)
	}
	receive(t, client, store, "F", familyChat, text("x"))
	receive(t, client, store, "C", clientChat, text("x"))
	share(t, store, clientChat)
	if _, err := store.share(sharingChoice{All: true}, noTwin); err != nil {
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
		if ok, said := sendWhatsAppMessage(client, store, recipient, "x", ""); ok || !strings.Contains(said, "The user") {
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

// chooserFor is what the command does with a store.
func chooserFor(t *testing.T, client *whatsmeow.Client, store *MessageStore) *chooser {
	t.Helper()
	choose := &chooser{
		load: func() (sharingList, error) {
			mode, chats, err := store.chatsToShare(client.Store.LIDs)
			return sharingList{mode, chats}, err
		},
		save: func(choice sharingChoice) (bool, error) { return store.share(choice, client.Store.GetAltJID) },
	}
	if _, err := choose.refresh(); err != nil {
		t.Fatal(err)
	}
	return choose
}

func TestWhatComesInWhileSomebodyChooses(t *testing.T) {
	number := func(c *chooser, chat types.JID) int { return c.numbers[chat.String()] }
	t.Run("a picked person writes under the other id", func(t *testing.T) {
		store, client := newTestStore(t), newTestClient(t)
		if err := errors.Join(store.noteSharing(shareAll), store.StoreChat(sentToPN.String(), "Nora", sentAt), store.StoreChat(familyChat.String(), "Mum", sentAt)); err != nil {
			t.Fatal(err)
		}
		choose := chooserFor(t, client, store)
		receive(t, client, store, "NEW", sentChat, text("new words"))
		if _, err := choose.share(false, []int{number(choose, sentToPN)}); err != nil {
			t.Fatal(err)
		}
		if storedMessage(t, store, "NEW") == "" || countRows(t, store, "SELECT COUNT(*) FROM chats WHERE shared") != 2 {
			t.Error("the message is lost")
		}
	})
	t.Run("a new chat", func(t *testing.T) {
		store, client := newTestStore(t), newTestClient(t)
		receive(t, client, store, "C", clientChat, text("x"))
		if err := store.noteSharing(shareAll); err != nil {
			t.Fatal(err)
		}
		choose := chooserFor(t, client, store)
		receive(t, client, store, "F", familyChat, text("x"))
		_, err := choose.share(false, []int{number(choose, clientChat)})
		if err == nil || !strings.Contains(err.Error(), "changed in the meantime") || storedMessage(t, store, "F") == "" || store.sharingMode() != shareAll {
			t.Errorf("a chat that was not in the list: %v, %q", err, storedMessage(t, store, "F"))
		}
		if _, err := choose.share(false, []int{number(choose, clientChat)}); err != nil || storedMessage(t, store, "F") != "" {
			t.Errorf("after another look: %v", err)
		}
	})
	t.Run("two lists at once", func(t *testing.T) {
		store, client := newTestStore(t), newTestClient(t)
		for id, chat := range map[string]types.JID{"C": clientChat, "F": familyChat, "T": teamChat} {
			receive(t, client, store, id, chat, text("x"))
		}
		share(t, store, clientChat)
		one, two := chooserFor(t, client, store), chooserFor(t, client, store)
		if _, err := one.share(false, []int{number(one, clientChat), number(one, familyChat)}); err != nil {
			t.Fatal(err)
		}
		if _, err := two.share(false, []int{number(two, clientChat), number(two, teamChat)}); err == nil || countRows(t, store, "SELECT COUNT(*) FROM chats WHERE shared") != 2 {
			t.Errorf("the older list took back what the newer one added: %v", err)
		}
	})
}

func TestAnInterruptedLinkSharesNothing(t *testing.T) {
	inLinkTest(t, true, nil, func(lt *linkTest) {
		lt.want(stepScan)
		if mode := lt.store.sharingMode(); mode != shareAsking {
			lt.Errorf("the mode before anybody has linked is %s", mode)
		}
	})
}

func TestWhatWasDeletedCannotBeReadInTheFiles(t *testing.T) {
	store, client := newTestStore(t), newTestClient(t)
	holds := func(word string) (files []string) {
		t.Helper()
		err := filepath.WalkDir(storeDir(), func(path string, entry os.DirEntry, err error) error {
			if err != nil || entry.IsDir() {
				return err
			}
			data, err := os.ReadFile(path)
			if strings.Contains(string(data), word) {
				files = append(files, filepath.Base(path))
			}
			return err
		})
		if err != nil {
			t.Fatal(err)
		}
		return files
	}
	for i := range 60 {
		receive(t, client, store, "F"+strconv.Itoa(i), familyChat, text("quetzalcoatlus "+strings.Repeat("x", 300)))
	}
	receive(t, client, store, "C", clientChat, text("x"))
	// The MCP server and earlier bridges write without clearing what they replace.
	for _, query := range []string{"PRAGMA secure_delete = OFF", "UPDATE messages SET status = content || content", "UPDATE messages SET status = NULL", "PRAGMA secure_delete = ON"} {
		if _, err := store.db.Exec(query); err != nil {
			t.Fatal(err)
		}
	}
	reader, err := sql.Open("sqlite", storeDSN("messages.db")) // an agent asks something at that moment
	if err != nil {
		t.Fatal(err)
	}
	defer reader.Close()
	reading, err := reader.Query("SELECT id FROM messages")
	if err != nil || !reading.Next() {
		t.Fatal(err)
	}
	if _, err := store.db.Exec("PRAGMA busy_timeout = 50"); err != nil {
		t.Fatal(err)
	}
	left, err := store.share(sharingChoice{JIDs: []string{clientChat.String()}, Seen: map[string]bool{familyChat.String(): true}}, noTwin)
	if err != nil || !left || !store.sharing.wipe {
		t.Fatalf("while somebody reads: left %v, %v", left, err)
	}
	reading.Close()
	store.sharing.mu.Lock()
	err = store.wipe()
	store.sharing.mu.Unlock()
	if files := holds("quetzalcoatlus"); err != nil || len(files) != 0 || store.sharing.wipe {
		t.Errorf("still readable in %v, %v", files, err)
	}
}

func TestTheLibraryKeepsNoTextOfOtherChats(t *testing.T) {
	for when, tidy := range map[string]func(*MessageStore) error{
		"every minute": func(*MessageStore) error { return tidySession(false) },
		"at the end":   (*MessageStore).Close,
	} {
		t.Run(when, func(t *testing.T) {
			store, client := newTestStore(t), newTestClient(t)
			receive(t, client, store, "C", clientChat, text("x"))
			share(t, store, clientChat)
			session, err := openSession(waLog.Noop)
			if err != nil {
				t.Fatal(err)
			}
			defer session.Close()
			device := session.NewDevice()
			(&linkTest{T: t}).save(&whatsmeow.Client{Store: device}, *client.Store.ID)
			for i := range 80 {
				hash := sha256.Sum256([]byte(strconv.Itoa(i)))
				if err := errors.Join(device.EventBuffer.PutBufferedEvent(t.Context(), hash, []byte("quetzalcoatlus "+strings.Repeat("x", 300)), time.Now()),
					device.EventBuffer.ClearBufferedEventPlaintext(t.Context(), hash)); err != nil {
					t.Fatal(err)
				}
			}
			if err := tidy(store); err != nil {
				t.Fatal(err)
			}
			for _, name := range []string{"whatsapp.db", "whatsapp.db-wal"} {
				if data, _ := os.ReadFile(filepath.Join(storeDir(), name)); strings.Contains(string(data), "quetzalcoatlus") {
					t.Errorf("still readable in %s", name)
				}
			}
		})
	}
}

func TestAnAddedChatIsAskedForWhateverItsLastMessageWas(t *testing.T) {
	store, client := newTestStore(t), newTestClient(t)
	receive(t, client, store, "C", clientChat, text("x"))
	share(t, store, clientChat)
	reaction := historyItem("REACTION", clientChat, &waE2E.Message{ReactionMessage: &waE2E.ReactionMessage{Text: proto.String("+"), Key: client.BuildMessageKey(teamChat, clientChat, "T1")}})
	reaction.Message.MessageTimestamp = proto.Uint64(uint64(sentAt.Unix() + 60))
	syncHistory(client, store, teamChat, reaction, historyItem("T1", clientChat, text("words")))
	share(t, store, clientChat, teamChat)
	asked := 0
	if err := catchUp(t.Context(), client, store, func(context.Context, *waE2E.Message) error { asked++; return nil }); err != nil || asked != 2 {
		t.Errorf("asked the phone %d times, %v", asked, err)
	}
}

func TestSentMessagesFollowTheChoice(t *testing.T) {
	for shared, chat := range map[bool]types.JID{true: sentToPN, false: clientChat} {
		store, client := newTestStore(t), newTestClient(t)
		if err := errors.Join(store.StoreChat(sentToPN.String(), "Nora", sentAt), store.StoreChat(clientChat.String(), "x", sentAt)); err != nil {
			t.Fatal(err)
		}
		share(t, store, chat) // for the second one, this happens while the message is on its way
		if ok, said := deliverMessage(fakeSender{resp: sentResponse("SENT", sentAt)}, store, sentToPN, "x", text("x"), noChatName, client.Store.GetAltJID, waLog.Noop); !ok {
			t.Fatal(said)
		}
		if n := countRows(t, store, "SELECT COUNT(*) FROM messages JOIN chats ON jid = chat_jid WHERE shared"); (n == 1) != shared || !shared && storedMessage(t, store, "SENT") != "" {
			t.Errorf("shared %v: the agent sees %d messages", shared, n)
		}
	}
}

func TestAMessageWaitsIfNobodyKnowsWhoseItIs(t *testing.T) {
	store, client := newTestStore(t), newTestClient(t)
	if err := store.StoreChat(sentToPN.String(), "Nora", sentAt); err != nil {
		t.Fatal(err)
	}
	share(t, store, sentToPN)
	store.sharing.mu.RLock()
	defer store.sharing.mu.RUnlock()
	if shared, err := store.shares(sentChat, func(context.Context, types.JID) (types.JID, error) { return types.EmptyJID, errors.New("locked") }); shared || !errors.Is(err, errNotSaved) {
		t.Errorf("%v, %v", shared, err)
	}
	_ = client
}

func TestAnEmptyChoiceIsRefused(t *testing.T) {
	store, client := newTestStore(t), newTestClient(t)
	receive(t, client, store, "C", clientChat, text("x"))
	if code, _ := postTo(t, restHandler(client, store, testToken), "/api/sharing", `{}`); code != http.StatusBadRequest || storedMessage(t, store, "C") == "" {
		t.Errorf("status %d", code)
	}
}

func TestTheAgentHearsWhyItCannotSend(t *testing.T) {
	store, client := newTestStore(t), newTestClient(t)
	receive(t, client, store, "C", clientChat, text("x"))
	receive(t, client, store, "F", familyChat, text("x"))
	share(t, store, clientChat)
	for _, recipient := range []string{familyChat.String(), "15550109999"} { // it must not hear which of them exists
		if ok, said := sendWhatsAppMessage(client, store, recipient, "x", ""); ok || said != notShared(runtime.GOOS) ||
			!strings.Contains(said, "whatsapp-bridge chats") || !strings.Contains(said, "write the first message on the phone") {
			t.Errorf("%s: %q", recipient, said)
		}
	}
}

func TestManyChoicesAskThePhoneOnlyOnceMore(t *testing.T) {
	var state sharing
	begun, end, rounds := make(chan struct{}), make(chan struct{}), 0
	first := make(chan struct{})
	go func() {
		defer close(first)
		state.askOnce(func() {
			if rounds++; rounds == 1 {
				close(begun)
				<-end
			}
		})
	}()
	<-begun
	for range 20 { // none of them waits for the phone
		state.askOnce(func() { t.Error("two rounds at once") })
	}
	close(end)
	<-first
	if rounds != 2 {
		t.Errorf("%d rounds", rounds)
	}
}
