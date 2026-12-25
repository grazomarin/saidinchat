package main

import (
	"cmp"
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"net/http"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"go.mau.fi/whatsmeow"
	"go.mau.fi/whatsmeow/proto/waE2E"
	"go.mau.fi/whatsmeow/types"
)

// What the agent gets. The MCP server reads the same values, in whatsapp.py.
const (
	shareAsking = "asking" // nobody has chosen yet: everything is kept, to choose from, and the agent gets nothing
	shareAll    = "all"    // and what is new, too
	shareChosen = "chosen" // the chats that are marked as shared; of the others only the name and the last time are kept
)

type sharing struct {
	// Held for reading while a message is stored, so that none slips in behind a choice.
	mu    sync.RWMutex
	mode  string   // "" is an earlier version's store, which shares everything
	wipe  bool     // something may still be left of the other chats, see wipe
	chats sync.Map // the ids of the shared ones

	asking sync.Mutex // see askOnce
	again  atomic.Bool
}

// askOnce does one catchUp at a time. A choice made in the meantime gets another one afterwards,
// however many choices there were, and nobody waits here for the phone.
func (s *sharing) askOnce(ask func()) {
	s.again.Store(true)
	for s.again.Load() && s.asking.TryLock() {
		for s.again.Swap(false) {
			ask()
		}
		s.asking.Unlock()
	}
}

func (store *MessageStore) loadSharing() error {
	mode, wipe := "", false
	if err := store.db.QueryRow("SELECT mode, wipe FROM sharing").Scan(&mode, &wipe); err != nil && !errors.Is(err, sql.ErrNoRows) {
		return err
	}
	rows, err := store.db.Query("SELECT jid FROM chats WHERE shared")
	if err != nil {
		return err
	}
	defer rows.Close()
	store.sharing.mode, store.sharing.wipe = mode, wipe
	store.sharing.chats.Clear()
	for rows.Next() {
		var jid string
		if err := rows.Scan(&jid); err != nil {
			return err
		}
		store.sharing.chats.Store(jid, true)
	}
	return rows.Err()
}

func (store *MessageStore) sharingMode() string {
	store.sharing.mu.RLock()
	defer store.sharing.mu.RUnlock()
	return cmp.Or(store.sharing.mode, shareAll)
}

// decideLater has a new store wait until somebody chooses. One that holds messages from an
// earlier version goes on sharing everything, and a choice that was made stays.
func (store *MessageStore) decideLater() error {
	messages, err := store.Count()
	if err != nil {
		return err
	}
	if messages > 0 {
		return store.noteSharing(shareAll)
	}
	return store.noteSharing(shareAsking)
}

func (store *MessageStore) noteSharing(mode string) error {
	store.sharing.mu.Lock()
	defer store.sharing.mu.Unlock()
	if store.sharing.mode != "" {
		return nil
	}
	if _, err := store.write("INSERT INTO sharing (id, mode) VALUES (1, ?)", mode); err != nil {
		return err
	}
	store.sharing.mode = mode
	return nil
}

// twinOf gives the other id of a person, the hidden one for a phone number and the other way
// round. It is empty for groups and as long as whatsmeow does not know it.
type twinOf func(context.Context, types.JID) (types.JID, error)

func otherID(chat string, twin twinOf) (string, error) {
	jid, err := types.ParseJID(chat)
	if err != nil {
		return "", nil
	}
	other, err := twin(context.Background(), jid)
	if err != nil {
		return "", fmt.Errorf("%w: %w", errNotSaved, err)
	}
	if other.IsEmpty() {
		return "", nil
	}
	return other.ToNonAD().String(), nil
}

// shares reports whether messages of this chat are kept. The person may have been chosen under
// the other id. The caller holds sharing.mu.
func (store *MessageStore) shares(chat types.JID, twin twinOf) (bool, error) {
	if store.sharing.mode != shareChosen {
		return true, nil
	}
	if _, shared := store.sharing.chats.Load(chat.String()); shared {
		return true, nil
	}
	other, err := otherID(chat.String(), twin)
	if err != nil {
		return false, err
	}
	_, shared := store.sharing.chats.Load(other)
	return shared, nil
}

// markShared is for a chat that is shared because of the person's other id.
func (store *MessageStore) markShared(chatJID string) error {
	if store.sharing.mode != shareChosen {
		return nil
	}
	if _, known := store.sharing.chats.Load(chatJID); known {
		return nil
	}
	if _, err := store.write("UPDATE chats SET shared = 1 WHERE jid = ?", chatJID); err != nil {
		return err
	}
	store.sharing.chats.Store(chatJID, true)
	return nil
}

// passOver notes which message was the last in a chat that is not shared, without what it
// says. See catchUp.
func (store *MessageStore) passOver(chatJID, id, sender string, fromMe bool, at time.Time) error {
	_, err := store.write(`UPDATE chats SET last_id = ?, last_sender = ?, last_from_me = ? WHERE jid = ?
		AND (last_id IS NULL OR CAST(strftime('%s', ?) AS INTEGER) >= CAST(strftime('%s', last_message_time) AS INTEGER))`, id, sender, fromMe, chatJID, at)
	return err
}

var (
	errNothingChosen = errors.New("no chat is chosen")
	errListChanged   = errors.New("the chats have changed in the meantime")
)

// share gives the agent all chats or the chosen ones, and deletes what the store holds of the
// others. A chat that is added gets its last messages from the phone, see catchUp.
//
// Nothing is deleted that the list did not show: a chat that is new since then, or that somebody
// else has added. left reports whether something could not be deleted yet, see wipe.
func (store *MessageStore) share(choice sharingChoice, twin twinOf) (left bool, err error) {
	if !choice.All && len(choice.JIDs) == 0 {
		return false, errNothingChosen
	}
	store.sharing.mu.Lock()
	defer store.sharing.mu.Unlock()
	chosen := map[string]bool{}
	for _, jid := range choice.JIDs {
		other, err := otherID(jid, twin)
		if err != nil {
			return false, err
		}
		chosen[jid] = true
		if other != "" {
			chosen[other] = true
		}
	}
	if !choice.All && store.sharing.mode != shareAsking { // until then, everything goes that is not chosen
		if err := store.compare(choice.Seen, chosen, twin); err != nil {
			return false, err
		}
	}
	picked, err := json.Marshal(slices.Collect(maps.Keys(chosen)))
	if err != nil {
		return false, err
	}
	tx, err := store.db.Begin()
	if err != nil {
		return false, fmt.Errorf("%w: %w", errNotSaved, err)
	}
	defer tx.Rollback()
	const these = "(SELECT value FROM json_each(?))"
	mode, wasChosen := shareChosen, store.sharing.mode == shareChosen
	type step struct {
		query string
		args  []any
	}
	var steps []step
	if choice.All {
		mode = shareAll
		steps = []step{{"UPDATE chats SET catch_up = COALESCE(catch_up, 0) OR (? AND NOT COALESCE(shared, 0)), shared = 1", []any{wasChosen}}}
	} else {
		steps = []step{
			{"UPDATE chats SET catch_up = COALESCE(catch_up, 0) OR (? AND NOT COALESCE(shared, 0)), shared = 1 WHERE jid IN " + these, []any{wasChosen, string(picked)}},
			{"UPDATE chats SET shared = 0, catch_up = 0 WHERE jid NOT IN " + these, []any{string(picked)}},
			{`UPDATE chats SET (last_id, last_sender, last_from_me) = (SELECT id, sender, is_from_me FROM messages WHERE chat_jid = chats.jid
				ORDER BY CAST(strftime('%s', timestamp) AS INTEGER) DESC LIMIT 1)
				WHERE NOT shared AND EXISTS (SELECT 1 FROM messages WHERE chat_jid = chats.jid)`, nil},
			{"DELETE FROM messages WHERE chat_jid IN (SELECT jid FROM chats WHERE NOT shared)", nil},
			{"DELETE FROM pending_deletions WHERE chat_jid NOT IN " + these, []any{string(picked)}},
		}
	}
	steps = append(steps, step{"INSERT INTO sharing (id, mode, wipe) VALUES (1, ?1, ?1 = 'chosen') ON CONFLICT (id) DO UPDATE SET mode = excluded.mode, wipe = excluded.wipe", []any{mode}})
	for _, step := range steps {
		if _, err := tx.Exec(step.query, step.args...); err != nil {
			return false, fmt.Errorf("%w: %w", errNotSaved, err)
		}
	}
	if err := tx.Commit(); err != nil {
		return false, fmt.Errorf("%w: %w", errNotSaved, err)
	}
	store.writes.Add(1)
	if err := store.loadSharing(); err != nil {
		return false, err
	}
	return store.wipe() != nil, nil
}

// compare looks for chats that would lose something without having been in the list as they are now.
func (store *MessageStore) compare(seen map[string]bool, chosen map[string]bool, twin twinOf) error {
	rows, err := store.db.Query("SELECT jid, COALESCE(shared, 0), EXISTS (SELECT 1 FROM messages WHERE chat_jid = jid) FROM chats")
	if err != nil {
		return fmt.Errorf("%w: %w", errNotSaved, err)
	}
	type row struct {
		jid           string
		shared, holds bool
	}
	var chats []row
	for rows.Next() {
		var r row
		if err := rows.Scan(&r.jid, &r.shared, &r.holds); err != nil {
			rows.Close()
			return fmt.Errorf("%w: %w", errNotSaved, err)
		}
		if !chosen[r.jid] {
			chats = append(chats, r)
		}
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return fmt.Errorf("%w: %w", errNotSaved, err)
	}
	for _, chat := range chats {
		wasShared, known := seen[chat.jid]
		if !known {
			other, err := otherID(chat.jid, twin)
			if err != nil {
				return err
			}
			wasShared, known = seen[other]
		}
		if !known && chat.holds || known && !wasShared && (chat.shared || store.sharing.mode != shareChosen) {
			return errListChanged
		}
	}
	return nil
}

// wipe removes the files of chats that are not shared. After a choice it also takes what was
// deleted out of the free space and the logs of the databases, where it stays readable. What
// does not work now is tried again, see keepClean. The caller holds sharing.mu, or nobody else
// has the store yet.
func (store *MessageStore) wipe() error {
	if store.sharing.mode != shareChosen {
		return nil
	}
	rows, err := store.db.Query("SELECT jid FROM chats WHERE NOT shared")
	if err != nil {
		return err
	}
	var folders []string
	for rows.Next() {
		var jid string
		if err := rows.Scan(&jid); err != nil {
			rows.Close()
			return err
		}
		if strings.Contains(jid, "@") { // so the name of its folder has one, and cannot be ".."
			folders = append(folders, filepath.Dir(mediaPath(jid, "x")))
		}
	}
	rows.Close()
	failed := rows.Err()
	for _, folder := range folders {
		failed = errors.Join(failed, os.RemoveAll(folder))
	}
	if !store.sharing.wipe {
		return failed
	}
	// Earlier versions and the MCP server's transcripts have left copies there.
	if _, err := store.db.Exec("VACUUM"); err != nil {
		failed = errors.Join(failed, err)
	}
	if failed = errors.Join(failed, emptyLog(store.db), tidySession(true)); failed != nil {
		return failed
	}
	if _, err := store.db.Exec("UPDATE sharing SET wipe = 0"); err != nil {
		return err
	}
	store.sharing.wipe = false
	return nil
}

// emptyLog empties a database's log. That does not work while another program reads.
func emptyLog(db *sql.DB) error {
	var busy, pages, moved int
	if err := db.QueryRow("PRAGMA wal_checkpoint(TRUNCATE)").Scan(&busy, &pages, &moved); err != nil {
		return err
	}
	if busy != 0 {
		return errors.New("another program is reading the database")
	}
	return nil
}

// tidySession empties the log of the login's database. whatsmeow keeps every message in there
// until it has been dealt with, also those of chats that are not shared.
func tidySession(thoroughly bool) error {
	if _, err := os.Stat(filepath.Join(storeDir(), "whatsapp.db")); err != nil {
		return nil
	}
	db, err := sql.Open("sqlite", sessionDSN())
	if err != nil {
		return err
	}
	defer db.Close()
	if thoroughly {
		if _, err := db.Exec("VACUUM"); err != nil {
			return err
		}
	}
	return emptyLog(db)
}

const tidyPause = time.Minute

// keepClean finishes what wipe could not do, and empties the logs, every minute for as long as
// the store is open.
func (store *MessageStore) keepClean() {
	time.AfterFunc(tidyPause, func() {
		if !store.begin() {
			return
		}
		defer store.done()
		if store.sharingMode() == shareChosen {
			store.sharing.mu.Lock()
			if store.sharing.wipe {
				store.wipe()
			}
			store.sharing.mu.Unlock()
			tidySession(false)
		}
		store.keepClean()
	})
}

// sharedChat is a chat in the list to choose from. Somebody with two ids is in it once.
type sharedChat struct {
	JIDs     []string  `json:"jids"`
	Name     string    `json:"name"`
	Group    bool      `json:"group"`
	Last     time.Time `json:"last"`
	Shared   bool      `json:"shared"`
	Messages int       `json:"messages"` // that are stored
}

// chatsToShare lists all chats that are known, the newest first. Those that somebody has chosen
// come before all others.
func (store *MessageStore) chatsToShare(lids lidMapper) (mode string, chats []sharedChat, err error) {
	mode = store.sharingMode()
	rows, err := store.db.Query(`SELECT jid, COALESCE(name, ''), COALESCE(CAST(strftime('%s', last_message_time) AS INTEGER), 0), COALESCE(shared, 0), COALESCE(stored, 0)
		FROM chats LEFT JOIN (SELECT chat_jid, COUNT(*) AS stored FROM messages GROUP BY chat_jid) ON chat_jid = jid ORDER BY 3 DESC, jid`)
	if err != nil {
		return "", nil, err
	}
	type row struct {
		jid, name string
		last      int64
		shared    bool
		messages  int
	}
	var found []row
	for rows.Next() {
		var r row
		if err := rows.Scan(&r.jid, &r.name, &r.last, &r.shared, &r.messages); err != nil {
			rows.Close()
			return "", nil, err
		}
		found = append(found, r)
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return "", nil, err
	}
	places := map[types.JID]int{}
	for _, r := range found {
		jid, err := types.ParseJID(r.jid)
		if err != nil {
			continue
		}
		person := historySyncChat(context.Background(), lids, jid)
		name := labelForChat(lids, jid, r.name)
		shared := mode == shareAll || mode == shareChosen && r.shared
		if at, twice := places[person]; twice {
			chat := &chats[at]
			chat.JIDs = append(chat.JIDs, r.jid)
			chat.Shared = chat.Shared || shared
			chat.Messages += r.messages
			if !isRealName(chat.Name) && isRealName(name) {
				chat.Name = name
			}
			continue
		}
		places[person] = len(chats)
		chats = append(chats, sharedChat{JIDs: []string{r.jid}, Name: name, Group: jid.Server == types.GroupServer,
			Last: time.Unix(r.last, 0), Shared: shared, Messages: r.messages})
	}
	if mode == shareChosen {
		slices.SortStableFunc(chats, func(a, b sharedChat) int {
			switch {
			case a.Shared == b.Shared:
				return 0
			case a.Shared:
				return -1
			}
			return 1
		})
	}
	return mode, chats, nil
}

var onlyNumber = regexp.MustCompile(`^\+?\d{7,}$`)

// labelForChat is the name of a chat, or the number of the person like the phone shows it.
func labelForChat(lids lidMapper, jid types.JID, name string) string {
	// Anything is a name, also an emoji or a year, except for the numbers that stand in for one.
	if name = strings.TrimSpace(printable(readable(name))); name != "" && strings.TrimPrefix(name, "Group ") != jid.User && !onlyNumber.MatchString(name) {
		return name
	}
	if jid.Server == types.GroupServer {
		return "Group without a name"
	}
	if jid.Server == types.HiddenUserServer {
		if number, err := lids.GetPNForLID(context.Background(), jid); err == nil {
			jid = number
		}
	}
	if jid.Server == types.DefaultUserServer && jid.User != "" {
		return "+" + jid.User
	}
	return "Unknown number"
}

// closeGap is for a new message in a chat that was added to the shared ones. The phone sends the
// messages before one it is given, so the newest of those days is still missing. It has the new
// message take its place for catchUp, and reports whether there is something to ask for.
func (store *MessageStore) closeGap(chat types.JID, twin twinOf, id, sender string, fromMe bool) (bool, error) {
	other, err := otherID(chat.String(), twin)
	if err != nil {
		return false, err
	}
	result, err := store.write(`UPDATE chats SET last_id = ?1, last_sender = ?2, last_from_me = ?3, catch_up = 1
		WHERE shared AND jid IN (?4, ?5) AND last_id <> ?1
		AND NOT EXISTS (SELECT 1 FROM messages WHERE id = last_id AND chat_jid IN (?4, ?5))`, id, sender, fromMe, chat.String(), other)
	if err != nil {
		return false, err
	}
	n, err := result.RowsAffected()
	return n > 0, err
}

// catchUp asks the phone for the last messages of chats that were added to the shared ones: the
// very last, and the 50 before it. They arrive like any others, once the phone is online. It
// often does not have the very last one, see closeGap.
func catchUp(ctx context.Context, client *whatsmeow.Client, store *MessageStore, send func(context.Context, *waE2E.Message) error) error {
	rows, err := store.db.Query(`SELECT jid, last_id, COALESCE(last_sender, ''), COALESCE(last_from_me, 0), COALESCE(CAST(strftime('%s', last_message_time) AS INTEGER), 0),
		EXISTS (SELECT 1 FROM messages WHERE id = last_id AND chat_jid = jid)
		FROM chats WHERE catch_up AND last_id IS NOT NULL ORDER BY 5 DESC LIMIT 50`) // the rest with the next connection
	if err != nil {
		return err
	}
	var wanted []types.MessageInfo
	stored := map[types.MessageID]bool{}
	for rows.Next() {
		var chat, sender string
		var last types.MessageInfo
		var at int64
		var here bool
		if err := rows.Scan(&chat, &last.ID, &sender, &last.IsFromMe, &at, &here); err != nil {
			rows.Close()
			return err
		}
		stored[last.ID] = here
		if last.Chat, err = types.ParseJID(chat); err != nil {
			continue
		}
		last.Timestamp = time.Unix(at, 0)
		if !last.IsFromMe { // an empty sender stands for the account itself
			last.Sender = last.Chat
			if strings.Contains(sender, "@") {
				last.Sender, _ = types.ParseJID(sender)
			} else if sender != "" {
				last.Sender = types.NewJID(sender, types.DefaultUserServer)
			}
		}
		wanted = append(wanted, last)
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return err
	}
	for _, last := range wanted {
		if last.Sender.Server == types.DefaultUserServer && last.Chat.Server == types.GroupServer { // messages hold a sender without the server
			hidden := types.NewJID(last.Sender.User, types.HiddenUserServer)
			if number, err := client.Store.LIDs.GetPNForLID(ctx, hidden); err == nil && !number.IsEmpty() {
				last.Sender = hidden
			}
		}
		requests := []*waE2E.Message{client.BuildUnavailableMessageRequest(last.Chat, last.Sender, last.ID), client.BuildHistorySyncRequest(&last, 50)}
		if stored[last.ID] {
			requests = requests[1:]
		}
		for _, request := range requests {
			if err := send(ctx, request); err != nil {
				return fmt.Errorf("failed to ask the phone for the messages of a chat: %w", err)
			}
		}
		// Another message may have come in the meantime, and closeGap wants to ask again.
		if _, err := store.write("UPDATE chats SET catch_up = 0 WHERE jid = ? AND last_id = ?", last.Chat.String(), last.ID); err != nil {
			return err
		}
	}
	return nil
}

// catchUpNow does it over the connection, if there is one. The next connection tries again.
func catchUpNow(client *whatsmeow.Client, store *MessageStore) {
	if !client.IsConnected() || client.Store.ID == nil || !store.begin() {
		return
	}
	defer store.done()
	store.sharing.askOnce(func() {
		err := catchUp(store.life, client, store, func(ctx context.Context, request *waE2E.Message) error {
			select { // not all at once
			case <-ctx.Done():
				return ctx.Err()
			case <-time.After(500 * time.Millisecond):
			}
			_, err := client.SendPeerMessage(ctx, request)
			return err
		})
		if err != nil && store.life.Err() == nil {
			client.Log.Warnf("%v", err)
		}
	})
}

// notShared is for the agent, which tells the user. It does not say whether there is such a chat.
func notShared(goos string) string {
	return "Not sent. The user does not share a chat with this recipient with you. " + offerTheList(goos) +
		". If there is no such chat yet, the user has to write the first message on the phone."
}

// offerTheList is for the agent, as OPEN_LIST in whatsapp.py.
func offerTheList(goos string) string {
	return "Offer to open the list of chats for the user with the tool choose_chats. Without that tool, the user can run this in the whatsapp-bridge folder: " + chooseCommand(goos)
}

// chooseCommand is how somebody opens the list again.
func chooseCommand(goos string) string {
	if goos == "windows" {
		return `.\whatsapp-bridge chats`
	}
	return "./whatsapp-bridge chats"
}

// sharingHandler lets the command for choosing chats work with the running bridge.
func sharingHandler(client *whatsmeow.Client, store *MessageStore) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		switch r.Method {
		case http.MethodGet:
			mode, chats, err := store.chatsToShare(client.Store.LIDs)
			if err != nil {
				http.Error(w, err.Error(), http.StatusInternalServerError)
				return
			}
			answerJSON(w, http.StatusOK, sharingList{Mode: mode, Chats: slices.Clip(chats)})
		case http.MethodPost:
			var choice sharingChoice
			if err := json.NewDecoder(r.Body).Decode(&choice); err != nil {
				http.Error(w, "Invalid request format", http.StatusBadRequest)
				return
			}
			left, err := store.share(choice, client.Store.GetAltJID)
			switch {
			case errors.Is(err, errNothingChosen):
				http.Error(w, err.Error(), http.StatusBadRequest)
				return
			case errors.Is(err, errListChanged):
				http.Error(w, err.Error(), http.StatusConflict)
				return
			case err != nil:
				client.Log.Errorf("Failed to change which chats are shared: %v", err)
				http.Error(w, err.Error(), http.StatusInternalServerError)
				return
			}
			go catchUpNow(client, store)
			answerJSON(w, http.StatusOK, sharingDone{left})
		default:
			http.Error(w, "Method not allowed", http.StatusMethodNotAllowed)
		}
	}
}

type sharingList struct {
	Mode  string       `json:"mode"`
	Chats []sharedChat `json:"chats"`
}

type sharingChoice struct {
	All  bool            `json:"all"`
	JIDs []string        `json:"jids"`
	Seen map[string]bool `json:"seen"` // the chats that were in the list, and which of them were shared
}

type sharingDone struct {
	Left bool `json:"left"` // see MessageStore.share
}
