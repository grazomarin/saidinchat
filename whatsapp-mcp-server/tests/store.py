"""A throwaway copy of the bridge's store, with synthetic rows only.

Names, texts and message ids may be bytes, for text that is not valid UTF-8. The bridge used to store such text as it came.
"""
import os
import sqlite3
import tempfile
from unittest import mock

import whatsapp

SCHEMA = """
CREATE TABLE chats (jid TEXT PRIMARY KEY, name TEXT, last_message_time TIMESTAMP);
CREATE TABLE messages (
    id TEXT, chat_jid TEXT, sender TEXT, content TEXT, timestamp TIMESTAMP, is_from_me BOOLEAN,
    media_type TEXT, filename TEXT, PRIMARY KEY (id, chat_jid));
"""


class Store:
    def __init__(self, test):
        self.dir = test.enterContext(tempfile.TemporaryDirectory())
        self.db = os.path.join(self.dir, "messages.db")
        self.con = sqlite3.connect(self.db)
        self.con.executescript(SCHEMA)
        patcher = mock.patch.object(whatsapp, "MESSAGES_DB_PATH", self.db)
        patcher.start()
        test.addCleanup(patcher.stop)
        test.addCleanup(self.con.close)

    def chat(self, jid, name):
        self.con.execute("INSERT INTO chats VALUES (?, CAST(? AS TEXT), '2026-07-01 09:00:00+00:00')", (jid, name))
        self.con.commit()

    def message(self, id, chat_jid, timestamp="2026-07-01 09:00:00+00:00", content="", from_me=False,
                media_type=None, audio=False, sender=None):
        """audio=True also writes the note's file where the bridge would have saved it."""
        filename = f"{id}.ogg" if media_type == "audio" else None
        self.con.execute(
            "INSERT INTO messages (id, chat_jid, sender, content, timestamp, is_from_me, media_type, filename) "
            "VALUES (CAST(? AS TEXT), ?, ?, CAST(? AS TEXT), ?, ?, ?, ?)",
            (id, chat_jid, sender or chat_jid.split("@")[0], content, timestamp, from_me, media_type, filename))
        self.con.commit()
        if audio:
            os.makedirs(os.path.join(self.dir, chat_jid), exist_ok=True)
            open(os.path.join(self.dir, chat_jid, filename), "wb").close()
        return os.path.join(self.dir, chat_jid, filename or "")

    def mark(self, id, status):
        """What the bridge does when a message is edited or deleted. Stores of older bridges lack the column."""
        if "status" not in {row[1] for row in self.con.execute("PRAGMA table_info(messages)")}:
            self.con.execute("ALTER TABLE messages ADD COLUMN status TEXT")
        self.con.execute("UPDATE messages SET status=? WHERE id=?", (status, id))
        self.con.commit()

    def transcript(self, id):
        return self.con.execute("SELECT transcription, transcription_model FROM messages WHERE id=?", (id,)).fetchone()

    def session(self, lids=(), contacts=()):
        """The bridge's whatsmeow session store: LID-to-phone map and contact names.

        lids: (lid_user, phone_user) pairs.
        contacts: (jid, full_name, push_name) or (jid, full_name, push_name, business_name).
        """
        con = sqlite3.connect(os.path.join(self.dir, "whatsapp.db"))
        con.executescript("""
            CREATE TABLE IF NOT EXISTS whatsmeow_lid_map (lid TEXT PRIMARY KEY, pn TEXT UNIQUE NOT NULL);
            CREATE TABLE IF NOT EXISTS whatsmeow_contacts (
                our_jid TEXT, their_jid TEXT, first_name TEXT, full_name TEXT, push_name TEXT,
                business_name TEXT, redacted_phone TEXT, PRIMARY KEY (our_jid, their_jid));
        """)
        con.executemany("INSERT INTO whatsmeow_lid_map VALUES (?, ?)", lids)
        con.executemany("INSERT INTO whatsmeow_contacts VALUES ('me@s.whatsapp.net', ?, '', CAST(? AS TEXT), ?, ?, '')",
                        [(*c, "")[:4] for c in contacts])
        con.commit()
        con.close()
