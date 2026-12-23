package main

import (
	"context"
	"database/sql"
	"encoding/binary"
	"encoding/json"
	"fmt"
	"io"
	"math"
	"math/rand"
	"net"
	"net/http"
	"os"
	"os/signal"
	"path/filepath"
	"reflect"
	"strconv"
	"strings"
	"syscall"
	"time"
	"unicode"
	"unicode/utf8"

	"github.com/mattn/go-isatty"
	"github.com/mdp/qrterminal"
	_ "modernc.org/sqlite" // pure Go, so building needs no C compiler

	"bytes"

	"go.mau.fi/whatsmeow"
	waProto "go.mau.fi/whatsmeow/binary/proto"
	"go.mau.fi/whatsmeow/proto/waMmsRetry"
	"go.mau.fi/whatsmeow/store/sqlstore"
	"go.mau.fi/whatsmeow/types"
	"go.mau.fi/whatsmeow/types/events"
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
	if err := os.MkdirAll(storeDir(), 0o700); err != nil {
		return err
	}
	return os.Chmod(storeDir(), 0o700)
}

// storeDSN is the SQLite address of a file in the store. _time_format keeps times
// in the form that existing stores and the MCP server use.
func storeDSN(file string) string {
	path := filepath.ToSlash(filepath.Join(storeDir(), file))
	return "file:" + strings.NewReplacer("%", "%25", "?", "%3f", "#", "%23").Replace(path) +
		"?_foreign_keys=on&_busy_timeout=10000&_time_format=sqlite"
}

// Initialize message store
func NewMessageStore() (*MessageStore, error) {
	if err := makeStoreDir(); err != nil {
		return nil, fmt.Errorf("failed to create store directory: %v", err)
	}

	// Open SQLite database for messages
	// WAL: someone reading does not hold up an arriving message, and a first
	// history sync is several times faster.
	db, err := sql.Open("sqlite", storeDSN("messages.db")+"&_journal_mode=WAL")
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
			PRIMARY KEY (id, chat_jid),
			FOREIGN KEY (chat_jid) REFERENCES chats(jid)
		);
	`)
	if err != nil {
		db.Close()
		return nil, fmt.Errorf("failed to create tables: %v", err)
	}

	// Backfill direct_path for databases created before the column existed.
	// A fresh DB already has it from CREATE TABLE above, so ignore the
	// "duplicate column name" error that ALTER then returns.
	if _, err := db.Exec("ALTER TABLE messages ADD COLUMN direct_path TEXT"); err != nil &&
		!strings.Contains(err.Error(), "duplicate column name") {
		db.Close()
		return nil, fmt.Errorf("failed to add direct_path column: %v", err)
	}

	return &MessageStore{db: db}, nil
}

// Close the database connection
func (store *MessageStore) Close() error {
	return store.db.Close()
}

// Store a chat in the database.
// last_message_time only ever ADVANCES: an out-of-order or history-sync write
// must not move a chat's newest-activity time backward. Stored times carry the
// offset of the zone the bridge ran in, so they are compared as instants, not
// as text.
func (store *MessageStore) StoreChat(jid, name string, lastMessageTime time.Time) error {
	_, err := store.db.Exec(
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

	// Not INSERT OR REPLACE: that drops the row, and with it the transcription
	// column the MCP server (transcribe.py) adds and owns. An existing filename is
	// kept because the media was saved to disk under it.
	_, err := store.db.Exec(
		`INSERT INTO messages
		(id, chat_jid, sender, content, timestamp, is_from_me, media_type, filename, url, direct_path, media_key, file_sha256, file_enc_sha256, file_length)
		VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)
		ON CONFLICT(id, chat_jid) DO UPDATE SET
			sender = excluded.sender,
			content = excluded.content,
			timestamp = excluded.timestamp,
			is_from_me = excluded.is_from_me,
			media_type = excluded.media_type,
			filename = CASE WHEN COALESCE(messages.filename, '') != '' THEN messages.filename ELSE excluded.filename END,
			url = excluded.url,
			direct_path = excluded.direct_path,
			media_key = excluded.media_key,
			file_sha256 = excluded.file_sha256,
			file_enc_sha256 = excluded.file_enc_sha256,
			file_length = excluded.file_length`,
		id, chatJID, sender, content, timestamp, isFromMe, mediaType, filename, url, directPath, mediaKey, fileSHA256, fileEncSHA256, fileLength,
	)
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
	return ""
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

// Function to send a WhatsApp message
func sendWhatsAppMessage(client *whatsmeow.Client, messageStore *MessageStore, recipient string, message string, mediaPath string) (bool, string) {
	if !client.IsConnected() {
		return false, "Not connected to WhatsApp"
	}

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

	msg := &waProto.Message{}

	// Check if we have media to send
	if mediaPath != "" {
		// Read media file
		mediaData, err := os.ReadFile(mediaPath)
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
			mediaType = whatsmeow.MediaDocument
			mimeType = "application/octet-stream"
		}

		// Upload media to WhatsApp servers
		resp, err := client.Upload(context.Background(), mediaData, mediaType)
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
				fmt.Printf("Not an Ogg Opus file: %s\n", mimeType)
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
			msg.DocumentMessage = &waProto.DocumentMessage{
				Title:         proto.String(mediaPath[strings.LastIndex(mediaPath, "/")+1:]),
				Caption:       proto.String(message),
				Mimetype:      proto.String(mimeType),
				URL:           &resp.URL,
				DirectPath:    &resp.DirectPath,
				MediaKey:      resp.MediaKey,
				FileEncSHA256: resp.FileEncSHA256,
				FileSHA256:    resp.FileSHA256,
				FileLength:    &resp.FileLength,
			}
		}
	} else {
		msg.Conversation = proto.String(message)
	}

	return deliverMessage(client, messageStore, recipientJID, recipient, msg, sentChatName(client, messageStore), client.Log)
}

type messageSender interface {
	SendMessage(ctx context.Context, to types.JID, message *waProto.Message, extra ...whatsmeow.SendRequestExtra) (whatsmeow.SendResponse, error)
}

// deliverMessage sends msg and records it in the local history. WhatsApp does
// not echo a message back to the device that sent it, so no event will store it.
// A failed write still reports success: the message is already delivered, and a
// failure would invite a resend.
func deliverMessage(sender messageSender, store *MessageStore, to types.JID, recipient string, msg *waProto.Message,
	chatName func(types.JID) string, logger waLog.Logger) (bool, string) {
	resp, err := sender.SendMessage(context.Background(), to, msg)
	if err != nil {
		return false, fmt.Sprintf("Error sending message: %v", err)
	}

	if err := recordSentMessage(store, resp, msg, chatName); err != nil {
		logger.Warnf("Sent message %s to %s but failed to store it: %v", resp.ID, resp.Chat, err)
		return true, fmt.Sprintf("Message sent to %s, but it was not saved to the local history: %v", recipient, err)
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
		return GetChatName(client, store, jid, jid.String(), nil, "", client.Log)
	}
}

func recordSentMessage(store *MessageStore, resp whatsmeow.SendResponse, msg *waProto.Message, chatName func(types.JID) string) error {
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

	chatJID := resp.Chat.String()
	if err := store.StoreChat(chatJID, chatName(resp.Chat), timestamp); err != nil {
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

	// Check for video message
	if vid := msg.GetVideoMessage(); vid != nil {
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
// '@'). The sender column stores the bare user everywhere; the live path uses
// msg.Info.Sender.User, so the history-sync path strips Key.Participant to match.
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
// Toggle off with WHATSAPP_EAGER_DOWNLOAD=false.
func eagerDownloadEnabled() bool {
	return strings.ToLower(os.Getenv("WHATSAPP_EAGER_DOWNLOAD")) != "false"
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

func handleMessage(client *whatsmeow.Client, messageStore *MessageStore, msg *events.Message, logger waLog.Logger) {
	// Save message to database
	chatJID := msg.Info.Chat.String()
	// Skip WhatsApp Status/Stories (status@broadcast): not a real chat, and it
	// spams sender-key decrypt errors and clutters the DB with story media.
	if chatJID == "status@broadcast" {
		return
	}
	sender := msg.Info.Sender.User

	// Extract text content
	content := extractTextContent(msg.Message)

	// Extract media info
	mediaType, filename, url, directPath, mediaKey, fileSHA256, fileEncSHA256, fileLength := extractMediaInfo(msg.Message)

	// Skip if there's no content and no media
	if content == "" && mediaType == "" {
		return
	}

	// Make the stored media filename unique per message so same-second media
	// don't collide on the timestamp-based name from extractMediaInfo.
	if mediaType != "" {
		filename = uniqueMediaFilename(msg.Info.ID, filename)
	}

	// Get appropriate chat name (pass nil for conversation since we don't have one for regular messages)
	name := GetChatName(client, messageStore, msg.Info.Chat, chatJID, nil, sender, logger)

	// Update chat in database with the message timestamp (keeps last message time
	// updated). Only for messages we actually store, so a reaction/edit with no
	// stored content doesn't float an empty chat to the top of the list.
	err := messageStore.StoreChat(chatJID, name, msg.Info.Timestamp)
	if err != nil {
		logger.Warnf("Failed to store chat: %v", err)
	}

	// Store message in database
	err = messageStore.StoreMessage(
		msg.Info.ID,
		chatJID,
		sender,
		content,
		msg.Info.Timestamp,
		msg.Info.IsFromMe,
		mediaType,
		filename,
		url,
		directPath,
		mediaKey,
		fileSHA256,
		fileEncSHA256,
		fileLength,
	)

	if err != nil {
		logger.Warnf("Failed to store message: %v", err)
	} else {
		// Log message reception
		timestamp := msg.Info.Timestamp.Format("2006-01-02 15:04:05")
		direction := "←"
		if msg.Info.IsFromMe {
			direction = "→"
		}

		// Never the text: a service manager keeps this output outside the store.
		kind := mediaType
		if kind == "" {
			kind = "text"
		}
		fmt.Printf("[%s] %s %s: %s %s\n", timestamp, direction, sender, kind, msg.Info.ID)

		// Eager-download media now, while the CDN URL is still valid (best-effort,
		// off the event path). Live messages only — history-sync media is usually
		// already expired. See eagerDownloadEnabled for the why.
		if mediaType != "" && eagerDownloadEnabled() && fileLength > 0 && fileLength <= maxEagerBytes() {
			go func(id, cjid string) {
				if ok, _, _, path, err := downloadMedia(client, messageStore, id, cjid); err != nil {
					logger.Warnf("Eager media download failed for %s: %v", id, err)
				} else if ok {
					logger.Infof("Eager-downloaded media to %s", path)
				}
			}(msg.Info.ID, chatJID)
		}
	}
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
	_, err := store.db.Exec(
		"UPDATE messages SET url = ?, direct_path = ?, media_key = ?, file_sha256 = ?, file_enc_sha256 = ?, file_length = ? WHERE id = ? AND chat_jid = ?",
		url, directPath, mediaKey, fileSHA256, fileEncSHA256, fileLength, id, chatJID,
	)
	return err
}

// UpdateMediaPath refreshes just the url + direct_path for a message after a
// media retry returns a new signed path. The media key and hashes are intrinsic
// to the file's encryption and never change on a retry, so they're left alone.
func (store *MessageStore) UpdateMediaPath(id, chatJID, url, directPath string) error {
	_, err := store.db.Exec(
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

// Function to download media from a message
func downloadMedia(client *whatsmeow.Client, messageStore *MessageStore, messageID, chatJID string) (bool, string, string, string, error) {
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

	fmt.Printf("Attempting to download media for message %s in chat %s...\n", messageID, chatJID)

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
	mediaData, err := client.Download(context.Background(), downloader)
	if err != nil {
		return false, "", "", "", fmt.Errorf("failed to download media: %v", err)
	}

	// Save the downloaded media to file
	if err := os.WriteFile(localPath, mediaData, 0644); err != nil {
		return false, "", "", "", fmt.Errorf("failed to save media file: %v", err)
	}

	fmt.Printf("Successfully downloaded %s media to %s (%d bytes)\n", mediaType, absPath, len(mediaData))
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
	chatJID := evt.ChatID.String()
	messageID := evt.MessageID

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

	ok, mt, filename, path, err := downloadMedia(client, messageStore, messageID, chatJID)
	if err != nil {
		logger.Warnf("Media retry download failed for %s: %v", messageID, err)
		return
	}
	if ok {
		logger.Infof("Media retry succeeded: downloaded %s media %s to %s", mt, filename, path)
	}
}

// Exit codes for failures a restart cannot fix. The systemd unit lists them in
// RestartPreventExitStatus, and read_chat.py in the MCP server maps them to advice.
const (
	exitNeedsLink = 3
	exitOutdated  = 4
)

func fatalExit(evt interface{}) (int, string) {
	switch evt.(type) {
	case *events.ClientOutdated:
		return exitOutdated, "WhatsApp rejected this build as outdated; run update.sh"
	case *events.LoggedOut:
		return exitNeedsLink, "WhatsApp logged this device out; run the bridge in a terminal and scan the QR code"
	}
	return 0, ""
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

// The API has no authentication, so it must not be reachable from other hosts.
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
	switch strings.ToLower(strings.TrimSpace(os.Getenv("WHATSAPP_READ_ONLY"))) {
	case "", "0", "false", "no", "off":
		return false
	}
	return true
}

func restHandler(client *whatsmeow.Client, messageStore *MessageStore) http.Handler {
	mux := http.NewServeMux()
	mux.HandleFunc("/api/status", statusHandler(client))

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
			fmt.Printf("Received request to send %s to %s\n", req.MediaPath, req.Recipient)
		} else {
			fmt.Printf("Received request to send a message to %s\n", req.Recipient)
		}

		// Send the message
		success, message := sendWhatsAppMessage(client, messageStore, req.Recipient, req.Message, req.MediaPath)
		fmt.Println("Message sent", success, message)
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
		success, mediaType, filename, path, err := downloadMedia(client, messageStore, req.MessageID, req.ChatJID)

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

	return localOnly(mux)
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

func startRESTServer(client *whatsmeow.Client, messageStore *MessageStore, port int) {
	serverAddr := listenAddr(port)
	fmt.Printf("Starting REST API server on %s...\n", serverAddr)

	// Run server in a goroutine so it doesn't block
	go func() {
		if err := http.ListenAndServe(serverAddr, restHandler(client, messageStore)); err != nil {
			fmt.Printf("REST API server error: %v\n", err)
		}
	}()
}

func main() {
	// Set up logger
	logger := waLog.Stdout("Client", "INFO", true)
	logger.Infof("Starting WhatsApp client...")

	port, err := restPort()
	if err != nil {
		logger.Errorf("%v", err)
		os.Exit(1)
	}

	// Create database connection for storing session data
	dbLog := waLog.Stdout("Database", "INFO", true)

	if err := makeStoreDir(); err != nil {
		logger.Errorf("Failed to create store directory: %v", err)
		return
	}

	container, err := sqlstore.New(context.Background(), "sqlite", storeDSN("whatsapp.db"), dbLog)
	if err != nil {
		logger.Errorf("Failed to connect to database: %v", err)
		return
	}

	// Get device store - This contains session information
	deviceStore, err := container.GetFirstDevice(context.Background())
	if err != nil {
		if err == sql.ErrNoRows {
			// No device exists, create one
			deviceStore = container.NewDevice()
			logger.Infof("Created new device")
		} else {
			logger.Errorf("Failed to get device: %v", err)
			return
		}
	}

	// Create client instance
	client := whatsmeow.NewClient(deviceStore, logger)
	if client == nil {
		logger.Errorf("Failed to create WhatsApp client")
		return
	}

	// Initialize message store
	messageStore, err := NewMessageStore()
	if err != nil {
		logger.Errorf("Failed to initialize message store: %v", err)
		return
	}
	defer messageStore.Close()

	// Setup event handling for messages and history sync
	client.AddEventHandler(func(evt interface{}) {
		if code, reason := fatalExit(evt); code != 0 {
			logger.Errorf("%s", reason)
			os.Exit(code)
		}
		switch v := evt.(type) {
		case *events.Message:
			// Process regular messages
			handleMessage(client, messageStore, v, logger)

		case *events.HistorySync:
			// Process history sync events
			handleHistorySync(client, messageStore, v, logger)

		case *events.MediaRetry:
			// Phone responded to a media-retry request: decrypt, refresh the
			// path, and download the re-served media off the event path.
			go handleMediaRetry(client, messageStore, v, logger)

		case *events.Connected:
			logger.Infof("Connected to WhatsApp")
		}
	})

	// Create channel to track connection success
	connected := make(chan bool, 1)

	if client.Store.ID == nil && !isatty.IsTerminal(os.Stdout.Fd()) {
		logger.Errorf("Not linked to WhatsApp; run the bridge in a terminal and scan the QR code")
		os.Exit(exitNeedsLink)
	}

	// Connect to WhatsApp
	if client.Store.ID == nil {
		// No ID stored, this is a new client, need to pair with phone
		qrChan, _ := client.GetQRChannel(context.Background())
		err = client.Connect()
		if err != nil {
			logger.Errorf("Failed to connect: %v", err)
			return
		}

		// Print QR code for pairing with phone
		for evt := range qrChan {
			if evt.Event == "code" {
				fmt.Println("\nScan this QR code with your WhatsApp app:")
				qrterminal.GenerateHalfBlock(evt.Code, qrterminal.L, os.Stdout)
			} else if evt.Event == "success" {
				connected <- true
				break
			}
		}

		// Wait for connection
		select {
		case <-connected:
			fmt.Println("\nSuccessfully connected and authenticated!")
		case <-time.After(3 * time.Minute):
			logger.Errorf("Timeout waiting for QR code scan")
			return
		}
	} else {
		// Already logged in, just connect
		err = client.Connect()
		if err != nil {
			logger.Errorf("Failed to connect: %v", err)
			return
		}
		connected <- true
	}

	// Wait a moment for connection to stabilize
	time.Sleep(2 * time.Second)

	if !client.IsConnected() {
		logger.Errorf("Failed to establish stable connection")
		return
	}

	fmt.Println("\n✓ Connected to WhatsApp.")

	if n, err := refreshChatNames(context.Background(), messageStore, client.Store.Contacts, client.Store.LIDs); err != nil {
		logger.Warnf("Failed to refresh chat names: %v", err)
	} else if n > 0 {
		logger.Infof("Renamed %d chats from the contact store", n)
	}

	// Start REST API server
	startRESTServer(client, messageStore, port)

	// Create a channel to keep the main goroutine alive
	exitChan := make(chan os.Signal, 1)
	signal.Notify(exitChan, syscall.SIGINT, syscall.SIGTERM)

	fmt.Println("REST server is running. Press Ctrl+C to disconnect and exit.")

	// Wait for termination signal
	<-exitChan

	fmt.Println("Disconnecting...")
	// Disconnect client
	client.Disconnect()
}

// GetChatName determines the appropriate name for a chat based on JID and other info
func GetChatName(client *whatsmeow.Client, messageStore *MessageStore, jid types.JID, chatJID string, conversation interface{}, sender string, logger waLog.Logger) string {
	// First, check if chat already exists in database with a name
	var existingName string
	err := messageStore.db.QueryRow("SELECT name FROM chats WHERE jid = ?", chatJID).Scan(&existingName)
	if err == nil && existingName != "" {
		// The cached name may be a placeholder (the bare number, or a push name).
		// If a better name is known now, refresh it.
		if jid.Server != "g.us" && isPlaceholderName(existingName) {
			if better := betterChatName(context.Background(), client.Store.Contacts, client.Store.LIDs, jid, existingName); better != "" {
				logger.Infof("Refreshing chat name for %s: %s -> %s", chatJID, existingName, better)
				return better
			}
		}
		// Chat exists with a name, use that
		logger.Infof("Using existing chat name for %s: %s", chatJID, existingName)
		return existingName
	}

	// Need to determine chat name
	var name string

	if jid.Server == "g.us" {
		// This is a group chat
		logger.Infof("Getting name for group: %s", chatJID)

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
			groupInfo, err := client.GetGroupInfo(context.Background(), jid)
			if err == nil && groupInfo.Name != "" {
				name = groupInfo.Name
			} else {
				// Fallback name for groups
				name = fmt.Sprintf("Group %s", jid.User)
			}
		}

		logger.Infof("Using group name: %s", name)
	} else {
		// This is an individual contact
		logger.Infof("Getting name for contact: %s", chatJID)

		// Not the sender: in a one-to-one chat that may be me.
		if name = contactName(context.Background(), client.Store.Contacts, client.Store.LIDs, jid); name == "" {
			name = jid.User
		}

		logger.Infof("Using contact name: %s", name)
	}

	return name
}

// Handle history sync events
func handleHistorySync(client *whatsmeow.Client, messageStore *MessageStore, historySync *events.HistorySync, logger waLog.Logger) {
	fmt.Printf("Received history sync event (%s, chunk %d) with %d conversations\n",
		historySync.Data.GetSyncType(), historySync.Data.GetChunkOrder(), len(historySync.Data.Conversations))

	syncedCount := 0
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
		fmt.Printf("History sync conversation %s (sent as %s): %d messages, end of history %v\n",
			chatJID, *conversation.ID, len(conversation.Messages), conversation.GetEndOfHistoryTransfer())

		// Get appropriate chat name by passing the history sync conversation directly
		name := GetChatName(client, messageStore, jid, chatJID, conversation, "", logger)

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
				messageStore.StoreChat(chatJID, name, lastMessageTime)
			}

			// Store messages, skipping only the individual malformed ones.
			for _, msg := range messages {
				if msg == nil || msg.Message == nil {
					continue
				}

				content := extractTextContent(msg.Message.Message)

				// Extract media info
				var mediaType, filename, url, directPath string
				var mediaKey, fileSHA256, fileEncSHA256 []byte
				var fileLength uint64

				if msg.Message.Message != nil {
					mediaType, filename, url, directPath, mediaKey, fileSHA256, fileEncSHA256, fileLength = extractMediaInfo(msg.Message.Message)
				}

				// Skip messages with no content and no media
				if content == "" && mediaType == "" {
					continue
				}

				// Determine sender. Store the bare user (digits before '@') to
				// match the live path (msg.Info.Sender.User); Key.Participant is a
				// full JID.
				var sender string
				isFromMe := false
				if msg.Message.Key != nil {
					if msg.Message.Key.FromMe != nil {
						isFromMe = *msg.Message.Key.FromMe
					}
					if !isFromMe && msg.Message.Key.Participant != nil && *msg.Message.Key.Participant != "" {
						sender = bareUser(*msg.Message.Key.Participant)
					} else if isFromMe {
						sender = client.Store.ID.User
						if jid.Server == types.HiddenUserServer && !client.Store.GetLID().IsEmpty() {
							sender = client.Store.GetLID().User
						}
					} else {
						sender = jid.User
					}
				} else {
					sender = jid.User
				}

				// Store message
				msgID := ""
				if msg.Message.Key != nil && msg.Message.Key.ID != nil {
					msgID = *msg.Message.Key.ID
				}

				// Make the stored media filename unique per message so same-second
				// media don't collide on the timestamp-based name.
				if mediaType != "" {
					filename = uniqueMediaFilename(msgID, filename)
				}

				// Get message timestamp
				timestamp := time.Time{}
				if ts := msg.Message.GetMessageTimestamp(); ts != 0 {
					timestamp = time.Unix(int64(ts), 0)
				} else {
					continue
				}

				err = messageStore.StoreMessage(
					msgID,
					chatJID,
					sender,
					content,
					timestamp,
					isFromMe,
					mediaType,
					filename,
					url,
					directPath,
					mediaKey,
					fileSHA256,
					fileEncSHA256,
					fileLength,
				)
				if err != nil {
					logger.Warnf("Failed to store history message: %v", err)
				} else {
					syncedCount++
				}
			}
		}
	}

	fmt.Printf("History sync complete. Stored %d messages.\n", syncedCount)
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
		return fmt.Errorf("client is not logged in; scan the QR code first")
	}
	if count <= 0 {
		count = 100
	}

	anchor, err := historyAnchor(messageStore, chatJID, messageID)
	if err != nil {
		return err
	}
	if requestChatJID != "" {
		if anchor.Chat, err = types.ParseJID(requestChatJID); err != nil {
			return fmt.Errorf("invalid request chat JID %q: %w", requestChatJID, err)
		}
	}

	historyMsg := client.BuildHistorySyncRequest(&anchor, count)
	if historyMsg == nil {
		return fmt.Errorf("failed to build history sync request")
	}

	// On-demand history requests are peer-data-operation messages addressed to
	// the user's own device (per BuildHistorySyncRequest docs), not to a chat.
	if _, err := client.SendPeerMessage(context.Background(), historyMsg); err != nil {
		return fmt.Errorf("failed to request history sync: %w", err)
	}

	fmt.Printf("History sync requested (%d messages before %s in %s). Waiting for server response...\n", count, anchor.ID, anchor.Chat)
	return nil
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
				if headPos+12 <= len(pageData) {
					preSkip = binary.LittleEndian.Uint16(pageData[headPos+10 : headPos+12])
					sampleRate = binary.LittleEndian.Uint32(pageData[headPos+12 : headPos+16])
					foundOpusHead = true
					fmt.Printf("Found OpusHead: sampleRate=%d, preSkip=%d\n", sampleRate, preSkip)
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
		fmt.Println("Warning: OpusHead not found, using default values")
	}

	// Calculate duration based on granule position
	if lastGranule > 0 {
		// Formula for duration: (lastGranule - preSkip) / sampleRate
		durationSeconds := float64(lastGranule-uint64(preSkip)) / float64(sampleRate)
		duration = uint32(math.Ceil(durationSeconds))
		fmt.Printf("Calculated Opus duration from granule: %f seconds (lastGranule=%d)\n",
			durationSeconds, lastGranule)
	} else {
		// Fallback to rough estimation if granule position not found
		fmt.Println("Warning: No valid granule position found, using estimation")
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

	fmt.Printf("Ogg Opus analysis: size=%d bytes, calculated duration=%d sec, waveform=%d bytes\n",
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

// historySyncChat files a phone-number conversation under the contact's LID when
// one is known: live messages for that contact arrive under the LID.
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
		if _, err := store.db.Exec("UPDATE chats SET name = ? WHERE jid = ?", name, c.jid); err != nil {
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
