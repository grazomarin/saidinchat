package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"os"
	"os/exec"
	"regexp"
	"runtime"
	"slices"
	"strings"
	"sync"
	"time"

	"go.mau.fi/whatsmeow"
	"go.mau.fi/whatsmeow/types"
)

// listOpener opens the list of chats in the browser when an agent asks for it. Only the person at
// the page can change anything: the agent does not get the address, and does not hear which of the
// chats it asks for exist.
type listOpener struct {
	client *whatsmeow.Client
	store  *MessageStore
	browse func(address string) error
	serve  func(*linkBoard, func(context.Context, linkOrder) error, func() pickList) (func() string, func(), error)

	mu   sync.Mutex
	list *openList // one at a time, however many agents ask
}

type openList struct {
	choose     *chooser
	board      *linkBoard
	newAddress func() string
	end        context.CancelFunc
	opened     time.Time

	ended  chan struct{}
	chosen bool // may be read once it has ended
}

// openedList is the answer for the MCP server.
type openedList struct {
	Result string `json:"result"`           // "chosen", "closed", "open" or "no browser"
	Shared *int   `json:"shared,omitempty"` // how many chats the agent gets now, nil for all
	Added  bool   `json:"added,omitempty"`
}

var (
	errNoBrowser = errors.New("there is no browser")
	errNoChats   = errors.New("There are no chats yet. They come from the phone after linking")
)

// The browser may need some time for a new page, and one that is loaded again is gone for a moment.
const (
	pageLoads  = 20 * time.Second
	pageIsGone = 5 * time.Second
)

func newListOpener(client *whatsmeow.Client, store *MessageStore) *listOpener {
	return &listOpener{client: client, store: store, browse: browseForAgent, serve: servePage}
}

// ServeHTTP opens the list and waits a while for the choice, so that the agent can go on by itself.
func (o *listOpener) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		http.Error(w, "Method not allowed", http.StatusMethodNotAllowed)
		return
	}
	var asked struct {
		Add  []string `json:"add"`
		Wait int      `json:"wait"` // in seconds
	}
	if err := json.NewDecoder(r.Body).Decode(&asked); err != nil {
		http.Error(w, "Invalid request format", http.StatusBadRequest)
		return
	}
	list, err := o.open(asked.Add)
	switch {
	case errors.Is(err, errNoBrowser):
		answerJSON(w, http.StatusOK, openedList{Result: "no browser"})
		return
	case err != nil:
		http.Error(w, err.Error(), http.StatusInternalServerError)
		return
	}
	late := time.NewTimer(time.Duration(min(max(asked.Wait, 0), 300)) * time.Second)
	defer late.Stop()
	answer := openedList{Result: "open"}
	select {
	case <-list.ended:
		if answer.Result = "closed"; list.chosen {
			state := list.board.now()
			answer = openedList{"chosen", state.Shared, state.Added}
		}
	case <-late.C:
	case <-o.store.life.Done():
	case <-r.Context().Done():
	}
	answerJSON(w, http.StatusOK, answer)
}

func (o *listOpener) open(names []string) (*openList, error) {
	o.mu.Lock()
	defer o.mu.Unlock()
	if o.list == nil || o.list.over() {
		list, err := o.start()
		if err != nil {
			return nil, err
		}
		o.list = list
	}
	list := o.list
	version := list.choose.suggest(names)
	list.board.change(func(s *linkState) {
		if s.Step == stepChoose {
			s.Picks = version
		}
	})
	if !list.opened.IsZero() && (list.board.unasked() < pageIsGone || time.Since(list.opened) < pageLoads) {
		return list, nil
	}
	if err := o.browse(list.newAddress()); err != nil {
		if !errors.Is(err, errNoBrowser) {
			o.client.Log.Warnf("Failed to open the browser: %v", err)
		}
		list.end()
		<-list.ended
		return nil, errNoBrowser
	}
	list.opened = time.Now()
	list.board.expectPage()
	fmt.Println("An agent has opened the list of your chats in the browser")
	return list, nil
}

func (l *openList) over() bool {
	select {
	case <-l.ended:
		return true
	default:
		return false
	}
}

func (o *listOpener) start() (*openList, error) {
	list := &openList{board: newLinkBoard(), ended: make(chan struct{})}
	list.choose = &chooser{
		load: func() (sharingList, error) {
			mode, chats, err := o.store.chatsToShare(o.client.Store.LIDs)
			return sharingList{mode, chats}, err
		},
		save: func(choice sharingChoice) (left bool, err error) {
			if !o.store.begin() {
				return false, errors.New("the bridge is ending")
			}
			defer o.store.done()
			if left, err = o.store.share(choice, o.client.Store.GetAltJID); err == nil {
				go catchUpNow(o.client, o.store)
			}
			return left, err
		},
	}
	version, err := list.choose.refresh()
	if err == nil && version == 0 {
		err = errNoChats
	}
	if err != nil {
		return nil, err
	}
	list.board.step(stepChoose, func(s *linkState) { s.Picks, s.CanKeep = version, !list.choose.picks().Asking })
	chosen := make(chan struct{})
	newAddress, closePage, err := o.serve(list.board, chooseOrders(list.board, list.choose, sync.OnceFunc(func() { close(chosen) })), list.choose.picks)
	if err != nil {
		return nil, err
	}
	list.newAddress = newAddress
	var life context.Context
	life, list.end = context.WithCancel(o.store.life)
	go list.run(life, chosen, closePage)
	return list, nil
}

// run ends the page once somebody has chosen, has closed it, or has forgotten it.
func (l *openList) run(life context.Context, chosen <-chan struct{}, closePage func()) {
	defer l.end()
	defer closePage()
	over, began := make(chan struct{}), time.Now()
	defer close(over)
	go keepFresh(l.board, l.choose, over)
	tick := time.NewTicker(time.Second)
	defer tick.Stop()
	for {
		select {
		case <-chosen:
			l.chosen = true
			close(l.ended)
			for start := time.Now(); !l.board.upToDate() && l.board.unasked() < pollTime && time.Since(start) < 3*time.Second; {
				time.Sleep(20 * time.Millisecond)
			}
			return
		case <-tick.C:
			if l.board.unasked() < showPause && time.Since(began) < showLimit {
				continue
			}
		case <-life.Done():
		}
		l.board.change(func(s *linkState) { s.Over = true })
		close(l.ended)
		return
	}
}

// ---- what the agent asks for ----

// askedFor is a chat that the agent would like to get, in its own words, and those that it may mean.
type askedFor struct {
	Name string `json:"name"`
	IDs  []int  `json:"ids"`
}

const (
	askedAtOnce = 20
	askedLength = 60
)

// suggest notes chats for the page to show first. It returns the version of the list.
func (c *chooser) suggest(names []string) int {
	c.mu.Lock()
	defer c.mu.Unlock()
	for _, name := range names {
		name = strings.TrimSpace(printable(readable(name)))
		if short := []rune(name); len(short) > askedLength {
			name = string(short[:askedLength])
		}
		if name != "" && len(c.asked) < askedAtOnce && !slices.Contains(c.asked, name) {
			c.asked = append(c.asked, name)
			c.version++
		}
	}
	return c.version
}

// meant returns the numbers of the chats that a name may stand for. The lock has to be held.
func (c *chooser) meant(name string) []int {
	same, similar := []int{}, []int{}
	number := digitsOf(name)
	for _, chat := range c.list.Chats {
		id := c.numbers[chat.JIDs[0]]
		if folded(chat.Name) == folded(name) || slices.ContainsFunc(chat.JIDs, func(jid string) bool {
			user, server, _ := strings.Cut(jid, "@")
			return jid == name || server == types.DefaultUserServer && user == number && likeAPhone.MatchString(name)
		}) {
			same = append(same, id)
		} else if finds(name, chat.Name) {
			similar = append(similar, id)
		}
	}
	if len(same) > 0 {
		return same
	}
	return similar
}

// ---- the browser ----

func browseForAgent(address string) error {
	command := browserForAgent(runtime.GOOS, os.Getenv, exec.LookPath, isTerminal(os.Stdout), func() string {
		settings, _ := exec.Command("systemctl", "--user", "show-environment").Output()
		return string(settings)
	})
	if command == nil {
		return errNoBrowser
	}
	return openBrowser(command, address)
}

var aScreen = regexp.MustCompile(`(?m)^(WAYLAND_)?DISPLAY=.`)

// browserForAgent is browserCommand for a bridge that may run in the background. On Linux, systemd
// often starts it before there is a screen, and would end a browser of the bridge's together with
// the bridge. So systemd has to start the browser, too, and it knows the screen by then.
func browserForAgent(goos string, getenv func(string) string, find func(string) (string, error), onTerminal bool, settings func() string) []string {
	if goos != "linux" || onTerminal || getenv("INVOCATION_ID") == "" {
		return browserCommand(goos, getenv, find, true)
	}
	screen := ""
	if aScreen.MatchString(settings()) {
		screen = "known to systemd"
	}
	command := browserCommand(goos, func(name string) string {
		if name == "DISPLAY" || name == "WAYLAND_DISPLAY" {
			return screen
		}
		return getenv(name)
	}, find, true)
	if command == nil {
		return nil
	}
	if _, err := find("systemd-run"); err != nil {
		return nil
	}
	return append([]string{"systemd-run", "--user", "--quiet", "--collect", "--wait", "--property=KillMode=process", "--description=Open the list of chats"}, command...)
}
