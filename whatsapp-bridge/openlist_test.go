package main

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"os/exec"
	"slices"
	"strings"
	"sync"
	"testing"
	"testing/synctest"
	"time"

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

func TestAnAgentOpensTheList(t *testing.T) {
	p := newOpenedPage(t, clientChat)
	code, said := postTo(t, p.opener, "/", `{"add":["familia"]}`)
	if code != http.StatusOK || said != `{"result":"open"}`+"\n" || p.opened() != 1 {
		t.Fatalf("%d %s, opened %d", code, said, p.opened())
	}
	// It hears the same whether there is such a chat or not, and never where the page is.
	if _, other := postTo(t, p.opener, "/", `{"add":["nobody", " ", "familia"]}`); other != said || p.opened() != 1 {
		t.Errorf("for a chat that does not exist: %s, opened %d", other, p.opened())
	}
	list := p.chats()
	if want := []askedFor{{"familia", []int{p.numbered(t, "Família")}}, {"nobody", []int{}}}; len(list.Asked) != 2 ||
		!slices.Equal(list.Asked[0].IDs, want[0].IDs) || list.Asked[1].Name != "nobody" || len(list.Asked[1].IDs) != 0 {
		t.Errorf("the page gets %+v, want %+v", list.Asked, want)
	}
	for _, chat := range list.Chats { // nothing is shared by asking for it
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
	if err := p.do(t.Context(), linkOrder{do: "share", ids: []int{p.numbered(t, "Família"), p.numbered(t, "Nora (bike shop)")}}); err != nil {
		t.Fatal(err)
	}
	if said := <-answered; said != `{"result":"chosen","shared":2,"added":true}`+"\n" {
		t.Errorf("after the choice: %s", said)
	}
	if countRows(t, p.store, "SELECT COUNT(*) FROM chats WHERE shared") != 2 {
		t.Error("the choice has no effect")
	}

	// The next call opens a new list, without what was asked for before.
	if _, said := postTo(t, p.opener, "/", `{}`); said != `{"result":"open"}`+"\n" || p.opened() != 2 || len(p.chats().Asked) != 0 {
		t.Errorf("again: %s, opened %d, %+v", said, p.opened(), p.chats().Asked)
	}
}

func TestTheOpenedListEnds(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		p := newOpenedPage(t, clientChat)
		ask := func(body string) (result string) {
			t.Helper()
			var answer openedList
			if code, said := postTo(t, p.opener, "/", body); code != http.StatusOK || json.Unmarshal([]byte(said), &answer) != nil {
				t.Fatalf("%d %s", code, said)
			}
			return answer.Result
		}
		began := time.Now()
		if result := ask(`{"wait":45}`); result != "open" || time.Since(began) != 45*time.Second {
			t.Errorf("%s after %v", result, time.Since(began))
		}
		// Nobody has the page open. Who asks again gets it back.
		if ask(`{}`); p.opened() != 2 {
			t.Errorf("opened %d times", p.opened())
		}
		if ask(`{}`); p.opened() != 2 {
			t.Error("opened again while the browser still loads it")
		}
		time.Sleep(pageLoads)
		looking, away := context.WithCancel(t.Context())
		var page sync.WaitGroup
		page.Go(func() {
			for looking.Err() == nil {
				p.board.wait(looking, p.board.now().Version, true)
			}
		})
		time.Sleep(10 * time.Minute)
		if result := ask(`{}`); result != "open" || p.opened() != 2 || p.ended() != 0 {
			t.Errorf("while somebody looks at it: %s, opened %d, ended %d", result, p.opened(), p.ended())
		}
		away()
		page.Wait()
		began = time.Now()
		if result := ask(`{"wait":300}`); result != "closed" || time.Since(began) > showPause+2*time.Second {
			t.Errorf("after closing it: %s after %v", result, time.Since(began))
		}
		if synctest.Wait(); p.ended() != 1 || !p.board.now().Over || countRows(t, p.store, "SELECT COUNT(*) FROM chats WHERE shared") != 1 {
			t.Errorf("ended %d, %+v", p.ended(), p.board.now())
		}

		// The store ends while the list is open and an agent waits.
		time.AfterFunc(time.Second, p.store.finish)
		if result := ask(`{"wait":45}`); result == "chosen" {
			t.Error(result)
		}
		if synctest.Wait(); p.ended() != 2 {
			t.Error("the page is left")
		}
		if err := p.do(t.Context(), linkOrder{do: "share", ids: []int{1}}); err == nil {
			t.Error("a choice was saved after the end")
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
	if !p.opener.list.over() {
		t.Error("the page is left")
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
	c := &chooser{load: func() (sharingList, error) {
		list := sharingList{Mode: shareChosen}
		for i, name := range []string{"Nora", "Nora (bike shop)", "Book club", "Book club", "+4915550110004", "Olá", "2026"} {
			list.Chats = append(list.Chats, sharedChat{JIDs: []string{"4915550110" + string(rune('0'+i)) + "@s.whatsapp.net"}, Name: name})
		}
		list.Chats[2].JIDs = []string{"1203630001@g.us"}
		return list, nil
	}}
	if _, err := c.refresh(); err != nil {
		t.Fatal(err)
	}
	for name, want := range map[string][]int{
		"nora": {1}, "bike": {2}, "book club": {3, 4}, "ola": {6}, "nobody": {}, "2026": {7},
		"+49 1555 0110-004": {5}, "0155 5011 0004": {5}, "+49 1555 01101": {2}, "1203630001@g.us": {3}, "o": {1, 2, 3, 4, 6},
	} {
		c.mu.Lock()
		got := c.meant(name)
		c.mu.Unlock()
		if !slices.Equal(got, want) {
			t.Errorf("%q: %v, want %v", name, got, want)
		}
	}
	before := c.suggest(nil)
	if after := c.suggest([]string{"", "a\nb" + strings.Repeat("c", 100)}); after != before+1 || c.picks().Asked[0].Name != "ab"+strings.Repeat("c", askedLength-2) {
		t.Errorf("%d, %+v", after, c.picks().Asked)
	}
	for i := range 100 {
		c.suggest([]string{strings.Repeat("x", i%50+1)})
	}
	if n := len(c.picks().Asked); n != askedAtOnce {
		t.Errorf("%d are noted", n)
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
