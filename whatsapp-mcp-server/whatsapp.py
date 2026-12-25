import contextlib
import json
import pathlib
import re
import sqlite3
import sys
from datetime import datetime
from dataclasses import dataclass
from itertools import zip_longest
from typing import Dict, List, Optional, Tuple, Union
import os.path
import requests
from urllib3.exceptions import ProtocolError, ReadTimeoutError
import audio


def _log(message) -> None:
    """Write diagnostics to stderr.

    stdout is the MCP JSON-RPC channel, so anything printed there corrupts the
    protocol stream. All diagnostics in this module must go to stderr instead.
    """
    sys.stderr.write(f"{message}\n")

# The bridge reads the same two settings: storeDir and restPort in main.go.
STORE_DIR = os.environ.get("WHATSAPP_STORE") or os.path.join(os.path.dirname(os.path.abspath(__file__)), "..", "whatsapp-bridge", "store")
if not os.path.isabs(STORE_DIR):
    # The two programs run in different folders, and neither expands "~".
    sys.exit(f"WHATSAPP_STORE must be a full path, the same one for the bridge and this server, not {STORE_DIR!r}.")
MESSAGES_DB_PATH = os.path.join(STORE_DIR, "messages.db")
WHATSAPP_API_BASE_URL = f"http://127.0.0.1:{os.environ.get('WHATSAPP_BRIDGE_PORT') or 8090}/api"

# Clients cut or refuse longer answers, each at a length of its own.
ANSWER_LIMIT = 100_000  # characters
MAX_ROWS = 500

@dataclass
class Message:
    timestamp: datetime
    sender: str
    content: str
    is_from_me: bool
    chat_jid: str
    id: str
    chat_name: Optional[str] = None
    media_type: Optional[str] = None
    status: Optional[str] = None  # "edited" or "deleted"
    sender_name: Optional[str] = None

@dataclass
class Chat:
    jid: str
    name: Optional[str]
    last_message_time: Optional[datetime]
    last_message: Optional[str] = None
    last_sender: Optional[str] = None
    last_is_from_me: Optional[bool] = None
    last_sender_name: Optional[str] = None

    @property
    def is_group(self) -> bool:
        """Determine if chat is a group based on JID pattern."""
        return self.jid.endswith("@g.us")

@dataclass
class Contact:
    phone_number: str
    name: Optional[str]
    jid: str

@dataclass
class MessageContext:
    message: Message
    before: List[Message]
    after: List[Message]
    note: Optional[str] = None

def connect(timeout: float = 5) -> sqlite3.Connection:
    """The bridge's messages. sqlite3 would create an empty file where there is none."""
    try:
        empty = os.path.getsize(MESSAGES_DB_PATH) == 0
    except OSError:
        empty = True
    if empty:
        raise LookupError("Start the bridge first: there are no messages in "
                          f"{os.path.normpath(os.path.dirname(MESSAGES_DB_PATH))} yet.")
    conn = sqlite3.connect(MESSAGES_DB_PATH, timeout=timeout)
    conn.text_factory = _text
    try:
        conn.execute("PRAGMA secure_delete = ON")  # so that nobody can read what the bridge deletes later
        _hide_what_is_not_shared(conn)
    except BaseException:
        conn.close()
        raise
    return conn


def _sharing(conn) -> str:
    """Which chats the user shares: "all", the "chosen" ones, or "asking" until the user has chosen. See sharing.go in the bridge."""
    if not conn.execute("SELECT 1 FROM main.sqlite_master WHERE type = 'table' AND name = 'sharing'").fetchone():
        return "all"  # an older bridge
    row = conn.execute("SELECT mode FROM main.sharing").fetchone()
    return row[0] if row else "all"


def _hide_what_is_not_shared(conn) -> None:
    """Views in the place of the two tables, so that no query of this server can show other chats.

    SQLite looks for a name among the temporary ones first. A change has to name main.messages.
    """
    mode = _sharing(conn)
    if mode == "all":
        return
    shown = "shared" if mode == "chosen" else "0"
    conn.execute(f"CREATE TEMP VIEW chats AS SELECT * FROM main.chats WHERE {shown}")
    conn.execute(f"CREATE TEMP VIEW messages AS SELECT * FROM main.messages WHERE chat_jid IN (SELECT jid FROM main.chats WHERE {shown})")


NOT_SAVED_YET = "None of its messages are saved yet. If the user has only just shared this chat, they have to come from the phone first."


def nothing(answer: str, jid: Optional[str] = None) -> str:
    """An answer without results, which the agent must not take for "never happened" if some chats are kept from it.

    jid is the chat or person that it is about. For a chat that is shared, there is nothing to offer.
    """
    note = sharing_note()
    if note == NOT_CHOSEN:  # bridge_problem() says that one
        return answer
    if jid:
        jids = person_jids(jid)
        conn = connect()
        try:
            if conn.execute(f"SELECT 1 FROM messages WHERE chat_jid IN ({_placeholders(jids)}) LIMIT 1", jids).fetchone():
                return answer
            if note and conn.execute(f"SELECT 1 FROM chats WHERE jid IN ({_placeholders(jids)}) LIMIT 1", jids).fetchone() \
                    or _passed_over(conn, f"chat_jid IN ({_placeholders(jids)})", jids):
                return NOT_SAVED_YET
        finally:
            conn.close()
    return f"{answer} {note}" if note else answer


def _passed_over(conn, where: str = "1", params=()) -> List[Tuple[str, str, int]]:
    """What the bridge asked the phone for after a chat was added and does not have: the chat, the sender and
    the time of each message, the oldest first. See catchUp in the bridge."""
    if not conn.execute("SELECT 1 FROM main.sqlite_master WHERE type = 'table' AND name = 'passed_over'").fetchone():
        return []  # an older bridge
    return conn.execute(f"SELECT chat_jid, sender, at FROM main.passed_over p WHERE NOT deleted AND {where} "
                        "AND chat_jid IN (SELECT jid FROM chats) AND NOT EXISTS (SELECT 1 FROM messages WHERE id = p.id) ORDER BY at", params).fetchall()


def _instead_of_the_last(conn, jids: Optional[List[str]] = None) -> Dict[str, str]:
    """What to show in the place of a chat's last message where that is missing."""
    waiting = _passed_over(conn, f"chat_jid IN ({_placeholders(jids)})", jids) if jids else _passed_over(conn)
    return {chat: NOT_SAVED_YET for chat, _, _ in waiting if not conn.execute("SELECT 1 FROM messages WHERE chat_jid = ? LIMIT 1", (chat,)).fetchone()} \
        | {jid: _missing_note(found) for jid, found in _newest_missing(conn, jids).items()}


def _missing(conn, jids: Optional[List[str]] = None) -> Dict[str, List[Tuple[datetime, bool]]]:
    """When the missing messages of a chat were written, and whether each is newer than all that are here. A person's
    chat is in it under both ids. One without any message is not, because then they are all on their way."""
    rows = _passed_over(conn, f"chat_jid IN ({_placeholders(jids)})", jids) if jids else _passed_over(conn)
    times: Dict[str, List[int]] = {}
    for jid, _, at in rows:
        times.setdefault(jid, []).append(at)
    missing: Dict[str, List[Tuple[datetime, bool]]] = {}
    for jid in times:
        if jid in missing:
            continue
        both = person_jids(jid)
        newest = conn.execute(f"SELECT MAX({_epoch('timestamp')}) FROM messages WHERE chat_jid IN ({_placeholders(both)})", both).fetchone()[0]
        if newest is None:
            continue
        found = [(datetime.fromtimestamp(at).astimezone(), at >= newest) for at in sorted(at for j in both for at in times.get(j, []))]
        missing.update({j: found for j in both})
    return missing


def _newest_missing(conn, jids: Optional[List[str]] = None) -> Dict[str, List[Tuple[datetime, bool]]]:
    """Only these make the message that is here a wrong answer to what the last one is."""
    return {jid: [m for m in found if m[1]] for jid, found in _missing(conn, jids).items() if found[-1][1]}


def _span(times: List[datetime]) -> str:
    return f"from {times[0]:%Y-%m-%d %H:%M}" + (f" to {times[-1]:%Y-%m-%d %H:%M}" if len(times) > 1 else "")


def _missing_note(found: List[Tuple[datetime, bool]]) -> str:
    said = []
    for newest in (False, True):
        times = [at for at, is_newest in found if is_newest == newest]
        if times and newest:
            what, are = ("The newest message", "is") if len(times) == 1 else (f"The newest {len(times)} messages", "are")
            said.append(f"{what} of this chat, {_span(times)}, {are} not here yet. The phone has to be online for that, and sometimes somebody "
                        "has to write in the chat again. Tell the user, and do not take an older message for the newest.")
        elif times:
            said.append(f"{len(times)} {'message' if len(times) == 1 else 'messages'} of this chat, {_span(times)}, "
                        f"{'is' if len(times) == 1 else 'are'} not here. They may still come once the phone is online.")
    return " ".join(said)


def missing_note(jid: Optional[str], after: float = 0, before: float = float("inf"), person: bool = False) -> Optional[str]:
    """What an answer about this chat has to add if messages of that time are missing. Without a chat, it is about the
    newest message of any. With person, it is also about what that person has written in groups."""
    conn = connect()
    try:
        if not jid:
            chats = {min(person_jids(j)): found for j, found in _newest_missing(conn).items() if after <= found[-1][0].timestamp() < before}
            if not chats:
                return None
            count = "one chat" if len(chats) == 1 else f"{len(chats)} chats"
            return f"The newest message of {count} is not here yet. list_chats says which. The phone has to be online for that."
        jids = person_jids(jid)
        found = [m for m in _missing(conn, jids).get(jids[0], []) if after <= m[0].timestamp() < before]
        said = [_missing_note(found)] if found else []
        if person:
            senders = jids + [j.split("@")[0] for j in jids]
            elsewhere = [datetime.fromtimestamp(at).astimezone() for chat, _, at in _passed_over(conn, f"NOT from_me AND sender IN ({_placeholders(senders)})", senders)
                         if chat not in jids and after <= at < before]
            if elsewhere:
                said.append(f"{len(elsewhere)} {'message' if len(elsewhere) == 1 else 'messages'} of this person in groups, {_span(elsewhere)}, "
                            f"{'is' if len(elsewhere) == 1 else 'are'} not here yet.")
        return " ".join(said) or None
    finally:
        conn.close()


CHOOSE = r".\whatsapp-bridge chats" if os.name == "nt" else "./whatsapp-bridge chats"
OPEN_LIST = ("Offer to open the list of chats for the user with the tool choose_chats. Without that tool, "
             f"the user can run this in the whatsapp-bridge folder: {CHOOSE}")
NOT_CHOSEN = f"The user has not chosen yet which chats to share with you. {OPEN_LIST}"


def sharing_note() -> Optional[str]:
    """For an answer without results: the chat may be there, but not shared."""
    try:
        conn = connect()
    except LookupError:
        return None
    try:
        mode = _sharing(conn)
        if mode == "all":
            return None
        if mode != "chosen":
            return NOT_CHOSEN
        count = conn.execute("SELECT COUNT(*) FROM chats").fetchone()[0]
        return f"The user shares only {count} {'chat' if count == 1 else 'chats'} with you. {OPEN_LIST}"
    finally:
        conn.close()


def _text(stored: bytes) -> str:
    """Stored text. Some of it is not valid UTF-8, such as a message cut in the middle of an emoji."""
    return stored.decode(errors="replace")


def _column(conn, table: str, name: str) -> str:
    """A column of messages that some stores lack, or NULL in its place."""
    return f"{table}.{name}" if name in {row[1] for row in conn.execute("PRAGMA table_info(messages)")} else "NULL"


def status_column(conn, table: str) -> str:
    """What the bridge noted about a message, "edited" or "deleted". Stores of older bridges lack the column."""
    return _column(conn, table, "status")


def _last_message_columns(conn, table: str) -> str:
    """What _brief needs, and the sender. There is no transcription column until the first note is transcribed."""
    return (f"{table}.content, {table}.media_type, {_column(conn, table, 'transcription')}, {status_column(conn, table)}, "
            f"{table}.sender, {table}.is_from_me")


def refuse_negative(**numbers) -> None:
    """SQLite takes a negative LIMIT for no limit."""
    for name, number in numbers.items():
        if number < 0:
            raise ValueError(f"{name} must not be negative")


def _one_more(limit: int) -> int:
    """How many rows to fetch: one more than the answer may hold shows that it is not complete."""
    return min(limit, MAX_ROWS) + 1 if limit else 0


def _more(what: str, shown: int, offset: int) -> str:
    """The last line of an answer that is not complete. The page it names may repeat a few, but skips none."""
    return (f"There are more {what}. Continue with limit={shown}, page={(offset + shown) // shown} "
            "and the pages after it.")


# Stored times carry the offset of the zone the bridge ran in, so they are
# compared as instants, never as text.
def _epoch(column: str) -> str:
    return f"CAST(strftime('%s', {column}) AS INTEGER)"


def _when(stored: str) -> datetime:
    """A stored timestamp in local time."""
    return datetime.fromisoformat(stored).astimezone()


def not_a_copy(jids: Optional[List[str]] = None) -> Tuple[str, List[str]]:
    """SQL condition on `messages`, and its parameters, that hides a copy.

    History sync once filed some messages under a person's phone-number chat that
    live delivery had already stored under their LID. Show the LID copy only. The
    two paths recorded times up to seconds apart, and senders choose message ids,
    so a copy must also match in content, type and time.

    jids: the person's chats when the query selects by chat, so a row is hidden
    only when its copy is in the result. Without them a copy in any LID chat
    counts, which is right as long as message ids stay unique across people.
    """
    where, params = "lid_copy.chat_jid LIKE '%@lid'", []
    if jids is not None:
        where += f" AND lid_copy.chat_jid IN ({_placeholders(jids)})"
        params = list(jids)
    return f"""NOT (messages.chat_jid LIKE '%@s.whatsapp.net' AND EXISTS (
    SELECT 1 FROM messages lid_copy
    WHERE lid_copy.id = messages.id AND {where}
      AND lid_copy.content IS messages.content AND lid_copy.media_type IS messages.media_type
      AND ABS(CAST(strftime('%s', lid_copy.timestamp) AS INTEGER)
              - CAST(strftime('%s', messages.timestamp) AS INTEGER)) <= 60))""", params


def _placeholders(values) -> str:
    return ",".join("?" * len(values))


def _session_rows(sql: str, params=()) -> list:
    """Rows from the bridge's whatsmeow session store, or [] if it can't be read."""
    path = pathlib.Path(MESSAGES_DB_PATH).with_name("whatsapp.db")
    try:
        con = sqlite3.connect(f"{path.as_uri()}?mode=ro", uri=True, timeout=10)  # as_uri: "?" and "#" end a path here
        con.text_factory = _text
        try:
            return con.execute(sql, params).fetchall()
        finally:
            con.close()
    except sqlite3.Error:
        return []


def twin_jid(jid: str) -> Optional[str]:
    """The same person's other JID (phone number or LID), from the bridge's session store."""
    user, _, server = jid.partition("@")
    columns = {"lid": ("lid", "pn", "s.whatsapp.net"), "s.whatsapp.net": ("pn", "lid", "lid")}.get(server)
    if not columns:
        return None
    here, there, other_server = columns
    rows = _session_rows(f"SELECT {there} FROM whatsmeow_lid_map WHERE {here}=?", (user,))
    return f"{rows[0][0]}@{other_server}" if rows else None


def bare_number(text: str) -> str:
    """A phone number as WhatsApp ids hold it, or the text itself when it is not one.

    Numbers copied from WhatsApp carry invisible direction marks and dashes of their own.
    """
    digits = re.sub(r"[^0-9]", "", text)
    signs = r"[0-9\s+().\-\u2010-\u2015\u200e\u200f\u202a-\u202e\u2066-\u2069]+"
    return digits if len(digits) > 3 and re.fullmatch(signs, text) else text


def person_jids(jid: str) -> List[str]:
    """A JID, or a phone number, with the same person's other JID if known.

    WhatsApp moved one-to-one chats from phone numbers to LIDs, so one person's
    messages can sit under both.
    """
    if "@" not in jid:
        jid = f"{bare_number(jid)}@s.whatsapp.net"
    twin = twin_jid(jid)
    return [jid, twin] if twin else [jid]


def contact_name(user: str) -> Optional[str]:
    """A person's name from WhatsApp's contact store, by bare user or JID: the
    address-book name, else the business name, else the name they set
    themselves. The last two are chosen by their owners, so they are marked "~"
    as WhatsApp marks the last, and cannot pass for an address-book name."""
    candidates = [user] if "@" in user else [f"{user}@lid", f"{user}@s.whatsapp.net"]
    jids = [j for c in candidates for j in person_jids(c)]
    rows = _session_rows(
        f"SELECT full_name, business_name, push_name FROM whatsmeow_contacts WHERE their_jid IN ({_placeholders(jids)})",
        jids)
    for column, mark in ((0, ""), (1, "~"), (2, "~")):
        for row in rows:
            if row[column]:
                return row[column] if row[column].startswith(mark) else mark + row[column]
    return None


def _is_placeholder(name: Optional[str]) -> bool:
    """A name that is only a number, or a self-set push name."""
    return not name or name.isdigit() or name.startswith("~")


def _display_name(name: Optional[str], jid: str) -> str:
    """A stored chat name unless it is a placeholder; else the contact store's
    name, else a self-set push name, else the chat's own number. A stored number
    may be someone else's (mine, from an old bridge fallback)."""
    if not _is_placeholder(name):
        return name
    return contact_name(jid) or (name if name and not name.isdigit() else jid.split("@")[0])


def get_sender_name(sender_jid: str) -> str:
    try:
        conn = connect()
        cursor = conn.cursor()
        
        # First try matching by exact JID
        cursor.execute("""
            SELECT name
            FROM chats
            WHERE jid = ?
            LIMIT 1
        """, (sender_jid,))
        
        result = cursor.fetchone()

        # Extract the bare user part (digits before '@') if it's a JID
        if '@' in sender_jid:
            phone_part = sender_jid.split('@')[0]
        else:
            phone_part = sender_jid

        # If no exact-JID result, match by the EXACT bare user, anchored so a
        # short number cannot substring-match an unrelated longer JID/LID.
        if not result:
            cursor.execute("""
                SELECT name
                FROM chats
                WHERE jid LIKE ?
                ORDER BY jid
                LIMIT 1
            """, (f"{phone_part}@%",))

            result = cursor.fetchone()

        return _display_name(result[0] if result else None, sender_jid)

    except sqlite3.Error as e:
        # Name resolution is a display helper; surface the error to stderr but
        # still return a usable identifier so message formatting doesn't break.
        _log(f"Database error while getting sender name: {e}")
        return sender_jid.split('@')[0] if '@' in sender_jid else sender_jid
    finally:
        if 'conn' in locals():
            conn.close()

def _get_transcription(message_id: str, chat_jid: str) -> Optional[str]:
    """Return a cached voice-note transcript if one exists, else None (handles the
    transcription column not existing yet / the note not being transcribed)."""
    try:
        conn = connect()
        row = conn.execute(
            "SELECT transcription FROM messages WHERE id=? AND chat_jid=?",
            (message_id, chat_jid),
        ).fetchone()
        return row[0] if row and row[0] else None
    except sqlite3.Error:
        return None  # transcription column may not exist yet
    finally:
        if 'conn' in locals():
            conn.close()


def _name_of(sender: Optional[str], is_from_me: Optional[bool]) -> Optional[str]:
    return "Me" if is_from_me else inline(get_sender_name(sender)) if sender else None


def _transcript_of(message: Message) -> Optional[str]:
    return _get_transcription(message.id, message.chat_jid) if message.media_type == "audio" else None


def inline(text: str) -> str:
    """Text that may hold other people's words, with every line after the first indented, so that none
    of them passes for a message or a line of ours."""
    return "\n    ".join(text.splitlines())


def marked(text: Optional[str], status: Optional[str]) -> Optional[str]:
    """The text, saying so when its sender edited or deleted it."""
    if status == "edited":
        return " ".join(filter(None, (text, "(edited)")))
    if status == "deleted":
        return " ".join(filter(None, ("(deleted by the sender)", text)))
    return text


def _words(content: Optional[str], media_type: Optional[str], transcript: Optional[str]) -> Optional[str]:
    """What was said: the text or caption, or for a voice note its transcript."""
    if media_type != "audio":
        return content
    return f'"{transcript}"' if transcript else "(voice note, no transcript)"


def _brief(content: Optional[str], media_type: Optional[str], transcript: Optional[str], status: Optional[str] = None) -> Optional[str]:
    """A message as the text of one field, with the kind of media in front."""
    kind = f"[{media_type}]" if media_type else None
    text = " ".join(filter(None, (kind, marked(_words(content, media_type, transcript), status))))
    return inline(text) if text else content


def format_message(message: Message, show_chat_info: bool = True) -> str:
    """Print a single message with consistent formatting."""
    output = ""
    
    when = message.timestamp.astimezone()
    if show_chat_info and message.chat_name:
        output += f"[{when:%Y-%m-%d %H:%M:%S}] Chat: {json.dumps(message.chat_name, ensure_ascii=False)} "  # anyone in a group can rename it
    else:
        output += f"[{when:%Y-%m-%d %H:%M:%S}] "
        
    content_prefix = ""
    display_content = _words(message.content, message.media_type, _transcript_of(message))
    if message.media_type:
        content_prefix = f"[{message.media_type} - Message ID: {message.id} - Chat JID: {message.chat_jid}] "

    try:
        sender_name = get_sender_name(message.sender) if not message.is_from_me else "Me"
        output += f"From: {sender_name}: {content_prefix}{marked(display_content, message.status)}"
    except Exception as e:
        _log(f"Error formatting message: {e}")
    return inline(output) + "\n"


def _dedup_and_sort(messages: List[Message]) -> List[Message]:
    """Dedup messages by their (id, chat_jid) identity, then sort ascending by
    (timestamp, id).

    Context expansion concatenates before+target+after blocks for every page
    row; adjacent rows share neighbours, so the raw concat repeats messages and
    scrambles chronological order. Collapsing on the composite identity and
    re-sorting yields a clean, in-order transcript.
    """
    seen = set()
    unique = []
    for message in messages:
        key = (message.id, message.chat_jid)
        if key in seen:
            continue
        seen.add(key)
        unique.append(message)
    unique.sort(key=lambda m: (m.timestamp, m.id))
    return unique

def list_messages(
    after: Optional[str] = None,
    before: Optional[str] = None,
    sender_phone_number: Optional[str] = None,
    chat_jid: Optional[str] = None,
    query: Optional[str] = None,
    limit: int = 20,
    page: int = 0,
    include_context: bool = True,
    context_before: int = 1,
    context_after: int = 1
) -> List[Message]:
    """Get messages matching the specified criteria with optional context."""
    refuse_negative(limit=limit, page=page, context_before=context_before, context_after=context_after)
    try:
        conn = connect()
        cursor = conn.cursor()
        
        # Build base query
        query_parts = [f"SELECT messages.timestamp, messages.sender, chats.name, messages.content, messages.is_from_me, chats.jid, messages.id, messages.media_type, {status_column(conn, 'messages')} FROM messages"]
        query_parts.append("JOIN chats ON messages.chat_jid = chats.jid")
        where_clauses = []
        params = []
        chat_jids = None

        # Add filters. Timestamps are stored as ISO strings WITH offsets (e.g.
        # "2026-07-01 09:00:00+04:00"), so a lexical string compare would filter
        # by wall-clock text rather than by true instant. Compare by UTC epoch:
        # strftime('%s', ...) normalizes the stored offset to UTC, and
        # datetime.timestamp() yields the matching UTC epoch for the bound.
        if after:
            try:
                after_dt = datetime.fromisoformat(after)
            except ValueError:
                raise ValueError(f"Invalid date format for 'after': {after}. Please use ISO-8601 format.")

            where_clauses.append("CAST(strftime('%s', messages.timestamp) AS INTEGER) > ?")
            params.append(int(after_dt.timestamp()))

        if before:
            try:
                before_dt = datetime.fromisoformat(before)
            except ValueError:
                raise ValueError(f"Invalid date format for 'before': {before}. Please use ISO-8601 format.")

            where_clauses.append("CAST(strftime('%s', messages.timestamp) AS INTEGER) < ?")
            params.append(int(before_dt.timestamp()))

        if sender_phone_number:
            senders = [j.split("@")[0] for j in person_jids(sender_phone_number)]
            where_clauses.append(f"messages.sender IN ({_placeholders(senders)})")
            params.extend(senders)

        if chat_jid:
            chat_jids = person_jids(chat_jid)
            where_clauses.append(f"messages.chat_jid IN ({_placeholders(chat_jids)})")
            params.extend(chat_jids)
            
        if query:
            # Voice notes are searched by their transcript. The column is missing until the first one is made.
            texts = ["content"] + [row[1] for row in cursor.execute("PRAGMA table_info(messages)") if row[1] == "transcription"]
            conn.create_function("fold", 1, _fold, deterministic=True)
            where_clauses.append("(" + " OR ".join(f"instr({_folded(f'messages.{text}')}, ?) > 0" for text in texts) + ")")
            params.extend([_fold(query)] * len(texts))

        copy_clause, copy_params = not_a_copy(chat_jids)
        where_clauses.append(copy_clause)
        params.extend(copy_params)

        if where_clauses:
            query_parts.append("WHERE " + " AND ".join(where_clauses))
            
        # Add pagination
        offset = page * limit
        query_parts.append(f"ORDER BY {_epoch('messages.timestamp')} DESC, messages.id DESC")
        query_parts.append("LIMIT ? OFFSET ?")
        params.extend([_one_more(limit), offset])
        
        cursor.execute(" ".join(query_parts), tuple(params))
        messages = cursor.fetchall()
        
        result = []
        for msg in messages:
            message = Message(
                timestamp=_when(msg[0]),
                sender=msg[1],
                chat_name=msg[2],
                content=msg[3],
                is_from_me=msg[4],
                chat_jid=msg[5],
                id=msg[6],
                media_type=msg[7],
                status=msg[8]
            )
            result.append(message)
            
        note = missing_note(chat_jid or sender_phone_number, after_dt.timestamp() if after else 0, before_dt.timestamp() if before else float("inf"),
                            person=not chat_jid) if not page else None
        if not result:
            return "\n".join(filter(None, (nothing("No messages to display.", chat_jid), note)))

        # Newest match first, until the answer is full.
        texts, shown, used, answered, trimmed = {}, [], 0, 0, 0
        for match in result[:min(limit, MAX_ROWS)]:
            block = [match]
            if include_context:
                # Pass chat_jid so context is scoped to the correct chat (id
                # alone is not unique). The nearest messages come first.
                # An id that is not valid UTF-8 is not found again, so that message comes without context.
                with contextlib.suppress(ValueError):
                    context = _stored_context(
                        match.id, context_before, context_after, chat_jid=match.chat_jid
                    )
                    block += [m for pair in zip_longest(context.before, context.after) for m in pair if m]
            new = {(m.id, m.chat_jid): format_message(m) for m in block if (m.id, m.chat_jid) not in texts}
            size = sum(map(len, new.values()))
            if texts and used + size > ANSWER_LIMIT:
                break
            while len(new) > 1 and size > ANSWER_LIMIT:
                size -= len(new.popitem()[1])
                trimmed += 1
            texts |= new
            shown += [m for m in block if (m.id, m.chat_jid) in texts]
            used += size
            answered += 1
            if trimmed:
                break

        if include_context:
            # Matches share neighbours, so the raw concatenation would repeat
            # messages and scramble chronological order.
            shown = _dedup_and_sort(shown)
        output = "".join(texts[m.id, m.chat_jid] for m in shown)
        if trimmed:
            output += f"Left out: {trimmed} messages around this one, too long for one answer.\n"
        if answered < len(result):
            output += _more("messages", answered, offset)
        return f"{output.rstrip()}\n{note}" if note else output

    except sqlite3.Error as e:
        # Surface DB errors instead of masquerading as an empty result.
        _log(f"Database error: {e}")
        raise
    finally:
        if 'conn' in locals():
            conn.close()


def get_message_context(
    message_id: str,
    before: int = 5,
    after: int = 5,
    chat_jid: Optional[str] = None
) -> MessageContext:
    """The messages around one, with the names, transcripts and kinds of media that read_chat shows."""
    context = _stored_context(message_id, before, after, chat_jid)
    for message in (context.message, *context.before, *context.after):
        message.sender_name = _name_of(message.sender, message.is_from_me)
        message.content = _brief(message.content, message.media_type, _transcript_of(message))
    return context


def _stored_context(message_id: str, before: int, after: int, chat_jid: Optional[str]) -> MessageContext:
    """Get context around a specific message, as it is in the store.

    The message identity is the composite (id, chat_jid) primary key, so an id
    alone can match rows in different chats. Pass chat_jid to disambiguate; it is
    optional for backward compatibility.
    """
    refuse_negative(before=before, after=after)
    before, after = min(before, MAX_ROWS), min(after, MAX_ROWS)
    try:
        conn = connect()
        cursor = conn.cursor()

        status = status_column(conn, "messages")

        # Get the target message first, scoped by chat_jid when provided so the
        # right chat's row is selected (id alone is not unique).
        if chat_jid:
            jids = person_jids(chat_jid)
            cursor.execute(f"""
                SELECT messages.timestamp, messages.sender, chats.name, messages.content, messages.is_from_me, chats.jid, messages.id, messages.chat_jid, messages.media_type, {status}
                FROM messages
                JOIN chats ON messages.chat_jid = chats.jid
                WHERE messages.id = ? AND messages.chat_jid IN ({_placeholders(jids)})
                ORDER BY messages.chat_jid = ? DESC
            """, (message_id, *jids, chat_jid))
        else:
            cursor.execute(f"""
                SELECT messages.timestamp, messages.sender, chats.name, messages.content, messages.is_from_me, chats.jid, messages.id, messages.chat_jid, messages.media_type, {status}
                FROM messages
                JOIN chats ON messages.chat_jid = chats.jid
                WHERE messages.id = ?
            """, (message_id,))
        msg_data = cursor.fetchone()

        if not msg_data:
            raise ValueError(f"Message with ID {message_id} not found")

        target_message = Message(
            timestamp=_when(msg_data[0]),
            sender=msg_data[1],
            chat_name=msg_data[2],
            content=msg_data[3],
            is_from_me=msg_data[4],
            chat_jid=msg_data[5],
            id=msg_data[6],
            media_type=msg_data[8],
            status=msg_data[9]
        )

        target_ts = int(datetime.fromisoformat(msg_data[0]).timestamp())
        target_id = msg_data[6]
        jids = person_jids(msg_data[7])  # the chat may go on under the person's other id
        copies, copy_params = not_a_copy(jids)

        # Get messages before. Timestamps are second-granular, so a strict `<`
        # would drop messages sharing the target's exact second. Compare on the
        # (timestamp, id) tuple instead: this includes same-second neighbours and
        # the strict id tiebreak excludes the target itself without duplicating.
        cursor.execute("""
            SELECT messages.timestamp, messages.sender, chats.name, messages.content, messages.is_from_me, chats.jid, messages.id, messages.media_type, {status}
            FROM messages
            JOIN chats ON messages.chat_jid = chats.jid
            WHERE messages.chat_jid IN ({chats})
              AND ({ts} < ? OR ({ts} = ? AND messages.id < ?))
              AND {copies}
            ORDER BY {ts} DESC, messages.id DESC
            LIMIT ?
        """.format(ts=_epoch("messages.timestamp"), chats=_placeholders(jids), copies=copies, status=status),
            (*jids, target_ts, target_ts, target_id, *copy_params, before))

        before_messages = []
        for msg in cursor.fetchall():
            before_messages.append(Message(
                timestamp=_when(msg[0]),
                sender=msg[1],
                chat_name=msg[2],
                content=msg[3],
                is_from_me=msg[4],
                chat_jid=msg[5],
                id=msg[6],
                media_type=msg[7],
                status=msg[8]
            ))

        # Get messages after (same-second-inclusive, id tiebreak excludes target).
        cursor.execute("""
            SELECT messages.timestamp, messages.sender, chats.name, messages.content, messages.is_from_me, chats.jid, messages.id, messages.media_type, {status}
            FROM messages
            JOIN chats ON messages.chat_jid = chats.jid
            WHERE messages.chat_jid IN ({chats})
              AND ({ts} > ? OR ({ts} = ? AND messages.id > ?))
              AND {copies}
            ORDER BY {ts} ASC, messages.id ASC
            LIMIT ?
        """.format(ts=_epoch("messages.timestamp"), chats=_placeholders(jids), copies=copies, status=status),
            (*jids, target_ts, target_ts, target_id, *copy_params, after))

        after_messages = []
        for msg in cursor.fetchall():
            after_messages.append(Message(
                timestamp=_when(msg[0]),
                sender=msg[1],
                chat_name=msg[2],
                content=msg[3],
                is_from_me=msg[4],
                chat_jid=msg[5],
                id=msg[6],
                media_type=msg[7],
                status=msg[8]
            ))

        return MessageContext(
            message=target_message,
            before=before_messages,
            after=after_messages,
            note=missing_note(jids[0], target_ts) if len(after_messages) < after else None
        )

    except sqlite3.Error as e:
        _log(f"Database error: {e}")
        raise
    finally:
        if 'conn' in locals():
            conn.close()


def list_chats(
    query: Optional[str] = None,
    limit: int = 20,
    page: int = 0,
    include_last_message: bool = True,
    sort_by: str = "last_active"
) -> List[Union[Chat, str]]:
    """Get chats matching the specified criteria. The last item is a line of text when some were left out."""
    refuse_negative(limit=limit, page=page)
    try:
        conn = connect()
        cursor = conn.cursor()
        
        # Build base query
        last = _last_message_columns(conn, "messages") if include_last_message else "NULL, NULL, NULL, NULL, NULL, NULL"
        query_parts = [f"SELECT chats.jid, chats.name, chats.last_message_time, {last} FROM chats"]
        
        if include_last_message:
            # Join exactly the single latest message per chat. Matching on
            # last_message_time equality returns one row per same-second tie,
            # which duplicates chats and miscounts LIMIT; selecting the latest
            # id (timestamp desc, id tiebreak) yields exactly one row per chat.
            query_parts.append("""
                LEFT JOIN messages ON messages.chat_jid = chats.jid
                AND messages.id = (
                    SELECT m2.id FROM messages m2
                    WHERE m2.chat_jid = chats.jid
                    ORDER BY {} DESC, m2.id DESC
                    LIMIT 1
                )
            """.format(_epoch("m2.timestamp")))

        where_clauses = []
        params = []
        
        if query:
            conn.create_function("fold", 1, _fold, deterministic=True)
            # The end of an id, such as @lid, holds short names like Li, so it counts only when the query has an @.
            jid = "chats.jid" if "@" in query else "substr(chats.jid, 1, instr(chats.jid, '@') - 1)"
            where_clauses.append(f"(instr({_folded('chats.name')}, ?1) > 0 OR instr({_folded(jid)}, ?1) > 0 OR instr({jid}, ?2) > 0)")
            params.extend([_fold(query), bare_number(query)])
            
        if where_clauses:
            query_parts.append("WHERE " + " AND ".join(where_clauses))
            
        # Add sorting
        order_by = f"{_epoch('chats.last_message_time')} DESC" if sort_by == "last_active" else "chats.name"
        query_parts.append(f"ORDER BY {order_by}")
        
        # Add pagination
        offset = (page ) * limit
        query_parts.append("LIMIT ? OFFSET ?")
        params.extend([_one_more(limit), offset])
        
        cursor.execute(" ".join(query_parts), tuple(params))
        return _fitting_chats(cursor.fetchall(), limit, offset, _instead_of_the_last(conn) if include_last_message else {})

    except sqlite3.Error as e:
        # Surface DB errors instead of masquerading as an empty result.
        _log(f"Database error: {e}")
        raise
    finally:
        if 'conn' in locals():
            conn.close()


def _fitting_chats(rows, limit: int, offset: int, missing: Dict[str, str]) -> List[Union[Chat, str]]:
    """The chats that fit in one answer, and a last line on how to get the rest."""
    chats, used = [], 0
    for chat_data in rows[:min(limit, MAX_ROWS)]:
        if chat_data[0] in missing:
            chat_data = (*chat_data[:3], missing[chat_data[0]], None, None, None, None, None)
        last_message = _brief(*chat_data[3:7])
        used += 200 + len(chat_data[1] or "") + len(last_message or "")
        if chats and used > ANSWER_LIMIT:
            break
        chats.append(Chat(
            jid=chat_data[0],
            name=chat_data[1],
            last_message_time=_when(chat_data[2]) if chat_data[2] else None,
            last_message=last_message,
            last_sender=chat_data[7],
            last_is_from_me=chat_data[8],
            last_sender_name=_name_of(*chat_data[7:9])
        ))
    if len(chats) < len(rows):
        chats.append(_more("chats", len(chats), offset))
    return chats


def _folded(column: str) -> str:
    """The SQL for a column in the form that _fold gives. sqlite3 hands text to a function only when all of
    it is valid UTF-8, so it goes there as bytes."""
    return f"fold(CAST({column} AS BLOB))"


def _fold(text: Union[str, bytes, None]) -> str:
    """Text for case-insensitive matching. casefold() turns İ into i plus a
    combining dot, and leaves ı, which Azerbaijani pairs with I."""
    if isinstance(text, bytes):
        text = _text(text)
    return (text or "").casefold().replace("\u0307", "").replace("ı", "i")


def search_contacts(query: str) -> List[Union[Contact, str]]:
    """Search people by name or number, in chats and in WhatsApp's contact store. The last item is a line
    of text when some were left out.

    A person under both a phone number and a LID is listed once. Matching is done
    here because SQLite folds case for ASCII letters only.
    """
    try:
        conn = connect()
        cursor = conn.cursor()
        cursor.execute("SELECT jid, name FROM chats WHERE jid NOT LIKE '%@g.us' AND jid NOT LIKE '%@broadcast'")
        wanted, number = _fold(query.strip()), _fold(bare_number(query.strip()))

        def has_number(jid):  # list_chats says why
            return number in _fold(jid if "@" in query else jid.split("@")[0])

        found = [(jid, name) for jid, name in cursor.fetchall() if wanted in _fold(name) or has_number(jid)]
        known = [(row[0], None) for row in _session_rows(
                     "SELECT their_jid, full_name, push_name, business_name FROM whatsmeow_contacts")
                 if has_number(row[0]) or any(wanted in _fold(name) for name in row[1:])]
        if _sharing(conn) != "all":  # only people whose chat is shared
            shared = {row[0] for row in conn.execute("SELECT jid FROM chats")}
            known = [person for person in known if shared.intersection(person_jids(person[0]))]
        found += known

        people = {}
        for jid, name in found:
            jids = person_jids(jid)
            key = min(jids)
            if key in people:
                continue
            name = _display_name(name, jid)
            phone = next((j.split("@")[0] for j in jids if j.endswith("@s.whatsapp.net")), "")
            people[key] = Contact(phone_number=phone, name=name, jid=jid)
        listed = sorted(people.values(), key=lambda c: (c.name or "", c.jid))
        left_out = [f"Left out: {len(listed) - 50} more people. Search for more of the name or the number."] if len(listed) > 50 else []
        return listed[:50] + left_out

    except sqlite3.Error as e:
        # Surface DB errors instead of masquerading as an empty result.
        _log(f"Database error: {e}")
        raise
    finally:
        if 'conn' in locals():
            conn.close()


def _latest_message_sql(alias: str, chat: str) -> str:
    """Join condition picking the single latest message of a chat."""
    return f"""{alias}.chat_jid = {chat} AND {alias}.id = (
                SELECT m2.id FROM messages m2 WHERE m2.chat_jid = {chat}
                ORDER BY {_epoch("m2.timestamp")} DESC, m2.id DESC LIMIT 1)"""


def get_contact_chats(jid: str, limit: int = 20, page: int = 0) -> List[Union[Chat, str]]:
    """Get all chats involving the contact: their own chats and the groups they wrote in.

    Args:
        jid: The contact's JID or phone number
        limit: Maximum number of chats to return (default 20)
        page: Page number for pagination (default 0)

    The last item is a line of text when some were left out.
    """
    refuse_negative(limit=limit, page=page)
    try:
        conn = connect()
        cursor = conn.cursor()
        jids = person_jids(jid)
        users = [j.split("@")[0] for j in jids]
        cursor.execute(f"""
            SELECT c.jid, c.name, c.last_message_time, {_last_message_columns(conn, "m")}
            FROM chats c
            LEFT JOIN messages m ON {_latest_message_sql("m", "c.jid")}
            WHERE c.jid IN ({_placeholders(jids)})
               OR c.jid IN (SELECT chat_jid FROM messages WHERE sender IN ({_placeholders(users)}))
            ORDER BY {_epoch("c.last_message_time")} DESC
            LIMIT ? OFFSET ?
        """, (*jids, *users, _one_more(limit), page * limit))

        return _fitting_chats(cursor.fetchall(), limit, page * limit, _instead_of_the_last(conn))

    except sqlite3.Error as e:
        # Surface DB errors instead of masquerading as an empty result.
        _log(f"Database error: {e}")
        raise
    finally:
        if 'conn' in locals():
            conn.close()


def get_last_interaction(jid: str) -> str:
    """Get the most recent message from or to the contact, in any chat."""
    try:
        conn = connect()
        cursor = conn.cursor()
        jids = person_jids(jid)
        users = [j.split("@")[0] for j in jids]
        cursor.execute(f"""
            SELECT m.timestamp, m.sender, c.name, m.content, m.is_from_me, c.jid, m.id, m.media_type, {status_column(conn, "m")}
            FROM messages m
            JOIN chats c ON m.chat_jid = c.jid
            WHERE m.sender IN ({_placeholders(users)}) OR c.jid IN ({_placeholders(jids)})
            ORDER BY {_epoch("m.timestamp")} DESC, m.id DESC
            LIMIT 1
        """, (*users, *jids))

        msg_data = cursor.fetchone()

        if not msg_data:
            return nothing("No messages from or to this number or id.", jid)

        message = Message(
            timestamp=_when(msg_data[0]),
            sender=msg_data[1],
            chat_name=msg_data[2],
            content=msg_data[3],
            is_from_me=msg_data[4],
            chat_jid=msg_data[5],
            id=msg_data[6],
            media_type=msg_data[7],
            status=msg_data[8]
        )

        return format_message(message) + (missing_note(jid, message.timestamp.timestamp(), person=True) or "")

    except sqlite3.Error as e:
        # Surface DB errors instead of masquerading as "no interaction found".
        _log(f"Database error: {e}")
        raise
    finally:
        if 'conn' in locals():
            conn.close()


def get_chat(chat_jid: str, include_last_message: bool = True) -> Optional[Chat]:
    """Get chat metadata by JID, covering the same person's other JID."""
    try:
        conn = connect()
        cursor = conn.cursor()
        jids = person_jids(chat_jid)
        cursor.execute(f"SELECT jid, name, last_message_time FROM chats WHERE jid IN ({_placeholders(jids)})", jids)
        rows = sorted(cursor.fetchall(), key=lambda r: r[0] != chat_jid)  # the asked-for chat first
        if not rows:
            return None

        jid = rows[0][0]
        name = next((r[1] for r in rows if not _is_placeholder(r[1])), None) or _display_name(rows[0][1], jid)
        times = [_when(r[2]) for r in rows if r[2]]
        chat = Chat(jid=jid, name=name, last_message_time=max(times) if times else None)

        if include_last_message:
            cursor.execute(f"""
                SELECT {_last_message_columns(conn, "messages")} FROM messages
                WHERE chat_jid IN ({_placeholders(jids)})
                ORDER BY {_epoch("timestamp")} DESC, id DESC
                LIMIT 1
            """, jids)
            last, missing = cursor.fetchone(), _instead_of_the_last(conn, jids)
            note = next((missing[j] for j in jids if missing.get(j, NOT_SAVED_YET) != NOT_SAVED_YET), None)
            if note or missing and not last:
                chat.last_message = note or NOT_SAVED_YET
            elif last:
                chat.last_message, chat.last_sender, chat.last_is_from_me = _brief(*last[:4]), last[4], last[5]
                chat.last_sender_name = _name_of(*last[4:6])
        return chat

    except sqlite3.Error as e:
        # Surface DB errors instead of masquerading as "chat not found".
        _log(f"Database error: {e}")
        raise
    finally:
        if 'conn' in locals():
            conn.close()


def get_direct_chat_by_contact(sender_phone_number: str) -> Optional[Chat]:
    """Get chat metadata by phone number, covering the person's LID chat."""
    number = bare_number(sender_phone_number)
    try:
        conn = connect()
        cursor = conn.cursor()
        # Anchor the match to the EXACT bare user ("<number>@..."), not an
        # unanchored '%number%' substring that could match an unrelated JID/LID.
        cursor.execute(
            "SELECT jid FROM chats WHERE instr(jid, ?) = 1 AND jid NOT LIKE '%@g.us' LIMIT 1",
            (f"{number}@",))
        row = cursor.fetchone()
    except sqlite3.Error as e:
        # Surface DB errors instead of masquerading as "chat not found".
        _log(f"Database error: {e}")
        raise
    finally:
        if 'conn' in locals():
            conn.close()
    return get_chat(row[0] if row else f"{number}@s.whatsapp.net")


def bridge_headers() -> dict:
    """The bridge writes a token into the store and wants it with every call. Older bridges write none."""
    try:
        with open(os.path.join(os.path.dirname(MESSAGES_DB_PATH), "api-token"), encoding="utf-8") as f:
            token = f.read().strip()
    except (OSError, ValueError):
        return {}
    return {"Authorization": f"Bearer {token}"} if token else {}


def direct(method: str, url: str, **options) -> requests.Response:
    """A request to the bridge on this computer. The usual requests functions would hand it to a proxy
    that the environment names, and put a password from .netrc in the place of the token."""
    with requests.Session() as session:
        session.trust_env = False
        return session.request(method, url, **options)


def tell_bridge_agent(name: str) -> None:
    """While somebody links their account, the bridge's page waits for this to say that the agent is there."""
    try:
        direct("POST", f"{WHATSAPP_API_BASE_URL}/agent", json={"name": name}, headers=bridge_headers(), timeout=(.5, 2))
    except requests.RequestException:
        pass


def other_store() -> str:
    """What a 401 from the bridge means."""
    return ("the bridge and this server do not share the same store folder. This server uses "
            f"{os.path.normpath(os.path.dirname(MESSAGES_DB_PATH))}. Set WHATSAPP_STORE to one folder for both")


def choose_chats(add: Optional[List[str]] = None, wait: int = 45) -> str:
    """Have the bridge open its list of chats in the browser, and wait so many seconds for the choice.

    Some clients give up on a tool after a minute.
    """
    by_hand = f"Ask the user to run this in the whatsapp-bridge folder: {CHOOSE}"
    try:
        response = direct("POST", f"{WHATSAPP_API_BASE_URL}/sharing/page", json={"add": add or [], "wait": wait},
                          headers=bridge_headers(), timeout=(5, wait + 10))
    except requests.ConnectionError:
        return f"The list did not open, because the bridge is not running. {by_hand}"
    except requests.Timeout:
        return f"The bridge did not answer. If no page has opened in the browser: {by_hand}"
    if response.status_code == 401:
        return f"The list did not open: {other_store()}."
    if response.status_code == 404:
        return "The list did not open, because the bridge that is running is an older version. The user has to update it and start it again."
    if response.status_code != 200:
        return f"That did not work: {response.text.strip()[:300]}"
    said = response.json()
    if said["result"] == "chosen":
        shared = said.get("shared")
        now = "all chats, new ones too" if shared is None else f"{shared} {'chat' if shared == 1 else 'chats'}"
        return f"The user has chosen, and shares {now} with you now." + (
            " The phone sends the last messages of the added chats, which can take a minute." if said.get("added") else "")
    return {
        "closed": "The list has been closed, and nothing has changed. Do not open it again unless the user asks for it.",
        "enough": "The list did not open. It has been closed several times in the last minutes without a change, so do not ask for it again. "
                  f"The user can open it with this in the whatsapp-bridge folder: {CHOOSE}",
        "no browser": f"The bridge cannot open a browser here. {by_hand}",
    }.get(said["result"], "The list is open in the user's browser, and the user has not chosen yet. Ask the user to tell you when it is done."
          + (" It was open already, so what you ask for now is not marked in it. The user can find it with the search there." if said.get("unmarked") else ""))


def _send(payload, seconds) -> Tuple[bool, str]:
    """Hand a message to the bridge and wait at most this long for its answer."""
    try:
        response = direct("POST", f"{WHATSAPP_API_BASE_URL}/send", json=payload, headers=bridge_headers(), timeout=(5, seconds))
        if response.status_code == 200:
            result = response.json()
            return result.get("success", False), result.get("message", "Unknown response")
        if response.status_code == 401:
            return False, f"Not sent: {other_store()}."
        return False, f"Error: HTTP {response.status_code} - {response.text}"
    except requests.RequestException as e:
        # These two happen after the bridge was reached, so it may have passed the message on.
        if e.args and isinstance(e.args[0], (ReadTimeoutError, ProtocolError)):
            return False, "The bridge did not answer. The message may still have been sent, so check the chat before sending it again."
        return False, f"Request error: {str(e)}"
    except Exception as e:
        return False, f"Unexpected error: {str(e)}"

def send_message(recipient: str, message: str) -> Tuple[bool, str]:
    if not recipient:
        return False, "Recipient must be provided"
    return _send({"recipient": recipient, "message": message}, 120)  # WhatsApp itself may take 75 seconds

def send_file(recipient: str, media_path: str) -> Tuple[bool, str]:
    if not recipient:
        return False, "Recipient must be provided"
    if not media_path:
        return False, "Media path must be provided"
    if not os.path.isfile(media_path):
        return False, f"Media file not found: {media_path}"
    return _send({"recipient": recipient, "media_path": media_path}, 600)

def send_audio_message(recipient: str, media_path: str) -> Tuple[bool, str]:
    if not recipient:
        return False, "Recipient must be provided"
    if not media_path:
        return False, "Media path must be provided"
    if not os.path.isfile(media_path):
        return False, f"Media file not found: {media_path}"
    if media_path.endswith(".ogg"):
        return _send({"recipient": recipient, "media_path": media_path}, 600)

    try:
        temp_ogg_path = audio.convert_to_opus_ogg_temp(media_path)
    except Exception as e:
        return False, f"Error converting file to opus ogg. You likely need to install ffmpeg: {str(e)}"
    try:
        return _send({"recipient": recipient, "media_path": temp_ogg_path}, 600)
    finally:
        # The bridge reads the file before it sends, so it is no longer needed.
        try:
            os.remove(temp_ogg_path)
        except OSError as e:
            _log(f"Failed to remove temp audio file {temp_ogg_path}: {e}")

def download_media(message_id: str, chat_jid: str) -> Tuple[Optional[str], str]:
    """Download media from a message.
    
    Args:
        message_id: The ID of the message containing the media
        chat_jid: The JID of the chat containing the message
    
    Returns:
        The local file path and "", or None and the reason
    """
    payload = {"message_id": message_id, "chat_jid": chat_jid}
    try:
        response = direct("POST", f"{WHATSAPP_API_BASE_URL}/download", json=payload, headers=bridge_headers(), timeout=120)
    except requests.ConnectionError:
        return None, "the bridge is not running"
    except requests.Timeout:
        return None, "the bridge did not answer in time"
    except requests.RequestException as e:
        return None, str(e)

    if response.status_code == 401:
        return None, other_store()
    try:
        result = response.json()
        if response.status_code == 200 and result["success"]:
            return result["path"], ""
        reason = result["message"].removeprefix("Failed to download media: ")
    except (ValueError, LookupError, TypeError, AttributeError):  # something else has the port
        return None, f"HTTP {response.status_code} - {response.text[:200]}"
    reason = re.sub(r'\b(Get|Post) "[^"]*": ', "", reason)  # a long address, and another one for every file
    # whatsmeow's words when WhatsApp's servers no longer give out the file.
    gone = re.search(r"status code (403|404|410)\b", reason)
    return None, f"the media link has expired (WhatsApp answered {gone[1]})" if gone else reason


def _self_check():
    """Stdlib-only self-checks for the two non-trivial fixes (H1, M5).

    Run with `python whatsapp.py`; asserts raise on regression.
    """
    def _mk(id_, ts, chat="c@s.whatsapp.net"):
        return Message(
            timestamp=datetime.fromisoformat(ts),
            sender="1", content=id_, is_from_me=False, chat_jid=chat, id=id_,
        )

    # --- H1: context dedup + chronological re-sort -------------------------
    a = _mk("A", "2026-07-01 09:00:00+04:00")
    b = _mk("B", "2026-07-01 09:00:01+04:00")
    c = _mk("C", "2026-07-01 09:00:02+04:00")
    # Mimic the raw before+target+after concat over adjacent targets A, B, C
    # (page is DESC, each block interleaves), which repeats and scrambles rows.
    raw = [b, a, b, c, a, b, c, b]
    out = _dedup_and_sort(raw)
    assert [m.id for m in out] == ["A", "B", "C"], [m.id for m in out]
    # A cross-chat row with the SAME id must NOT be collapsed away.
    a_other = _mk("A", "2026-07-01 09:00:00+04:00", chat="other@s.whatsapp.net")
    out2 = _dedup_and_sort([a, a_other, a])
    assert len(out2) == 2, out2
    assert {m.chat_jid for m in out2} == {"c@s.whatsapp.net", "other@s.whatsapp.net"}

    # --- M5: timezone-correct after/before filter (compare true UTC instant) --
    conn = sqlite3.connect(":memory:")
    conn.execute("CREATE TABLE messages (id TEXT, chat_jid TEXT, timestamp TEXT)")
    # 06:51:46+04:00 == 02:51:46 UTC
    conn.execute("INSERT INTO messages VALUES ('m1','c','2026-07-01 06:51:46+04:00')")
    expr = "CAST(strftime('%s', timestamp) AS INTEGER) > ?"
    after_excl = int(datetime.fromisoformat("2026-07-01 03:00:00+00:00").timestamp())
    after_incl = int(datetime.fromisoformat("2026-07-01 02:00:00+00:00").timestamp())
    n_excl = conn.execute(f"SELECT COUNT(*) FROM messages WHERE {expr}", (after_excl,)).fetchone()[0]
    n_incl = conn.execute(f"SELECT COUNT(*) FROM messages WHERE {expr}", (after_incl,)).fetchone()[0]
    conn.close()
    assert n_excl == 0, f"msg at 06:51:46+04:00 should be excluded by after=03:00:00+00:00, got {n_excl}"
    assert n_incl == 1, f"msg at 06:51:46+04:00 should be included by after=02:00:00+00:00, got {n_incl}"

    _log("whatsapp.py self-checks passed (H1 dedup/sort, M5 timezone filter)")


if __name__ == "__main__":
    _self_check()
