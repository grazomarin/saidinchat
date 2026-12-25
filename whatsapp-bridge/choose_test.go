package main

import (
	"context"
	"encoding/json"
	"errors"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"testing/synctest"
	"time"

	"go.mau.fi/whatsmeow/types"
	"go.mau.fi/whatsmeow/types/events"
)

// arrives has the phone send three chats, as after linking.
func (lt *linkTest) arrives() {
	lt.Helper()
	client := lt.client(-1)
	for id, chat := range map[string]types.JID{"TEAM": teamChat, "CLIENT": clientChat, "FAMILY": familyChat} {
		syncHistory(client, lt.store, chat, historyItem(id, clientChat, text("x")))
	}
	for chat, name := range map[types.JID]string{teamChat: "Frontend team", clientChat: "Riverside client", familyChat: "Grandma"} {
		if err := lt.store.RenameChat(chat.String(), name); err != nil {
			lt.Fatal(err)
		}
	}
	time.Sleep(1500 * time.Millisecond)
	synctest.Wait()
}

func (lt *linkTest) chatNumbers() map[string]int {
	numbers := map[string]int{}
	for _, chat := range lt.choose.Load().picks().Chats {
		numbers[chat.Name] = chat.ID
	}
	return numbers
}

func TestChoosingChatsRightAfterLinking(t *testing.T) {
	inLinkTest(t, true, nil, func(lt *linkTest) {
		lt.want(stepScan)
		defer lt.lookAtIt()()
		lt.agree(lt.client(-1), myPhone)
		sendEvent(lt.client(-1), &events.Connected{})
		if state := lt.want(stepChoose); state.Picks != 0 || state.CanKeep || !state.CanUnlink || state.Account.Ending != "2890" {
			lt.Errorf("before the first chats: %+v", state)
		}
		lt.arrives()
		if state := lt.want(stepChoose); state.Picks == 0 {
			lt.Error("there is no list yet")
		}
		numbers := lt.chatNumbers()
		if len(numbers) != 3 {
			lt.Fatalf("the list has %v", numbers)
		}
		for _, order := range []linkOrder{{do: "share"}, {do: "share", ids: []int{77}}, {do: "keep"}, {do: "choose"}} {
			if err := lt.do(context.Background(), order); err == nil {
				lt.Errorf("%+v is possible", order)
			}
			lt.want(stepChoose)
		}
		if err := lt.do(context.Background(), linkOrder{do: "share", ids: []int{numbers["Riverside client"]}}); err != nil {
			lt.Fatal(err)
		}
		state := lt.want(stepLinked)
		if state.Shared == nil || *state.Shared != 1 || *state.Messages != 1 || len(state.Chats) != 1 || state.Chats[0].Name != "Riverside client" {
			lt.Errorf("after the choice: %+v", state)
		}
		if storedMessage(lt.T, lt.store, "FAMILY") != "" {
			lt.Error("a chat that was not chosen is still there")
		}

		// More of the history comes, and the choice can be changed.
		syncHistory(lt.client(-1), lt.store, familyChat, historyItem("FAMILY2", types.EmptyJID, text("x")))
		if err := lt.order("choose"); err != nil {
			lt.Fatal(err)
		}
		if state := lt.want(stepChoose); !state.CanKeep || state.Picks == 0 {
			lt.Errorf("choosing again: %+v", state)
		}
		again := lt.chatNumbers()
		if len(again) != 3 || again["Grandma"] != numbers["Grandma"] {
			lt.Errorf("the numbers were %v and are %v", numbers, again)
		}
		if err := lt.order("keep"); err != nil {
			lt.Fatal(err)
		}
		if state := lt.want(stepLinked); state.Shared == nil || *state.Shared != 1 {
			lt.Errorf("after keeping it: %+v", state)
		}
	})
}

// An agent of before may open its own page meanwhile, or somebody runs the command.
func TestTheLinkingPageFollowsAChoiceMadeElsewhere(t *testing.T) {
	inLinkTest(t, true, nil, func(lt *linkTest) {
		lt.want(stepScan)
		lt.agree(lt.client(-1), myPhone)
		sendEvent(lt.client(-1), &events.Connected{})
		lt.arrives()
		lt.want(stepChoose)
		share(lt.T, lt.store, clientChat)
		time.Sleep(2 * time.Second)
		if state := lt.want(stepLinked); state.Shared == nil || *state.Shared != 1 {
			lt.Errorf("%+v", state)
		}
	})
}

func TestTheTerminalFollowsAChoiceMadeElsewhere(t *testing.T) {
	list := []pick{{ID: 1, On: true}, {ID: 2, On: true}, {ID: 3}, {ID: 4}}
	front := &linkFront{chats: func() pickList { return pickList{Chats: slices.Clone(list)} }, picked: []int{1, 2}}
	front.list()
	front.picked = []int{1, 4} // somebody has typed 2 and 4
	list[0].On, list[2].On = false, true
	if front.list(); !slices.Equal(front.picked, []int{4, 3}) {
		t.Errorf("%v", front.picked)
	}
	if front.list(); !slices.Equal(front.picked, []int{4, 3}) {
		t.Errorf("then %v", front.picked)
	}
}

// Linking again after a logout must not ask again.
func TestLinkingAgainKeepsTheChoice(t *testing.T) {
	inLinkTest(t, true, func(store *MessageStore) {
		storeOldMessages(t, myPhone.User)(store)
		share(t, store, sentChat)
	}, func(lt *linkTest) {
		lt.want(stepScan)
		lt.agree(lt.client(-1), myPhone)
		sendEvent(lt.client(-1), &events.Connected{})
		if state := lt.want(stepLinked); state.Shared == nil || *state.Shared != 1 {
			lt.Errorf("%+v", state)
		}
	})
}

func TestChoosingChatsInTheTerminal(t *testing.T) {
	inLinkTest(t, false, nil, func(lt *linkTest) {
		lt.closePage = nil
		mark := 0
		typeLine, _, over := lt.front(false, 80, 50)
		typeLine("15550102890")
		lt.want(stepPhone)
		lt.agree(lt.client(-1), myPhone)
		sendEvent(lt.client(-1), &events.Connected{})
		wantSaid(lt.T, lt.since(&mark), "Linked, number ending in 2890.", "type unlink", "Your chats are on their way.")
		lt.arrives()
		numbers := lt.chatNumbers()
		line := func(name string) string { return " " + itoa(numbers[name]) + "  Jan 15  " + name + "\n" }
		wantSaid(lt.T, lt.since(&mark), "Which chats can your agent read?", line("Frontend team"), "all for every chat, new ones too: ")
		typeLine("river")
		if said := lt.since(&mark); !strings.Contains(said, line("Riverside client")) || strings.Contains(said, "Frontend") {
			lt.Errorf("looking for a name: %q", said)
		}
		typeLine("nobody")
		wantSaid(lt.T, lt.since(&mark), `There is no chat with "nobody" in its name.`)
		typeLine(itoa(numbers["Riverside client"]) + ", " + itoa(numbers["Grandma"]) + " 99")
		wantSaid(lt.T, lt.since(&mark), "There is no chat with the number 99.", "Picked: ", "Riverside client", "Press Enter to share them")
		typeLine(itoa(numbers["Grandma"]))
		wantSaid(lt.T, lt.since(&mark), "Picked: Riverside client\nPress Enter to share it")
		typeLine("")
		lt.want(stepLinked)
		wantSaid(lt.T, lt.since(&mark), "Your agent can read 1 chat.")
		if storedMessage(lt.T, lt.store, "FAMILY") != "" || storedMessage(lt.T, lt.store, "CLIENT") == "" {
			lt.Error("the wrong chats are left")
		}
		lt.stop <- os.Interrupt
		over()
	})
}

// The phone number of somebody and the hidden id turn out to be one person after a tick.
func TestAPickSurvivesWhenTwoChatsBecomeOne(t *testing.T) {
	chat := func(name string, jids ...string) sharedChat { return sharedChat{JIDs: jids, Name: name} }
	lists := [][]sharedChat{
		{chat("A", "a"), chat("+1555", "pn"), chat("B", "b"), chat("Nora", "lid")},
		{chat("A", "a"), chat("Nora", "lid", "pn"), chat("B", "b")},
		{chat("Nora", "pn", "lid"), chat("A", "a"), chat("B", "b")},
	}
	var saved []string
	choose := &chooser{save: func(choice sharingChoice) (bool, error) { saved = choice.JIDs; return false, nil }}
	for i, list := range lists {
		choose.load = func() (sharingList, error) { return sharingList{shareAsking, list}, nil }
		if _, err := choose.refresh(); err != nil {
			t.Fatal(err)
		}
		for _, number := range []int{2, 4} { // the two that were Nora
			front := &linkFront{chats: choose.picks, picked: []int{number}}
			front.list()
			if i > 0 && (len(front.picked) != 1 || front.picked[0] != front.chats().Chats[2-i].ID && i == 2) {
				t.Errorf("list %d: %d became %v", i, number, front.picked)
			}
			if _, err := choose.share(false, []int{number}); err != nil || i > 0 && len(saved) != 2 {
				t.Errorf("list %d: %d shares %v, %v", i, number, saved, err)
			}
		}
	}
}

// Whoever closes the page can go on in the terminal.
func TestThePageForChoosingWasClosed(t *testing.T) {
	inLinkTest(t, true, nil, func(lt *linkTest) {
		mark := 0
		_, _, over := lt.front(true, 80, 50)
		lt.want(stepScan)
		leave := lt.lookAtIt()
		lt.agree(lt.client(-1), myPhone)
		sendEvent(lt.client(-1), &events.Connected{})
		lt.arrives()
		wantSaid(lt.T, lt.since(&mark), "Choose on the page which chats your agent can read. Press Enter to do it here instead.")
		leave()
		time.Sleep(62 * time.Second)
		wantSaid(lt.T, lt.since(&mark), "Which chats can your agent read?")
		lt.stop <- os.Interrupt
		over()
	})
}

func itoa(n int) string { b, _ := json.Marshal(n); return string(b) }

func TestThePageGetsTheListWithoutTheIDsOfWhatsApp(t *testing.T) {
	page := newLinkPage("127.0.0.1:4567", newLinkBoard(), nil, func() pickList {
		return pickList{Asking: true, Chats: []pick{{ID: 1, Name: "<b>Nora</b>", Last: 5, On: true, Messages: 2}}}
	})
	session := page.open(t)
	for _, known := range []bool{true, false} {
		r := httptest.NewRequest("GET", "http://"+page.address+"/chats", nil)
		if known {
			r.Header.Set("X-Link-Session", session)
		}
		w := httptest.NewRecorder()
		page.ServeHTTP(w, r)
		want := `{"asking":true,"all":false,"chats":[{"id":1,"name":"<b>Nora</b>","group":false,"last":5,"on":true,"messages":2}],"wishes":{}}` + "\n"
		if known && w.Body.String() != want || !known && w.Code != 403 {
			t.Errorf("signed in %v: %d %s", known, w.Code, w.Body)
		}
	}
}

// ---- the command ----

// storeForTheCommand has two chats with a message in each, saved before chats could be chosen.
func storeForTheCommand(t *testing.T) *MessageStore {
	t.Helper()
	linkedStore(t)
	store, err := NewMessageStore()
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { store.Close() })
	if _, err := apiToken(); err != nil {
		t.Fatal(err)
	}
	for _, chat := range []types.JID{clientChat, familyChat} {
		if err := store.StoreChat(chat.String(), "Chat "+chat.User[14:], sentAt); err != nil {
			t.Fatal(err)
		}
		if err := store.StoreMessage("M"+chat.User, chat.String(), chat.User, "x", sentAt, false, "", "", "", "", nil, nil, nil, 0); err != nil {
			t.Fatal(err)
		}
	}
	return store
}

func TestTheCommandWorksWithAndWithoutARunningBridge(t *testing.T) {
	for _, running := range []bool{true, false} {
		store := storeForTheCommand(t)
		t.Setenv("WHATSAPP_BRIDGE_PORT", "1") // nothing listens there
		if running {
			token, _ := os.ReadFile(apiTokenFile())
			server := httptest.NewServer(restHandler(newTestClient(t), store, string(token)))
			defer server.Close()
			t.Setenv("WHATSAPP_BRIDGE_PORT", server.URL[strings.LastIndex(server.URL, ":")+1:])
		} else {
			store.Close()
		}
		choose, end, err := openChooser()
		if err != nil {
			t.Fatal(running, err)
		}
		list := choose.picks()
		if list.Asking || len(list.Chats) != 2 || !list.Chats[0].On || choose.shared() != nil {
			t.Fatalf("running %v: %+v", running, list)
		}
		board, chosen := newLinkBoard(), 0
		board.step(stepChoose, nil)
		do := chooseOrders(board, choose, func() { chosen++ })
		for _, order := range []linkOrder{{do: "keep"}, {do: "unlink"}, {do: "share"}} {
			if do(context.Background(), order) == nil {
				t.Errorf("%+v is possible", order)
			}
		}
		if err := do(context.Background(), linkOrder{do: "share", ids: []int{1}}); err != nil {
			t.Fatal(err)
		}
		if state := board.now(); state.Step != stepChosen || state.Shared == nil || *state.Shared != 1 || chosen != 1 {
			t.Errorf("running %v, afterwards: %+v", running, state)
		}
		end()
		again, err := NewMessageStore()
		if err != nil {
			t.Fatal(err)
		}
		if n, _ := again.Count(); n != 1 || again.sharingMode() != shareChosen {
			t.Errorf("running %v: %d messages are left, %s", running, n, again.sharingMode())
		}
		again.Close()
	}
}

func TestTheCommandSaysWhatIsMissing(t *testing.T) {
	t.Setenv("WHATSAPP_BRIDGE_PORT", "1")
	t.Chdir(t.TempDir())
	if _, _, err := openChooser(); err == nil || !strings.Contains(err.Error(), "link your WhatsApp first") {
		t.Errorf("without a store: %v", err)
	}
	if _, err := os.Stat(storeDir()); !os.IsNotExist(err) {
		t.Error("asking makes a store")
	}
	store := storeForTheCommand(t)
	lock, err := os.OpenFile(filepath.Join(storeDir(), "bridge.lock"), os.O_CREATE|os.O_RDWR, 0o600)
	if err != nil {
		t.Fatal(err)
	}
	defer lock.Close()
	if lockedElsewhere(lock) {
		t.Fatal("the lock is taken")
	}
	if _, _, err := openChooser(); err == nil || !strings.Contains(err.Error(), "another port") {
		t.Errorf("with a bridge on another port: %v", err)
	}
	server := httptest.NewServer(restHandler(newTestClient(t), store, "another token"))
	defer server.Close()
	t.Setenv("WHATSAPP_BRIDGE_PORT", server.URL[strings.LastIndex(server.URL, ":")+1:])
	if _, _, err := openChooser(); err == nil || !strings.Contains(err.Error(), "another store folder") {
		t.Errorf("with the bridge of another store: %v", err)
	}
}

// Deleting what is stored needs a yes in the terminal.
func TestTheTerminalAsksBeforeItDeletes(t *testing.T) {
	store := storeForTheCommand(t)
	choose := &chooser{
		load: func() (sharingList, error) {
			mode, chats, err := store.chatsToShare(newTestClient(t).Store.LIDs)
			return sharingList{mode, chats}, err
		},
		save: func(choice sharingChoice) (bool, error) { return store.share(choice, noTwin) },
	}
	if _, err := choose.refresh(); err != nil {
		t.Fatal(err)
	}
	board := newLinkBoard()
	board.step(stepChoose, func(s *linkState) { s.Picks, s.CanKeep = 1, true })
	said := captureStdout(t, func() {
		defer func() { terminal = console{} }()
		terminal.start(false)
		front := &linkFront{board: board, do: chooseOrders(board, choose, func() {}), chats: choose.picks, welcomed: true}
		front.show(board.now())
		for _, line := range []string{"1", "", "no"} {
			front.typed(line)
		}
		if n, _ := store.Count(); n != 2 {
			t.Errorf("%d messages are left without a yes", n)
		}
		for _, line := range []string{"", "yes"} {
			front.typed(line)
		}
	})
	wantSaid(t, said, "*    1", "Your agent can read all of them now, and new ones.", "Picked: Chat 3\nPress Enter to share it",
		"This deletes 1 saved message in 1 other chat from this computer, and you can't undo it. If you add a chat again later, your phone only sends about its last 50 messages. Type yes to go on: ",
		"Nothing has changed.")
	if n, _ := store.Count(); n != 1 || board.now().Step != stepChosen {
		t.Errorf("%d messages are left, step %s", n, board.now().Step)
	}
	var help advice
	if err := chooseOrders(newLinkBoard(), choose, nil)(context.Background(), linkOrder{do: "share"}); err == nil || errors.As(err, &help) {
		t.Errorf("an order in another step: %v", err)
	}
}
