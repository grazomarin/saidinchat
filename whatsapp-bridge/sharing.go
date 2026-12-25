package main

import (
	"cmp"
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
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
	chats sync.Map // the ids of the shared ones
}

func (store *MessageStore) loadSharing() error {
	mode := ""
	if err := store.db.QueryRow("SELECT mode FROM sharing").Scan(&mode); err != nil && !errors.Is(err, sql.ErrNoRows) {
		return err
	}
	rows, err := store.db.Query("SELECT jid FROM chats WHERE shared")
	if err != nil {
		return err
	}
	defer rows.Close()
	store.sharing.mode = mode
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

// shares reports whether messages of this chat are kept. twin gives the other id of a person,
// who may have been chosen under that one. The caller holds sharing.mu.
func (store *MessageStore) shares(chat types.JID, twin func(context.Context, types.JID) (types.JID, error)) bool {
	if store.sharing.mode != shareChosen {
		return true
	}
	if _, shared := store.sharing.chats.Load(chat.String()); shared {
		return true
	}
	other, err := twin(context.Background(), chat)
	if err != nil || other.IsEmpty() {
		return false
	}
	_, shared := store.sharing.chats.Load(other.String())
	return shared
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
		AND CAST(strftime('%s', ?) AS INTEGER) >= CAST(strftime('%s', last_message_time) AS INTEGER)`, id, sender, fromMe, chatJID, at)
	return err
}

// share gives the agent all chats or those with these ids, and deletes what the store holds of
// the others. A chat that is added gets its last messages from the phone, see catchUp.
func (store *MessageStore) share(all bool, jids []string) error {
	chosen, err := json.Marshal(append([]string{}, jids...))
	if err != nil {
		return err
	}
	store.sharing.mu.Lock()
	defer store.sharing.mu.Unlock()
	tx, err := store.db.Begin()
	if err != nil {
		return fmt.Errorf("%w: %w", errNotSaved, err)
	}
	defer tx.Rollback()
	const these = "(SELECT value FROM json_each(?))"
	mode, wasChosen := shareChosen, store.sharing.mode == shareChosen
	type step struct {
		query string
		args  []any
	}
	var steps []step
	if all {
		mode = shareAll
		steps = []step{{"UPDATE chats SET catch_up = COALESCE(catch_up, 0) OR (? AND NOT COALESCE(shared, 0)), shared = 1", []any{wasChosen}}}
	} else {
		steps = []step{
			{"UPDATE chats SET catch_up = COALESCE(catch_up, 0) OR (? AND NOT COALESCE(shared, 0)), shared = 1 WHERE jid IN " + these, []any{wasChosen, string(chosen)}},
			{"UPDATE chats SET shared = 0, catch_up = 0 WHERE jid NOT IN " + these, []any{string(chosen)}},
			{`UPDATE chats SET (last_id, last_sender, last_from_me) = (SELECT id, sender, is_from_me FROM messages WHERE chat_jid = chats.jid
				ORDER BY CAST(strftime('%s', timestamp) AS INTEGER) DESC LIMIT 1)
				WHERE NOT shared AND EXISTS (SELECT 1 FROM messages WHERE chat_jid = chats.jid)`, nil},
			{"DELETE FROM messages WHERE chat_jid IN (SELECT jid FROM chats WHERE NOT shared)", nil},
			{"DELETE FROM pending_deletions WHERE chat_jid NOT IN " + these, []any{string(chosen)}},
		}
	}
	steps = append(steps, step{"INSERT INTO sharing (id, mode) VALUES (1, ?) ON CONFLICT (id) DO UPDATE SET mode = excluded.mode", []any{mode}})
	for _, step := range steps {
		if _, err := tx.Exec(step.query, step.args...); err != nil {
			return fmt.Errorf("%w: %w", errNotSaved, err)
		}
	}
	if err := tx.Commit(); err != nil {
		return fmt.Errorf("%w: %w", errNotSaved, err)
	}
	store.writes.Add(1)
	if err := store.loadSharing(); err != nil {
		return err
	}
	return store.wipeOthers()
}

// wipeOthers removes the files of chats that are not shared, and what the database's log still
// has of their messages.
func (store *MessageStore) wipeOthers() error {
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
	store.forgetLog()
	return failed
}

// forgetLog empties the database's log, where deleted text stays readable for a while. It does
// nothing while the MCP server reads; the log is overwritten later then.
func (store *MessageStore) forgetLog() { store.db.Exec("PRAGMA wal_checkpoint(TRUNCATE)") }

// sharedChat is a chat in the list to choose from. Somebody with two ids is in it once.
type sharedChat struct {
	JIDs     []string  `json:"jids"`
	Name     string    `json:"name"`
	Group    bool      `json:"group"`
	Last     time.Time `json:"last"`
	Shared   bool      `json:"shared"`
	Messages int       `json:"messages"` // that are stored
}

// chatsToShare lists all chats that are known, the newest first.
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
	return mode, chats, nil
}

// labelForChat is the name of a chat, or the number of the person like the phone shows it.
func labelForChat(lids lidMapper, jid types.JID, name string) string {
	if name = strings.TrimSpace(printable(readable(name))); isRealName(name) {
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

// catchUp asks the phone for the last messages of chats that were added to the shared ones: the
// very last, and the 50 before it. They arrive like any others, once the phone is online.
func catchUp(ctx context.Context, client *whatsmeow.Client, store *MessageStore, send func(context.Context, *waE2E.Message) error) error {
	rows, err := store.db.Query(`SELECT jid, last_id, COALESCE(last_sender, ''), COALESCE(last_from_me, 0), COALESCE(CAST(strftime('%s', last_message_time) AS INTEGER), 0)
		FROM chats WHERE catch_up AND last_id IS NOT NULL`)
	if err != nil {
		return err
	}
	var wanted []types.MessageInfo
	for rows.Next() {
		var chat, sender string
		var last types.MessageInfo
		var at int64
		if err := rows.Scan(&chat, &last.ID, &sender, &last.IsFromMe, &at); err != nil {
			rows.Close()
			return err
		}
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
		for _, request := range []*waE2E.Message{
			client.BuildUnavailableMessageRequest(last.Chat, last.Sender, last.ID),
			client.BuildHistorySyncRequest(&last, 50),
		} {
			if err := send(ctx, request); err != nil {
				return fmt.Errorf("failed to ask the phone for the messages of a chat: %w", err)
			}
		}
		if _, err := store.write("UPDATE chats SET catch_up = 0 WHERE jid = ?", last.Chat.String()); err != nil {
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
	err := catchUp(store.life, client, store, func(ctx context.Context, request *waE2E.Message) error {
		_, err := client.SendPeerMessage(ctx, request)
		return err
	})
	if err != nil && store.life.Err() == nil {
		client.Log.Warnf("%v", err)
	}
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
			if err := store.share(choice.All, choice.JIDs); err != nil {
				client.Log.Errorf("Failed to change which chats are shared: %v", err)
				http.Error(w, err.Error(), http.StatusInternalServerError)
				return
			}
			go catchUpNow(client, store)
			answerJSON(w, http.StatusOK, struct{}{})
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
	All  bool     `json:"all"`
	JIDs []string `json:"jids"`
}
