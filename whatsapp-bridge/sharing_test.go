package main

import (
	"bytes"
	"cmp"
	"context"
	"crypto/sha256"
	"database/sql"
	"errors"
	"fmt"
	"maps"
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
	"go.mau.fi/whatsmeow/proto/waCommon"
	"go.mau.fi/whatsmeow/proto/waE2E"
	"go.mau.fi/whatsmeow/proto/waHistorySync"
	"go.mau.fi/whatsmeow/types"
	"go.mau.fi/whatsmeow/types/events"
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
	want := []string{"SECOND in " + teamChat.String() + " by " + clientChat.String(), "FIRST in " + teamChat.String() + " by " + clientChat.String(), "FIRST in " + teamChat.String() + " by " + clientChat.User + "@s.whatsapp.net",
		"50 before SECOND in " + teamChat.String()}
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
	if ask(); !slices.Equal(asked, want) {
		t.Errorf("asked for %q after the failure", asked)
	}
}

// thePhone answers like a real one. Tried on 25 December 2026: the history holds what is older than
// the link and came before the given message, and only newer messages are sent again one by one.
type thePhone struct {
	t      *testing.T
	client *whatsmeow.Client
	store  *MessageStore
	linked int // the minute, like those of the messages
	chat   map[string]int
	asleep bool
}

func (p *thePhone) history(kind waHistorySync.HistorySync_HistorySyncType, ids ...string) {
	p.t.Helper()
	var items []*waHistorySync.HistorySyncMsg
	for _, id := range ids {
		item := historyItem(id, clientChat, text("words of "+id))
		item.Message.MessageTimestamp = proto.Uint64(uint64(p.when(id).Unix()))
		items = append(items, item)
	}
	if err := handleHistorySync(p.client, p.store, &events.HistorySync{Data: &waHistorySync.HistorySync{SyncType: kind.Enum(),
		Conversations: []*waHistorySync.Conversation{{ID: proto.String(teamChat.String()), Messages: items}}}}, waLog.Noop); err != nil {
		p.t.Fatal(err)
	}
}

func (p *thePhone) when(id string) time.Time {
	return sentAt.Add(time.Duration(p.chat[id]) * time.Minute)
}

func (p *thePhone) live(id, resent string) {
	p.t.Helper()
	m := liveEvent(id, teamChat, clientChat, text("words of "+id))
	m.Info.Timestamp, m.UnavailableRequestID = p.when(id), resent
	if err := handleMessage(p.client, p.store, m, waLog.Noop); err != nil {
		p.t.Fatal(err)
	}
}

// write is somebody who writes in the group n times, once a minute.
func (p *thePhone) write(n int) (ids []string) {
	for range n {
		id := fmt.Sprintf("M%03d", len(p.chat))
		p.chat[id] = len(p.chat)
		ids = append(ids, id)
	}
	return ids
}

func (p *thePhone) answer(_ context.Context, m *waE2E.Message) error {
	request := m.GetProtocolMessage().GetPeerDataOperationRequestMessage()
	if p.asleep {
		return nil
	}
	for _, one := range request.GetPlaceholderMessageResendRequest() {
		if id := one.GetMessageKey().GetID(); p.chat[id] >= p.linked && one.GetMessageKey().GetParticipant() == clientChat.String() {
			p.live(id, "REQUEST")
		}
	}
	if before := request.GetHistorySyncOnDemandRequest(); before != nil {
		var ids []string
		for id, at := range p.chat {
			if at < p.linked && at < p.chat[before.GetOldestMsgID()] {
				ids = append(ids, id)
			}
		}
		slices.Sort(ids)
		p.history(waHistorySync.HistorySync_ON_DEMAND, ids[max(0, len(ids)-int(before.GetOnDemandMsgCount())):]...)
	}
	return nil
}

func (p *thePhone) catchUp() {
	p.t.Helper()
	if err := catchUp(p.t.Context(), p.client, p.store, p.answer); err != nil {
		p.t.Fatal(err)
	}
}

func (p *thePhone) stored() (ids []string) {
	p.t.Helper()
	rows, err := p.store.db.Query("SELECT id FROM messages WHERE chat_jid = ? AND content = 'words of ' || id ORDER BY id", teamChat.String())
	if err != nil {
		p.t.Fatal(err)
	}
	defer rows.Close()
	for rows.Next() {
		var id string
		if err := rows.Scan(&id); err != nil {
			p.t.Fatal(err)
		}
		ids = append(ids, id)
	}
	return ids
}

func TestWhatComesOfAChatThatIsAddedLater(t *testing.T) {
	for name, tc := range map[string]struct {
		before, after int // how many messages there were before the link, and since
		want          int // the last ones
		next          int // and once somebody has written again
	}{
		"nothing new since the link":  {before: 10, want: 9, next: 11},
		"some before, some since":     {before: 80, after: 20, want: 50, next: 51},
		"few before, some since":      {before: 10, after: 20, want: 30, next: 31},
		"only since the link":         {after: 20, want: 20, next: 21},
		"more since than are noted":   {before: 80, after: 70, want: 50, next: 51},
		"exactly as many as noted":    {before: 80, after: 50, want: 50, next: 51},
		"nobody has ever written":     {next: 1},
		"one since the link and none": {after: 1, want: 1, next: 2},
	} {
		t.Run(name, func(t *testing.T) {
			p := &thePhone{t: t, client: newTestClient(t), store: newTestStore(t), chat: map[string]int{}, linked: tc.before}
			if err := p.store.decideLater(); err != nil {
				t.Fatal(err)
			}
			if err := p.store.StoreChat(teamChat.String(), "Team", sentAt.Add(-time.Hour)); err != nil {
				t.Fatal(err)
			}
			receive(t, p.client, p.store, "C", clientChat, text("x"))
			if ids := p.write(tc.before); len(ids) > 0 {
				p.history(waHistorySync.HistorySync_RECENT, ids...)
			}
			share(t, p.store, clientChat)
			for _, id := range p.write(tc.after) {
				p.live(id, "")
			}
			check := func(what string, want int) {
				t.Helper()
				all := slices.Sorted(maps.Keys(p.chat))
				if got := p.stored(); !slices.Equal(got, all[len(all)-want:]) {
					t.Errorf("%s: %d messages, %q to %q, want the last %d of %d", what, len(got), slices.Concat(got, []string{""})[0], slices.Concat([]string{""}, got)[len(got)], want, len(all))
				}
			}
			if n := countRows(t, p.store, "SELECT COUNT(*) FROM passed_over"); n > noted {
				t.Errorf("%d messages are noted", n)
			}
			share(t, p.store, clientChat, teamChat)
			p.catchUp()
			if tc.after == 0 && tc.before > 0 { // the newest one is missing
				if got := p.stored(); len(got) != tc.want || got[tc.want-1] != fmt.Sprintf("M%03d", tc.want-1) {
					t.Errorf("without the newest one: %q", got)
				}
			} else {
				check("after the choice", tc.want)
			}
			p.live(p.write(1)[0], "")
			p.catchUp()
			check("after the next message", tc.next)
		})
	}
}

func TestAChatThatIsTakenOutAndAddedAgain(t *testing.T) {
	p := &thePhone{t: t, client: newTestClient(t), store: newTestStore(t), chat: map[string]int{}, linked: 5}
	receive(t, p.client, p.store, "C", clientChat, text("x"))
	p.history(waHistorySync.HistorySync_RECENT, p.write(5)...)
	come := func(n int) {
		for _, id := range p.write(n) {
			p.live(id, "")
		}
	}
	come(55)
	share(t, p.store, clientChat, teamChat)
	come(20)
	share(t, p.store, clientChat)
	come(5)
	// The sender deletes two, and somebody else tries to delete one.
	for id, by := range map[string]types.JID{"M082": clientChat, "M083": familyChat, "M070": clientChat} {
		if err := handleMessage(p.client, p.store, liveEvent("DELETE"+id, teamChat, by, &waE2E.Message{ProtocolMessage: &waE2E.ProtocolMessage{
			Type: waE2E.ProtocolMessage_REVOKE.Enum(), Key: &waCommon.MessageKey{ID: proto.String(id)}}}), waLog.Noop); err != nil {
			t.Fatal(err)
		}
	}
	share(t, p.store, clientChat, teamChat)
	p.asleep = true
	p.catchUp()
	come(1) // before the phone has answered
	p.asleep = false
	p.catchUp()
	var want []string
	for i := 36; i < 86; i++ {
		if i != 82 && i != 70 {
			want = append(want, fmt.Sprintf("M%03d", i))
		}
	}
	if got := p.stored(); !slices.Equal(got, want) {
		t.Errorf("stored %q\nwant %q", got, want)
	}
	if n := countRows(t, p.store, "SELECT COUNT(*) FROM passed_over WHERE NOT deleted AND id NOT IN (SELECT id FROM messages)"); n != 0 {
		t.Errorf("%d messages count as missing", n)
	}
}

func TestOlderMessagesOnRequest(t *testing.T) {
	p := &thePhone{t: t, client: newTestClient(t), store: newTestStore(t), chat: map[string]int{}, linked: 10}
	if err := errors.Join(p.store.decideLater(), p.store.StoreChat(clientChat.String(), "Nora", sentAt)); err != nil {
		t.Fatal(err)
	}
	old := p.write(10)
	share(t, p.store, clientChat)
	for _, id := range p.write(60) {
		p.live(id, "")
	}
	share(t, p.store, clientChat, teamChat)
	p.catchUp()
	if got := p.stored(); len(got) != noted || got[0] != "M020" {
		t.Fatalf("stored %q", got)
	}
	request, _, err := olderMessages(p.client, p.store, 100, "", "", "") // before the oldest that is stored
	if err != nil {
		t.Fatal(err)
	}
	if err := p.answer(t.Context(), request); err != nil {
		t.Fatal(err)
	}
	if got := p.stored(); len(got) != noted+len(old) {
		t.Errorf("%d messages after somebody asked for older ones", len(got))
	}
}

// The newest message comes only when there is a newer one to ask with, see catchUp.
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
	if got := asked(); !slices.Equal(got, []string{"itself", "NEXT"}) {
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
	if got := asked(); !slices.Equal(got, []string{"itself", "SENT"}) {
		t.Errorf("after a message of mine: %q", got)
	}

	// Somebody may take the chat out just when a message has come.
	share(t, store, clientChat, familyChat)
	share(t, store, clientChat)
	if gap, err := store.closeGap(familyChat, noTwin, passedOver{id: "X", sender: familyChat.String(), at: sentAt.Add(2 * time.Hour)}); gap || err != nil {
		t.Errorf("asks for a chat that is not shared: %v, %v", gap, err)
	}
}

// What a review found on 25 December 2026.

func TestTheNotesGoWithTheAccount(t *testing.T) {
	store, client := newTestStore(t), newTestClient(t)
	if err := errors.Join(store.BelongsTo("111"), store.decideLater(), store.StoreChat(clientChat.String(), "Nora", sentAt)); err != nil {
		t.Fatal(err)
	}
	receive(t, client, store, "A1", teamChat, text("x"))
	share(t, store, clientChat) // it has no messages
	receive(t, client, store, "A2", teamChat, text("y"))
	if n := countRows(t, store, "SELECT COUNT(*) FROM messages"); n != 0 {
		t.Fatal("messages", n)
	}
	if err := store.BelongsTo("222"); err != nil {
		t.Fatal(err)
	}
	if n := countRows(t, store, "SELECT COUNT(*) FROM chats"); n != 0 {
		t.Errorf("%d chats", n)
	}
	if n := countRows(t, store, "SELECT COUNT(*) FROM passed_over"); n != 0 {
		t.Errorf("%d notes of the first account are still there", n)
	}
}

func TestAPersonWithTwoIDsHasOneListOfNotes(t *testing.T) {
	store, client := newTestStore(t), newTestClient(t)
	if err := errors.Join(store.noteSharing(shareAll), store.StoreChat(sentToPN.String(), "Nora", sentAt), store.StoreChat(sentChat.String(), "Nora", sentAt),
		store.StoreMessage("OLDPN", sentToPN.String(), sentToPN.User, "x", sentAt, false, "", "", "", "", nil, nil, nil, 0),
		store.StoreChat(clientChat.String(), "c", sentAt)); err != nil {
		t.Fatal(err)
	}
	twin := client.Store.GetAltJID
	choose := func(chats ...types.JID) {
		choice := sharingChoice{Seen: map[string]bool{}}
		_, list, _ := store.chatsToShare(client.Store.LIDs)
		for _, c := range list {
			for _, j := range c.JIDs {
				choice.Seen[j] = c.Shared
			}
		}
		for _, c := range chats {
			choice.JIDs = append(choice.JIDs, c.String())
		}
		if _, err := store.share(choice, twin); err != nil {
			t.Fatal(err)
		}
	}
	for i := range noted {
		if err := store.StoreMessage(fmt.Sprint("BOTH", i), []types.JID{sentToPN, sentChat}[i%2].String(), sentToPN.User, "x", sentAt.Add(-time.Hour), false, "", "", "", "", nil, nil, nil, 0); err != nil {
			t.Fatal(err)
		}
	}
	choose(clientChat)
	if n := countRows(t, store, "SELECT COUNT(*) FROM passed_over"); n != noted {
		t.Errorf("%d messages of one person are noted", n)
	}
	for i := range 60 {
		m := liveEvent(fmt.Sprintf("L%02d", i), sentChat, sentChat, text("x"))
		m.Info.Timestamp = sentAt.Add(time.Duration(i+1) * time.Hour)
		if err := handleMessage(client, store, m, waLog.Noop); err != nil {
			t.Fatal(err)
		}
	}
	choose(clientChat, sentChat)
	send := func(_ context.Context, m *waE2E.Message) error {
		for _, one := range m.GetProtocolMessage().GetPeerDataOperationRequestMessage().GetPlaceholderMessageResendRequest() {
			id := one.GetMessageKey().GetID()
			chat, _ := types.ParseJID(one.GetMessageKey().GetRemoteJID())
			e := liveEvent(id, chat, chat, text("x"))
			e.UnavailableRequestID = "R"
			if id != "OLDPN" {
				var n int
				fmt.Sscanf(id, "L%d", &n)
				e.Info.Timestamp = sentAt.Add(time.Duration(n+1) * time.Hour)
			}
			if err := handleMessage(client, store, e, waLog.Noop); err != nil {
				return err
			}
		}
		return nil
	}
	if err := catchUp(t.Context(), client, store, send); err != nil {
		t.Fatal(err)
	}
	if n := countRows(t, store, "SELECT COUNT(*) FROM messages WHERE id BETWEEN 'L10' AND 'L59'"); n != noted || storedMessage(t, store, "OLDPN") != "" {
		t.Errorf("%d of the last 50 messages are there, and the one before them: %q", n, storedMessage(t, store, "OLDPN"))
	}

	// Whoever wants older ones may name the chat by its phone number.
	if _, _, err := olderMessages(client, store, 100, sentChat.String(), "L10", sentToPN.String()); err != nil {
		t.Fatal(err)
	}
	{
		item := historyItem("ANCIENT", types.EmptyJID, text("old"))
		item.Message.MessageTimestamp = proto.Uint64(uint64(sentAt.Add(-time.Hour).Unix()))
		if err := handleHistorySync(client, store, &events.HistorySync{Data: &waHistorySync.HistorySync{SyncType: waHistorySync.HistorySync_ON_DEMAND.Enum(),
			Conversations: []*waHistorySync.Conversation{{ID: proto.String(sentToPN.String()), Messages: []*waHistorySync.HistorySyncMsg{item}}}}}, waLog.Noop); err != nil {
			t.Fatal(err)
		}
		if storedMessage(t, store, "ANCIENT") == "" {
			t.Errorf("the older message that somebody asked for was dropped")
		}
	}
}

func TestAChatThatIsTakenOutInTheMeantimeIsNotAskedFor(t *testing.T) {
	store, client := newTestStore(t), newTestClient(t)
	if err := errors.Join(store.decideLater(), store.StoreChat(clientChat.String(), "Nora", sentAt)); err != nil {
		t.Fatal(err)
	}
	share(t, store, clientChat)
	receive(t, client, store, "T1", teamChat, text("x"))
	receive(t, client, store, "F1", familyChat, text("x"))
	share(t, store, clientChat, teamChat, familyChat)
	var asked []string
	if err := catchUp(t.Context(), client, store, func(_ context.Context, m *waE2E.Message) error {
		r := m.GetProtocolMessage().GetPeerDataOperationRequestMessage()
		if h := r.GetHistorySyncOnDemandRequest(); h != nil {
			asked = append(asked, h.GetChatJID())
			if len(asked) == 1 {
				share(t, store, clientChat) // both are taken out again
			}
		}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	if len(asked) != 1 {
		t.Errorf("asked for %q although nothing but %s is shared", asked, clientChat)
	}
}

func TestADeletionUnderTheOtherID(t *testing.T) {
	store, client := newTestStore(t), newTestClient(t)
	if err := errors.Join(store.decideLater(), store.StoreChat(clientChat.String(), "Nora", sentAt)); err != nil {
		t.Fatal(err)
	}
	share(t, store, clientChat)
	e := liveEvent("G1", teamChat, sentChat, text("x")) // by LID
	if err := handleMessage(client, store, e, waLog.Noop); err != nil {
		t.Fatal(err)
	}
	if err := handleMessage(client, store, liveEvent("D1", teamChat, sentToPN, revokeOf("G1", sentToPN)), waLog.Noop); err != nil {
		t.Fatal(err)
	}
	if n := countRows(t, store, "SELECT COUNT(*) FROM passed_over WHERE id = 'G1' AND deleted"); n != 1 {
		t.Errorf("the deletion of G1 was not noted, so it is asked for and counts as missing")
	}
	// the store itself knows that both are the same person
	share(t, store, clientChat, teamChat)
	if err := handleMessage(client, store, liveEvent("G2", teamChat, sentChat, text("x")), waLog.Noop); err != nil {
		t.Fatal(err)
	}
	handleMessage(client, store, liveEvent("D2", teamChat, sentToPN, revokeOf("G2", sentToPN)), waLog.Noop)
	t.Log("the same in a shared chat:", storedMessage(t, store, "G2"))
}

func TestMyOwnDeletion(t *testing.T) {
	store, client := newTestStore(t), newTestClient(t)
	own := client.Store.GetJID().ToNonAD()
	alt, err := client.Store.GetAltJID(t.Context(), own)
	t.Log("other id of mine:", alt, err)
	if err := errors.Join(store.decideLater(), store.StoreChat(clientChat.String(), "Nora", sentAt)); err != nil {
		t.Fatal(err)
	}
	share(t, store, clientChat)
	e := liveEvent("G1", teamChat, sentByMe, text("x"))
	e.Info.IsFromMe = true
	if err := handleMessage(client, store, e, waLog.Noop); err != nil {
		t.Fatal(err)
	}
	d := liveEvent("D1", teamChat, own, revokeOf("G1", own))
	d.Info.IsFromMe = true
	if err := handleMessage(client, store, d, waLog.Noop); err != nil {
		t.Fatal(err)
	}
	if n := countRows(t, store, "SELECT COUNT(*) FROM passed_over WHERE id = 'G1' AND deleted"); n != 1 {
		t.Errorf("the deletion of my own G1 was not noted")
	}
}

func TestManyChatsAtOnce(t *testing.T) {
	store, client := newTestStore(t), newTestClient(t)
	if err := errors.Join(store.decideLater(), store.StoreChat(clientChat.String(), "Nora", sentAt)); err != nil {
		t.Fatal(err)
	}
	share(t, store, clientChat)
	for i := range 60 {
		receive(t, client, store, fmt.Sprint("M", i), types.NewJID(fmt.Sprint(120363000000001000+i), types.GroupServer), text("x"))
	}
	if _, err := store.share(sharingChoice{All: true}, noTwin); err != nil {
		t.Fatal(err)
	}
	asked := 0
	var s sharing
	s.askOnce(func() {
		catchUp(t.Context(), client, store, func(_ context.Context, m *waE2E.Message) error {
			if m.GetProtocolMessage().GetPeerDataOperationRequestMessage().GetHistorySyncOnDemandRequest() != nil {
				asked++
			}
			return nil
		})
	})
	if left := countRows(t, store, "SELECT COUNT(*) FROM chats WHERE catch_up"); left != 0 {
		t.Errorf("asked for %d chats, %d wait for another connection", asked, left)
	}
}

func TestAnAnswerForAChatThatIsTakenOutAgain(t *testing.T) {
	p := &thePhone{t: t, client: newTestClient(t), store: newTestStore(t), chat: map[string]int{}, linked: 5}
	receive(t, p.client, p.store, "C", clientChat, text("x"))
	p.history(waHistorySync.HistorySync_RECENT, p.write(5)...)
	share(t, p.store, clientChat)
	for _, id := range p.write(60) {
		p.live(id, "")
	}
	share(t, p.store, clientChat, teamChat)
	var requests []*waE2E.Message
	if err := catchUp(t.Context(), p.client, p.store, func(_ context.Context, m *waE2E.Message) error { requests = append(requests, m); return nil }); err != nil {
		t.Fatal(err)
	}
	share(t, p.store, clientChat)
	for _, r := range requests {
		p.answer(t.Context(), r)
	}
	if got := p.stored(); len(got) != 0 {
		t.Errorf("stored %q", got)
	}
	if n := countRows(t, p.store, "SELECT COUNT(*) FROM passed_over WHERE chat_jid = ?", teamChat.String()); n != 50 {
		t.Errorf("%d notes", n)
	}
	share(t, p.store, clientChat, teamChat)
	p.catchUp()
	if got := p.stored(); len(got) != 50 || !slices.IsSorted(got) || got[0] != "M015" {
		t.Errorf("added again: %d %q", len(got), got)
	}
}

func TestTheNextMessageUnderTheOtherIDAfterSharingEverything(t *testing.T) {
	store, client := newTestStore(t), newTestClient(t)
	if err := errors.Join(store.noteSharing(shareAll), store.StoreChat(sentToPN.String(), "Nora", sentAt),
		store.StoreMessage("X", sentToPN.String(), sentToPN.User, "x", sentAt, false, "", "", "", "", nil, nil, nil, 0),
		store.StoreChat(clientChat.String(), "c", sentAt)); err != nil {
		t.Fatal(err)
	}
	twin := client.Store.GetAltJID
	if _, err := store.share(sharingChoice{JIDs: []string{clientChat.String()}, Seen: map[string]bool{sentToPN.String(): true, clientChat.String(): true}}, twin); err != nil {
		t.Fatal(err)
	}
	if _, err := store.share(sharingChoice{All: true}, twin); err != nil {
		t.Fatal(err)
	}
	var asked []string
	ask := func() {
		asked = nil
		if err := catchUp(t.Context(), client, store, func(_ context.Context, m *waE2E.Message) error {
			if h := m.GetProtocolMessage().GetPeerDataOperationRequestMessage().GetHistorySyncOnDemandRequest(); h != nil {
				asked = append(asked, h.GetOldestMsgID())
			}
			return nil
		}); err != nil {
			t.Fatal(err)
		}
	}
	ask()
	t.Log("first", asked)
	n := liveEvent("N", sentChat, sentChat, text("y"))
	n.Info.Timestamp = sentAt.Add(time.Hour)
	if err := handleMessage(client, store, n, waLog.Noop); err != nil {
		t.Fatal(err)
	}
	if ask(); len(asked) != 1 {
		t.Errorf("X is still missing, and the next message asks for %q", asked)
	}
}

func TestADeletionThatComesBeforeItsMessage(t *testing.T) {
	store, client := newTestStore(t), newTestClient(t)
	if err := errors.Join(store.decideLater(), store.StoreChat(clientChat.String(), "Nora", sentAt)); err != nil {
		t.Fatal(err)
	}
	share(t, store, clientChat)
	receive(t, client, store, "D", teamChat, revokeOf("H1", clientChat))
	syncHistory(client, store, teamChat, historyItem("H1", clientChat, text("x")))
	if n := countRows(t, store, "SELECT COUNT(*) FROM passed_over WHERE id = 'H1' AND NOT deleted"); n != 0 {
		t.Errorf("H1 counts as there to be fetched")
	}
}

func TestWhatIsNotedOfAChatThatIsTakenOut(t *testing.T) {
	p := &thePhone{t: t, client: newTestClient(t), store: newTestStore(t), chat: map[string]int{}}
	receive(t, p.client, p.store, "C", clientChat, text("x"))
	for _, id := range p.write(60) {
		p.live(id, "")
	}
	if err := handleMessage(p.client, p.store, liveEvent("D", teamChat, clientChat, revokeOf("M058", clientChat)), waLog.Noop); err != nil {
		t.Fatal(err)
	}
	share(t, p.store, clientChat)
	if n, oldest := countRows(t, p.store, "SELECT COUNT(*) FROM passed_over"), countRows(t, p.store, "SELECT COUNT(*) FROM passed_over WHERE id < 'M010'"); n != noted || oldest != 0 {
		t.Errorf("%d messages are noted, %d of them too old", n, oldest)
	}
	share(t, p.store, clientChat, teamChat)
	_, missing, since, err := p.store.passedOverIn(teamChat, noTwin)
	if err != nil || since == nil || *since != p.when("M010").Unix() || slices.ContainsFunc(missing, func(m types.MessageInfo) bool { return m.ID == "M058" }) {
		t.Errorf("asks for %d messages, back to %v, %v", len(missing), since, err)
	}
	// An old message that is sent late is no reason to ask again.
	if gap, err := p.store.closeGap(teamChat, noTwin, passedOver{id: "LATE", sender: clientChat.String(), at: p.when("M030")}); gap || err != nil {
		t.Errorf("asks because of an old message: %v, %v", gap, err)
	}
}

// The phone may have messages from before the link that this bridge has never seen.
func TestOldMessagesThatWereNeverNoted(t *testing.T) {
	p := &thePhone{t: t, client: newTestClient(t), store: newTestStore(t), chat: map[string]int{}, linked: 30}
	receive(t, p.client, p.store, "C", clientChat, text("x"))
	p.write(30)
	share(t, p.store, clientChat)
	for _, id := range p.write(5) {
		p.live(id, "")
	}
	share(t, p.store, clientChat, teamChat)
	p.catchUp()
	if got := p.stored(); len(got) != 35 {
		t.Errorf("%d messages, want all 35", len(got))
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
