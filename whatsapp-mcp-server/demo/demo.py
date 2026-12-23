"""Try the tools on an invented group chat, before linking a WhatsApp account.

    uv run demo/demo.py            print the chat, with its voice notes transcribed on this computer
    uv run demo/demo.py --mcp      serve the same chat to an MCP client over stdio

Nothing here connects to WhatsApp. The people, the messages and the computer-made voices are invented.
"""
import os
import shutil
import sqlite3
import sys
import tempfile
from datetime import datetime, time, timedelta

HERE = os.path.dirname(os.path.abspath(__file__))
GROUP = "120363000000000042@g.us"
NINA, THEO, LUCIA = "15550101", "15550102", "15550103"
ME = "15550100"
# (time, sender, text or .ogg file)
CHAT = [
    ("09:12", NINA, "Flights are booked! We land in Lisbon on Friday at 14:05 ✈️"),
    ("09:31", THEO, "theo-1.ogg"),
    ("09:40", ME, "Great, I'll meet you two at the airport"),
    ("11:47", NINA, "nina-1.ogg"),
    ("12:03", THEO, "I'm in for dinner"),
    ("13:20", LUCIA, "lucia-1.ogg"),
]


def build(folder):
    """A message store like the bridge's, holding yesterday's chat."""
    yesterday = datetime.now().astimezone() - timedelta(days=1)
    with sqlite3.connect(os.path.join(folder, "messages.db")) as con:
        con.executescript("""
            CREATE TABLE chats (jid TEXT PRIMARY KEY, name TEXT, last_message_time TIMESTAMP);
            CREATE TABLE messages (id TEXT, chat_jid TEXT, sender TEXT, content TEXT, timestamp TIMESTAMP,
                                   is_from_me BOOLEAN, media_type TEXT, filename TEXT, PRIMARY KEY (id, chat_jid));
        """)
        os.makedirs(os.path.join(folder, GROUP))
        for number, (at, sender, said) in enumerate(CHAT, 1):
            stamp = datetime.combine(yesterday.date(), time.fromisoformat(at)).astimezone().isoformat(" ")
            voice = said.endswith(".ogg")
            if voice:
                shutil.copy(os.path.join(HERE, said), os.path.join(folder, GROUP))
            con.execute("INSERT INTO messages VALUES (?, ?, ?, ?, ?, ?, ?, ?)",
                        (f"DEMO{number}", GROUP, sender, "" if voice else said, stamp, sender == ME,
                         "audio" if voice else "", said if voice else ""))
        con.execute("INSERT INTO chats VALUES (?, 'Lisbon trip', ?)", (GROUP, stamp))
    con.close()
    with sqlite3.connect(os.path.join(folder, "whatsapp.db")) as con:
        con.executescript("""
            CREATE TABLE whatsmeow_lid_map (lid TEXT PRIMARY KEY, pn TEXT UNIQUE NOT NULL);
            CREATE TABLE whatsmeow_contacts (our_jid TEXT, their_jid TEXT, first_name TEXT, full_name TEXT,
                                             push_name TEXT, business_name TEXT, redacted_phone TEXT);
        """)
        con.executemany("INSERT INTO whatsmeow_contacts VALUES ('', ?, '', ?, '', '', '')",
                        [(f"{NINA}@s.whatsapp.net", "Nina"), (f"{THEO}@s.whatsapp.net", "Theo"),
                         (f"{LUCIA}@s.whatsapp.net", "Lucía")])
    con.close()


def main():
    with tempfile.TemporaryDirectory(prefix="whatsapp-demo-") as folder:
        build(folder)
        # Set before the import: the tools read them once. Port 9 answers nobody, so nothing can be sent.
        os.environ.update(WHATSAPP_STORE=folder, WHATSAPP_BRIDGE_PORT="9", WHATSAPP_READ_ONLY="1")
        sys.path.insert(0, os.path.dirname(HERE))
        import read_chat
        read_chat.bridge_status = lambda: "Demo: an invented chat, no WhatsApp account."
        if "--mcp" in sys.argv[1:]:
            import main as server
            server.mcp.run(transport="stdio")
        else:
            sys.stdout.reconfigure(encoding="utf-8")  # Windows has a narrower one for pipes and files
            print("Transcribing three voice notes. The first run downloads the speech model (1.6 GB).", file=sys.stderr)
            print(read_chat.read_chat("Lisbon trip", day="yesterday"))


if __name__ == "__main__":
    main()
