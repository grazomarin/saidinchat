package main

import (
	"bytes"
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"os/exec"
	"os/signal"
	"path/filepath"
	"reflect"
	"regexp"
	"runtime"
	"slices"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"time"
	"unicode"

	waStore "go.mau.fi/whatsmeow/store"
	"golang.org/x/text/unicode/norm"
)

// chooser is the list of chats that the page and the terminal show. Every chat has a number
// there that stays the same while the list grows.
type chooser struct {
	load func() (sharingList, error)
	save func(sharingChoice) (left bool, err error)
	idle bool // no bridge runs that could ask the phone for messages

	mu      sync.Mutex
	list    sharingList
	numbers map[string]int // by every id of a chat
	merged  map[int]int    // the number of a chat that turned out to be the same person's, and the one it has now
	version int
	wishes  wished // of an agent, see wish
}

// pickList is what the page gets.
type pickList struct {
	Asking bool   `json:"asking"` // nobody has chosen yet
	All    bool   `json:"all"`    // the agent gets all of them, and new ones
	Chats  []pick `json:"chats"`
	Wishes wished `json:"wishes"`
}

type pick struct {
	ID       int    `json:"id"`
	Name     string `json:"name"`
	Group    bool   `json:"group"`
	Last     int64  `json:"last"` // in seconds
	On       bool   `json:"on"`
	Messages int    `json:"messages"`       // that are saved
	Also     []int  `json:"also,omitempty"` // numbers it had, which may be picked
}

// refresh reads the list. The version it returns is another one if something has changed, and
// 0 while there is no chat.
func (c *chooser) refresh() (version int, err error) {
	list, err := c.load()
	if err != nil {
		return 0, err
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.version > 0 && reflect.DeepEqual(list, c.list) || len(list.Chats) == 0 {
		return c.version, nil
	}
	if c.numbers == nil {
		c.numbers, c.merged = map[string]int{}, map[int]int{}
	}
	for _, chat := range list.Chats {
		number := 0
		for _, jid := range chat.JIDs {
			number = cmp.Or(number, c.numbers[jid])
		}
		if number == 0 {
			number = len(c.numbers) + 1 // some are left out when somebody has two ids
		}
		for _, jid := range chat.JIDs {
			if before := c.numbers[jid]; before != 0 && before != number {
				for old, now := range c.merged {
					if now == before {
						c.merged[old] = number
					}
				}
				c.merged[before] = number
			}
			c.numbers[jid] = number
		}
	}
	c.list = list
	c.version++
	return c.version, nil
}

func (c *chooser) picks() pickList {
	c.mu.Lock()
	defer c.mu.Unlock()
	picks := pickList{Asking: c.list.Mode == shareAsking, All: c.list.Mode == shareAll, Chats: []pick{}}
	for _, chat := range c.list.Chats {
		number, also := c.numbers[chat.JIDs[0]], []int(nil)
		for old, now := range c.merged {
			if now == number {
				also = append(also, old)
			}
		}
		slices.Sort(also)
		picks.Chats = append(picks.Chats, pick{number, chat.Name, chat.Group, chat.Last.Unix(), chat.Shared, chat.Messages, also})
	}
	now := func(numbers []int) (list []int) {
		for _, number := range numbers {
			if number = cmp.Or(c.merged[number], number); !slices.Contains(list, number) {
				list = append(list, number)
			}
		}
		return list
	}
	picks.Wishes = wished{now(c.wishes.Sure), now(c.wishes.Fitting), c.wishes.Unclear, c.wishes.Missing}
	return picks
}

// asking reports whether nobody has chosen yet.
func (c *chooser) asking() bool {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.list.Mode == shareAsking
}

// chosenNow is what a choice has led to.
type chosenNow struct {
	added bool // a chat came to those that were shared before
	left  bool // see MessageStore.share
}

func (c *chooser) share(all bool, numbers []int) (done chosenNow, err error) {
	c.mu.Lock()
	choice := sharingChoice{All: all, Seen: map[string]bool{}}
	numbers = slices.Clone(numbers)
	for i, number := range numbers {
		numbers[i] = cmp.Or(c.merged[number], number)
	}
	for _, chat := range c.list.Chats {
		for _, jid := range chat.JIDs {
			choice.Seen[jid] = chat.Shared
		}
		if all || slices.Contains(numbers, c.numbers[chat.JIDs[0]]) {
			choice.JIDs = append(choice.JIDs, chat.JIDs...)
			done.added = done.added || c.list.Mode == shareChosen && !chat.Shared
		}
	}
	c.mu.Unlock()
	if !all && len(choice.JIDs) == 0 {
		return chosenNow{}, advice("Pick at least one chat.")
	}
	done.left, err = c.save(choice)
	if errors.Is(err, errListChanged) {
		c.refresh()
		return chosenNow{}, advice("Your chats have changed in the meantime. Look at the list once more, then share them.")
	} else if err != nil {
		return chosenNow{}, advice(fmt.Sprintf("The choice could not be saved: %v.", err))
	}
	return done, nil
}

// afterwards is what somebody has to know about it.
func (s linkState) afterwards() (lines []string) {
	if s.Added && s.Idle {
		lines = append(lines, "Start the bridge to get the last messages of the chats you added. Your phone has to be online for that.")
	} else if s.Added {
		lines = append(lines, "Your phone sends the last messages of the chats you added. Keep it online.")
	}
	if s.Left {
		lines = append(lines, "Some files of the other chats could not be deleted yet. The bridge tries again while it runs.")
	}
	return lines
}

// ---- in the terminal ----

const listedAtOnce = 20

var (
	numbersOnly = regexp.MustCompile(`^[\d\s,]+$`)
	likeAPhone  = regexp.MustCompile(`^\+?[\d\s()./-]{5,}$`)
)

// finds reports whether somebody who types this means the chat with this name. Accents do not
// matter, nor how a phone number is written.
func finds(wanted, name string) bool {
	if strings.Contains(folded(name), folded(wanted)) {
		return true
	}
	if !likeAPhone.MatchString(strings.TrimSpace(wanted)) {
		return false
	}
	number := strings.TrimLeft(digitsOf(wanted), "0")
	return len(number) >= 4 && strings.HasPrefix(name, "+") && strings.Contains(digitsOf(name), number)
}

func digitsOf(text string) string {
	return strings.Map(func(r rune) rune {
		if r < '0' || r > '9' {
			return -1
		}
		return r
	}, text)
}

func folded(text string) string {
	return strings.ToLower(strings.Map(func(r rune) rune {
		if unicode.Is(unicode.Mn, r) {
			return -1
		}
		return r
	}, norm.NFD.String(text)))
}

// showChoose is the step in which somebody chooses the chats, on the page or here.
func (f *linkFront) showChoose(state, last linkState) {
	f.welcome(state)
	switch {
	case f.browser && !state.Over:
		if last.Step != stepChoose {
			terminal.print("Choose on the page which chats your agent can read. Press Enter to do it here instead.\n\n")
		}
	case f.alone:
		if last.Step != stepChoose && !state.CanKeep {
			terminal.print("Your agent gets no chats until you choose them. To do that, run this in a second terminal: %s\n", chooseCommand(runtime.GOOS))
		}
	case state.Picks == 0:
		if last.Step != stepChoose || last.Over != state.Over {
			terminal.print("Your chats are on their way. Keep WhatsApp open on your phone.\n")
		}
	case !f.listed:
		f.browser = false
		f.listChats("")
	}
}

// list is what can be chosen. Numbers that were typed stay picked if their chat has another one now.
func (f *linkFront) list() pickList {
	list := f.chats()
	if f.every {
		f.picked = nil
	}
	before := f.on
	f.on = map[int]bool{}
	for _, chat := range list.Chats {
		f.on[chat.ID] = chat.On
		if f.every {
			f.picked = append(f.picked, chat.ID)
			continue
		}
		if was, known := before[chat.ID]; known && was != chat.On { // somebody has chosen on a page
			if at := slices.Index(f.picked, chat.ID); at < 0 && chat.On {
				f.picked = append(f.picked, chat.ID)
			} else if at >= 0 && !chat.On {
				f.picked = slices.Delete(f.picked, at, at+1)
			}
		}
		for _, old := range chat.Also {
			if at := slices.Index(f.picked, old); at >= 0 {
				f.picked = slices.Delete(f.picked, at, at+1)
				if !slices.Contains(f.picked, chat.ID) {
					f.picked = append(f.picked, chat.ID)
				}
			}
		}
	}
	return list
}

// listChats prints the newest chats, or those with this in their name.
func (f *linkFront) listChats(wanted string) {
	list := f.list()
	if !f.listed {
		f.listed = true
		terminal.print("Which chats can your agent read? Messages of the others get deleted from this computer.\n")
		if list.All {
			f.every = true
			list = f.list()
		} else if !list.Asking {
			for _, chat := range list.Chats {
				if chat.On {
					f.picked = append(f.picked, chat.ID)
				}
			}
		}
	}
	shown, left := 0, 0
	for _, chat := range list.Chats {
		if !finds(wanted, chat.Name) {
			continue
		}
		if shown == listedAtOnce {
			left++
			continue
		}
		if shown == 0 {
			terminal.print("\n")
		}
		shown++
		mark := " "
		if slices.Contains(f.picked, chat.ID) {
			mark = "*"
		}
		terminal.print("%s %4d  %s  %s\n", mark, chat.ID, time.Unix(chat.Last, 0).Format("Jan _2"), chat.Name)
	}
	if shown == 0 {
		terminal.print("There is no chat with %q in its name.\n", wanted)
	} else if left > 0 {
		terminal.print("        and %d more\n", left)
	}
	f.askChats()
}

// notAllComeBack is what adding a chat again can do, see catchUp.
const notAllComeBack = "If you add a chat again later, your phone only sends about its last 50 messages."

func (f *linkFront) askChats() {
	if f.every {
		terminal.print("\nYour agent can read all of them now, and new ones. Type the numbers of chats to take out, part of a name to find one, " +
			"none to start from nothing, or just Enter to keep it as it is: ")
		return
	}
	if len(f.picked) == 0 {
		terminal.print("\nType the numbers of the chats, part of a name to find one, or all for every chat, new ones too: ")
		return
	}
	var names []string
	for _, chat := range f.list().Chats {
		if slices.Contains(f.picked, chat.ID) {
			names = append(names, chat.Name)
		}
	}
	if len(names) > 8 {
		names = append(names[:7], fmt.Sprintf("%d more", len(names)-7))
	}
	terminal.print("\nPicked: %s\nPress Enter to share %s, or type more numbers or names. A number that is picked is taken out: ", strings.Join(names, ", "),
		map[bool]string{true: "it", false: "them"}[len(f.picked) == 1])
}

func (f *linkFront) typedChoice(line string, state linkState) {
	list := f.list()
	if f.sure != nil {
		order := *f.sure
		if f.sure = nil; strings.EqualFold(line, "yes") {
			f.shareNow(order)
		} else {
			terminal.print("Nothing has changed.\n")
			f.askChats()
		}
		return
	}
	switch {
	case f.browser:
		if line == "" {
			f.browser = false
			f.showChoose(state, linkState{})
		}
	case state.Picks == 0:
	case strings.EqualFold(line, "all"):
		f.shareNow(linkOrder{do: "share", all: true})
	case strings.EqualFold(line, "none"):
		f.picked, f.every = nil, false
		f.askChats()
	case line == "" && (len(f.picked) == 0 || f.every):
		if !state.CanKeep || f.order(linkOrder{do: "keep"}) != nil {
			f.listChats("")
		}
	case line == "":
		order := linkOrder{do: "share", ids: f.picked}
		messages, chats := 0, 0
		for _, chat := range list.Chats {
			if !slices.Contains(f.picked, chat.ID) && chat.Messages > 0 {
				messages, chats = messages+chat.Messages, chats+1
			}
		}
		if list.Asking || messages == 0 {
			f.shareNow(order)
			return
		}
		f.sure = &order
		terminal.print("This deletes %s in %s from this computer, and you can't undo it. %s Type yes to go on: ",
			counted(messages, "saved message"), counted(chats, "other chat"), notAllComeBack)
	case numbersOnly.MatchString(line):
		words := strings.FieldsFunc(line, func(r rune) bool { return r < '0' || r > '9' })
		if slices.ContainsFunc(words, func(word string) bool { return word[0] == '0' || len(word) > 4 }) {
			f.listChats(line) // the phone number of somebody who has no name
			return
		}
		f.every = false
		for _, word := range words {
			number, err := strconv.Atoi(word)
			if at := slices.Index(f.picked, number); at >= 0 {
				f.picked = slices.Delete(f.picked, at, at+1)
			} else if err == nil && slices.ContainsFunc(list.Chats, func(chat pick) bool { return chat.ID == number }) {
				f.picked = append(f.picked, number)
			} else {
				terminal.print("There is no chat with the number %s.\n", word)
			}
		}
		f.askChats()
	default:
		f.listChats(line)
	}
}

func (f *linkFront) shareNow(order linkOrder) {
	var help advice
	if err := f.order(order); errors.As(err, &help) {
		terminal.print("%s\n", help)
		f.askChats()
	}
}

// canRead says what was chosen.
func canRead(shared *int) string {
	if shared == nil {
		return "Your agent can read all chats, new ones too."
	}
	return "Your agent can read " + counted(*shared, "chat") + "."
}

// ---- the command ----

// otherBridge works with the bridge that is running.
type otherBridge struct {
	address, token string
}

var errNoBridge = errors.New("no bridge is running")

func (b otherBridge) call(method string, body, answer any) error {
	var sent bytes.Buffer
	if body != nil {
		if err := json.NewEncoder(&sent).Encode(body); err != nil {
			return err
		}
	}
	request, err := http.NewRequest(method, "http://"+b.address+"/api/sharing", &sent)
	if err != nil {
		return err
	}
	request.Header.Set("Authorization", "Bearer "+b.token)
	client := &http.Client{Timeout: 5 * time.Minute, Transport: &http.Transport{}} // without a proxy
	response, err := client.Do(request)
	if errors.Is(err, syscall.ECONNREFUSED) {
		return errNoBridge
	} else if err != nil {
		return err
	}
	defer response.Body.Close()
	switch response.StatusCode {
	case http.StatusOK:
		return json.NewDecoder(response.Body).Decode(answer)
	case http.StatusConflict:
		return errListChanged
	case http.StatusNotFound:
		return errors.New("the bridge that is running is an older version. Stop it and start it again")
	case http.StatusUnauthorized:
		return errors.New("the bridge that is running uses another store folder. Set WHATSAPP_STORE and WHATSAPP_BRIDGE_PORT here as you do for that bridge")
	}
	said, _ := io.ReadAll(io.LimitReader(response.Body, 1000))
	return errors.New(strings.TrimSpace(string(said)))
}

// openChooser returns the list of the running bridge, or that of the store if none runs.
func openChooser() (choose *chooser, end func(), err error) {
	port, err := restPort()
	if err != nil {
		return nil, nil, err
	}
	notLinked := errors.New("link your WhatsApp first: start the bridge without \"chats\"")
	token, err := os.ReadFile(apiTokenFile())
	if errors.Is(err, os.ErrNotExist) {
		return nil, nil, notLinked
	} else if err != nil {
		return nil, nil, err
	}
	running := otherBridge{listenAddr(port), strings.TrimSpace(string(token))}
	choose = &chooser{
		load: func() (list sharingList, err error) { return list, running.call(http.MethodGet, nil, &list) },
		save: func(choice sharingChoice) (bool, error) {
			var done sharingDone
			err := running.call(http.MethodPost, choice, &done)
			return done.Left, err
		},
	}
	if _, err := choose.refresh(); !errors.Is(err, errNoBridge) {
		return choose, func() {}, err
	}

	lock, err := os.OpenFile(filepath.Join(storeDir(), "bridge.lock"), os.O_CREATE|os.O_RDWR, 0o600)
	if err != nil {
		return nil, nil, err
	}
	if lockedElsewhere(lock) {
		lock.Close()
		return nil, nil, errors.New("a bridge uses this store folder on another port. Set WHATSAPP_BRIDGE_PORT here as you do for that bridge")
	}
	session, err := openSession(newLogger("Database"))
	if err != nil {
		lock.Close()
		return nil, nil, err
	}
	store, err := NewMessageStore()
	if err != nil {
		session.Close()
		lock.Close()
		return nil, nil, err
	}
	end = func() {
		store.Close()
		session.Close()
		lock.Close()
	}
	device, err := session.GetFirstDevice(context.Background())
	if err == nil && device.ID == nil {
		err = notLinked
	}
	if err == nil {
		err = store.noteSharing(shareAll)
	}
	if err != nil {
		end()
		return nil, nil, err
	}
	choose.load = func() (sharingList, error) {
		mode, chats, err := store.chatsToShare(session.LIDMap)
		return sharingList{mode, chats}, err
	}
	twin := (&waStore.Device{LIDs: session.LIDMap}).GetAltJID
	choose.save = func(choice sharingChoice) (bool, error) { return store.share(choice, twin) }
	choose.idle = true
	_, err = choose.refresh()
	return choose, end, err
}

// chooseChats is the command "chats". It returns the exit code.
func chooseChats() int {
	choose, end, err := openChooser()
	if err != nil {
		fmt.Fprintf(os.Stderr, "Cannot change which chats are shared: %v\n", err)
		return 1
	}
	defer end()
	if len(choose.picks().Chats) == 0 {
		fmt.Println("There are no chats yet. They come from your phone after linking.")
		return 1
	}

	stop := make(chan os.Signal, 1)
	signal.Notify(stop, syscall.SIGINT, syscall.SIGTERM)
	typing := isTerminal(os.Stdin)
	terminal.start(movesCursor(os.Stdout))
	defer terminal.finish()

	board, chosen, gone := newLinkBoard(), make(chan struct{}), make(chan struct{})
	board.step(stepChoose, func(s *linkState) { s.Picks, s.CanKeep = 1, !choose.picks().Asking })
	do := chooseOrders(board, choose, sync.OnceFunc(func() { close(chosen) }))
	front := &linkFront{board: board, do: do, chats: choose.picks, alone: !typing, welcomed: true, gone: sync.OnceFunc(func() { close(gone) })}
	closePage, opened, served := func() {}, make(chan error, 1), false
	if command := browserCommand(runtime.GOOS, os.Getenv, exec.LookPath, typing); command != nil {
		if newAddress, end, err := servePage(board, do, choose.picks); err == nil {
			front.browser, front.last.Step, closePage, served = true, stepChoose, end, true
			terminal.print("Your browser opens with your chats. If it doesn't, press Enter and choose here instead.\n")
			go func() { opened <- openBrowser(command, newAddress()) }()
		}
	}
	over := make(chan struct{})
	if typing {
		front.lines = typedLines(os.Stdin, over, over)
	} else if !front.browser {
		fmt.Fprintln(os.Stderr, "Run this in a terminal.")
		return 1
	}
	var showing sync.WaitGroup
	showing.Go(func() { front.run(opened, over) })
	showing.Go(func() { keepFresh(board, choose, over) })
	code := 0
	select {
	case <-chosen:
		state := board.now()
		for start := time.Now(); served && !board.upToDate() && board.unasked() < pollTime && time.Since(start) < 3*time.Second; {
			time.Sleep(20 * time.Millisecond)
		}
		terminal.last("\n" + strings.Join(append([]string{canRead(state.Shared)}, state.afterwards()...), "\n") + "\n")
	case <-gone: // the terminal has closed, or somebody has pressed Ctrl+D
		terminal.last("\nNothing has changed.\n")
	case <-stop:
		terminal.last("\nNothing has changed.\n")
		code = 130
	}
	closePage()
	close(over)
	showing.Wait()
	return code
}

// keepFresh shows chats and messages that come in while somebody chooses.
func keepFresh(board *linkBoard, choose *chooser, over <-chan struct{}) {
	tick := time.NewTicker(3 * time.Second)
	defer tick.Stop()
	for {
		select {
		case <-over:
			return
		case <-tick.C:
			noteVersion(board, choose)
		}
	}
}

func noteVersion(board *linkBoard, choose *chooser) {
	if version, err := choose.refresh(); err == nil {
		board.change(func(s *linkState) {
			if s.Step == stepChoose {
				s.Picks, s.CanKeep = version, !choose.asking() // somebody may have chosen elsewhere
			}
		})
	}
}

// chooseOrders answers the page and the terminal while the command runs.
func chooseOrders(board *linkBoard, choose *chooser, ended func()) func(context.Context, linkOrder) error {
	var mu sync.Mutex
	return func(_ context.Context, order linkOrder) error {
		mu.Lock()
		defer mu.Unlock()
		if board.now().Step != stepChoose {
			return errNotNow
		}
		var done chosenNow
		switch order.do {
		case "share":
			var err error
			if done, err = choose.share(order.all, order.ids); err != nil {
				noteVersion(board, choose)
				return err
			}
			if _, err := choose.refresh(); err != nil {
				return advice(err.Error())
			}
		case "keep":
			if !board.now().CanKeep {
				return errNotNow
			}
		default:
			return errNotNow
		}
		board.step(stepChosen, func(s *linkState) {
			s.Shared, s.Added, s.Idle, s.Left, s.Over = choose.shared(), done.added, choose.idle, done.left, true
		})
		ended()
		return nil
	}
}

// shared is the number of chats that are shared, nil for all.
func (c *chooser) shared() *int {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.list.Mode == shareAll {
		return nil
	}
	n := 0
	for _, chat := range c.list.Chats {
		if chat.Shared {
			n++
		}
	}
	return &n
}
