package main

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"os"
	"os/exec"
	"regexp"
	"runtime"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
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
	fetch  func(*whatsmeow.Client, *MessageStore) // the last messages of chats that were added

	mu     sync.Mutex
	list   *openList   // one at a time, however many agents ask
	vainly []time.Time // when lists were opened that somebody closed without sharing anything
}

type openList struct {
	choose *chooser
	board  *linkBoard
	asked  []string // for by the agent that opened it, see askedNames
	opened time.Time
	end    context.CancelFunc
	ended  chan struct{}

	chosen         bool        // may be read once it has ended
	saving, shared atomic.Bool // what was there before can also be chosen, and then nothing is shared
}

// openedList is the answer for the MCP server.
type openedList struct {
	Result   string `json:"result"`             // "chosen", "closed", "open", "no browser" or "enough"
	Shared   *int   `json:"shared,omitempty"`   // how many chats the agent gets now, nil for all
	Added    bool   `json:"added,omitempty"`    // see linkState
	Unmarked bool   `json:"unmarked,omitempty"` // the list was open already, and does not show what is asked for now
}

var (
	errNoBrowser = errors.New("there is no browser")
	errNoChats   = errors.New("There are no chats yet. They come from the phone after linking")
	errEnough    = errors.New("the list was closed too often")
)

const (
	pageIsGone  = 8 * time.Second // a page that is loaded again does not ask for a moment
	vainAtMost  = 3
	vainFor     = 10 * time.Minute
	askedAtOnce = 20
)

func newListOpener(client *whatsmeow.Client, store *MessageStore) *listOpener {
	return &listOpener{client: client, store: store, browse: browseForAgent, serve: servePage, fetch: catchUpNow}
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
	if len(asked.Add) > askedAtOnce {
		http.Error(w, "Ask for 20 chats at most", http.StatusBadRequest)
		return
	}
	names := askedNames(asked.Add)
	list, err := o.open(names)
	switch {
	case errors.Is(err, errNoBrowser):
		answerJSON(w, http.StatusOK, openedList{Result: "no browser"})
		return
	case errors.Is(err, errEnough):
		answerJSON(w, http.StatusOK, openedList{Result: "enough"})
		return
	case err != nil:
		http.Error(w, err.Error(), http.StatusInternalServerError)
		return
	}
	late := time.NewTimer(time.Duration(min(max(asked.Wait, 0), 300)) * time.Second)
	defer late.Stop()
	select {
	case <-list.ended:
	case <-late.C:
	case <-o.store.life.Done():
	case <-r.Context().Done():
	}
	answer := openedList{Result: "open", Unmarked: slices.ContainsFunc(names, func(name string) bool { return !slices.Contains(list.asked, name) })}
	switch over := list.over(); {
	case over && list.chosen:
		state := list.board.now()
		answer = openedList{Result: "chosen", Shared: state.Shared, Added: state.Added}
	case o.store.life.Err() != nil:
		http.Error(w, "The bridge is being stopped", http.StatusServiceUnavailable)
		return
	case over:
		answer = openedList{Result: "closed"}
	}
	answerJSON(w, http.StatusOK, answer)
}

// open returns the list that is open, or opens one. What an agent asks for has to be in it from
// the start: somebody who is about to confirm must not get more than they have seen.
func (o *listOpener) open(names []string) (*openList, error) {
	o.mu.Lock()
	defer o.mu.Unlock()
	if o.list != nil {
		if !o.list.over() {
			return o.list, nil
		}
		if o.list.shared.Load() {
			o.vainly = nil
		} else {
			o.vainly = append(o.vainly, o.list.opened)
		}
		o.list = nil
	}
	o.vainly = slices.DeleteFunc(o.vainly, func(opened time.Time) bool { return time.Since(opened) > vainFor })
	if len(o.vainly) >= vainAtMost {
		return nil, errEnough
	}
	list, newAddress, err := o.start(names)
	if err != nil {
		return nil, err
	}
	if err := o.browse(newAddress()); err != nil {
		if !errors.Is(err, errNoBrowser) {
			o.client.Log.Warnf("Failed to open the browser: %v", err)
		}
		list.end()
		<-list.ended
		return nil, errNoBrowser
	}
	o.list = list
	say("An agent has opened the list of your chats in the browser\n")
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

func (o *listOpener) start(names []string) (list *openList, newAddress func() string, err error) {
	list = &openList{board: newLinkBoard(), asked: names, opened: time.Now(), ended: make(chan struct{})}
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
			list.saving.Store(true)
			defer list.saving.Store(false)
			if left, err = o.store.share(choice, o.client.Store.GetAltJID); err == nil {
				list.shared.Store(true)
				go o.fetch(o.client, o.store)
			}
			return left, err
		},
	}
	version, err := list.choose.refresh()
	if err == nil && version == 0 {
		err = errNoChats
	}
	if err != nil {
		return nil, nil, err
	}
	list.choose.wish(names, o.client.Store.GetAltJID)
	list.board.step(stepChoose, func(s *linkState) { s.Picks, s.CanKeep = version, !list.choose.asking() })
	chosen := make(chan struct{})
	newAddress, closePage, err := o.serve(list.board, chooseOrders(list.board, list.choose, sync.OnceFunc(func() { close(chosen) })), list.choose.picks)
	if err != nil {
		return nil, nil, err
	}
	var life context.Context
	life, list.end = context.WithCancel(o.store.life)
	go list.run(life, chosen, closePage)
	return list, newAddress, nil
}

// run ends the page once somebody has chosen, has closed it, or has forgotten it.
func (l *openList) run(life context.Context, chosen <-chan struct{}, closePage func()) {
	defer l.end()
	defer closePage()
	over, began, loaded := make(chan struct{}), time.Now(), false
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
			away, patience := l.board.unasked(), showPause // the browser may have to start first
			if loaded = loaded || away == 0; loaded {
				patience = pageIsGone
			}
			if l.saving.Load() || away < patience && time.Since(began) < showLimit {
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

// wished is what an agent asks for, as the page gets it: chats from the list, and never the
// agent's own words. Somebody else may have put them into its mouth.
type wished struct {
	Sure    []int `json:"sure,omitempty"`    // each is the only chat that can be meant
	Fitting []int `json:"fitting,omitempty"` // several fit one name, and somebody has to pick
	Unclear int   `json:"unclear,omitempty"` // names that several fit
	Missing int   `json:"missing,omitempty"` // names that none fits
}

func askedNames(add []string) (names []string) {
	for _, name := range add {
		if name = folded(strings.TrimSpace(printable(readable(name)))); name != "" && !slices.Contains(names, name) {
			names = append(names, name)
		}
	}
	return names
}

// wish notes what the page shows first.
func (c *chooser) wish(names []string, twin twinOf) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.list.Mode == shareAll {
		return
	}
	for _, name := range names {
		switch chats := c.meant(name, twin); {
		case len(chats) == 0:
			c.wishes.Missing++
		case len(chats) > 1:
			c.wishes.Unclear++
			for _, chat := range chats {
				c.wishes.Fitting = append(c.wishes.Fitting, c.numbers[chat.JIDs[0]])
			}
		case !chats[0].Shared:
			c.wishes.Sure = append(c.wishes.Sure, c.numbers[chats[0].JIDs[0]])
		}
	}
}

// meant returns the chats that a name may stand for, those with exactly this name first. A number or
// an id belongs to one chat, but a stranger can take the name of a friend. The lock has to be held.
func (c *chooser) meant(name string, twin twinOf) (chats []sharedChat) {
	ids := []string{name}
	if likeAPhone.MatchString(name) {
		number := types.NewJID(strings.TrimPrefix(digitsOf(name), "00"), types.DefaultUserServer).String()
		other, _ := otherID(number, twin)
		ids = append(ids, number, other)
	}
	exact := 0
	for _, chat := range c.list.Chats {
		switch {
		case slices.ContainsFunc(chat.JIDs, func(jid string) bool { return slices.Contains(ids, jid) }):
			return []sharedChat{chat}
		case folded(chat.Name) == name:
			chats = slices.Insert(chats, exact, chat)
			exact++
		case finds(name, chat.Name):
			chats = append(chats, chat)
		}
	}
	return chats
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
// the bridge. So systemd has to start the browser, too, and it knows the screen by then. A tmux
// that is older than the screen does not know it either.
func browserForAgent(goos string, getenv func(string) string, find func(string) (string, error), onTerminal bool, settings func() string) []string {
	own := browserCommand(goos, getenv, find, true)
	if goos != "linux" || own != nil && (onTerminal || getenv("INVOCATION_ID") == "") {
		return own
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
