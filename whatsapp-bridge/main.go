package main

import (
	"context"
	cryptorand "crypto/rand"
	"crypto/sha256"
	"crypto/subtle"
	"database/sql"
	"encoding/binary"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math"
	"math/rand"
	"mime"
	"net"
	"net/http"
	"os"
	"os/signal"
	"path/filepath"
	"reflect"
	"regexp"
	"runtime"
	"runtime/debug"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"time"
	"unicode"
	"unicode/utf8"

	"github.com/mattn/go-isatty"
	"modernc.org/sqlite" // pure Go, so building needs no C compiler
	sqlite3 "modernc.org/sqlite/lib"

	"bytes"

	"go.mau.fi/whatsmeow"
	"go.mau.fi/whatsmeow/appstate"
	waProto "go.mau.fi/whatsmeow/binary/proto"
	"go.mau.fi/whatsmeow/proto/waE2E"
	"go.mau.fi/whatsmeow/proto/waHistorySync"
	"go.mau.fi/whatsmeow/proto/waMmsRetry"
	"go.mau.fi/whatsmeow/proto/waWeb"
	waStore "go.mau.fi/whatsmeow/store"
	"go.mau.fi/whatsmeow/store/sqlstore"
	"go.mau.fi/whatsmeow/types"
	"go.mau.fi/whatsmeow/types/events"
	"go.mau.fi/whatsmeow/util/keys"
	waLog "go.mau.fi/whatsmeow/util/log"
	"google.golang.org/protobuf/proto"
)

// Message represents a chat message for our client
type Message struct {
	Time      time.Time
	Sender    string
	Content   string
	IsFromMe  bool
	MediaType string
	Filename  string
}

// Database handler for storing message history
type MessageStore struct {
	db *sql.DB
	// When WhatsApp was last asked for the name of a group, by group.
	groupsAsked sync.Map
	// How often something was written, and how many parts of the history were stored.
	writes, histories atomic.Int64

	sharing sharing

	// life ends with the store. using is held by what works with it in the background.
	life  context.Context
	end   context.CancelFunc
	using sync.RWMutex
}

// begin is for work in the background, which has to call done. It returns false once the
// store ends: its folder may get the messages of another account then.
func (store *MessageStore) begin() bool { return store.life.Err() == nil && store.using.TryRLock() }

func (store *MessageStore) done() { store.using.RUnlock() }

// finish cuts short what still works with the store and waits until nothing does. Ten seconds
// have to be enough: Ctrl+C waits for it, too.
func (store *MessageStore) finish() {
	store.end()
	for start := time.Now(); !store.using.TryLock() && time.Since(start) < 10*time.Second; { // for good
		time.Sleep(10 * time.Millisecond)
	}
}

// storeDir holds the messages, the media and the WhatsApp login. whatsapp.py in
// the MCP server reads the same setting.
func storeDir() string {
	if dir := os.Getenv("WHATSAPP_STORE"); dir != "" {
		return dir
	}
	return "store"
}

// makeStoreDir also closes a folder that older versions left readable by every
// user of the computer.
func makeStoreDir() error {
	if dir := os.Getenv("WHATSAPP_STORE"); dir != "" && !filepath.IsAbs(dir) {
		return fmt.Errorf("WHATSAPP_STORE must be a full path, not %q: the MCP server runs in another folder and would look elsewhere", dir)
	}
	if err := os.MkdirAll(storeDir(), 0o700); err != nil {
		return err
	}
	return os.Chmod(storeDir(), 0o700)
}

// storeDSN is the SQLite address of a file in the store. _time_format keeps times
// in the form that existing stores and the MCP server use. WAL: someone reading does not
// hold up an arriving message, and saving waits far less for the disk. In the other mode a
// busy disk can keep a file locked until _busy_timeout, which stops the bridge.
func storeDSN(file string) string {
	path := filepath.ToSlash(filepath.Join(storeDir(), file))
	return "file:" + strings.NewReplacer("%", "%25", "?", "%3f", "#", "%23").Replace(path) +
		"?_foreign_keys=on&_busy_timeout=10000&_time_format=sqlite&_journal_mode=WAL"
}

// openSession opens the login of the linked device. Its transactions read before they
// write, and without _txlock two of them at a time fail with "database is locked".
func openSession(log waLog.Logger) (*sqlstore.Container, error) {
	return sqlstore.New(context.Background(), "sqlite", sessionDSN(), log)
}

// sessionDSN overwrites what is deleted, see tidySession.
func sessionDSN() string {
	return storeDSN("whatsapp.db") + "&_txlock=immediate&_pragma=secure_delete(1)"
}

// apiToken returns the token that every call to the API must carry, and makes one
// on the first start. whatsapp.py in the MCP server reads the same file.
func apiToken() (string, error) {
	path := apiTokenFile()
	kept, err := os.ReadFile(path)
	if err != nil && !errors.Is(err, os.ErrNotExist) {
		return "", err
	}
	token := strings.TrimSpace(string(kept))
	if token == "" {
		random := make([]byte, 32)
		if _, err := cryptorand.Read(random); err != nil {
			return "", err
		}
		token = hex.EncodeToString(random)
		if err := os.WriteFile(path, []byte(token), 0o600); err != nil {
			return "", err
		}
	}
	return token, os.Chmod(path, 0o600)
}

func apiTokenFile() string {
	return filepath.Join(storeDir(), "api-token")
}

// Initialize message store
func NewMessageStore() (*MessageStore, error) {
	if err := makeStoreDir(); err != nil {
		return nil, fmt.Errorf("failed to create store directory: %v", err)
	}

	// Open SQLite database for messages
	db, err := sql.Open("sqlite", storeDSN("messages.db"))
	if err != nil {
		return nil, fmt.Errorf("failed to open message database: %v", err)
	}
	// Writers in this process queue up here instead of failing with "database is
	// locked", which would lose the message. So never hold rows open across another query.
	db.SetMaxOpenConns(1)

	// Create tables if they don't exist
	_, err = db.Exec(`
		CREATE TABLE IF NOT EXISTS chats (
			jid TEXT PRIMARY KEY,
			name TEXT,
			last_message_time TIMESTAMP
		);
		
		CREATE TABLE IF NOT EXISTS messages (
			id TEXT,
			chat_jid TEXT,
			sender TEXT,
			content TEXT,
			timestamp TIMESTAMP,
			is_from_me BOOLEAN,
			media_type TEXT,
			filename TEXT,
			url TEXT,
			direct_path TEXT,
			media_key BLOB,
			file_sha256 BLOB,
			file_enc_sha256 BLOB,
			file_length INTEGER,
			status TEXT,
			PRIMARY KEY (id, chat_jid),
			FOREIGN KEY (chat_jid) REFERENCES chats(jid)
		);

		CREATE INDEX IF NOT EXISTS messages_by_chat ON messages(chat_jid);

		CREATE TABLE IF NOT EXISTS pending_history (
			id TEXT PRIMARY KEY,
			notification BLOB
		);

		CREATE TABLE IF NOT EXISTS pending_deletions (
			id TEXT,
			chat_jid TEXT,
			author TEXT,
			PRIMARY KEY (id, chat_jid, author)
		);

		CREATE TABLE IF NOT EXISTS passed_over ( -- see passOver
			chat_jid TEXT NOT NULL,
			id TEXT NOT NULL,
			sender TEXT NOT NULL,
			from_me BOOLEAN NOT NULL,
			at INTEGER NOT NULL,
			deleted BOOLEAN NOT NULL DEFAULT 0,
			PRIMARY KEY (chat_jid, id)
		);

		CREATE TABLE IF NOT EXISTS owner (
			id INTEGER PRIMARY KEY CHECK (id = 1),
			account TEXT NOT NULL
		);

		CREATE TABLE IF NOT EXISTS sharing (
			id INTEGER PRIMARY KEY CHECK (id = 1),
			mode TEXT NOT NULL,
			wipe BOOLEAN NOT NULL DEFAULT 0
		);

		PRAGMA secure_delete = ON; -- so that nobody can read what was deleted
	`)
	if err != nil {
		db.Close()
		return nil, fmt.Errorf("failed to create tables: %v", err)
	}

	// Add what databases created by older versions lack. A fresh DB already has
	// these columns from CREATE TABLE above, so ignore the "duplicate column name"
	// error that ALTER then returns.
	for _, column := range []string{"messages ADD COLUMN direct_path TEXT", "messages ADD COLUMN status TEXT",
		"chats ADD COLUMN shared INTEGER", "chats ADD COLUMN catch_up INTEGER", "chats ADD COLUMN since INTEGER"} { // see sharing.go
		if _, err := db.Exec("ALTER TABLE " + column); err != nil && !strings.Contains(err.Error(), "duplicate column name") {
			db.Close()
			return nil, fmt.Errorf("failed to change the table %s: %v", column, err)
		}
	}

	// Older versions also kept the server or the device of a sender.
	for _, rest := range []string{"@", ":"} {
		if _, err := db.Exec("UPDATE messages SET sender = substr(sender, 1, instr(sender, ?) - 1) WHERE instr(sender, ?) > 1", rest, rest); err != nil {
			db.Close()
			return nil, fmt.Errorf("failed to shorten the senders: %v", err)
		}
	}

	store := &MessageStore{db: db}
	store.life, store.end = context.WithCancel(context.Background())
	if err := store.loadSharing(); err != nil {
		db.Close()
		return nil, fmt.Errorf("failed to read which chats are shared: %v", err)
	}
	store.wipe() // The last run may have ended before everything was gone.
	store.keepClean()
	return store, nil
}

// Close the database connection
func (store *MessageStore) Close() error {
	store.end()
	if store.sharingMode() == shareChosen {
		tidySession(false) // the next minute of keepClean does not come
	}
	return store.db.Close()
}

// Owner returns the number of the account whose messages these are, "" if it is not known:
// earlier versions did not note it.
func (store *MessageStore) Owner() (account string, err error) {
	err = store.db.QueryRow("SELECT account FROM owner").Scan(&account)
	if errors.Is(err, sql.ErrNoRows) {
		err = nil
	}
	return account, err
}

// BelongsTo notes the owner. Whoever has messages here stays the owner. Anyone else loses the
// store to the new account, with the chats and the history that were only announced.
func (store *MessageStore) BelongsTo(account string) error {
	owner, err := store.Owner()
	if err != nil || owner == account {
		return err
	}
	if owner != "" {
		for _, change := range []string{"DELETE FROM pending_history", "DELETE FROM pending_deletions", "DELETE FROM passed_over", "DELETE FROM chats",
			"UPDATE sharing SET mode = 'asking', wipe = 0"} {
			if _, err := store.write(change + " WHERE NOT EXISTS (SELECT 1 FROM messages)"); err != nil {
				return err
			}
		}
		store.sharing.mu.Lock()
		err := store.loadSharing()
		store.sharing.mu.Unlock()
		if err != nil {
			return err
		}
	}
	_, err = store.write(`INSERT INTO owner (id, account) VALUES (1, ?)
		ON CONFLICT DO UPDATE SET account = excluded.account WHERE NOT EXISTS (SELECT 1 FROM messages)`, account)
	return err
}

// errNotSaved is about the database and not about one message: the next message would be
// lost, too.
var errNotSaved = errors.New("cannot save messages")

// refused reports whether the database turned down these values only. They would fail
// again after every restart, so they must not stop the bridge.
func refused(err error) bool {
	var failure *sqlite.Error
	return errors.As(err, &failure) && failure.Code()&0xff == sqlite3.SQLITE_CONSTRAINT
}

func readable(text string) string { return strings.ToValidUTF8(text, "\uFFFD") }

// write is the way into the database for everything that arrives or is sent. Text from
// other people can be cut in the middle of a character, and the MCP server cannot read
// a row that holds such text.
func (store *MessageStore) write(query string, args ...any) (sql.Result, error) {
	for i, arg := range args {
		if text, ok := arg.(string); ok {
			args[i] = readable(text)
		}
	}
	result, err := store.db.Exec(query, args...)
	if err != nil && !refused(err) {
		err = fmt.Errorf("%w: %w", errNotSaved, err)
	}
	store.writes.Add(1)
	return result, err
}

// Store a chat in the database.
// last_message_time only ever ADVANCES: an out-of-order or history-sync write
// must not move a chat's newest-activity time backward. Stored times carry the
// offset of the zone the bridge ran in, so they are compared as instants, not
// as text.
func (store *MessageStore) StoreChat(jid, name string, lastMessageTime time.Time) error {
	_, err := store.write(
		`INSERT INTO chats (jid, name, last_message_time) VALUES (?, ?, ?)
		 ON CONFLICT(jid) DO UPDATE SET
			name = excluded.name,
			last_message_time = CASE
				WHEN chats.last_message_time IS NULL
					OR CAST(strftime('%s', excluded.last_message_time) AS INTEGER) > CAST(strftime('%s', chats.last_message_time) AS INTEGER)
				THEN excluded.last_message_time ELSE chats.last_message_time END`,
		jid, name, lastMessageTime,
	)
	return err
}

// Store a message in the database
func (store *MessageStore) StoreMessage(id, chatJID, sender, content string, timestamp time.Time, isFromMe bool,
	mediaType, filename, url, directPath string, mediaKey, fileSHA256, fileEncSHA256 []byte, fileLength uint64) error {
	// Only store if there's actual content or media
	if content == "" && mediaType == "" {
		return nil
	}

	// The sender declares the size, and SQLite holds no larger number.
	if fileLength > math.MaxInt64 {
		fileLength = math.MaxInt64
	}

	// Whoever sends a message chooses its id, so a second message with the same id
	// may only replace one by the same sender.
	//
	// Not INSERT OR REPLACE: that drops the row, and with it the transcription
	// column the MCP server (transcribe.py) adds and owns. An existing filename is
	// kept because the media was saved to disk under it, and the text of an edited
	// or deleted message because this may be the original arriving again.
	result, err := store.write(
		`INSERT INTO messages
		(id, chat_jid, sender, content, timestamp, is_from_me, media_type, filename, url, direct_path, media_key, file_sha256, file_enc_sha256, file_length)
		VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)
		ON CONFLICT(id, chat_jid) DO UPDATE SET
			sender = excluded.sender,
			content = CASE WHEN COALESCE(messages.status, '') != '' THEN messages.content ELSE excluded.content END,
			timestamp = excluded.timestamp,
			is_from_me = excluded.is_from_me,
			media_type = excluded.media_type,
			filename = CASE WHEN COALESCE(messages.filename, '') != '' THEN messages.filename ELSE excluded.filename END,
			url = excluded.url,
			direct_path = excluded.direct_path,
			media_key = excluded.media_key,
			file_sha256 = excluded.file_sha256,
			file_enc_sha256 = excluded.file_enc_sha256,
			file_length = excluded.file_length
		WHERE messages.is_from_me = excluded.is_from_me AND messages.sender IN (excluded.sender, ?)`,
		id, chatJID, sender, content, timestamp, isFromMe, mediaType, filename, url, directPath, mediaKey, fileSHA256, fileEncSHA256, fileLength,
		unknownSender(chatJID, sender),
	)
	if err != nil {
		return err
	}
	if n, err := result.RowsAffected(); err != nil || n > 0 {
		return err
	}
	// The same file is the same message, by someone whose two ids are not known to
	// belong together yet. Its address may have expired since.
	found, err := store.changeMessage("UPDATE messages SET url = ?, direct_path = ? WHERE id = ? AND chat_jid = ? AND file_sha256 = ? AND media_key = ?",
		url, directPath, id, chatJID, fileSHA256, mediaKey)
	if err == nil && !found {
		err = fmt.Errorf("message id %s is already stored for a message from someone else", id)
	}
	return err
}

// unknownSender is what the sender column holds for a message whose author was
// not known: the group's own id. Its author may claim such a message.
func unknownSender(chatJID, sender string) string {
	if strings.HasSuffix(chatJID, "@"+types.GroupServer) {
		return bareUser(chatJID)
	}
	return sender
}

// EditMessage gives a stored message its new text and reports whether there was
// such a message by this sender. A deleted message stays as it was.
func (store *MessageStore) EditMessage(id, chatJID, sender, content string, isFromMe bool) (bool, error) {
	return store.changeMessage(`UPDATE messages SET
			sender = ?,
			content = CASE WHEN status = 'deleted' THEN content ELSE ? END,
			status = CASE WHEN status = 'deleted' THEN status ELSE 'edited' END
		WHERE id = ? AND chat_jid = ? AND sender IN (?, ?) AND is_from_me = ?`,
		sender, content, id, chatJID, sender, unknownSender(chatJID, sender), isFromMe)
}

// MarkDeleted keeps the text: the message was here, and someone may have acted on it.
func (store *MessageStore) MarkDeleted(id, chatJID, sender string) (bool, error) {
	return store.changeMessage("UPDATE messages SET sender = ?, status = 'deleted' WHERE id = ? AND chat_jid = ? AND sender IN (?, ?)",
		sender, id, chatJID, sender, unknownSender(chatJID, sender))
}

func (store *MessageStore) changeMessage(query string, args ...any) (bool, error) {
	result, err := store.write(query, args...)
	if err != nil {
		return false, err
	}
	n, err := result.RowsAffected()
	return n > 0, err
}

// RenameChat changes the name of a chat that is already stored.
func (store *MessageStore) RenameChat(jid, name string) error {
	_, err := store.write("UPDATE chats SET name = ? WHERE jid = ?", name, jid)
	return err
}

// Get messages from a chat
func (store *MessageStore) GetMessages(chatJID string, limit int) ([]Message, error) {
	rows, err := store.db.Query(
		"SELECT sender, content, timestamp, is_from_me, media_type, filename FROM messages WHERE chat_jid = ? ORDER BY timestamp DESC LIMIT ?",
		chatJID, limit,
	)
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	var messages []Message
	for rows.Next() {
		var msg Message
		var timestamp time.Time
		err := rows.Scan(&msg.Sender, &msg.Content, &timestamp, &msg.IsFromMe, &msg.MediaType, &msg.Filename)
		if err != nil {
			return nil, err
		}
		msg.Time = timestamp
		messages = append(messages, msg)
	}

	return messages, nil
}

// Get all chats
func (store *MessageStore) GetChats() (map[string]time.Time, error) {
	rows, err := store.db.Query("SELECT jid, last_message_time FROM chats ORDER BY last_message_time DESC")
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	chats := make(map[string]time.Time)
	for rows.Next() {
		var jid string
		var lastMessageTime time.Time
		err := rows.Scan(&jid, &lastMessageTime)
		if err != nil {
			return nil, err
		}
		chats[jid] = lastMessageTime
	}

	return chats, nil
}

// Extract text content from a message
func extractTextContent(msg *waProto.Message) string {
	if msg == nil {
		return ""
	}

	if text := msg.GetConversation(); text != "" {
		return text
	} else if extendedText := msg.GetExtendedTextMessage(); extendedText != nil {
		return extendedText.GetText()
	}

	// Captions. The live path has unwrapped DocumentWithCaptionMessage already;
	// history sync has not.
	if inner := msg.GetDocumentWithCaptionMessage().GetMessage(); inner != nil {
		msg = inner
	}
	if img := msg.GetImageMessage(); img != nil {
		return img.GetCaption()
	} else if vid := msg.GetVideoMessage(); vid != nil {
		return vid.GetCaption()
	} else if doc := msg.GetDocumentMessage(); doc != nil {
		return doc.GetCaption()
	}
	return placeholderText(msg)
}

// placeholderText stands in for a message that has neither text nor a file, so
// that the chat does not look complete without it. Reactions are left out.
func placeholderText(msg *waProto.Message) string {
	if inner := msg.GetPollCreationMessageV4().GetMessage(); inner != nil {
		msg = inner
	}
	for _, poll := range []*waProto.PollCreationMessage{msg.GetPollCreationMessage(), msg.GetPollCreationMessageV2(),
		msg.GetPollCreationMessageV3(), msg.GetPollCreationMessageV5(), msg.GetPollCreationMessageV6()} {
		if poll != nil {
			return placeholder("poll", poll.GetName())
		}
	}
	if place := msg.GetLocationMessage(); place != nil {
		return placeholder("location", place.GetName(), place.GetAddress(),
			fmt.Sprintf("%.5f, %.5f", place.GetDegreesLatitude(), place.GetDegreesLongitude()))
	} else if place := msg.GetLiveLocationMessage(); place != nil {
		return placeholder("live location", place.GetCaption())
	} else if contact := msg.GetContactMessage(); contact != nil {
		return placeholder("contact", contact.GetDisplayName())
	} else if contacts := msg.GetContactsArrayMessage(); contacts != nil {
		var names []string
		for _, contact := range contacts.GetContacts() {
			names = append(names, contact.GetDisplayName())
		}
		return placeholder("contacts", strings.Join(names, ", "), contacts.GetDisplayName())
	} else if event := msg.GetEventMessage(); event != nil {
		return placeholder("event", event.GetName())
	} else if invite := msg.GetGroupInviteMessage(); invite != nil {
		return placeholder("group invite", invite.GetGroupName())
	} else if buttons := msg.GetButtonsMessage(); buttons != nil {
		return placeholder("message with buttons", buttons.GetContentText(), buttons.GetText())
	} else if template := msg.GetTemplateMessage(); template != nil {
		return placeholder("message with buttons",
			template.GetHydratedTemplate().GetHydratedContentText(),
			template.GetHydratedFourRowTemplate().GetHydratedContentText(),
			template.GetInteractiveMessageTemplate().GetBody().GetText())
	} else if interactive := msg.GetInteractiveMessage(); interactive != nil {
		return placeholder("message with buttons", interactive.GetBody().GetText(), interactive.GetHeader().GetTitle())
	} else if list := msg.GetListMessage(); list != nil {
		return placeholder("message with buttons", list.GetDescription(), list.GetTitle())
	} else if reply := msg.GetButtonsResponseMessage(); reply != nil {
		return placeholder("chose", reply.GetSelectedDisplayText())
	} else if reply := msg.GetTemplateButtonReplyMessage(); reply != nil {
		return placeholder("chose", reply.GetSelectedDisplayText())
	} else if reply := msg.GetListResponseMessage(); reply != nil {
		return placeholder("chose", reply.GetTitle(), reply.GetDescription())
	} else if reply := msg.GetInteractiveResponseMessage(); reply != nil {
		return placeholder("chose", reply.GetBody().GetText())
	} else if product := msg.GetProductMessage(); product != nil {
		return placeholder("product", product.GetProduct().GetTitle(), product.GetBody())
	} else if order := msg.GetOrderMessage(); order != nil {
		return placeholder("order", order.GetOrderTitle(), order.GetMessage())
	} else if invoice := msg.GetInvoiceMessage(); invoice != nil {
		return placeholder("invoice", invoice.GetNote())
	} else if request := msg.GetRequestPaymentMessage(); request != nil {
		return placeholder("payment request", extractTextContent(request.GetNoteMessage()))
	} else if payment := msg.GetSendPaymentMessage(); payment != nil {
		return placeholder("payment", extractTextContent(payment.GetNoteMessage()))
	} else if stickers := msg.GetStickerPackMessage(); stickers != nil {
		return placeholder("sticker pack", stickers.GetName())
	} else if msg.GetCallLogMesssage() != nil {
		return placeholder("call")
	} else if call := msg.GetScheduledCallCreationMessage(); call != nil {
		return placeholder("planned call", call.GetTitle())
	} else if msg.GetHighlyStructuredMessage() != nil {
		return placeholder("business message")
	} else if msg.GetRichResponseMessage() != nil {
		return placeholder("AI answer")
	}
	return ""
}

// placeholder is "[kind: detail]" with the first detail that is known.
func placeholder(kind string, details ...string) string {
	for _, detail := range details {
		if detail != "" {
			return "[" + kind + ": " + detail + "]"
		}
	}
	return "[" + kind + "]"
}

// SendMessageResponse represents the response for the send message API
type SendMessageResponse struct {
	Success bool   `json:"success"`
	Message string `json:"message"`
}

// SendMessageRequest represents the request body for the send message API
type SendMessageRequest struct {
	Recipient string `json:"recipient"`
	Message   string `json:"message"`
	MediaPath string `json:"media_path,omitempty"`
}

// readFileToSend reads a file, unless it lies directly in the store folder under
// whatever name or link: the login, the messages and the API token are there.
// Media is one folder further down and may be forwarded.
func readFileToSend(path string) ([]byte, error) {
	// Compared before the file is opened: closing a second handle on a database
	// drops the locks SQLite holds on it.
	file, err := os.Stat(path)
	if err != nil {
		return nil, err
	}
	entries, err := os.ReadDir(storeDir())
	if err != nil {
		return nil, err
	}
	for _, entry := range entries {
		kept, err := os.Stat(filepath.Join(storeDir(), entry.Name()))
		if err == nil && os.SameFile(file, kept) {
			return nil, fmt.Errorf("%s belongs to the bridge's own store and is never sent", path)
		}
	}
	return os.ReadFile(path)
}

// documentToSend gives a file its own name and type; without them it arrives as
// an unnamed .bin file.
func documentToSend(path, caption string, upload whatsmeow.UploadResponse) *waProto.DocumentMessage {
	name := lastPathPart(path)
	mimeType := mime.TypeByExtension(filepath.Ext(name))
	if mimeType == "" {
		mimeType = "application/octet-stream"
	}
	return &waProto.DocumentMessage{
		FileName:      proto.String(name),
		Title:         proto.String(name),
		Caption:       proto.String(caption),
		Mimetype:      proto.String(mimeType),
		URL:           &upload.URL,
		DirectPath:    &upload.DirectPath,
		MediaKey:      upload.MediaKey,
		FileEncSHA256: upload.FileEncSHA256,
		FileSHA256:    upload.FileSHA256,
		FileLength:    &upload.FileLength,
	}
}

// Function to send a WhatsApp message
func sendWhatsAppMessage(client *whatsmeow.Client, messageStore *MessageStore, recipient string, message string, mediaPath string) (bool, string) {
	// Create JID for recipient
	var recipientJID types.JID
	var err error

	// Check if recipient is a JID
	isJID := strings.Contains(recipient, "@")

	if isJID {
		// Parse the JID string
		recipientJID, err = types.ParseJID(recipient)
		if err != nil {
			return false, fmt.Sprintf("Error parsing JID: %v", err)
		}
	} else {
		// Create JID from phone number
		recipientJID = types.JID{
			User:   recipient,
			Server: "s.whatsapp.net", // For personal chats
		}
	}

	messageStore.sharing.mu.RLock()
	shared, err := messageStore.shares(recipientJID, client.Store.GetAltJID)
	messageStore.sharing.mu.RUnlock()
	if err != nil {
		return false, fmt.Sprintf("Not sent: %v", err)
	}
	if !shared {
		return false, notShared(runtime.GOOS)
	}
	if !client.IsConnected() {
		return false, "Not connected to WhatsApp"
	}

	msg := &waProto.Message{}

	// Check if we have media to send
	if mediaPath != "" {
		// Read media file
		mediaData, err := readFileToSend(mediaPath)
		if err != nil {
			return false, fmt.Sprintf("Error reading media file: %v", err)
		}

		// Determine media type and mime type based on file extension
		fileExt := strings.ToLower(mediaPath[strings.LastIndex(mediaPath, ".")+1:])
		var mediaType whatsmeow.MediaType
		var mimeType string

		// Handle different media types
		switch fileExt {
		// Image types
		case "jpg", "jpeg":
			mediaType = whatsmeow.MediaImage
			mimeType = "image/jpeg"
		case "png":
			mediaType = whatsmeow.MediaImage
			mimeType = "image/png"
		case "gif":
			mediaType = whatsmeow.MediaImage
			mimeType = "image/gif"
		case "webp":
			mediaType = whatsmeow.MediaImage
			mimeType = "image/webp"

		// Audio types
		case "ogg":
			mediaType = whatsmeow.MediaAudio
			mimeType = "audio/ogg; codecs=opus"

		// Video types
		case "mp4":
			mediaType = whatsmeow.MediaVideo
			mimeType = "video/mp4"
		case "avi":
			mediaType = whatsmeow.MediaVideo
			mimeType = "video/avi"
		case "mov":
			mediaType = whatsmeow.MediaVideo
			mimeType = "video/quicktime"

		// Document types (for any other file type)
		default:
			mediaType = whatsmeow.MediaDocument // documentToSend finds the mime type
		}

		// Upload media to WhatsApp servers
		resp, err := client.Upload(messageStore.life, mediaData, mediaType)
		if err != nil {
			return false, fmt.Sprintf("Error uploading media: %v", err)
		}

		// Create the appropriate message type based on media type
		switch mediaType {
		case whatsmeow.MediaImage:
			msg.ImageMessage = &waProto.ImageMessage{
				Caption:       proto.String(message),
				Mimetype:      proto.String(mimeType),
				URL:           &resp.URL,
				DirectPath:    &resp.DirectPath,
				MediaKey:      resp.MediaKey,
				FileEncSHA256: resp.FileEncSHA256,
				FileSHA256:    resp.FileSHA256,
				FileLength:    &resp.FileLength,
			}
		case whatsmeow.MediaAudio:
			// Handle ogg audio files
			var seconds uint32 = 30 // Default fallback
			var waveform []byte = nil

			// Try to analyze the ogg file
			if strings.Contains(mimeType, "ogg") {
				analyzedSeconds, analyzedWaveform, err := analyzeOggOpus(mediaData)
				if err == nil {
					seconds = analyzedSeconds
					waveform = analyzedWaveform
				} else {
					return false, fmt.Sprintf("Failed to analyze Ogg Opus file: %v", err)
				}
			} else {
				say("Not an Ogg Opus file: %s\n", mimeType)
			}

			msg.AudioMessage = &waProto.AudioMessage{
				Mimetype:      proto.String(mimeType),
				URL:           &resp.URL,
				DirectPath:    &resp.DirectPath,
				MediaKey:      resp.MediaKey,
				FileEncSHA256: resp.FileEncSHA256,
				FileSHA256:    resp.FileSHA256,
				FileLength:    &resp.FileLength,
				Seconds:       proto.Uint32(seconds),
				PTT:           proto.Bool(true),
				Waveform:      waveform,
			}
		case whatsmeow.MediaVideo:
			msg.VideoMessage = &waProto.VideoMessage{
				Caption:       proto.String(message),
				Mimetype:      proto.String(mimeType),
				URL:           &resp.URL,
				DirectPath:    &resp.DirectPath,
				MediaKey:      resp.MediaKey,
				FileEncSHA256: resp.FileEncSHA256,
				FileSHA256:    resp.FileSHA256,
				FileLength:    &resp.FileLength,
			}
		case whatsmeow.MediaDocument:
			msg.DocumentMessage = documentToSend(mediaPath, message, resp)
		}
	} else {
		msg.Conversation = proto.String(message)
	}

	ok, said := deliverMessage(client, messageStore, recipientJID, recipient, msg, sentChatName(client, messageStore), client.Store.GetAltJID, client.Log)
	go catchUpNow(client, messageStore) // see closeGap
	return ok, said
}

type messageSender interface {
	SendMessage(ctx context.Context, to types.JID, message *waProto.Message, extra ...whatsmeow.SendRequestExtra) (whatsmeow.SendResponse, error)
}

// deliverMessage sends msg and records it in the local history. WhatsApp does
// not echo a message back to the device that sent it, so no event will store it.
// A failed write still reports success: the message is already delivered, and a
// failure would invite a resend.
func deliverMessage(sender messageSender, store *MessageStore, to types.JID, recipient string, msg *waProto.Message,
	chatName func(types.JID) string, twin twinOf, logger waLog.Logger) (bool, string) {
	resp, err := sender.SendMessage(store.life, to, msg)
	if err != nil {
		return false, fmt.Sprintf("Error sending message: %v", err)
	}

	if err := recordSentMessage(store, resp, msg, chatName, twin); err != nil {
		logger.Warnf("Sent message %s to %s but failed to store it: %v", resp.ID, resp.Chat, err)
		return true, fmt.Sprintf("Message sent to %s, but it was not saved to the local history: %v", recipient, err)
	}
	at := resp.Timestamp
	if at.IsZero() {
		at = time.Now()
	}
	if _, err := store.closeGap(resp.Chat, twin, passedOver{id: resp.ID, sender: resp.Sender.ToNonAD().String(), fromMe: true, at: at}); err != nil {
		logger.Warnf("Failed to look for messages that are missing: %v", err)
	}
	return true, fmt.Sprintf("Message sent to %s (saved in chat %s as %s)", recipient, resp.Chat, resp.ID)
}

// recordSentMessage files the message under resp.Chat, not the requested
// recipient: whatsmeow sends a phone-number recipient to its LID, and the rest of
// that conversation is stored under the LID.
// sentChatName names the chat a send lands in, by the same lookup received
// messages use.
func sentChatName(client *whatsmeow.Client, store *MessageStore) func(types.JID) string {
	return func(jid types.JID) string {
		return GetChatName(client, store, jid, jid.String(), nil, "")
	}
}

func recordSentMessage(store *MessageStore, resp whatsmeow.SendResponse, msg *waProto.Message, chatName func(types.JID) string, twin twinOf) error {
	// Zero when the server's ack carries no timestamp.
	timestamp := resp.Timestamp
	if timestamp.IsZero() {
		timestamp = time.Now().Truncate(time.Second)
	}

	content := extractTextContent(msg)
	mediaType, filename, url, directPath, mediaKey, fileSHA256, fileEncSHA256, fileLength := extractMediaInfo(msg)
	if mediaType != "" {
		filename = uniqueMediaFilename(resp.ID, filename)
	}

	chatJID, name := resp.Chat.String(), chatName(resp.Chat)
	store.sharing.mu.RLock()
	defer store.sharing.mu.RUnlock()
	shared, err := store.shares(resp.Chat, twin)
	if err != nil {
		return err
	}
	if err := store.StoreChat(chatJID, name, timestamp); err != nil {
		return err
	}
	if !shared { // somebody has taken the chat out while the message was on its way
		return store.passOver(resp.Chat, twin, passedOver{id: resp.ID, sender: resp.Sender.ToNonAD().String(), fromMe: true, at: timestamp})
	}
	if err := store.markShared(chatJID); err != nil {
		return err
	}
	return store.StoreMessage(resp.ID, chatJID, resp.Sender.User, content, timestamp, true,
		mediaType, filename, url, directPath, mediaKey, fileSHA256, fileEncSHA256, fileLength)
}

// Extract media info from a message
func extractMediaInfo(msg *waProto.Message) (mediaType string, filename string, url string, directPath string, mediaKey []byte, fileSHA256 []byte, fileEncSHA256 []byte, fileLength uint64) {
	if msg == nil {
		return "", "", "", "", nil, nil, nil, 0
	}
	// See extractTextContent.
	if inner := msg.GetDocumentWithCaptionMessage().GetMessage(); inner != nil {
		msg = inner
	}

	// Check for image message
	if img := msg.GetImageMessage(); img != nil {
		return "image", "image_" + time.Now().Format("20060102_150405") + ".jpg",
			img.GetURL(), img.GetDirectPath(), img.GetMediaKey(), img.GetFileSHA256(), img.GetFileEncSHA256(), img.GetFileLength()
	}

	// Check for video message; a round video note is a video of its own kind
	vid := msg.GetVideoMessage()
	if vid == nil {
		vid = msg.GetPtvMessage()
	}
	if vid != nil {
		return "video", "video_" + time.Now().Format("20060102_150405") + ".mp4",
			vid.GetURL(), vid.GetDirectPath(), vid.GetMediaKey(), vid.GetFileSHA256(), vid.GetFileEncSHA256(), vid.GetFileLength()
	}

	// Check for audio message
	if aud := msg.GetAudioMessage(); aud != nil {
		return "audio", "audio_" + time.Now().Format("20060102_150405") + ".ogg",
			aud.GetURL(), aud.GetDirectPath(), aud.GetMediaKey(), aud.GetFileSHA256(), aud.GetFileEncSHA256(), aud.GetFileLength()
	}

	// Check for document message
	if doc := msg.GetDocumentMessage(); doc != nil {
		filename := doc.GetFileName()
		if filename == "" {
			filename = "document_" + time.Now().Format("20060102_150405")
		}
		return "document", filename,
			doc.GetURL(), doc.GetDirectPath(), doc.GetMediaKey(), doc.GetFileSHA256(), doc.GetFileEncSHA256(), doc.GetFileLength()
	}

	// Check for sticker message (downloaded as an image on WhatsApp's CDN)
	if sticker := msg.GetStickerMessage(); sticker != nil {
		return "sticker", "sticker_" + time.Now().Format("20060102_150405") + ".webp",
			sticker.GetURL(), sticker.GetDirectPath(), sticker.GetMediaKey(), sticker.GetFileSHA256(), sticker.GetFileEncSHA256(), sticker.GetFileLength()
	}

	return "", "", "", "", nil, nil, nil, 0
}

// bareUser returns the user part of a JID string (everything before the first
// '@'). The sender column stores the bare user everywhere.
func bareUser(jid string) string {
	if i := strings.IndexByte(jid, '@'); i >= 0 {
		return jid[:i]
	}
	return jid
}

// sanitizeFilenameComponent replaces every character that isn't alphanumeric,
// '-' or '_' with '_' so a value can be safely embedded in a filesystem path.
func sanitizeFilenameComponent(s string) string {
	return strings.Map(func(r rune) rune {
		switch {
		case r >= 'a' && r <= 'z', r >= 'A' && r <= 'Z', r >= '0' && r <= '9', r == '-', r == '_':
			return r
		default:
			return '_'
		}
	}, s)
}

// uniqueMediaFilename prefixes a media filename with the (sanitized) message ID
// so distinct messages processed within the same wall-clock second don't collide
// on the timestamp-based name from extractMediaInfo. An empty id or filename is
// returned unchanged.
func uniqueMediaFilename(messageID, filename string) string {
	if filename == "" || messageID == "" {
		return filename
	}
	return sanitizeFilenameComponent(messageID) + "_" + plainFilename(filename)
}

// printable drops control characters: names and message ids are chosen by other
// people, and a terminal obeys some of these characters.
func printable(s string) string {
	return strings.Map(func(r rune) rune {
		if unicode.IsControl(r) {
			return -1
		}
		return r
	}, s)
}

// plainFilename makes a file name chosen by whoever sent the document safe to
// create on Linux, macOS and Windows: no folders, no reserved characters, and
// short enough for a file system that allows 255 bytes.
func plainFilename(name string) string {
	name = lastPathPart(name)
	name = strings.Map(func(r rune) rune {
		if unicode.IsControl(r) || strings.ContainsRune(`<>:"|?*`, r) {
			return '_'
		}
		return r
	}, strings.ToValidUTF8(name, "_"))
	name = strings.TrimRight(name, ". ")
	if name == "" {
		return "file"
	}
	const maxBytes = 150
	if ext := filepath.Ext(name); len(name) > maxBytes && len(ext) < maxBytes {
		keep := maxBytes - len(ext)
		for !utf8.RuneStart(name[keep]) {
			keep--
		}
		name = name[:keep] + ext
	} else if len(name) > maxBytes {
		name = strings.ToValidUTF8(name[:maxBytes], "")
	}
	return name
}

func lastPathPart(name string) string {
	return name[strings.LastIndexAny(name, `/\`)+1:]
}

// mediaPath is where a chat's media file is kept. Rows stored by older versions
// can hold a sender's file name as it came, so folders are dropped here too.
// transcribe.py builds the same path; keep them in sync.
func mediaPath(chatJID, filename string) string {
	chat := strings.NewReplacer(":", "_", "/", "_", `\`, "_").Replace(chatJID)
	return filepath.Join(storeDir(), chat, lastPathPart(filename))
}

// latestValidTimestamp returns the greatest non-zero time in times (the zero
// time if there are none). It lets a chat's last_message_time be computed from
// the whole history-sync conversation instead of a single, possibly-malformed
// head element.
func latestValidTimestamp(times []time.Time) time.Time {
	var latest time.Time
	for _, t := range times {
		if !t.IsZero() && t.After(latest) {
			latest = t
		}
	}
	return latest
}

// buildRetryMessageInfo reconstructs the types.MessageInfo that
// Client.SendMediaRetryReceipt needs from the columns we persist per message.
// The receipt keys off ID + Chat + IsFromMe, plus the participant (Sender) when
// the chat is a group. sender is stored bare (digits only), so for a group we
// re-attach the default user server to form the participant JID; for a 1:1 the
// receipt ignores Sender, so we just use the chat peer.
func buildRetryMessageInfo(messageID, chatJID, senderBareUser string, isFromMe bool, timestamp time.Time) (types.MessageInfo, error) {
	if messageID == "" {
		return types.MessageInfo{}, fmt.Errorf("message ID is empty")
	}
	chat, err := types.ParseJID(chatJID)
	if err != nil {
		return types.MessageInfo{}, fmt.Errorf("invalid chat JID %q: %w", chatJID, err)
	}
	isGroup := chat.Server == types.GroupServer
	var sender types.JID
	if isGroup {
		if senderBareUser == "" {
			return types.MessageInfo{}, fmt.Errorf("group message %s has no stored sender; cannot build retry participant", messageID)
		}
		sender = types.NewJID(senderBareUser, types.DefaultUserServer)
	} else {
		// 1:1 chat: SendMediaRetryReceipt doesn't emit a participant, so the
		// exact Sender is immaterial; the chat peer is the natural choice.
		sender = chat.ToNonAD()
	}
	return types.MessageInfo{
		MessageSource: types.MessageSource{
			Chat:     chat,
			Sender:   sender,
			IsFromMe: isFromMe,
			IsGroup:  isGroup,
		},
		ID:        messageID,
		Timestamp: timestamp,
	}, nil
}

// Handle regular incoming messages with media support
// eagerDownloadEnabled reports whether media should be fetched at receive time.
// WhatsApp expires a message's signed CDN URL within hours, so lazy on-demand
// download 403s; grabbing media on receive (while the URL is fresh) fixes that.
// Toggle off with WHATSAPP_EAGER_DOWNLOAD=off.
func eagerDownloadEnabled() bool {
	return switchedOn("WHATSAPP_EAGER_DOWNLOAD", true)
}

// switchedOn reads a setting that is on or off, and is byDefault when it is empty. The MCP
// server reads WHATSAPP_READ_ONLY with the same words.
func switchedOn(setting string, byDefault bool) bool {
	switch strings.ToLower(strings.TrimSpace(os.Getenv(setting))) {
	case "":
		return byDefault
	case "0", "false", "no", "off":
		return false
	}
	return true
}

// maxEagerBytes caps auto-download size (default 100 MB) via WHATSAPP_EAGER_MAX_MB.
func maxEagerBytes() uint64 {
	if v := os.Getenv("WHATSAPP_EAGER_MAX_MB"); v != "" {
		if mb, err := strconv.Atoi(v); err == nil && mb > 0 {
			return uint64(mb) * 1024 * 1024
		}
	}
	return 100 * 1024 * 1024
}

// wantsAutomaticDownload leaves out view-once media, which its sender meant to be
// seen once, and channels, which post a lot and are not conversations.
func wantsAutomaticDownload(msg *events.Message, declaredBytes uint64) bool {
	m := msg.Message
	viewOnce := msg.IsViewOnce || m.GetImageMessage().GetViewOnce() || m.GetVideoMessage().GetViewOnce() ||
		m.GetPtvMessage().GetViewOnce() || m.GetAudioMessage().GetViewOnce()
	return eagerDownloadEnabled() && !viewOnce && msg.Info.Chat.Server != types.NewsletterServer &&
		declaredBytes > 0 && declaredBytes <= maxEagerBytes()
}

// automaticDownloads holds one entry for each file being fetched unasked. A file is
// in memory as a whole while it is fetched, and strangers choose how many arrive.
var automaticDownloads = make(chan struct{}, 3)

// downloadAutomatically returns at once; the file waits its turn in the background.
func downloadAutomatically(media mediaServer, messageStore *MessageStore, messageID, chatJID string, logger waLog.Logger) {
	go func() {
		if !messageStore.begin() {
			return
		}
		defer messageStore.done()
		select {
		case automaticDownloads <- struct{}{}:
			defer func() { <-automaticDownloads }()
		case <-messageStore.life.Done():
			return
		}
		// The declared size may be a lie, and a stalled download would keep its place.
		ctx, cancel := context.WithTimeout(withByteLimit(messageStore.life, int64(maxEagerBytes())), 30*time.Minute)
		defer cancel()
		if _, _, _, _, err := downloadMedia(ctx, media, messageStore, messageID, chatJID); err != nil && messageStore.life.Err() == nil {
			logger.Warnf("Eager media download failed for %s: %v", messageID, err)
		}
	}()
}

type byteLimitKey struct{}

func withByteLimit(ctx context.Context, limit int64) context.Context {
	return context.WithValue(ctx, byteLimitKey{}, limit)
}

// byteLimit is what one download may take. Without a limit of its own it is one
// that the user asked for, and WhatsApp allows documents of 2 GB.
func byteLimit(ctx context.Context) int64 {
	if limit, ok := ctx.Value(byteLimitKey{}).(int64); ok {
		return limit
	}
	return 2 << 30
}

// mediaSilence is how long the media server may send nothing.
var mediaSilence = 30 * time.Second

// limitedTransport cuts a download off at the limit in its context. whatsmeow reads
// the whole answer into memory, whatever size the message declared. It also ends one that
// has stalled, because other downloads wait for it, and in whatsmeow even messages.
type limitedTransport struct{ http.RoundTripper }

func (t limitedTransport) RoundTrip(r *http.Request) (*http.Response, error) {
	if r.Body != nil { // an upload, which the server answers when it has all of it
		return t.RoundTripper.RoundTrip(r)
	}
	ctx, cancel := context.WithCancelCause(r.Context())
	silent := time.AfterFunc(mediaSilence, func() { cancel(fmt.Errorf("the media server sent nothing for %v", mediaSilence)) })
	resp, err := t.RoundTripper.RoundTrip(r.WithContext(ctx))
	if err != nil {
		silent.Stop()
		return nil, err
	}
	resp.Body = watchedBody{http.MaxBytesReader(nil, resp.Body, byteLimit(ctx)), silent}
	return resp, nil
}

type watchedBody struct {
	io.ReadCloser
	silent *time.Timer
}

func (b watchedBody) Read(p []byte) (int, error) {
	n, err := b.ReadCloser.Read(p)
	b.silent.Reset(mediaSilence)
	return n, err
}

func (b watchedBody) Close() error {
	b.silent.Stop()
	return b.ReadCloser.Close()
}

func mediaHTTPClient(transport http.RoundTripper) *http.Client {
	return &http.Client{Transport: limitedTransport{transport}}
}

func handleMessage(client *whatsmeow.Client, messageStore *MessageStore, msg *events.Message, logger waLog.Logger) error {
	chat := msg.Info.Chat
	// The phone shows a message through a broadcast list in the chat with its sender, but
	// one of mine in the chat of the list. msg keeps the list, because whatsmeow needs it
	// to read an encrypted edit.
	if msg.Info.IsIncomingBroadcast() && !msg.Info.IsFromMe {
		chat = msg.Info.Sender.ToNonAD()
	}
	chat = historySyncChat(context.Background(), client.Store.LIDs, chat)
	// Skip WhatsApp Status/Stories (status@broadcast): not a real chat, and it
	// spams sender-key decrypt errors and clutters the DB with story media.
	if chat == types.StatusBroadcastJID {
		return nil
	}

	kind, mediaBytes, err := fileMessage(client, messageStore, msg, chat, func(chat types.JID) error {
		// Update chat in database with the message timestamp (keeps last message time
		// updated). Only for messages we actually store, so a reaction/edit with no
		// stored content doesn't float an empty chat to the top of the list.
		name := GetChatName(client, messageStore, chat, chat.String(), nil, msg.Info.Sender.User)
		return messageStore.StoreChat(chat.String(), name, msg.Info.Timestamp)
	})
	if err != nil {
		logger.Warnf("Failed to store message: %v", err)
		return err
	}
	if kind == "" {
		return nil
	}

	// Log message reception
	timestamp := msg.Info.Timestamp.Format("2006-01-02 15:04:05")
	direction := "←"
	if msg.Info.IsFromMe {
		direction = "→"
	}
	// Never the text, and nobody's name or number, here and everywhere else: a service
	// manager keeps this output outside the store.
	asked := msg.UnavailableRequestID != "" // for by catchUp, and there may be 50 of them
	if !asked {
		say("[%s] %s %s %s\n", timestamp, direction, kind, printable(msg.Info.ID))
	}

	if !asked && kind != "edit" && kind != "deletion" {
		stored := storedChat(client, messageStore, msg.Info.ID, chat)
		gap, err := messageStore.closeGap(stored, client.Store.GetAltJID,
			passedOver{id: readable(msg.Info.ID), sender: msg.Info.Sender.ToNonAD().String(), fromMe: msg.Info.IsFromMe, at: msg.Info.Timestamp})
		if err != nil {
			logger.Warnf("Failed to look for messages that are missing: %v", err)
		} else if gap {
			go catchUpNow(client, messageStore)
		}
	}

	// Eager-download media now, while the CDN URL is still valid (best-effort,
	// off the event path). Live messages only — history-sync media is usually
	// already expired. See eagerDownloadEnabled for the why.
	if wantsAutomaticDownload(msg, mediaBytes) && messageStore.sharingMode() != shareAsking {
		downloadAutomatically(client, messageStore, msg.Info.ID, storedChat(client, messageStore, msg.Info.ID, chat).String(), logger)
	}
	return nil
}

// fileMessage stores a message, live or from history, in the given chat, or applies the
// edit or deletion it carries. It calls makeChat before it adds a row, and returns what
// kind of message it was, "" if there was nothing to store, and the declared size
// of a newly stored file.
//
// Of a message in a chat that is not shared, only passOver keeps something.
func fileMessage(client *whatsmeow.Client, messageStore *MessageStore, msg *events.Message, chat types.JID, makeChat func(types.JID) error) (kind string, mediaBytes uint64, err error) {
	messageStore.sharing.mu.RLock()
	defer messageStore.sharing.mu.RUnlock()
	shared, err := messageStore.shares(chat, client.Store.GetAltJID)
	if err != nil {
		return "", 0, err
	}
	// REVOKE is the zero value, so a message without this part would match too.
	if revoke := msg.Message.GetProtocolMessage(); revoke.GetKey() != nil && revoke.GetType() == waProto.ProtocolMessage_REVOKE {
		author := msg.Info.Sender
		if msg.Info.IsGroup && msg.Info.Edit == types.EditAttributeAdminRevoke {
			if author, err = types.ParseJID(revoke.GetKey().GetParticipant()); err != nil {
				return "", 0, fmt.Errorf("deletion of message %s: %w", revoke.GetKey().GetID(), err)
			}
		}
		id := readable(revoke.GetKey().GetID()) // as write stores it
		if err := messageStore.forget(chat, client.Store.GetAltJID, id, author, msg.Info.IsFromMe, msg.Info.Timestamp, shared); err != nil || !shared {
			return "", 0, err
		}
		chatJID := storedChat(client, messageStore, id, chat).String()
		// Noted first, because a history may be storing the message at this moment.
		_, err = messageStore.write("INSERT INTO pending_deletions (id, chat_jid, author) VALUES (?, ?, ?) ON CONFLICT DO NOTHING",
			id, chatJID, author.ToNonAD().String())
		if err != nil {
			return "", 0, err
		}
		if deleted, err := applyDeletions(client, messageStore, id, chatJID); err != nil || !deleted {
			return "", 0, err
		}
		return "deletion", 0, nil
	}

	edited, err := resolveEdit(client, msg)
	if err != nil {
		return "", 0, err
	}
	id := readable(msg.Info.ID)
	chat = storedChat(client, messageStore, id, chat)
	chatJID := chat.String()
	content := extractTextContent(msg.Message)
	mediaType, filename, url, directPath, mediaKey, fileSHA256, fileEncSHA256, fileLength := extractMediaInfo(msg.Message)

	// Skip if there's no content and no media
	if content == "" && mediaType == "" {
		return "", 0, nil
	}

	if !shared {
		if err := makeChat(chat); err != nil || edited {
			return "", 0, err
		}
		return "", 0, messageStore.passOver(chat, client.Store.GetAltJID, passedOver{id: id, sender: msg.Info.Sender.ToNonAD().String(), fromMe: msg.Info.IsFromMe, at: msg.Info.Timestamp})
	}

	sender := storedSender(client, messageStore, id, chatJID, msg.Info.Sender, msg.Info.IsFromMe)
	if edited {
		if found, err := messageStore.EditMessage(id, chatJID, sender, content, msg.Info.IsFromMe); err != nil || found {
			return "edit", 0, err
		}
		// Not stored, so the edit is all there is to keep.
	}

	// Make the stored media filename unique per message so same-second media
	// don't collide on the timestamp-based name from extractMediaInfo.
	if mediaType != "" {
		filename = uniqueMediaFilename(id, filename)
	}

	if err := errors.Join(makeChat(chat), messageStore.markShared(chatJID)); err != nil {
		return "", 0, err
	}
	err = messageStore.StoreMessage(id, chatJID, sender, content, msg.Info.Timestamp, msg.Info.IsFromMe,
		mediaType, filename, url, directPath, mediaKey, fileSHA256, fileEncSHA256, fileLength)
	if err != nil {
		return "", 0, err
	}
	if edited {
		if _, err := messageStore.EditMessage(id, chatJID, sender, content, msg.Info.IsFromMe); err != nil {
			return "", 0, err
		}
		mediaType, fileLength = "edit", 0
	}
	if _, err := applyDeletions(client, messageStore, id, chatJID); err != nil {
		return "", 0, err
	}
	if mediaType == "" {
		return "text", 0, nil
	}
	return mediaType, fileLength, nil
}

// applyDeletions marks a message as deleted once both the message and a deletion by its
// author are here. The deletion comes first when a history holds the message.
func applyDeletions(client *whatsmeow.Client, messageStore *MessageStore, id, chatJID string) (deleted bool, err error) {
	var authors string
	err = messageStore.db.QueryRow("SELECT COALESCE(group_concat(author, ' '), '') FROM pending_deletions WHERE id = ? AND chat_jid = ?", id, chatJID).Scan(&authors)
	if err != nil {
		return false, fmt.Errorf("%w: %w", errNotSaved, err)
	}
	for _, author := range strings.Fields(authors) {
		jid, err := types.ParseJID(author)
		if err != nil {
			continue
		}
		deleted, err := messageStore.MarkDeleted(id, chatJID, storedSender(client, messageStore, id, chatJID, jid, false))
		if err != nil {
			return false, err
		}
		if deleted {
			_, err := messageStore.write("DELETE FROM pending_deletions WHERE id = ? AND chat_jid = ?", id, chatJID)
			return true, err
		}
	}
	return false, nil
}

// resolveEdit reports whether msg is the new version of an earlier message. If so
// it leaves msg with the new content and the id of that earlier message, which is
// how ParseWebMessage already returns edits from history.
func resolveEdit(client *whatsmeow.Client, msg *events.Message) (bool, error) {
	edited := msg.IsEdit || (msg.NewsletterMeta != nil && !msg.NewsletterMeta.EditTS.IsZero())
	if secret := msg.Message.GetSecretEncryptedMessage(); secret.GetSecretEncType() == waE2E.SecretEncryptedMessage_MESSAGE_EDIT {
		id := secret.GetTargetMessageKey().GetID()
		content, err := client.DecryptSecretEncryptedMessage(context.Background(), msg)
		if err != nil {
			return false, fmt.Errorf("cannot read the edit of message %s: %w", id, err)
		}
		msg.Info.ID = id
		msg.RawMessage = content
		msg.UnwrapRaw()
		edited = true
	}
	if edit := msg.Message.GetProtocolMessage(); edit.GetType() == waProto.ProtocolMessage_MESSAGE_EDIT {
		msg.Info.ID = edit.GetKey().GetID()
		msg.Message = edit.GetEditedMessage()
		edited = true
	}
	return edited, nil
}

// storedChat returns the chat that already has this message, or the given one. A message is
// under the phone number of a person if their LID was not known when it came, and in
// stores of earlier versions.
func storedChat(client *whatsmeow.Client, messageStore *MessageStore, id string, chat types.JID) types.JID {
	other, err := client.Store.GetAltJID(context.Background(), chat)
	if err != nil || other.IsEmpty() {
		return chat
	}
	var found string
	err = messageStore.db.QueryRow("SELECT chat_jid FROM messages WHERE id = ? AND chat_jid IN (?, ?) ORDER BY chat_jid = ? DESC",
		id, chat.String(), other.String(), chat.String()).Scan(&found)
	if err != nil || found == chat.String() {
		return chat
	}
	return other
}

// storedSender returns the sender the way the stored copy of this message has it,
// if that is the same person. Everyone has two ids, a phone number and a LID, and
// a group can change from one to the other.
func storedSender(client *whatsmeow.Client, messageStore *MessageStore, id, chatJID string, sender types.JID, fromMe bool) string {
	var stored string
	var storedFromMe bool
	err := messageStore.db.QueryRow("SELECT sender, is_from_me FROM messages WHERE id = ? AND chat_jid = ?", id, chatJID).Scan(&stored, &storedFromMe)
	if err != nil || stored == "" || stored == sender.User || stored == unknownSender(chatJID, sender.User) {
		return sender.User
	}
	if fromMe && storedFromMe {
		return stored
	}
	if other, err := client.Store.GetAltJID(context.Background(), sender.ToNonAD()); err == nil && other.User == stored {
		return stored
	}
	return sender.User
}

// DownloadMediaRequest represents the request body for the download media API
type DownloadMediaRequest struct {
	MessageID string `json:"message_id"`
	ChatJID   string `json:"chat_jid"`
}

// DownloadMediaResponse represents the response for the download media API
type DownloadMediaResponse struct {
	Success  bool   `json:"success"`
	Message  string `json:"message"`
	Filename string `json:"filename,omitempty"`
	Path     string `json:"path,omitempty"`
}

// MediaRetryRequest represents the request body for the media retry API
type MediaRetryRequest struct {
	MessageID string `json:"message_id"`
	ChatJID   string `json:"chat_jid"`
}

// MediaRetryResponse represents the response for the media retry API
type MediaRetryResponse struct {
	Success bool   `json:"success"`
	Message string `json:"message"`
}

// ResyncHistoryRequest represents the request body for the history resync API.
// Count is optional; a non-positive value falls back to the default.
type ResyncHistoryRequest struct {
	Count int `json:"count,omitempty"`
	// Optional: request the messages before this stored message instead of
	// before the oldest one.
	ChatJID   string `json:"chat_jid,omitempty"`
	MessageID string `json:"message_id,omitempty"`
	// Optional: name the chat this way in the request, e.g. by phone number for
	// a chat stored under its LID.
	RequestChatJID string `json:"request_chat_jid,omitempty"`
}

// ResyncHistoryResponse represents the response for the history resync API
type ResyncHistoryResponse struct {
	Success bool   `json:"success"`
	Message string `json:"message"`
}

// Store additional media info in the database
func (store *MessageStore) StoreMediaInfo(id, chatJID, url, directPath string, mediaKey, fileSHA256, fileEncSHA256 []byte, fileLength uint64) error {
	_, err := store.write(
		"UPDATE messages SET url = ?, direct_path = ?, media_key = ?, file_sha256 = ?, file_enc_sha256 = ?, file_length = ? WHERE id = ? AND chat_jid = ?",
		url, directPath, mediaKey, fileSHA256, fileEncSHA256, fileLength, id, chatJID,
	)
	return err
}

// UpdateMediaPath refreshes just the url + direct_path for a message after a
// media retry returns a new signed path. The media key and hashes are intrinsic
// to the file's encryption and never change on a retry, so they're left alone.
func (store *MessageStore) UpdateMediaPath(id, chatJID, url, directPath string) error {
	_, err := store.write(
		"UPDATE messages SET url = ?, direct_path = ? WHERE id = ? AND chat_jid = ?",
		url, directPath, id, chatJID,
	)
	return err
}

// Get media info from the database
func (store *MessageStore) GetMediaInfo(id, chatJID string) (string, string, string, string, []byte, []byte, []byte, uint64, error) {
	var mediaType, filename, url, directPath string
	var mediaKey, fileSHA256, fileEncSHA256 []byte
	var fileLength uint64

	// COALESCE(direct_path, '') so rows inserted before the column existed
	// (NULL direct_path) scan into a string instead of erroring.
	err := store.db.QueryRow(
		"SELECT media_type, filename, url, COALESCE(direct_path, ''), media_key, file_sha256, file_enc_sha256, file_length FROM messages WHERE id = ? AND chat_jid = ?",
		id, chatJID,
	).Scan(&mediaType, &filename, &url, &directPath, &mediaKey, &fileSHA256, &fileEncSHA256, &fileLength)

	return mediaType, filename, url, directPath, mediaKey, fileSHA256, fileEncSHA256, fileLength, err
}

// MediaDownloader implements the whatsmeow.DownloadableMessage interface
type MediaDownloader struct {
	URL           string
	DirectPath    string
	MediaKey      []byte
	FileLength    uint64
	FileSHA256    []byte
	FileEncSHA256 []byte
	MediaType     whatsmeow.MediaType
}

// GetDirectPath implements the DownloadableMessage interface
func (d *MediaDownloader) GetDirectPath() string {
	return d.DirectPath
}

// GetURL implements the DownloadableMessage interface
func (d *MediaDownloader) GetURL() string {
	return d.URL
}

// GetMediaKey implements the DownloadableMessage interface
func (d *MediaDownloader) GetMediaKey() []byte {
	return d.MediaKey
}

// GetFileLength implements the DownloadableMessage interface
func (d *MediaDownloader) GetFileLength() uint64 {
	return d.FileLength
}

// GetFileSHA256 implements the DownloadableMessage interface
func (d *MediaDownloader) GetFileSHA256() []byte {
	return d.FileSHA256
}

// GetFileEncSHA256 implements the DownloadableMessage interface
func (d *MediaDownloader) GetFileEncSHA256() []byte {
	return d.FileEncSHA256
}

// GetMediaType implements the DownloadableMessage interface
func (d *MediaDownloader) GetMediaType() whatsmeow.MediaType {
	return d.MediaType
}

// mediaServer is the part of whatsmeow.Client that fetches files.
type mediaServer interface {
	Download(ctx context.Context, msg whatsmeow.DownloadableMessage) ([]byte, error)
}

// saveWhole makes a file appear only once all of it is written: a file that exists
// counts as downloaded.
func saveWhole(path string, data io.Reader) error {
	part, err := os.CreateTemp(filepath.Dir(path), ".download-*.part")
	if err != nil {
		return err
	}
	defer os.Remove(part.Name()) // gone already when all went well
	_, err = io.Copy(part, data)
	if closeErr := part.Close(); err == nil {
		err = closeErr
	}
	if err != nil {
		return err
	}
	return os.Rename(part.Name(), path)
}

// Function to download media from a message
func downloadMedia(ctx context.Context, media mediaServer, messageStore *MessageStore, messageID, chatJID string) (bool, string, string, string, error) {
	// Query the database for the message
	var mediaType, filename, url, directPath string
	var mediaKey, fileSHA256, fileEncSHA256 []byte
	var fileLength uint64
	var err error

	// Get media info from the database
	mediaType, filename, url, directPath, mediaKey, fileSHA256, fileEncSHA256, fileLength, err = messageStore.GetMediaInfo(messageID, chatJID)

	if err != nil {
		// Try to get basic info if extended info isn't available
		err = messageStore.db.QueryRow(
			"SELECT media_type, filename FROM messages WHERE id = ? AND chat_jid = ?",
			messageID, chatJID,
		).Scan(&mediaType, &filename)

		if err != nil {
			return false, "", "", "", fmt.Errorf("failed to find message: %v", err)
		}
	}

	// Check if this is a media message
	if mediaType == "" {
		return false, "", "", "", fmt.Errorf("not a media message")
	}

	localPath := mediaPath(chatJID, filename)
	if err := os.MkdirAll(filepath.Dir(localPath), 0755); err != nil {
		return false, "", "", "", fmt.Errorf("failed to create chat directory: %v", err)
	}

	// Get absolute path
	absPath, err := filepath.Abs(localPath)
	if err != nil {
		return false, "", "", "", fmt.Errorf("failed to get absolute path: %v", err)
	}

	// Check if file already exists
	if _, err := os.Stat(localPath); err == nil {
		// File exists, return it
		return true, mediaType, filename, absPath, nil
	}

	// Prefer the direct path persisted at store time; media can arrive with an
	// empty URL but a valid DirectPath. Only reconstruct it from the URL when we
	// don't have a stored one.
	if directPath == "" {
		directPath = extractDirectPathFromURL(url)
	}

	// If we don't have all the media info we need, we can't download. whatsmeow's
	// Download keys off DirectPath (not URL), so gate on DirectPath.
	if directPath == "" || len(mediaKey) == 0 || len(fileSHA256) == 0 || len(fileEncSHA256) == 0 || fileLength == 0 {
		return false, "", "", "", fmt.Errorf("incomplete media information for download")
	}

	say("Attempting to download media for message %s...\n", printable(messageID))

	// Create a downloader that implements DownloadableMessage
	var waMediaType whatsmeow.MediaType
	switch mediaType {
	case "image", "sticker":
		waMediaType = whatsmeow.MediaImage
	case "video":
		waMediaType = whatsmeow.MediaVideo
	case "audio":
		waMediaType = whatsmeow.MediaAudio
	case "document":
		waMediaType = whatsmeow.MediaDocument
	default:
		return false, "", "", "", fmt.Errorf("unsupported media type: %s", mediaType)
	}

	downloader := &MediaDownloader{
		URL:           url,
		DirectPath:    directPath,
		MediaKey:      mediaKey,
		FileLength:    fileLength,
		FileSHA256:    fileSHA256,
		FileEncSHA256: fileEncSHA256,
		MediaType:     waMediaType,
	}

	// Download the media using whatsmeow client
	mediaData, err := media.Download(ctx, downloader)
	var tooLarge *http.MaxBytesError
	if errors.As(err, &tooLarge) {
		err = fmt.Errorf("the file is larger than %d MB", tooLarge.Limit>>20)
	}
	if err != nil {
		return false, "", "", "", fmt.Errorf("failed to download media: %v", err)
	}

	// Save the downloaded media to file
	if err := saveWhole(localPath, bytes.NewReader(mediaData)); err != nil {
		return false, "", "", "", fmt.Errorf("failed to save media file: %v", err)
	}

	// Somebody may have stopped sharing the chat in the meantime.
	if n := 0; messageStore.db.QueryRow("SELECT COUNT(*) FROM messages WHERE id = ? AND chat_jid = ?", messageID, chatJID).Scan(&n) == nil && n == 0 {
		os.Remove(localPath)
		return false, "", "", "", errors.New("this chat is not shared any more")
	}

	say("Successfully downloaded %s media for message %s (%d bytes)\n", mediaType, printable(messageID), len(mediaData))
	return true, mediaType, filename, absPath, nil
}

// Extract direct path from a WhatsApp media URL
func extractDirectPathFromURL(url string) string {
	// The direct path is typically in the URL, we need to extract it
	// Example URL: https://mmg.whatsapp.net/v/t62.7118-24/13812002_698058036224062_3424455886509161511_n.enc?ccb=11-4&oh=...

	// Find the path part after the domain
	parts := strings.SplitN(url, ".net/", 2)
	if len(parts) < 2 {
		return url // Return original URL if parsing fails
	}

	// Keep the full path AND its query (?ccb&oh&oe... — the auth signature).
	// whatsmeow builds the download URL as host + directPath + "&hash=...", so the
	// signed query params must be preserved or the media server 403s. Stripping the
	// query here made every media download fail even though the file is still live.
	return "/" + parts[1]
}

// requestMediaRetry asks WhatsApp to re-serve the media for a stored message
// whose CDN copy has expired (403) or been moved (410). It reconstructs the
// message identity from the DB row and sends a media-retry receipt keyed by the
// stored media key. The refreshed media arrives asynchronously as an
// *events.MediaRetry, handled by handleMediaRetry.
func requestMediaRetry(client *whatsmeow.Client, messageStore *MessageStore, messageID, chatJID string) error {
	if !client.IsConnected() {
		return fmt.Errorf("not connected to WhatsApp")
	}

	// Load the minimum needed to rebuild the message identity + decrypt the key.
	var sender, mediaType string
	var isFromMe bool
	var timestamp time.Time
	var mediaKey []byte
	err := messageStore.db.QueryRow(
		"SELECT sender, is_from_me, timestamp, media_type, media_key FROM messages WHERE id = ? AND chat_jid = ?",
		messageID, chatJID,
	).Scan(&sender, &isFromMe, &timestamp, &mediaType, &mediaKey)
	if err != nil {
		return fmt.Errorf("failed to load message %s in %s: %w", messageID, chatJID, err)
	}
	if mediaType == "" {
		return fmt.Errorf("message %s is not a media message", messageID)
	}
	if len(mediaKey) == 0 {
		return fmt.Errorf("message %s has no stored media key; cannot request a media retry", messageID)
	}

	info, err := buildRetryMessageInfo(messageID, chatJID, sender, isFromMe, timestamp)
	if err != nil {
		return err
	}

	if err := client.SendMediaRetryReceipt(context.Background(), &info, mediaKey); err != nil {
		return fmt.Errorf("failed to send media retry receipt: %w", err)
	}
	return nil
}

// handleMediaRetry processes the phone's response to a media-retry request. It
// decrypts the notification with the same media key used to request it, swaps
// the refreshed direct path into the DB row, then re-runs the normal download
// path (which reads direct_path/media_key/hashes back out and writes the file to
// store/<chat with : -> _>/<stored filename>).
func handleMediaRetry(client *whatsmeow.Client, messageStore *MessageStore, evt *events.MediaRetry, logger waLog.Logger) {
	if !messageStore.begin() {
		return
	}
	defer messageStore.done()
	messageID := evt.MessageID
	chatJID := storedChat(client, messageStore, messageID, evt.ChatID).String()

	// The media key is intrinsic to the file and is what we requested the retry
	// with; it's required to decrypt the notification.
	mediaType, _, _, _, mediaKey, _, _, _, err := messageStore.GetMediaInfo(messageID, chatJID)
	if err != nil {
		logger.Warnf("Media retry for unknown message %s in %s: %v", messageID, chatJID, err)
		return
	}
	if len(mediaKey) == 0 {
		logger.Warnf("Media retry for %s in %s has no stored media key; cannot decrypt notification", messageID, chatJID)
		return
	}

	retryData, err := whatsmeow.DecryptMediaRetryNotification(evt, mediaKey)
	if err != nil {
		logger.Warnf("Failed to decrypt media retry notification for %s: %v", messageID, err)
		return
	}
	if retryData.GetResult() != waMmsRetry.MediaRetryNotification_SUCCESS {
		logger.Warnf("Media retry for %s (%s) was not successful: result=%s", messageID, mediaType, retryData.GetResult())
		return
	}

	newDirectPath := retryData.GetDirectPath()
	if newDirectPath == "" {
		logger.Warnf("Media retry for %s succeeded but carried no direct path", messageID)
		return
	}

	// Persist the refreshed path. The old signed URL is now stale; clear it so
	// downloadMedia relies on direct_path (which is what it keys off anyway).
	if err := messageStore.UpdateMediaPath(messageID, chatJID, "", newDirectPath); err != nil {
		logger.Warnf("Failed to persist refreshed media path for %s: %v", messageID, err)
		return
	}

	ok, mt, _, _, err := downloadMedia(messageStore.life, client, messageStore, messageID, chatJID)
	if err != nil {
		logger.Warnf("Media retry download failed for %s: %v", messageID, err)
		return
	}
	if ok {
		logger.Infof("Media retry succeeded: downloaded %s media for message %s", mt, messageID)
	}
}

// Exit codes for failures a restart cannot fix. The systemd unit lists them in
// RestartPreventExitStatus, and read_chat.py in the MCP server maps them to advice.
// Every other failure is 1.
const (
	exitNeedsLink = 3
	exitOutdated  = 4
)

// ending is why the bridge has to stop. It stays up for wait first, but offline: a
// service manager would start it again at once.
type ending struct {
	code   int
	reason string
	wait   time.Duration
}

// fatalExit returns code 0 for everything whatsmeow recovers from by itself. After
// a PermanentDisconnect it does not reconnect, and staying would mean no messages.
func fatalExit(evt interface{}) (code int, reason string, wait time.Duration) {
	switch evt := evt.(type) {
	case *events.ClientOutdated:
		return exitOutdated, "WhatsApp rejected this build as outdated; see \"Update\" in docs/keep-it-running.md", 0
	case *events.LoggedOut:
		return exitNeedsLink, "WhatsApp logged this device out. Start the bridge in a terminal to link it again", 0
	case *events.StreamReplaced:
		return 1, "Another program connected with this WhatsApp login, probably a second copy of the bridge on the same store folder", 0
	case *events.TemporaryBan:
		wait, note := evt.Expire, ""
		if wait <= 0 {
			wait, note = time.Hour, " (WhatsApp did not say for how long; this is a guess)"
		}
		return 1, fmt.Sprintf("WhatsApp has banned this account until %s%s. Reason: %s. The bridge stays offline until then",
			time.Now().Add(wait).Format("2006-01-02 15:04"), note, evt.Code), wait
	case *events.ConnectFailure:
		return 1, fmt.Sprintf("WhatsApp refused the connection (%s); stopping in a minute", strings.TrimSpace(evt.Reason.String()+" "+evt.Message)), time.Minute
	case events.PermanentDisconnect:
		return 1, "WhatsApp ended the connection for good: " + evt.PermanentDisconnectDescription(), 0
	}
	return 0, "", 0
}

type connState interface {
	IsConnected() bool
	IsLoggedIn() bool
}

func statusHandler(c connState) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		json.NewEncoder(w).Encode(map[string]bool{"connected": c.IsConnected(), "logged_in": c.IsLoggedIn()})
	}
}

// The API can send messages as the user, so it must not be reachable from other hosts.
func listenAddr(port int) string {
	return fmt.Sprintf("127.0.0.1:%d", port)
}

// restPort is where the MCP server finds the bridge. whatsapp.py reads the same setting.
func restPort() (int, error) {
	setting := os.Getenv("WHATSAPP_BRIDGE_PORT")
	if setting == "" {
		return 8090, nil
	}
	port, err := strconv.Atoi(setting)
	if err != nil || port < 1 || port > 65535 {
		return 0, fmt.Errorf("WHATSAPP_BRIDGE_PORT must be a number from 1 to 65535, not %q", setting)
	}
	return port, nil
}

// readOnly turns sending off here as well as in the MCP server, because an
// assistant with a shell can call this API directly.
func readOnly() bool {
	return switchedOn("WHATSAPP_READ_ONLY", false)
}

func sendingSwitch() string {
	if readOnly() {
		return "Sending is off (WHATSAPP_READ_ONLY)"
	}
	return "Sending is on (WHATSAPP_READ_ONLY=1 turns it off)"
}

func restHandler(client *whatsmeow.Client, messageStore *MessageStore, token string) http.Handler {
	api, mux := http.NewServeMux(), http.NewServeMux()
	api.HandleFunc("/api/status", statusHandler(client))
	api.HandleFunc("/api/agent", rememberAgent)
	api.HandleFunc("/", func(w http.ResponseWriter, r *http.Request) {
		if !messageStore.begin() {
			http.Error(w, "The store is being closed", http.StatusServiceUnavailable)
			return
		}
		defer messageStore.done()
		sharing := strings.HasPrefix(r.URL.Path, "/api/sharing")
		if sharing && client.Store.ID == nil {
			http.Error(w, "The bridge is not linked to WhatsApp. Link it first", http.StatusServiceUnavailable)
			return
		}
		if !sharing && client.Store.ID != nil && messageStore.sharingMode() == shareAsking {
			http.Error(w, "No chats are shared yet. "+offerTheList(runtime.GOOS), http.StatusForbidden)
			return
		}
		mux.ServeHTTP(w, r)
	})
	mux.HandleFunc("/api/sharing", sharingHandler(client, messageStore))
	mux.Handle("/api/sharing/page", newListOpener(client, messageStore))

	// Handler for sending messages
	mux.HandleFunc("/api/send", func(w http.ResponseWriter, r *http.Request) {
		// Only allow POST requests
		if r.Method != http.MethodPost {
			http.Error(w, "Method not allowed", http.StatusMethodNotAllowed)
			return
		}

		if readOnly() {
			http.Error(w, "Sending is turned off (WHATSAPP_READ_ONLY)", http.StatusForbidden)
			return
		}

		// Parse the request body
		var req SendMessageRequest
		if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
			http.Error(w, "Invalid request format", http.StatusBadRequest)
			return
		}

		// Validate request
		if req.Recipient == "" {
			http.Error(w, "Recipient is required", http.StatusBadRequest)
			return
		}

		if req.Message == "" && req.MediaPath == "" {
			http.Error(w, "Message or media path is required", http.StatusBadRequest)
			return
		}

		if req.MediaPath != "" {
			say("Received request to send a file\n")
		} else {
			say("Received request to send a message\n")
		}

		// Send the message
		success, message := sendWhatsAppMessage(client, messageStore, req.Recipient, req.Message, req.MediaPath)
		if success {
			say("Message sent\n")
		} else {
			client.Log.Warnf("Message not sent: %s", message)
		}
		// Set response headers
		w.Header().Set("Content-Type", "application/json")

		// Set appropriate status code
		if !success {
			w.WriteHeader(http.StatusInternalServerError)
		}

		// Send response
		json.NewEncoder(w).Encode(SendMessageResponse{
			Success: success,
			Message: message,
		})
	})

	// Handler for downloading media
	mux.HandleFunc("/api/download", func(w http.ResponseWriter, r *http.Request) {
		// Only allow POST requests
		if r.Method != http.MethodPost {
			http.Error(w, "Method not allowed", http.StatusMethodNotAllowed)
			return
		}

		// Parse the request body
		var req DownloadMediaRequest
		if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
			http.Error(w, "Invalid request format", http.StatusBadRequest)
			return
		}

		// Validate request
		if req.MessageID == "" || req.ChatJID == "" {
			http.Error(w, "Message ID and Chat JID are required", http.StatusBadRequest)
			return
		}

		// Download the media
		success, mediaType, filename, path, err := downloadMedia(messageStore.life, client, messageStore, req.MessageID, req.ChatJID)

		// Set response headers
		w.Header().Set("Content-Type", "application/json")

		// Handle download result
		if !success || err != nil {
			errMsg := "Unknown error"
			if err != nil {
				errMsg = err.Error()
			}

			w.WriteHeader(http.StatusInternalServerError)
			json.NewEncoder(w).Encode(DownloadMediaResponse{
				Success: false,
				Message: fmt.Sprintf("Failed to download media: %s", errMsg),
			})
			return
		}

		// Send successful response
		json.NewEncoder(w).Encode(DownloadMediaResponse{
			Success:  true,
			Message:  fmt.Sprintf("Successfully downloaded %s media", mediaType),
			Filename: filename,
			Path:     path,
		})
	})

	// Handler for requesting a media retry: ask WhatsApp to re-serve media whose
	// CDN copy expired (403) or is gone (410). Asynchronous — the file lands via
	// the *events.MediaRetry handler when the phone responds.
	mux.HandleFunc("/api/media-retry", func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodPost {
			http.Error(w, "Method not allowed", http.StatusMethodNotAllowed)
			return
		}

		var req MediaRetryRequest
		if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
			http.Error(w, "Invalid request format", http.StatusBadRequest)
			return
		}

		if req.MessageID == "" || req.ChatJID == "" {
			http.Error(w, "Message ID and Chat JID are required", http.StatusBadRequest)
			return
		}

		w.Header().Set("Content-Type", "application/json")

		if err := requestMediaRetry(client, messageStore, req.MessageID, req.ChatJID); err != nil {
			w.WriteHeader(http.StatusInternalServerError)
			json.NewEncoder(w).Encode(MediaRetryResponse{
				Success: false,
				Message: err.Error(),
			})
			return
		}

		json.NewEncoder(w).Encode(MediaRetryResponse{
			Success: true,
			Message: "Media retry requested; the file will be downloaded asynchronously when WhatsApp responds.",
		})
	})

	// Handler for requesting an on-demand history re-sync. Non-destructive: the
	// history-sync handler INSERT-OR-REPLACEs, so re-runs are safe.
	mux.HandleFunc("/api/resync-history", func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodPost {
			http.Error(w, "Method not allowed", http.StatusMethodNotAllowed)
			return
		}

		req, err := decodeResyncRequest(r)
		if err != nil {
			http.Error(w, err.Error(), http.StatusBadRequest)
			return
		}
		count := req.Count
		if count <= 0 {
			count = 100
		}

		w.Header().Set("Content-Type", "application/json")

		if err := requestHistorySync(client, messageStore, count, req.ChatJID, req.MessageID, req.RequestChatJID); err != nil {
			w.WriteHeader(http.StatusInternalServerError)
			json.NewEncoder(w).Encode(ResyncHistoryResponse{
				Success: false,
				Message: err.Error(),
			})
			return
		}

		json.NewEncoder(w).Encode(ResyncHistoryResponse{
			Success: true,
			Message: fmt.Sprintf("History re-sync requested for %d messages; results arrive asynchronously.", count),
		})
	})

	return localOnly(requireToken(token, http.MaxBytesHandler(api, 1<<20)))
}

// lastAgent is the name of the agent that has connected last. The linking page shows it.
var lastAgent atomic.Pointer[string]

func rememberAgent(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		http.Error(w, "Method not allowed", http.StatusMethodNotAllowed)
		return
	}
	var req struct{ Name string }
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		http.Error(w, "Invalid request format", http.StatusBadRequest)
		return
	}
	name := agentTitle(req.Name)
	if name == "" {
		http.Error(w, "Name is required", http.StatusBadRequest)
		return
	}
	lastAgent.Store(&name)
	w.Header().Set("Content-Type", "application/json")
	io.WriteString(w, "{}\n")
}

// agentTitle is what people call the agent that says this name over MCP.
func agentTitle(name string) string {
	name = strings.TrimSpace(printable(readable(name)))
	switch {
	case name == "claude-code":
		return "Claude Code"
	case name == "claude-ai":
		return "Claude Desktop"
	case strings.HasPrefix(name, "codex"):
		return "Codex"
	case strings.HasPrefix(name, "cursor"):
		return "Cursor"
	}
	if letters := []rune(name); len(letters) > 40 {
		name = string(letters[:40])
	}
	return name
}

// Every user and program of this computer can reach a loopback port, so the caller
// has to show that it can read the store folder.
func requireToken(token string, next http.Handler) http.Handler {
	file := apiTokenFile()
	if path, err := filepath.Abs(file); err == nil {
		file = path
	}
	want := []byte("Bearer " + token)
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if subtle.ConstantTimeCompare([]byte(r.Header.Get("Authorization")), want) != 1 {
			w.Header().Set("WWW-Authenticate", "Bearer")
			http.Error(w, `This API needs the header "Authorization: Bearer <token>" with the token from `+file, http.StatusUnauthorized)
			return
		}
		next.ServeHTTP(w, r)
	})
}

// Loopback alone does not keep web pages out: a browser on this machine sends
// cross-site POSTs without asking, and a hostile domain can resolve to 127.0.0.1.
// Browsers always put Origin on those POSTs and the real domain in Host. The MCP
// server sends neither.
func localOnly(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		host, _, err := net.SplitHostPort(r.Host)
		if err != nil {
			host = r.Host
		}
		_, fromBrowser := r.Header["Origin"]
		if fromBrowser || !(host == "127.0.0.1" || strings.EqualFold(host, "localhost")) {
			http.Error(w, "Only local programs may use this API", http.StatusForbidden)
			return
		}
		next.ServeHTTP(w, r)
	})
}

// phoneNumber also matches the hidden ids of people and the ids of groups.
var phoneNumber = regexp.MustCompile(`\b[0-9]{7,}`)

// stanza matches what WhatsApp sent, as whatsmeow prints it when handling it takes long or
// is cut short: with names, subjects of groups and line breaks, up to the end.
var stanza = regexp.MustCompile(`(?s)<([\w:]+) .*`)

// safeLogger keeps control characters that other people sent out of the terminal,
// also in whatsmeow's own lines. Line breaks stay, for its stack traces. Debugf is
// left alone because it is switched off. Names and numbers of people stay out of the
// lines that come up in normal use; an error may need them.
type safeLogger struct{ waLog.Logger }

// newLogger prints to the terminal, but not while that shows how to link.
func newLogger(module string) waLog.Logger {
	return safeLogger{consoleLogger{waLog.Stdout(module, "INFO", true)}}
}

func (l safeLogger) Errorf(msg string, args ...any) { l.Logger.Errorf("%s", printableLines(msg, args)) }
func (l safeLogger) Warnf(msg string, args ...any) {
	switch msg {
	case "Error sending close to websocket: %v": // WhatsApp hung up first, and the connection is closing either way
		return
	case "Missing response in item #%d of response to %s": // catchUp expects that, and the agent says what is missing
		return
	}
	l.Logger.Warnf("%s", withoutPeople(msg, args))
}
func (l safeLogger) Infof(msg string, args ...any)  { l.Logger.Infof("%s", withoutPeople(msg, args)) }
func (l safeLogger) Sub(module string) waLog.Logger { return safeLogger{l.Logger.Sub(module)} }

func withoutPeople(msg string, args []any) string {
	return phoneNumber.ReplaceAllString(stanza.ReplaceAllString(printableLines(msg, args), "<$1 …>"), "…")
}

func printableLines(msg string, args []any) string {
	lines := strings.Split(fmt.Sprintf(msg, args...), "\n")
	for i, line := range lines {
		lines[i] = printable(strings.ReplaceAll(line, "\t", "    "))
	}
	return strings.Join(lines, "\n")
}

func main() {
	switch command := strings.Join(os.Args[1:], " "); command {
	case "":
		os.Exit(run())
	case "chats":
		os.Exit(chooseChats())
	default:
		fmt.Fprintf(os.Stderr, "Unknown command %q. Without one, the bridge starts. With \"chats\", you choose which chats your agent can read.\n", command)
		os.Exit(2)
	}
}

// run returns the exit code.
func run() int {
	// Set up logger
	logger := newLogger("Client")
	onTerminal := isTerminal(os.Stdout)
	start := sync.OnceFunc(func() {
		logger.Infof("Starting WhatsApp client...")
		fmt.Println(sendingSwitch())
	})
	fail := func(format string, args ...any) int {
		start()
		logger.Errorf(format, args...)
		return 1
	}
	if !onTerminal {
		start() // in a terminal, linking has its own first lines
	}

	port, err := restPort()
	if err != nil {
		return fail("%v", err)
	}
	if err := makeStoreDir(); err != nil {
		return fail("Failed to create store directory: %v", err)
	}

	// Before anything else touches WhatsApp: a second copy would take the connection
	// away from the first and then fail to get the port.
	listener, err := net.Listen("tcp", listenAddr(port))
	if err != nil {
		return fail("Cannot listen on port %d: %v. Is the bridge already running? "+
			"If another program uses this port, set WHATSAPP_BRIDGE_PORT to a free one, for the bridge and for the MCP server", port, err)
	}
	defer listener.Close()

	// Two bridges with one store would mix the messages of two accounts.
	lock, err := os.OpenFile(filepath.Join(storeDir(), "bridge.lock"), os.O_CREATE|os.O_RDWR, 0o600)
	if err != nil {
		return fail("Cannot use the store folder: %v", err)
	}
	defer lock.Close()
	if lockedElsewhere(lock) {
		return fail("Another bridge already uses the store folder %s. Stop it, or set WHATSAPP_STORE to a folder of its own for this one, and for its MCP server", storeDir())
	}

	token, err := apiToken()
	if err != nil {
		return fail("Failed to prepare the API token in %s: %v", apiTokenFile(), err)
	}

	// Create database connection for storing session data
	container, err := openSession(newLogger("Database"))
	if err != nil {
		return fail("Failed to connect to database: %v", err)
	}

	// Get device store - This contains session information, or is empty before linking
	deviceStore, err := container.GetFirstDevice(context.Background())
	if err != nil {
		return fail("Failed to get device: %v", err)
	}

	// Initialize message store
	messageStore, err := NewMessageStore()
	if err != nil {
		return fail("Failed to initialize message store: %v", err)
	}

	stop := make(chan os.Signal, 1)
	endings := make(chan ending, 4)
	api := &currentAPI{}
	serve := func() {
		err := http.Serve(listener, api)
		tell(endings, ending{code: 1, reason: fmt.Sprintf("REST API server error: %v", err)})
	}
	if deviceStore.ID == nil {
		if !onTerminal {
			messageStore.Close()
			logger.Errorf("Not linked to WhatsApp. Start the bridge in a terminal to link it")
			return exitNeedsLink
		}
		signal.Notify(stop, syscall.SIGINT, syscall.SIGTERM)
		l, err := newLinker(logger, token, api, stop, endings, messageStore, container)
		if err != nil {
			return fail("Failed to read the store: %v", err)
		}
		go serve()
		return linkInteractively(l)
	}
	start()
	defer messageStore.Close()

	// Earlier versions did not note it, and after a logout nothing else says it for sure.
	owner, err := messageStore.Owner()
	if err == nil && owner == "" {
		err = messageStore.BelongsTo(deviceStore.ID.User)
	}
	if err == nil {
		err = messageStore.noteSharing(shareAll) // as earlier versions did
	}
	if err != nil {
		return fail("Failed to note whose messages these are: %v", err)
	}
	if messageStore.sharingMode() == shareAsking {
		fmt.Printf("No chats are shared with your agent yet. To choose them, run this in a second terminal: %s\n", chooseCommand(runtime.GOOS))
	}

	// Create client instance
	client := newClient(deviceStore, logger)
	connected := make(chan struct{}, 1)
	listen(client, client.AddEventHandlerWithSuccessStatus, messageStore, container, logger, connected, endings)

	fmt.Printf("Starting REST API server on %s...\n", listener.Addr())
	api.use(restHandler(client, messageStore, token))
	go serve()

	offline := make(chan struct{}, 1)
	keepTrying(client, offline)
	ctx, cancel := context.WithCancel(context.Background())
	signal.Notify(stop, syscall.SIGINT, syscall.SIGTERM)
	connecting := make(chan error, 1)
	go func() { connecting <- client.ConnectContext(ctx) }()
	select {
	case err = <-connecting:
	case <-stop:
		time.AfterFunc(time.Second, cancel) // whatsmeow would call it an error
		terminal.last("Disconnecting...\n")
		return 0
	}
	if err != nil {
		cancel()
		logger.Errorf("Failed to connect: %v", err)
		return 1
	}
	defer client.Disconnect()
	defer time.AfterFunc(time.Second, cancel) // Disconnect would wait for a connection attempt

	renaming, stopRenaming := context.WithCancel(context.Background())
	defer stopRenaming()
	return waitForEnd(logger, client, offline, connected, endings, stop, func() {
		fmt.Println("\n✓ Connected to WhatsApp. Leave this running. Ctrl+C stops it.")
		nameChats(renaming, messageStore, client, logger)
	})
}

func isTerminal(file *os.File) bool {
	return isatty.IsTerminal(file.Fd()) || isatty.IsCygwinTerminal(file.Fd())
}

// newClient makes a client whose downloads end when they stall or grow too large.
func newClient(device *waStore.Device, logger waLog.Logger) *whatsmeow.Client {
	client := whatsmeow.NewClient(device, logger)
	client.SetMediaHTTPClient(mediaHTTPClient(http.DefaultTransport.(*http.Transport).Clone()))
	return client
}

func nameChats(ctx context.Context, store *MessageStore, client *whatsmeow.Client, logger waLog.Logger) {
	if !store.begin() {
		return
	}
	defer store.done()
	n, err := refreshChatNames(ctx, store, client.Store.Contacts, client.Store.LIDs)
	if ctx.Err() != nil {
		return
	} else if err != nil {
		logger.Warnf("Failed to refresh chat names: %v", err)
	} else if n > 0 {
		logger.Infof("Renamed %d chats from the contact store", n)
	}
}

// listen has whatsmeow hand over what arrives, and confirm to WhatsApp only what is stored.
// register is AddEventHandlerWithSuccessStatus: for a handler that only listens, whatsmeow
// confirms everything.
func listen(client *whatsmeow.Client, register func(whatsmeow.EventHandlerWithSuccessStatus) uint32, messageStore *MessageStore,
	container *sqlstore.Container, logger waLog.Logger, connected chan<- struct{}, endings chan<- ending) {
	// The key of a message works only once, so whatsmeow has to keep the text of one that
	// is not stored: WhatsApp will send the same message again.
	client.EnableDecryptedEventBuffer = true
	// Posts in channels are confirmed at once otherwise. The sync of settings and the requests
	// for a second copy of a sent message now also have to be done before the next message
	// is read. whatsmeow reads on after five minutes if one of them hangs.
	client.SynchronousAck = true
	client.ManualHistorySyncDownload = true // see importHistories
	watchSession(client.Store, endings)
	register(eventHandler(client, messageStore, container, logger, connected, endings))
}

// saved reports whether WhatsApp may forget what has just arrived. If the database takes
// no writes, it has the bridge stop, before more is lost.
func saved(err error, endings chan<- ending) bool {
	if !errors.Is(err, errNotSaved) {
		return true
	}
	tell(endings, ending{1, fmt.Sprintf("Stopping in a minute: %v. Check that the disk has room and that no other program holds the store folder, "+
		"then start the bridge again. WhatsApp sends again what was not saved", err), time.Minute})
	return false
}

// sessionBuffer watches the writes that whatsmeow makes to whatsapp.db to read a message.
// When they fail there is no message to hand over, and whatsmeow only logs a warning.
type sessionBuffer struct {
	waStore.EventBuffer
	endings chan<- ending
}

// watchSession does nothing before linking, when the device has no stores yet.
func watchSession(device *waStore.Device, endings chan<- ending) {
	if device.EventBuffer != nil {
		device.EventBuffer = sessionBuffer{device.EventBuffer, endings}
		device.PreKeys = firstKeys{device.PreKeys, device.EventBuffer.DoDecryptionTxn}
	}
}

// firstKeys stores the 812 keys of a new link in one transaction. One by one they can take
// 20 seconds, in which somebody looks at the page for linking. No message can ask for a key at
// that time; later both would wait for each other.
type firstKeys struct {
	waStore.PreKeyStore
	atOnce func(context.Context, func(context.Context) error) error
}

func (f firstKeys) GetOrGenPreKeys(ctx context.Context, count uint32) (made []*keys.PreKey, err error) {
	if count <= whatsmeow.WantedPreKeyCount {
		return f.PreKeyStore.GetOrGenPreKeys(ctx, count)
	}
	err = f.atOnce(ctx, func(ctx context.Context) error {
		made, err = f.PreKeyStore.GetOrGenPreKeys(ctx, count)
		return err
	})
	return made, err
}

func (b sessionBuffer) GetBufferedEvent(ctx context.Context, hash [32]byte) (*waStore.BufferedEvent, error) {
	event, err := b.EventBuffer.GetBufferedEvent(ctx, hash)
	return event, b.check(err)
}

func (b sessionBuffer) DoDecryptionTxn(ctx context.Context, decrypt func(context.Context) error) error {
	return b.check(b.EventBuffer.DoDecryptionTxn(ctx, decrypt))
}

// check returns the one error for which whatsmeow leaves a message unconfirmed.
func (b sessionBuffer) check(err error) error {
	var failure *sqlite.Error
	if !errors.As(err, &failure) || refused(err) {
		return err
	}
	saved(fmt.Errorf("%w: %w", errNotSaved, failure), b.endings) // not err, which names the sender
	return fmt.Errorf("%w: %w", whatsmeow.ErrEventBufferDB, err)
}

// eventHandler stores what arrives and tells waitForEnd about the connection. It returns
// false for what must not be confirmed to WhatsApp.
func eventHandler(client *whatsmeow.Client, messageStore *MessageStore, container *sqlstore.Container, logger waLog.Logger,
	connected chan<- struct{}, endings chan<- ending) func(any) bool {
	var login atomic.Pointer[types.JID] // kept here, because whatsmeow empties the client's own at a logout
	if own := client.Store.GetJID(); !own.IsEmpty() {
		login.Store(&own)
	}
	var importing sync.Mutex
	var waiting atomic.Bool
	var again *time.Timer // one for all, so that every new connection does not add its own
	pause := historyPause
	var importInBackground func()
	importInBackground = func() {
		if waiting.Swap(true) {
			return // the import that waits for the running one takes everything that came since
		}
		go func() {
			if !messageStore.begin() {
				return
			}
			defer messageStore.done()
			importing.Lock()
			defer importing.Unlock()
			waiting.Store(false)
			err := importHistories(client, client, messageStore, logger)
			emptyLog(messageStore.db)                                  // the history was in it with all chats, also those that are not shared
			nameChats(messageStore.life, messageStore, client, logger) // some names come with a history, after the chats
			if saved(err, endings) && err != nil {
				if again != nil {
					again.Stop()
				}
				again = time.AfterFunc(pause, importInBackground)
			}
		}()
	}
	return func(evt any) bool {
		if code, reason, wait := fatalExit(evt); code != 0 {
			if _, loggedOut := evt.(*events.LoggedOut); loggedOut && login.Load() != nil {
				messageStore.end() // without the login, an import would fail for one message after the other
				if err := forgetSession(container, *login.Load()); err != nil {
					logger.Errorf("Failed to delete the old login, so delete whatsapp.db in the store folder yourself: %v", err)
				}
			}
			tell(endings, ending{code, reason, wait})
			return true
		}
		switch v := evt.(type) {
		case *events.Message:
			if history := v.Message.GetProtocolMessage().GetHistorySyncNotification(); history != nil && v.Info.IsFromMe {
				if !saved(messageStore.AnnounceHistory(v.Info.ID, history), endings) {
					return false
				}
				importInBackground()
				return true
			}
			// Process regular messages
			return saved(handleMessage(client, messageStore, v, logger), endings)

		case *events.MediaRetry:
			// Phone responded to a media-retry request: decrypt, refresh the
			// path, and download the re-served media off the event path.
			go handleMediaRetry(client, messageStore, v, logger)

		case *events.GroupInfo:
			if v.Name != nil && v.Name.Name != "" {
				return saved(messageStore.RenameChat(v.JID.String(), v.Name.Name), endings)
			}

		case *events.AppStateSyncComplete:
			if v.Name == appstate.WAPatchCriticalUnblockLow { // the address book, often after the first chats
				go nameChats(messageStore.life, messageStore, client, logger)
			}

		case *events.PairSuccess:
			watchSession(client.Store, endings) // linking has just given it its stores
			if !v.ID.IsEmpty() {
				login.Store(&v.ID)
				saved(errors.Join(messageStore.BelongsTo(v.ID.User), messageStore.decideLater()), endings)
			}

		case *events.Connected:
			logger.Infof("Connected to WhatsApp")
			tell(connected, struct{}{})
			importInBackground() // what the last run did not finish
			go catchUpNow(client, messageStore)
		}
		return true
	}
}

// tell never blocks: what is waiting there already says enough.
func tell[T any](c chan<- T, v T) {
	select {
	case c <- v:
	default:
	}
}

// forgetSession deletes a login that WhatsApp has ended, so that the next start can link
// again. whatsmeow deletes it too, but only after it has told us, and the process may be
// gone by then. Another login in the store, from a newer link, has to stay.
func forgetSession(container *sqlstore.Container, login types.JID) error {
	device, err := container.GetDevice(context.Background(), login)
	if err != nil || device == nil {
		return err
	}
	return device.Delete(context.Background())
}

// historyPause is how long a history waits that could not be downloaded.
var historyPause = 10 * time.Minute

// connectTimeout is how long WhatsApp may take to let a linked device in.
var connectTimeout = 2 * time.Minute

// keepTrying has whatsmeow go on when a linked device cannot reach WhatsApp, also at the
// start: at login the network may come up after the bridge. The pauses stay well below
// connectTimeout, and offline hears of every failure.
func keepTrying(client *whatsmeow.Client, offline chan<- struct{}) {
	client.InitialAutoReconnect = client.Store.ID != nil
	client.AutoReconnectHook = func(error) bool {
		client.AutoReconnectErrors = min(client.AutoReconnectErrors, 15) // 2 seconds each
		tell(offline, struct{}{})
		return true
	}
}

// waitForEnd starts onConnected at the first connection, and returns the exit code once
// there is a reason to stop.
func waitForEnd(logger waLog.Logger, client interface{ Disconnect() }, offline, connected <-chan struct{},
	endings <-chan ending, stop <-chan os.Signal, onConnected func()) int {
	tooLate := time.After(connectTimeout)
	var check <-chan time.Time
	var last ending
	var leaveAt time.Time
	for {
		select {
		case <-connected:
			tooLate = nil
			if onConnected != nil {
				go onConnected() // it can take many seconds, and Ctrl+C must not wait
				onConnected = nil
			}

		case <-offline:
			if tooLate != nil {
				tooLate = time.After(connectTimeout)
			}

		case <-tooLate:
			logger.Errorf("WhatsApp did not answer within %v. Check the internet connection and start the bridge again", connectTimeout)
			return 1

		case next := <-endings:
			if next.code == startOver {
				return startOver
			}
			logger.Errorf("%s", next.reason)
			// Code 1 has a service manager start the bridge again, and a ban must be over by then.
			if next.code == 1 && time.Now().Add(next.wait).Before(leaveAt) {
				continue
			}
			last = next
			if last.wait == 0 {
				return last.code
			}
			client.Disconnect()
			tooLate = nil
			// Round drops the monotonic clock, which stands still while a laptop sleeps.
			leaveAt = time.Now().Round(0).Add(last.wait)
			check = time.After(0)

		case <-check:
			left := time.Until(leaveAt)
			if left <= 0 {
				return last.code
			}
			if left > time.Minute {
				left = time.Minute
			}
			check = time.After(left)

		case <-stop:
			terminal.last("Disconnecting...\n")
			return 0
		}
	}
}

// groupName asks for the name of a group, at most once an hour: a group may have
// no name, and this comes up with every message in it.
func (store *MessageStore) groupName(jid types.JID, now time.Time, ask func() string) string {
	if last, ok := store.groupsAsked.Load(jid); ok && now.Sub(last.(time.Time)) < time.Hour {
		return ""
	}
	store.groupsAsked.Store(jid, now)
	return ask()
}

// GetChatName determines the appropriate name for a chat based on JID and other info
func GetChatName(client *whatsmeow.Client, messageStore *MessageStore, jid types.JID, chatJID string, conversation interface{}, sender string) string {
	// First, check if chat already exists in database with a name
	var existingName string
	err := messageStore.db.QueryRow("SELECT name FROM chats WHERE jid = ?", chatJID).Scan(&existingName)
	groupPlaceholder := fmt.Sprintf("Group %s", jid.User)
	if err == nil && existingName != "" && !(jid.Server == "g.us" && existingName == groupPlaceholder) {
		// The cached name may be a placeholder (the bare number, or a push name).
		// If a better name is known now, refresh it.
		if jid.Server != "g.us" && isPlaceholderName(existingName) {
			if better := betterChatName(context.Background(), client.Store.Contacts, client.Store.LIDs, jid, existingName); better != "" {
				return better
			}
		}
		// Chat exists with a name, use that
		return existingName
	}

	// Need to determine chat name
	var name string

	if jid.Server == "g.us" {
		// This is a group chat

		// Use conversation data if provided (from history sync)
		if conversation != nil {
			// Extract name from conversation if available
			// This uses type assertions to handle different possible types
			var displayName, convName *string
			// Try to extract the fields we care about regardless of the exact type
			v := reflect.ValueOf(conversation)
			if v.Kind() == reflect.Ptr && !v.IsNil() {
				v = v.Elem()

				// Try to find DisplayName field
				if displayNameField := v.FieldByName("DisplayName"); displayNameField.IsValid() && displayNameField.Kind() == reflect.Ptr && !displayNameField.IsNil() {
					dn := displayNameField.Elem().String()
					displayName = &dn
				}

				// Try to find Name field
				if nameField := v.FieldByName("Name"); nameField.IsValid() && nameField.Kind() == reflect.Ptr && !nameField.IsNil() {
					n := nameField.Elem().String()
					convName = &n
				}
			}

			// Use the name we found
			if displayName != nil && *displayName != "" {
				name = *displayName
			} else if convName != nil && *convName != "" {
				name = *convName
			}
		}

		// If we didn't get a name, try group info
		if name == "" {
			name = messageStore.groupName(jid, time.Now(), func() string {
				// The message waits for this answer.
				ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
				defer cancel()
				groupInfo, err := client.GetGroupInfo(ctx, jid)
				if err != nil {
					return ""
				}
				return groupInfo.Name
			})
			if name == "" {
				// Fallback name for groups
				name = groupPlaceholder
			}
		}
	} else {
		// This is an individual contact
		// Not the sender: in a one-to-one chat that may be me.
		if name = contactName(context.Background(), client.Store.Contacts, client.Store.LIDs, jid); name == "" {
			name = jid.User
		}
	}

	return name
}

// AnnounceHistory notes a history that the phone has put on WhatsApp's servers.
func (store *MessageStore) AnnounceHistory(id string, history *waE2E.HistorySyncNotification) error {
	notification, err := proto.Marshal(history)
	if err != nil {
		return err
	}
	_, err = store.write("INSERT INTO pending_history (id, notification) VALUES (?, ?) ON CONFLICT DO NOTHING", id, notification)
	return err
}

// importHistories stores the announced histories, oldest first. WhatsApp announces a
// history only once and whatsmeow confirms that at once, so an announcement is kept until
// all of the history is stored: after an interruption the next start goes on with it. One
// that cannot be downloaded now keeps its place, and the others go on without it.
func importHistories(client *whatsmeow.Client, media mediaServer, messageStore *MessageStore, logger waLog.Logger) error {
	tried := []string{}
	var failed error
	for {
		var id string
		var notification []byte
		before, err := json.Marshal(tried)
		if err != nil {
			return err
		}
		err = messageStore.db.QueryRow("SELECT id, notification FROM pending_history WHERE id NOT IN (SELECT value FROM json_each(?)) ORDER BY rowid LIMIT 1", string(before)).
			Scan(&id, &notification)
		if errors.Is(err, sql.ErrNoRows) {
			return failed
		} else if err != nil {
			return fmt.Errorf("%w: %w", errNotSaved, err)
		}
		tried = append(tried, id)
		if err := importHistory(client, media, messageStore, notification, logger); errors.Is(err, errNotSaved) {
			return err
		} else if err != nil {
			failed = err
			continue
		}
		if _, err := messageStore.write("DELETE FROM pending_history WHERE id = ?", id); err != nil {
			return err
		}
	}
}

// importHistory returns an error only if the history can be stored later. One that cannot
// be read is given up, as whatsmeow does itself; it would fail again at every start.
func importHistory(client *whatsmeow.Client, media mediaServer, messageStore *MessageStore, notification []byte, logger waLog.Logger) error {
	defer func() {
		if err := recover(); err != nil {
			logger.Errorf("Failed to read a history sync: %v\n%s", err, debug.Stack())
		}
	}()
	ctx := messageStore.life
	var history waE2E.HistorySyncNotification
	err := proto.Unmarshal(notification, &history)
	if err != nil {
		logger.Errorf("Failed to read a history sync: %v", err)
		return nil
	}
	if history.InitialHistBootstrapInlinePayload == nil {
		if !strings.HasPrefix(history.GetDirectPath(), "/") || len(history.GetFileEncSHA256()) != sha256.Size {
			logger.Errorf("Failed to download history sync: it does not say where it is")
			return nil
		}
		packed, err := media.Download(ctx, &history)
		if goneForGood(err) {
			logger.Errorf("Failed to download history sync: %v", err)
			return nil
		} else if ctx.Err() != nil {
			return ctx.Err()
		} else if err != nil {
			logger.Warnf("Failed to download history sync, will try again: %v", err)
			return err
		}
		history.InitialHistBootstrapInlinePayload = packed
	}
	// true has whatsmeow store what else came with the history first. Its pairs of phone
	// numbers and hidden ids decide which chat a message belongs to.
	data, err := client.DownloadHistorySync(ctx, &history, true)
	if ctx.Err() != nil {
		return ctx.Err()
	} else if err != nil {
		logger.Errorf("Failed to read a history sync: %v", err)
		return nil
	}
	if err := handleHistorySync(client, messageStore, &events.HistorySync{Data: data, Notification: &history}, logger); err != nil {
		return err
	}
	err = client.DeleteMedia(ctx, whatsmeow.MediaHistory, history.GetDirectPath(), history.GetFileEncSHA256(), history.GetEncHandle())
	if err != nil {
		logger.Warnf("Failed to delete history sync media from server: %v", err)
	}
	return nil
}

// goneForGood reports whether a history can never be downloaded. Everything else passes, and
// in the end WhatsApp deletes the file, which is one of these answers.
func goneForGood(err error) bool {
	for _, final := range []error{
		whatsmeow.ErrMediaDownloadFailedWith403, whatsmeow.ErrMediaDownloadFailedWith404, whatsmeow.ErrMediaDownloadFailedWith410,
		whatsmeow.ErrInvalidMediaEncSHA256, whatsmeow.ErrInvalidMediaHMAC, whatsmeow.ErrInvalidMediaSHA256,
	} {
		if errors.Is(err, final) {
			return true
		}
	}
	return false
}

// Handle history sync events. It fails only if the database takes no writes or ends.
func handleHistorySync(client *whatsmeow.Client, messageStore *MessageStore, historySync *events.HistorySync, logger waLog.Logger) error {
	syncedCount, chats := 0, map[types.JID]bool{}
	for _, conversation := range historySync.Data.Conversations {
		// Parse JID from the conversation
		if conversation.ID == nil {
			continue
		}

		chatJID := *conversation.ID
		if chatJID == "status@broadcast" {
			continue // skip Status/Stories, not a real chat
		}

		// Try to parse the JID
		jid, err := types.ParseJID(chatJID)
		if err != nil {
			logger.Warnf("Failed to parse JID %s: %v", chatJID, err)
			continue
		}
		jid = historySyncChat(context.Background(), client.Store.LIDs, jid)
		chatJID = jid.String()
		since := int64(0)
		if historySync.Data.GetSyncType() == waHistorySync.HistorySync_ON_DEMAND {
			other, err := otherID(chatJID, client.Store.GetAltJID)
			if err != nil {
				return err
			}
			if err := messageStore.db.QueryRow("SELECT COALESCE(MAX(since), 0) FROM chats WHERE jid IN (?, ?)", chatJID, other).Scan(&since); err != nil {
				return err
			}
		}

		// Get appropriate chat name by passing the history sync conversation directly
		name := GetChatName(client, messageStore, jid, chatJID, conversation, "")

		// Process messages
		messages := conversation.Messages
		if len(messages) > 0 {
			// Compute the chat's last_message_time as the MAX valid timestamp
			// across the WHOLE conversation, not messages[0]: a malformed head
			// element (nil / zero timestamp) must not gate or discard the rest of
			// the conversation.
			var msgTimes []time.Time
			for _, msg := range messages {
				if msg == nil || msg.Message == nil {
					continue
				}
				if ts := msg.Message.GetMessageTimestamp(); ts != 0 {
					msgTimes = append(msgTimes, time.Unix(int64(ts), 0))
				}
			}
			if lastMessageTime := latestValidTimestamp(msgTimes); !lastMessageTime.IsZero() {
				// Only create/update the chat row when the conversation has at
				// least one valid message (also keeps the messages FK satisfied).
				if err := messageStore.StoreChat(chatJID, name, lastMessageTime); err != nil {
					return err
				}
			}

			// Store messages, skipping only the individual malformed ones.
			for _, msg := range messages {
				if msg == nil || msg.Message == nil || msg.Message.GetMessageTimestamp() == 0 || int64(msg.Message.GetMessageTimestamp()) < since {
					continue
				}
				if err := messageStore.life.Err(); err != nil {
					return err // the rest comes with the next import
				}
				kind := ""
				evt, err := parseHistoryMessage(client, jid, msg.Message)
				if err == nil {
					kind, _, err = fileMessage(client, messageStore, evt, jid, func(types.JID) error { return nil })
				}
				if errors.Is(err, errNotSaved) {
					return err
				} else if err != nil {
					logger.Warnf("Failed to store history message: %v", err)
				} else if kind != "" {
					syncedCount++
					chats[jid] = true
				}
			}
		}
	}

	progress := ""
	if historySync.Data.Progress != nil {
		progress = fmt.Sprintf(", %d%% done", historySync.Data.GetProgress())
	}
	if syncedCount > 0 || len(historySync.Data.Conversations) > 0 && messageStore.sharingMode() == shareChosen {
		messageStore.histories.Add(1)
	}
	say("History sync: %s from %s stored%s (%s)\n", counted(syncedCount, "message"), counted(len(chats), "chat"), progress, historySync.Data.GetSyncType())
	return nil
}

// parseHistoryMessage reads a message from a history sync the way live messages
// arrive. A group message that names no author is kept under the group's own id,
// where StoreMessage lets a later sync fill in the author.
func parseHistoryMessage(client *whatsmeow.Client, chat types.JID, msg *waWeb.WebMessageInfo) (*events.Message, error) {
	if msg.GetParticipant() == "" && msg.GetKey().GetParticipant() == "" {
		msg.Participant = proto.String(chat.String())
	}
	// In a chat under a LID, whatsmeow gives up when it does not know mine yet.
	if own := client.Store.GetJID(); chat.Server == types.HiddenUserServer && client.Store.GetLID().IsEmpty() && !own.IsEmpty() &&
		msg.GetKey().GetFromMe() && msg.GetOriginalSelfAuthorUserJIDString() == "" {
		msg.OriginalSelfAuthorUserJIDString = proto.String(own.ToNonAD().String())
	}
	evt, err := client.ParseWebMessage(chat, msg)
	if err != nil {
		return nil, err
	}
	// It reads an edit without the usual wrapper, too, but does not say that it was one.
	raw := (&events.Message{RawMessage: msg.GetMessage()}).UnwrapRaw().Message
	evt.IsEdit = evt.IsEdit || raw.GetProtocolMessage().GetType() == waProto.ProtocolMessage_MESSAGE_EDIT
	return evt, nil
}

// requestHistorySync asks the user's primary device for the `count` messages
// immediately before an anchor message in one chat. The response arrives
// asynchronously as an *events.HistorySync (type ON_DEMAND) and is stored by
// handleHistorySync; re-runs are non-destructive.
//
// BuildHistorySyncRequest dereferences the anchor unconditionally, so a chat
// with no stored message cannot be filled this way.
func requestHistorySync(client *whatsmeow.Client, messageStore *MessageStore, count int, chatJID, messageID, requestChatJID string) error {
	if client == nil {
		return fmt.Errorf("client is not initialized")
	}
	if !client.IsConnected() {
		return fmt.Errorf("client is not connected to WhatsApp")
	}
	if client.Store.ID == nil {
		return fmt.Errorf("client is not linked to WhatsApp yet")
	}
	if count <= 0 {
		count = 100
	}

	historyMsg, before, err := olderMessages(client, messageStore, count, chatJID, messageID, requestChatJID)
	if err != nil {
		return err
	}

	// On-demand history requests are peer-data-operation messages addressed to
	// the user's own device (per BuildHistorySyncRequest docs), not to a chat.
	if _, err := client.SendPeerMessage(context.Background(), historyMsg); err != nil {
		return fmt.Errorf("failed to request history sync: %w", err)
	}

	say("History sync requested (%d messages before %s). Waiting for server response...\n", count, printable(before))
	return nil
}

// olderMessages builds the request for requestHistorySync, and returns the anchor's id.
func olderMessages(client *whatsmeow.Client, messageStore *MessageStore, count int, chatJID, messageID, requestChatJID string) (*waE2E.Message, string, error) {
	anchor, err := historyAnchor(messageStore, chatJID, messageID)
	if err != nil {
		return nil, "", err
	}
	stored := anchor.Chat.String()
	if requestChatJID != "" {
		if anchor.Chat, err = types.ParseJID(requestChatJID); err != nil {
			return nil, "", fmt.Errorf("invalid request chat JID %q: %w", requestChatJID, err)
		}
	}
	if err := messageStore.wantOlder(client.Store.GetAltJID, stored, anchor.Chat.String()); err != nil {
		return nil, "", err
	}
	return client.BuildHistorySyncRequest(&anchor, count), anchor.ID, nil
}

// historyAnchor returns the stored message (messageID in chatJID) to request
// history before, or the oldest stored message when none is named.
func historyAnchor(store *MessageStore, chatJID, messageID string) (types.MessageInfo, error) {
	query := "SELECT id, chat_jid, is_from_me, timestamp FROM messages ORDER BY CAST(strftime('%s', timestamp) AS INTEGER) ASC LIMIT 1"
	args := []any{}
	if messageID != "" {
		query = "SELECT id, chat_jid, is_from_me, timestamp FROM messages WHERE id = ? AND chat_jid = ?"
		args = []any{messageID, chatJID}
	}

	var id, anchorChatJID string
	var fromMe bool
	var timestamp time.Time
	if err := store.db.QueryRow(query, args...).Scan(&id, &anchorChatJID, &fromMe, &timestamp); err != nil {
		if err == sql.ErrNoRows {
			return types.MessageInfo{}, fmt.Errorf("no stored message to anchor the history request on (chat %q, message %q)", chatJID, messageID)
		}
		return types.MessageInfo{}, fmt.Errorf("failed to find an anchor message: %w", err)
	}

	chat, err := types.ParseJID(anchorChatJID)
	if err != nil {
		return types.MessageInfo{}, fmt.Errorf("invalid anchor chat JID %q: %w", anchorChatJID, err)
	}
	return types.MessageInfo{
		MessageSource: types.MessageSource{Chat: chat, IsFromMe: fromMe},
		ID:            id,
		Timestamp:     timestamp,
	}, nil
}

// analyzeOggOpus tries to extract duration and generate a simple waveform from an Ogg Opus file
func analyzeOggOpus(data []byte) (duration uint32, waveform []byte, err error) {
	// Try to detect if this is a valid Ogg file by checking for the "OggS" signature
	// at the beginning of the file
	if len(data) < 4 || string(data[0:4]) != "OggS" {
		return 0, nil, fmt.Errorf("not a valid Ogg file (missing OggS signature)")
	}

	// Parse Ogg pages to find the last page with a valid granule position
	var lastGranule uint64
	var sampleRate uint32 = 48000 // Default Opus sample rate
	var preSkip uint16 = 0
	var foundOpusHead bool

	// Scan through the file looking for Ogg pages
	for i := 0; i < len(data); {
		// Check if we have enough data to read Ogg page header
		if i+27 >= len(data) {
			break
		}

		// Verify Ogg page signature
		if string(data[i:i+4]) != "OggS" {
			// Skip until next potential page
			i++
			continue
		}

		// Extract header fields
		granulePos := binary.LittleEndian.Uint64(data[i+6 : i+14])
		pageSeqNum := binary.LittleEndian.Uint32(data[i+18 : i+22])
		numSegments := int(data[i+26])

		// Extract segment table
		if i+27+numSegments >= len(data) {
			break
		}
		segmentTable := data[i+27 : i+27+numSegments]

		// Calculate page size
		pageSize := 27 + numSegments
		for _, segLen := range segmentTable {
			pageSize += int(segLen)
		}
		if i+pageSize > len(data) {
			break // cut off
		}

		// Check if we're looking at an OpusHead packet (should be in first few pages)
		if !foundOpusHead && pageSeqNum <= 1 {
			// Look for "OpusHead" marker in this page
			pageData := data[i : i+pageSize]
			headPos := bytes.Index(pageData, []byte("OpusHead"))
			if headPos >= 0 && headPos+12 < len(pageData) {
				// Found OpusHead, extract sample rate and pre-skip
				// OpusHead format: Magic(8) + Version(1) + Channels(1) + PreSkip(2) + SampleRate(4) + ...
				headPos += 8 // Skip "OpusHead" marker
				// PreSkip is 2 bytes at offset 10
				if headPos+16 <= len(pageData) {
					preSkip = binary.LittleEndian.Uint16(pageData[headPos+10 : headPos+12])
					sampleRate = binary.LittleEndian.Uint32(pageData[headPos+12 : headPos+16])
					foundOpusHead = true
					say("Found OpusHead: sampleRate=%d, preSkip=%d\n", sampleRate, preSkip)
				}
			}
		}

		// Keep track of last valid granule position
		if granulePos != 0 {
			lastGranule = granulePos
		}

		// Move to next page
		i += pageSize
	}

	if !foundOpusHead {
		say("Warning: OpusHead not found, using default values\n")
	}

	// Calculate duration based on granule position
	if lastGranule > 0 {
		// Formula for duration: (lastGranule - preSkip) / sampleRate
		durationSeconds := float64(lastGranule-uint64(preSkip)) / float64(sampleRate)
		duration = uint32(math.Ceil(durationSeconds))
		say("Calculated Opus duration from granule: %f seconds (lastGranule=%d)\n",
			durationSeconds, lastGranule)
	} else {
		// Fallback to rough estimation if granule position not found
		say("Warning: No valid granule position found, using estimation\n")
		durationEstimate := float64(len(data)) / 2000.0 // Very rough approximation
		duration = uint32(durationEstimate)
	}

	// Make sure we have a reasonable duration (at least 1 second, at most 300 seconds)
	if duration < 1 {
		duration = 1
	} else if duration > 300 {
		duration = 300
	}

	// Generate waveform
	waveform = placeholderWaveform(duration)

	say("Ogg Opus analysis: size=%d bytes, calculated duration=%d sec, waveform=%d bytes\n",
		len(data), duration, len(waveform))

	return duration, waveform, nil
}

// min returns the smaller of x or y
func min(x, y int) int {
	if x < y {
		return x
	}
	return y
}

// placeholderWaveform generates a synthetic waveform for WhatsApp voice messages
// that appears natural with some variability based on the duration
func placeholderWaveform(duration uint32) []byte {
	// WhatsApp expects a 64-byte waveform for voice messages
	const waveformLength = 64
	waveform := make([]byte, waveformLength)

	// Seed the random number generator for consistent results with the same duration
	rand.Seed(int64(duration))

	// Create a more natural looking waveform with some patterns and variability
	// rather than completely random values

	// Base amplitude and frequency - longer messages get faster frequency
	baseAmplitude := 35.0
	frequencyFactor := float64(min(int(duration), 120)) / 30.0

	for i := range waveform {
		// Position in the waveform (normalized 0-1)
		pos := float64(i) / float64(waveformLength)

		// Create a wave pattern with some randomness
		// Use multiple sine waves of different frequencies for more natural look
		val := baseAmplitude * math.Sin(pos*math.Pi*frequencyFactor*8)
		val += (baseAmplitude / 2) * math.Sin(pos*math.Pi*frequencyFactor*16)

		// Add some randomness to make it look more natural
		val += (rand.Float64() - 0.5) * 15

		// Add some fade-in and fade-out effects
		fadeInOut := math.Sin(pos * math.Pi)
		val = val * (0.7 + 0.3*fadeInOut)

		// Center around 50 (typical voice baseline)
		val = val + 50

		// Ensure values stay within WhatsApp's expected range (0-100)
		if val < 0 {
			val = 0
		} else if val > 100 {
			val = 100
		}

		waveform[i] = byte(val)
	}

	return waveform
}

type lidForPN interface {
	GetLIDForPN(ctx context.Context, pn types.JID) (types.JID, error)
}

// historySyncChat files a phone-number conversation, live or from history, under the
// contact's LID when one is known: most messages for that contact arrive under the LID.
func historySyncChat(ctx context.Context, lids lidForPN, jid types.JID) types.JID {
	if jid.Server != types.DefaultUserServer {
		return jid
	}
	if lid, err := lids.GetLIDForPN(ctx, jid); err == nil && !lid.IsEmpty() {
		return lid
	}
	return jid
}

type contactGetter interface {
	GetContact(ctx context.Context, jid types.JID) (types.ContactInfo, error)
}

type lidMapper interface {
	GetPNForLID(ctx context.Context, lid types.JID) (types.JID, error)
	GetLIDForPN(ctx context.Context, pn types.JID) (types.JID, error)
}

// contactName returns the address-book name, else the business name, else the
// name the person set themselves; "" if none. The last two are marked "~", as
// WhatsApp marks the last.
// Address-book names are kept under the phone number and push names often
// under the LID, so both are looked up.
func contactName(ctx context.Context, contacts contactGetter, lids lidMapper, jid types.JID) string {
	ids := []types.JID{jid}
	var twin types.JID
	var err error
	switch jid.Server {
	case types.HiddenUserServer:
		twin, err = lids.GetPNForLID(ctx, jid)
	case types.DefaultUserServer:
		twin, err = lids.GetLIDForPN(ctx, jid)
	}
	if err == nil && !twin.IsEmpty() {
		ids = append(ids, twin)
	}
	var business, push string
	for _, id := range ids {
		c, err := contacts.GetContact(ctx, id)
		if err != nil {
			continue
		}
		if c.FullName != "" {
			return c.FullName
		}
		if business == "" {
			business = c.BusinessName
		}
		if push == "" {
			push = c.PushName
		}
	}
	// Only the address-book name is mine; a business picks its name like anyone
	// else, so it is marked too and cannot pass for a contact.
	for _, own := range []string{business, push} {
		if own == "" {
			continue
		}
		if !strings.HasPrefix(own, "~") {
			own = "~" + own
		}
		return own
	}
	return ""
}

// betterChatName returns a name to replace a placeholder with, or "" to keep it:
// the contact-store name, else the chat's own number when the placeholder is
// some other number (mine, from an old fallback).
func betterChatName(ctx context.Context, contacts contactGetter, lids lidMapper, jid types.JID, current string) string {
	name := contactName(ctx, contacts, lids, jid)
	if name == "" && strings.Trim(current, "0123456789") == "" {
		name = jid.User
	}
	if name == current {
		return ""
	}
	return name
}

// isPlaceholderName reports whether a chat's stored name is only a number (its
// own, or mine from an old fallback) or a self-set push name, which a
// better-known name should replace.
func isPlaceholderName(name string) bool {
	return strings.Trim(name, "0123456789") == "" || strings.HasPrefix(name, "~")
}

// refreshChatNames renames one-to-one chats whose stored name is a placeholder
// when a better name is known, and returns how many it renamed.
func refreshChatNames(ctx context.Context, store *MessageStore, contacts contactGetter, lids lidMapper) (int, error) {
	rows, err := store.db.Query("SELECT jid, name FROM chats")
	if err != nil {
		return 0, err
	}
	type chat struct{ jid, name string }
	var chats []chat
	for rows.Next() {
		var c chat
		var name sql.NullString
		if err := rows.Scan(&c.jid, &name); err != nil {
			rows.Close()
			return 0, err
		}
		c.name = name.String
		chats = append(chats, c)
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return 0, err
	}

	renamed := 0
	for _, c := range chats {
		if err := ctx.Err(); err != nil {
			return renamed, err
		}
		jid, err := types.ParseJID(c.jid)
		if err != nil || (jid.Server != types.DefaultUserServer && jid.Server != types.HiddenUserServer) {
			continue
		}
		var name string
		if isPlaceholderName(c.name) {
			name = betterChatName(ctx, contacts, lids, jid, c.name)
		} else if marked := contactName(ctx, contacts, lids, jid); marked == "~"+c.name {
			// Stored unmarked by an earlier version.
			name = marked
		}
		if name == "" {
			continue
		}
		if err := store.RenameChat(c.jid, name); err != nil {
			return renamed, err
		}
		renamed++
	}
	return renamed, nil
}

// decodeResyncRequest reads the optional JSON body. An anchor message is named by
// chat and id together; without one the request starts from the oldest stored
// message, so a chat alone would be silently ignored.
func decodeResyncRequest(r *http.Request) (ResyncHistoryRequest, error) {
	var req ResyncHistoryRequest
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil && err != io.EOF {
		return req, fmt.Errorf("invalid request body: %v", err)
	}
	if (req.ChatJID == "") != (req.MessageID == "") {
		return req, fmt.Errorf("chat_jid and message_id must be given together")
	}
	if req.RequestChatJID != "" && req.MessageID == "" {
		return req, fmt.Errorf("request_chat_jid needs chat_jid and message_id")
	}
	return req, nil
}
