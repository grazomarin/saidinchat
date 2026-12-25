package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os/exec"
	"reflect"
	"strings"
	"sync"
	"testing"
	"testing/synctest"
	"time"

	"go.mau.fi/whatsmeow"
	"go.mau.fi/whatsmeow/types"
)

// openedPage is a list that an agent has opened, without a server and a browser.
type openedPage struct {
	opener *listOpener
	store  *MessageStore

	mu        sync.Mutex
	addresses []string // that the browser got
	closed    int
	board     *linkBoard
	do        func(context.Context, linkOrder) error
	chats     func() pickList
}

func (p *openedPage) opened() int {
	p.mu.Lock()
	defer p.mu.Unlock()
	return len(p.addresses)
}

func (p *openedPage) ended() int {
	p.mu.Lock()
	defer p.mu.Unlock()
	return p.closed
}

func newOpenedPage(t *testing.T, chats ...types.JID) *openedPage {
	t.Helper()
	store, client := newTestStore(t), newTestClient(t)
	for _, chat := range []types.JID{clientChat, familyChat, teamChat} {
		receive(t, client, store, "M"+chat.User, chat, text("x"))
	}
	for name, chat := range map[string]types.JID{"Nora (bike shop)": clientChat, "Família": familyChat, "Book club": teamChat} {
		if err := store.StoreChat(chat.String(), name, sentAt); err != nil {
			t.Fatal(err)
		}
	}
	if len(chats) > 0 {
		share(t, store, chats...)
	}
	p := &openedPage{store: store, opener: newListOpener(client, store)}
	p.opener.browse = func(address string) error {
		p.mu.Lock()
		defer p.mu.Unlock()
		p.addresses = append(p.addresses, address)
		return nil
	}
	p.opener.serve = func(board *linkBoard, do func(context.Context, linkOrder) error, chats func() pickList) (func() string, func(), error) {
		p.mu.Lock()
		defer p.mu.Unlock()
		p.board, p.do, p.chats = board, do, chats
		return func() string { return "http://page/#secret" }, func() {
			p.mu.Lock()
			defer p.mu.Unlock()
			p.closed++
		}, nil
	}
	return p
}

// numbered finds a chat as the page does.
func (p *openedPage) numbered(t *testing.T, name string) int {
	t.Helper()
	for _, chat := range p.chats().Chats {
		if chat.Name == name {
			return chat.ID
		}
	}
	t.Fatalf("no chat %q in %+v", name, p.chats())
	return 0
}

// numberedOnce opens the list to see the number of a chat.
func (p *openedPage) numberedOnce(t *testing.T, name string) int {
	t.Helper()
	p.ask(t, `{}`)
	return p.numbered(t, name)
}

func TestAnAgentOpensTheList(t *testing.T) {
	p := newOpenedPage(t, clientChat)
	code, said := postTo(t, p.opener, "/", `{"add":["familia"]}`)
	if code != http.StatusOK || said != `{"result":"open"}`+"\n" || p.opened() != 1 {
		t.Fatalf("%d %s, opened %d", code, said, p.opened())
	}
	familia, nora := p.numbered(t, "Família"), p.numbered(t, "Nora (bike shop)")
	if wishes := p.chats().Wishes; !reflect.DeepEqual(wishes, wished{Sure: []int{familia}}) {
		t.Errorf("the page gets %+v", wishes)
	}
	// Whoever looks at the list gets no more than what was in it, whatever is asked for later. The
	// agent hears the same whether there is such a chat or not, and never where the page is.
	for add, want := range map[string]string{`"FAMILIA"`: `{"result":"open"}`, `"book"`: `{"result":"open","unmarked":true}`, `"nobody"`: `{"result":"open","unmarked":true}`} {
		version := p.board.now().Version
		if _, said := postTo(t, p.opener, "/", `{"add":[`+add+`]}`); said != want+"\n" || p.opened() != 1 {
			t.Errorf("then %s: %s, opened %d", add, said, p.opened())
		}
		if wishes := p.chats().Wishes; !reflect.DeepEqual(wishes, wished{Sure: []int{familia}}) || p.board.now().Version != version {
			t.Errorf("then %s: the page gets %+v", add, wishes)
		}
	}
	for _, chat := range p.chats().Chats { // nothing is shared by asking for it
		if chat.On != (chat.Name == "Nora (bike shop)") {
			t.Errorf("%+v", chat)
		}
	}
	if countRows(t, p.store, "SELECT COUNT(*) FROM chats WHERE shared") != 1 || !p.board.now().CanKeep {
		t.Error("the choice has changed, or cannot stay")
	}

	answered := make(chan string)
	go func() {
		_, said := postTo(t, p.opener, "/", `{"wait":60}`)
		answered <- said
	}()
	fetched := make(chan struct{})
	p.opener.fetch = func(*whatsmeow.Client, *MessageStore) { close(fetched) }
	if err := p.do(t.Context(), linkOrder{do: "share", ids: []int{familia, nora}}); err != nil {
		t.Fatal(err)
	}
	if said := <-answered; said != `{"result":"chosen","shared":2,"added":true}`+"\n" {
		t.Errorf("after the choice: %s", said)
	}
	if countRows(t, p.store, "SELECT COUNT(*) FROM chats WHERE shared") != 2 {
		t.Error("the choice has no effect")
	}
	select {
	case <-fetched:
	case <-time.After(5 * time.Second):
		t.Error("nobody asks the phone for the messages")
	}

	// The next call opens a new list, without what was asked for before.
	if _, said := postTo(t, p.opener, "/", `{}`); said != `{"result":"open"}`+"\n" || p.opened() != 2 || !reflect.DeepEqual(p.chats().Wishes, wished{}) {
		t.Errorf("again: %s, opened %d, %+v", said, p.opened(), p.chats().Wishes)
	}
}

// The page of an agent can be the first to ask, and somebody can choose elsewhere meanwhile.
func TestTheOpenedListFollowsAnotherChoice(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		p := newOpenedPage(t)
		if err := p.store.noteSharing(shareAsking); err != nil {
			t.Fatal(err)
		}
		postTo(t, p.opener, "/", `{"add":["nora"]}`)
		if list := p.chats(); !list.Asking || len(list.Wishes.Sure) != 1 || p.board.now().CanKeep {
			t.Errorf("before the first choice: %+v, %+v", list, p.board.now())
		}
		picks := p.board.now().Picks
		share(t, p.store, teamChat)
		time.Sleep(4 * time.Second)
		state, list := p.board.now(), p.chats()
		if list.Asking || state.Picks == picks || !state.CanKeep {
			t.Errorf("after a choice elsewhere: %+v, %+v", list, state)
		}
		for _, chat := range list.Chats {
			if chat.On != (chat.Name == "Book club") {
				t.Errorf("%+v", chat)
			}
		}
		if err := p.do(t.Context(), linkOrder{do: "keep"}); err != nil {
			t.Error(err)
		}
		time.Sleep(4 * time.Second)
	})
}

// look has a page ask for the state until the function it returns is called.
func (p *openedPage) look(t *testing.T) (away func()) {
	looking, stop := context.WithCancel(t.Context())
	var page sync.WaitGroup
	board := p.board
	page.Go(func() {
		for looking.Err() == nil {
			board.wait(looking, board.now().Version, true)
		}
	})
	return func() {
		stop()
		page.Wait()
	}
}

func (p *openedPage) ask(t *testing.T, body string) string {
	t.Helper()
	var answer openedList
	if code, said := postTo(t, p.opener, "/", body); code != http.StatusOK || json.Unmarshal([]byte(said), &answer) != nil {
		t.Fatalf("%d %s", code, said)
	}
	return answer.Result
}

func TestTheOpenedListEnds(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		p := newOpenedPage(t, clientChat)
		began := time.Now()
		if result := p.ask(t, `{"wait":45}`); result != "open" || time.Since(began) != 45*time.Second {
			t.Errorf("%s after %v", result, time.Since(began))
		}
		away := p.look(t) // the browser took that long
		time.Sleep(10 * time.Minute)
		if result := p.ask(t, `{}`); result != "open" || p.opened() != 1 || p.ended() != 0 {
			t.Errorf("while somebody looks at it: %s, opened %d, ended %d", result, p.opened(), p.ended())
		}
		away()
		time.Sleep(pageIsGone - 3*time.Second) // it is loaded again
		away = p.look(t)
		time.Sleep(time.Minute)
		if p.ended() != 0 {
			t.Error("the page cannot be loaded again")
		}

		// The agent hears soon that somebody has closed it.
		time.AfterFunc(5*time.Second, away)
		began = time.Now()
		if result := p.ask(t, `{"wait":45}`); result != "closed" || time.Since(began) > 5*time.Second+pageIsGone+2*time.Second {
			t.Errorf("after closing it: %s after %v", result, time.Since(began))
		}
		if synctest.Wait(); p.ended() != 1 || !p.board.now().Over || countRows(t, p.store, "SELECT COUNT(*) FROM chats WHERE shared") != 1 {
			t.Errorf("ended %d, %+v", p.ended(), p.board.now())
		}

		// Nobody ever loads it.
		began = time.Now()
		if result := p.ask(t, `{"wait":1000}`); result != "closed" || time.Since(began) > showPause+2*time.Second {
			t.Errorf("never loaded: %s after %v", result, time.Since(began))
		}

		// It stays open for two hours at most.
		p.ask(t, `{}`)
		away = p.look(t)
		time.Sleep(showLimit - time.Minute)
		if p.ended() != 2 {
			t.Error("it has ended too early")
		}
		time.Sleep(2 * time.Minute)
		if p.ended() != 3 {
			t.Error("it stays open for ever")
		}
		away()

		// An agent waits for five minutes at most, and not at all once its client has gone.
		p.ask(t, `{}`)
		away = p.look(t)
		began = time.Now()
		if result := p.ask(t, `{"wait":100000}`); result != "open" || time.Since(began) != 5*time.Minute {
			t.Errorf("%s after %v", result, time.Since(began))
		}
		gone, cancel := context.WithTimeout(t.Context(), time.Second)
		defer cancel()
		began = time.Now()
		p.opener.ServeHTTP(httptest.NewRecorder(), httptest.NewRequestWithContext(gone, http.MethodPost, "/", strings.NewReader(`{"wait":45}`)))
		if time.Since(began) != time.Second {
			t.Errorf("waits %v for a client that has gone", time.Since(began))
		}

		// The store ends while the list is open and an agent waits.
		time.AfterFunc(time.Second, p.store.finish)
		if code, said := postTo(t, p.opener, "/", `{"wait":45}`); code != http.StatusServiceUnavailable || !strings.Contains(said, "being stopped") {
			t.Errorf("%d %s", code, said)
		}
		away()
		if synctest.Wait(); p.ended() != 4 {
			t.Error("the page is left")
		}
		if err := p.do(t.Context(), linkOrder{do: "share", ids: []int{1}}); err == nil {
			t.Error("a choice was saved after the end")
		}
	})
}

// Whoever closes the list again and again has answered.
func TestAnAgentCannotNag(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		p := newOpenedPage(t, clientChat)
		nora := p.numberedOnce(t, "Nora (bike shop)")
		vainly := func() string {
			result := p.ask(t, `{"add":["familia"]}`)
			if result == "open" {
				away := p.look(t)
				time.Sleep(2 * time.Second)
				away()
				time.Sleep(pageIsGone + 2*time.Second)
			}
			return result
		}
		// To keep the choice as it was is no more than to close it.
		if err := p.do(t.Context(), linkOrder{do: "keep"}); err != nil {
			t.Fatal(err)
		}
		time.Sleep(4 * time.Second)
		for i, want := range []string{"open", "open", "enough", "enough"} {
			if got := vainly(); got != want {
				t.Errorf("%d: %s, want %s", i, got, want)
			}
		}
		time.Sleep(vainFor)
		if got := vainly(); got != "open" {
			t.Errorf("later: %s", got)
		}
		vainly()
		p.ask(t, `{}`)
		if err := p.do(t.Context(), linkOrder{do: "share", ids: []int{nora}}); err != nil {
			t.Fatal(err)
		}
		time.Sleep(4 * time.Second)
		if got := vainly(); got != "open" {
			t.Errorf("after a choice: %s", got)
		}
	})
}

func TestWithoutABrowser(t *testing.T) {
	p := newOpenedPage(t, clientChat)
	for _, fails := range []error{errNoBrowser, errors.New("exit status 4")} {
		p.opener.browse = func(string) error { return fails }
		if code, said := postTo(t, p.opener, "/", `{"wait":60}`); code != http.StatusOK || said != `{"result":"no browser"}`+"\n" {
			t.Errorf("%v: %d %s", fails, code, said)
		}
	}
	if p.opener.list != nil || p.ended() != 2 {
		t.Error("the page is left")
	}
	if code, said := postTo(t, p.opener, "/", `{"add":["`+strings.Repeat(`x","`, askedAtOnce)+`x"]}`); code != http.StatusBadRequest || !strings.Contains(said, "20 chats at most") {
		t.Errorf("too many: %d %s", code, said)
	}

	t.Setenv("WHATSAPP_LINK", "terminal")
	t.Setenv("INVOCATION_ID", "")
	api := restHandler(p.opener.client, p.store, testToken)
	if code, said := postTo(t, api, "/api/sharing/page", `{}`); code != http.StatusOK || !strings.Contains(said, "no browser") {
		t.Errorf("over the API: %d %s", code, said)
	}
	if code, _ := postTo(t, api, "/api/sharing/page", `x`); code != http.StatusBadRequest {
		t.Errorf("a broken request: %d", code)
	}
	empty := newListOpener(p.opener.client, newTestStore(t))
	if code, said := postTo(t, empty, "/", `{}`); code != http.StatusInternalServerError || !strings.Contains(said, "no chats yet") {
		t.Errorf("without chats: %d %s", code, said)
	}
}

func TestWhichChatsAnAgentMeans(t *testing.T) {
	const hidden = "300000000000008@lid"
	twin := func(_ context.Context, jid types.JID) (types.JID, error) {
		if jid.User == "14155550001" {
			return types.NewJID("300000000000008", types.HiddenUserServer), nil
		}
		return types.EmptyJID, nil
	}
	c := &chooser{load: func() (sharingList, error) {
		list := sharingList{Mode: shareChosen}
		for i, name := range []string{"Nora ❤", "Nora", "Book club", "Book club", "+4915550110004", "Olá", "2026", "Mia", "Nora (bike shop)"} {
			list.Chats = append(list.Chats, sharedChat{JIDs: []string{fmt.Sprintf("4915550110%03d@s.whatsapp.net", i)}, Name: name, Shared: name == "Olá"})
		}
		list.Chats[2].JIDs = []string{"1203630001@g.us"}
		list.Chats[4].JIDs = []string{"4915550110004@s.whatsapp.net"}
		list.Chats[7].JIDs = []string{hidden}
		return list, nil
	}}
	if _, err := c.refresh(); err != nil {
		t.Fatal(err)
	}
	for name, want := range map[string]wished{
		"Mia":               {Sure: []int{8}},
		"2026":              {Sure: []int{7}},
		"ola":               {}, // is shared
		"nora ❤":            {Sure: []int{1}},
		"nora":              {Fitting: []int{2, 1, 9}, Unclear: 1}, // somebody else may have taken the name
		"book club":         {Fitting: []int{3, 4}, Unclear: 1},
		"nobody":            {Missing: 1},
		"\u0301":            {},
		"+49 1555 0110-004": {Sure: []int{5}}, "0155 5011 0004": {Sure: []int{5}}, "0049 1555 0110001": {Sure: []int{2}},
		"1203630001@g.us": {Sure: []int{3}}, "+1 (415) 555-0001": {Sure: []int{8}}, hidden: {Sure: []int{8}},
	} {
		c.wishes = wished{}
		c.wish(askedNames([]string{name}), twin)
		if got := c.picks().Wishes; !reflect.DeepEqual(got, want) {
			t.Errorf("%q: %+v, want %+v", name, got, want)
		}
	}
	c.wishes = wished{}
	c.wish(askedNames([]string{"mia", "MIA", hidden, "nora", "nora ❤", "nobody", "no one"}), twin)
	if got, want := c.picks().Wishes, (wished{Sure: []int{8, 1}, Fitting: []int{2, 1, 9}, Unclear: 1, Missing: 2}); !reflect.DeepEqual(got, want) {
		t.Errorf("%+v, want %+v", got, want)
	}
	c.wishes, c.list.Mode = wished{}, shareAll
	c.wish([]string{"mia", "nobody"}, twin)
	if got := c.picks().Wishes; !reflect.DeepEqual(got, wished{}) {
		t.Errorf("although all are shared: %+v", got)
	}
}

func TestWhichBrowserOpensForAnAgent(t *testing.T) {
	const systemd = "systemd-run --user --quiet --collect --wait --property=KillMode=process --description=Open the list of chats xdg-open"
	screen := "HOME=/home/x\nWAYLAND_DISPLAY=wayland-0\n"
	for _, c := range []struct {
		name, goos       string
		env              map[string]string
		onTerminal       bool
		settings, missed string
		want             string
	}{
		{name: "in a terminal", goos: "linux", env: map[string]string{"DISPLAY": ":0", "INVOCATION_ID": "x"}, onTerminal: true, settings: screen, want: "xdg-open"},
		{name: "started in the background by hand", goos: "linux", env: map[string]string{"DISPLAY": ":0"}, want: "xdg-open"},
		{name: "before the screen", goos: "linux", env: map[string]string{"INVOCATION_ID": "x"}, settings: screen, want: systemd},
		{name: "after the screen", goos: "linux", env: map[string]string{"INVOCATION_ID": "x", "DISPLAY": ":0"}, settings: "DISPLAY=:0\n", want: systemd},
		{name: "a tmux from before the screen", goos: "linux", onTerminal: true, settings: screen, want: systemd},
		{name: "over SSH", goos: "linux", env: map[string]string{"SSH_CONNECTION": "x"}, onTerminal: true, settings: screen},
		{name: "a server", goos: "linux", env: map[string]string{"INVOCATION_ID": "x"}, settings: "HOME=/home/x\nDISPLAY=\n"},
		{name: "nobody is logged in any more", goos: "linux", env: map[string]string{"INVOCATION_ID": "x", "DISPLAY": ":0"}},
		{name: "no systemd-run", goos: "linux", env: map[string]string{"INVOCATION_ID": "x"}, settings: screen, missed: "systemd-run"},
		{name: "no xdg-open", goos: "linux", env: map[string]string{"INVOCATION_ID": "x"}, settings: screen, missed: "xdg-open"},
		{name: "asked for the terminal", goos: "linux", env: map[string]string{"INVOCATION_ID": "x", "WHATSAPP_LINK": "terminal"}, settings: screen},
		{name: "macOS", goos: "darwin", want: "open"},
		{name: "Windows", goos: "windows", want: "rundll32 url.dll,FileProtocolHandler"},
	} {
		find := func(program string) (string, error) {
			if program == c.missed {
				return "", exec.ErrNotFound
			}
			return "/bin/" + program, nil
		}
		got := browserForAgent(c.goos, func(name string) string { return c.env[name] }, find, c.onTerminal, func() string { return c.settings })
		if strings.Join(got, " ") != c.want {
			t.Errorf("%s: %q", c.name, got)
		}
	}
}
