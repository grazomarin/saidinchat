import sqlite3
import sys
from datetime import datetime
from dataclasses import dataclass
from typing import Optional, List, Tuple
import os.path
import requests
import json
import audio


def _log(message) -> None:
    """Write diagnostics to stderr.

    stdout is the MCP JSON-RPC channel, so anything printed there corrupts the
    protocol stream. All diagnostics in this module must go to stderr instead.
    """
    sys.stderr.write(f"{message}\n")

MESSAGES_DB_PATH = os.path.join(os.path.dirname(os.path.abspath(__file__)), '..', 'whatsapp-bridge', 'store', 'messages.db')
WHATSAPP_API_BASE_URL = "http://localhost:8090/api"  # local: :8080 is taken by Redlib; keep in sync with main.go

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

@dataclass
class Chat:
    jid: str
    name: Optional[str]
    last_message_time: Optional[datetime]
    last_message: Optional[str] = None
    last_sender: Optional[str] = None
    last_is_from_me: Optional[bool] = None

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

def get_sender_name(sender_jid: str) -> str:
    try:
        conn = sqlite3.connect(MESSAGES_DB_PATH)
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

        if result and result[0]:
            return result[0]
        # No confident match: return the bare number rather than a fuzzy wrong name
        return phone_part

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
        conn = sqlite3.connect(MESSAGES_DB_PATH)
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


def format_message(message: Message, show_chat_info: bool = True) -> None:
    """Print a single message with consistent formatting."""
    output = ""
    
    if show_chat_info and message.chat_name:
        output += f"[{message.timestamp:%Y-%m-%d %H:%M:%S}] Chat: {message.chat_name} "
    else:
        output += f"[{message.timestamp:%Y-%m-%d %H:%M:%S}] "
        
    content_prefix = ""
    display_content = message.content
    if hasattr(message, 'media_type') and message.media_type:
        content_prefix = f"[{message.media_type} - Message ID: {message.id} - Chat JID: {message.chat_jid}] "
        if message.media_type == 'audio':
            transcript = _get_transcription(message.id, message.chat_jid)
            display_content = f'"{transcript}"' if transcript else "(voice note, no transcript)"

    try:
        sender_name = get_sender_name(message.sender) if not message.is_from_me else "Me"
        output += f"From: {sender_name}: {content_prefix}{display_content}\n"
    except Exception as e:
        _log(f"Error formatting message: {e}")
    return output

def format_messages_list(messages: List[Message], show_chat_info: bool = True) -> None:
    output = ""
    if not messages:
        output += "No messages to display."
        return output

    for message in messages:
        output += format_message(message, show_chat_info)
    return output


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
    try:
        conn = sqlite3.connect(MESSAGES_DB_PATH)
        cursor = conn.cursor()
        
        # Build base query
        query_parts = ["SELECT messages.timestamp, messages.sender, chats.name, messages.content, messages.is_from_me, chats.jid, messages.id, messages.media_type FROM messages"]
        query_parts.append("JOIN chats ON messages.chat_jid = chats.jid")
        where_clauses = []
        params = []
        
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
            where_clauses.append("messages.sender = ?")
            params.append(sender_phone_number)
            
        if chat_jid:
            where_clauses.append("messages.chat_jid = ?")
            params.append(chat_jid)
            
        if query:
            where_clauses.append("LOWER(messages.content) LIKE LOWER(?)")
            params.append(f"%{query}%")
            
        if where_clauses:
            query_parts.append("WHERE " + " AND ".join(where_clauses))
            
        # Add pagination
        offset = page * limit
        query_parts.append("ORDER BY messages.timestamp DESC")
        query_parts.append("LIMIT ? OFFSET ?")
        params.extend([limit, offset])
        
        cursor.execute(" ".join(query_parts), tuple(params))
        messages = cursor.fetchall()
        
        result = []
        for msg in messages:
            message = Message(
                timestamp=datetime.fromisoformat(msg[0]),
                sender=msg[1],
                chat_name=msg[2],
                content=msg[3],
                is_from_me=msg[4],
                chat_jid=msg[5],
                id=msg[6],
                media_type=msg[7]
            )
            result.append(message)
            
        if include_context and result:
            # Add context for each message. Pass chat_jid so context is scoped
            # to the correct chat (id alone is not unique). Then dedup + re-sort:
            # adjacent page rows share neighbours, so the raw concatenation would
            # repeat messages and scramble chronological order.
            messages_with_context = []
            for msg in result:
                context = get_message_context(
                    msg.id, context_before, context_after, chat_jid=msg.chat_jid
                )
                messages_with_context.extend(context.before)
                messages_with_context.append(context.message)
                messages_with_context.extend(context.after)

            messages_with_context = _dedup_and_sort(messages_with_context)
            return format_messages_list(messages_with_context, show_chat_info=True)

        # Format and display messages without context
        return format_messages_list(result, show_chat_info=True)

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
    """Get context around a specific message.

    The message identity is the composite (id, chat_jid) primary key, so an id
    alone can match rows in different chats. Pass chat_jid to disambiguate; it is
    optional for backward compatibility.
    """
    try:
        conn = sqlite3.connect(MESSAGES_DB_PATH)
        cursor = conn.cursor()

        # Get the target message first, scoped by chat_jid when provided so the
        # right chat's row is selected (id alone is not unique).
        if chat_jid:
            cursor.execute("""
                SELECT messages.timestamp, messages.sender, chats.name, messages.content, messages.is_from_me, chats.jid, messages.id, messages.chat_jid, messages.media_type
                FROM messages
                JOIN chats ON messages.chat_jid = chats.jid
                WHERE messages.id = ? AND messages.chat_jid = ?
            """, (message_id, chat_jid))
        else:
            cursor.execute("""
                SELECT messages.timestamp, messages.sender, chats.name, messages.content, messages.is_from_me, chats.jid, messages.id, messages.chat_jid, messages.media_type
                FROM messages
                JOIN chats ON messages.chat_jid = chats.jid
                WHERE messages.id = ?
            """, (message_id,))
        msg_data = cursor.fetchone()

        if not msg_data:
            raise ValueError(f"Message with ID {message_id} not found")

        target_message = Message(
            timestamp=datetime.fromisoformat(msg_data[0]),
            sender=msg_data[1],
            chat_name=msg_data[2],
            content=msg_data[3],
            is_from_me=msg_data[4],
            chat_jid=msg_data[5],
            id=msg_data[6],
            media_type=msg_data[8]
        )

        target_ts = msg_data[0]
        target_jid = msg_data[7]
        target_id = msg_data[6]

        # Get messages before. Timestamps are second-granular, so a strict `<`
        # would drop messages sharing the target's exact second. Compare on the
        # (timestamp, id) tuple instead: this includes same-second neighbours and
        # the strict id tiebreak excludes the target itself without duplicating.
        cursor.execute("""
            SELECT messages.timestamp, messages.sender, chats.name, messages.content, messages.is_from_me, chats.jid, messages.id, messages.media_type
            FROM messages
            JOIN chats ON messages.chat_jid = chats.jid
            WHERE messages.chat_jid = ?
              AND (messages.timestamp < ? OR (messages.timestamp = ? AND messages.id < ?))
            ORDER BY messages.timestamp DESC, messages.id DESC
            LIMIT ?
        """, (target_jid, target_ts, target_ts, target_id, before))

        before_messages = []
        for msg in cursor.fetchall():
            before_messages.append(Message(
                timestamp=datetime.fromisoformat(msg[0]),
                sender=msg[1],
                chat_name=msg[2],
                content=msg[3],
                is_from_me=msg[4],
                chat_jid=msg[5],
                id=msg[6],
                media_type=msg[7]
            ))

        # Get messages after (same-second-inclusive, id tiebreak excludes target).
        cursor.execute("""
            SELECT messages.timestamp, messages.sender, chats.name, messages.content, messages.is_from_me, chats.jid, messages.id, messages.media_type
            FROM messages
            JOIN chats ON messages.chat_jid = chats.jid
            WHERE messages.chat_jid = ?
              AND (messages.timestamp > ? OR (messages.timestamp = ? AND messages.id > ?))
            ORDER BY messages.timestamp ASC, messages.id ASC
            LIMIT ?
        """, (target_jid, target_ts, target_ts, target_id, after))

        after_messages = []
        for msg in cursor.fetchall():
            after_messages.append(Message(
                timestamp=datetime.fromisoformat(msg[0]),
                sender=msg[1],
                chat_name=msg[2],
                content=msg[3],
                is_from_me=msg[4],
                chat_jid=msg[5],
                id=msg[6],
                media_type=msg[7]
            ))

        return MessageContext(
            message=target_message,
            before=before_messages,
            after=after_messages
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
) -> List[Chat]:
    """Get chats matching the specified criteria."""
    try:
        conn = sqlite3.connect(MESSAGES_DB_PATH)
        cursor = conn.cursor()
        
        # Build base query
        query_parts = ["""
            SELECT 
                chats.jid,
                chats.name,
                chats.last_message_time,
                messages.content as last_message,
                messages.sender as last_sender,
                messages.is_from_me as last_is_from_me
            FROM chats
        """]
        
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
                    ORDER BY m2.timestamp DESC, m2.id DESC
                    LIMIT 1
                )
            """)

        where_clauses = []
        params = []
        
        if query:
            where_clauses.append("(LOWER(chats.name) LIKE LOWER(?) OR chats.jid LIKE ?)")
            params.extend([f"%{query}%", f"%{query}%"])
            
        if where_clauses:
            query_parts.append("WHERE " + " AND ".join(where_clauses))
            
        # Add sorting
        order_by = "chats.last_message_time DESC" if sort_by == "last_active" else "chats.name"
        query_parts.append(f"ORDER BY {order_by}")
        
        # Add pagination
        offset = (page ) * limit
        query_parts.append("LIMIT ? OFFSET ?")
        params.extend([limit, offset])
        
        cursor.execute(" ".join(query_parts), tuple(params))
        chats = cursor.fetchall()
        
        result = []
        for chat_data in chats:
            chat = Chat(
                jid=chat_data[0],
                name=chat_data[1],
                last_message_time=datetime.fromisoformat(chat_data[2]) if chat_data[2] else None,
                last_message=chat_data[3],
                last_sender=chat_data[4],
                last_is_from_me=chat_data[5]
            )
            result.append(chat)
            
        return result

    except sqlite3.Error as e:
        # Surface DB errors instead of masquerading as an empty result.
        _log(f"Database error: {e}")
        raise
    finally:
        if 'conn' in locals():
            conn.close()


def search_contacts(query: str) -> List[Contact]:
    """Search contacts by name or phone number."""
    try:
        conn = sqlite3.connect(MESSAGES_DB_PATH)
        cursor = conn.cursor()
        
        # Split query into characters to support partial matching
        search_pattern = '%' +query + '%'
        
        cursor.execute("""
            SELECT DISTINCT 
                jid,
                name
            FROM chats
            WHERE 
                (LOWER(name) LIKE LOWER(?) OR LOWER(jid) LIKE LOWER(?))
                AND jid NOT LIKE '%@g.us'
            ORDER BY name, jid
            LIMIT 50
        """, (search_pattern, search_pattern))
        
        contacts = cursor.fetchall()
        
        result = []
        for contact_data in contacts:
            jid = contact_data[0]
            # A WhatsApp @lid JID hides the real number; its user part is an
            # internal LID integer, NOT a phone number. Don't present it as one.
            if jid.endswith('@lid'):
                phone_number = ""
            else:
                phone_number = jid.split('@')[0]
            contact = Contact(
                phone_number=phone_number,
                name=contact_data[1],
                jid=jid
            )
            result.append(contact)

        return result

    except sqlite3.Error as e:
        # Surface DB errors instead of masquerading as an empty result.
        _log(f"Database error: {e}")
        raise
    finally:
        if 'conn' in locals():
            conn.close()


def get_contact_chats(jid: str, limit: int = 20, page: int = 0) -> List[Chat]:
    """Get all chats involving the contact.
    
    Args:
        jid: The contact's JID to search for
        limit: Maximum number of chats to return (default 20)
        page: Page number for pagination (default 0)
    """
    try:
        conn = sqlite3.connect(MESSAGES_DB_PATH)
        cursor = conn.cursor()
        
        cursor.execute("""
            SELECT DISTINCT
                c.jid,
                c.name,
                c.last_message_time,
                m.content as last_message,
                m.sender as last_sender,
                m.is_from_me as last_is_from_me
            FROM chats c
            JOIN messages m ON c.jid = m.chat_jid
            WHERE m.sender = ? OR c.jid = ?
            ORDER BY c.last_message_time DESC
            LIMIT ? OFFSET ?
        """, (jid, jid, limit, page * limit))
        
        chats = cursor.fetchall()
        
        result = []
        for chat_data in chats:
            chat = Chat(
                jid=chat_data[0],
                name=chat_data[1],
                last_message_time=datetime.fromisoformat(chat_data[2]) if chat_data[2] else None,
                last_message=chat_data[3],
                last_sender=chat_data[4],
                last_is_from_me=chat_data[5]
            )
            result.append(chat)

        return result

    except sqlite3.Error as e:
        # Surface DB errors instead of masquerading as an empty result.
        _log(f"Database error: {e}")
        raise
    finally:
        if 'conn' in locals():
            conn.close()


def get_last_interaction(jid: str) -> str:
    """Get most recent message involving the contact."""
    try:
        conn = sqlite3.connect(MESSAGES_DB_PATH)
        cursor = conn.cursor()
        
        cursor.execute("""
            SELECT 
                m.timestamp,
                m.sender,
                c.name,
                m.content,
                m.is_from_me,
                c.jid,
                m.id,
                m.media_type
            FROM messages m
            JOIN chats c ON m.chat_jid = c.jid
            WHERE m.sender = ? OR c.jid = ?
            ORDER BY m.timestamp DESC
            LIMIT 1
        """, (jid, jid))
        
        msg_data = cursor.fetchone()
        
        if not msg_data:
            return None
            
        message = Message(
            timestamp=datetime.fromisoformat(msg_data[0]),
            sender=msg_data[1],
            chat_name=msg_data[2],
            content=msg_data[3],
            is_from_me=msg_data[4],
            chat_jid=msg_data[5],
            id=msg_data[6],
            media_type=msg_data[7]
        )
        
        return format_message(message)

    except sqlite3.Error as e:
        # Surface DB errors instead of masquerading as "no interaction found".
        _log(f"Database error: {e}")
        raise
    finally:
        if 'conn' in locals():
            conn.close()


def get_chat(chat_jid: str, include_last_message: bool = True) -> Optional[Chat]:
    """Get chat metadata by JID."""
    try:
        conn = sqlite3.connect(MESSAGES_DB_PATH)
        cursor = conn.cursor()
        
        query = """
            SELECT 
                c.jid,
                c.name,
                c.last_message_time,
                m.content as last_message,
                m.sender as last_sender,
                m.is_from_me as last_is_from_me
            FROM chats c
        """
        
        if include_last_message:
            # Join exactly the single latest message per chat (see list_chats):
            # last_message_time equality duplicates rows on same-second ties and
            # picks an arbitrary tied message; the latest-id subquery is exact.
            query += """
                LEFT JOIN messages m ON m.chat_jid = c.jid
                AND m.id = (
                    SELECT m2.id FROM messages m2
                    WHERE m2.chat_jid = c.jid
                    ORDER BY m2.timestamp DESC, m2.id DESC
                    LIMIT 1
                )
            """

        query += " WHERE c.jid = ?"
        
        cursor.execute(query, (chat_jid,))
        chat_data = cursor.fetchone()
        
        if not chat_data:
            return None
            
        return Chat(
            jid=chat_data[0],
            name=chat_data[1],
            last_message_time=datetime.fromisoformat(chat_data[2]) if chat_data[2] else None,
            last_message=chat_data[3],
            last_sender=chat_data[4],
            last_is_from_me=chat_data[5]
        )

    except sqlite3.Error as e:
        # Surface DB errors instead of masquerading as "chat not found".
        _log(f"Database error: {e}")
        raise
    finally:
        if 'conn' in locals():
            conn.close()


def get_direct_chat_by_contact(sender_phone_number: str) -> Optional[Chat]:
    """Get chat metadata by sender phone number."""
    try:
        conn = sqlite3.connect(MESSAGES_DB_PATH)
        cursor = conn.cursor()

        # Anchor the match to the EXACT bare user ("<number>@..."), not an
        # unanchored '%number%' substring that could match an unrelated JID/LID.
        # Join exactly the single latest message per chat (see list_chats).
        cursor.execute("""
            SELECT
                c.jid,
                c.name,
                c.last_message_time,
                m.content as last_message,
                m.sender as last_sender,
                m.is_from_me as last_is_from_me
            FROM chats c
            LEFT JOIN messages m ON m.chat_jid = c.jid
                AND m.id = (
                    SELECT m2.id FROM messages m2
                    WHERE m2.chat_jid = c.jid
                    ORDER BY m2.timestamp DESC, m2.id DESC
                    LIMIT 1
                )
            WHERE c.jid LIKE ? AND c.jid NOT LIKE '%@g.us'
            LIMIT 1
        """, (f"{sender_phone_number}@%",))

        chat_data = cursor.fetchone()

        if not chat_data:
            return None

        return Chat(
            jid=chat_data[0],
            name=chat_data[1],
            last_message_time=datetime.fromisoformat(chat_data[2]) if chat_data[2] else None,
            last_message=chat_data[3],
            last_sender=chat_data[4],
            last_is_from_me=chat_data[5]
        )

    except sqlite3.Error as e:
        # Surface DB errors instead of masquerading as "chat not found".
        _log(f"Database error: {e}")
        raise
    finally:
        if 'conn' in locals():
            conn.close()

def send_message(recipient: str, message: str) -> Tuple[bool, str]:
    try:
        # Validate input
        if not recipient:
            return False, "Recipient must be provided"
        
        url = f"{WHATSAPP_API_BASE_URL}/send"
        payload = {
            "recipient": recipient,
            "message": message,
        }
        
        response = requests.post(url, json=payload)
        
        # Check if the request was successful
        if response.status_code == 200:
            result = response.json()
            return result.get("success", False), result.get("message", "Unknown response")
        else:
            return False, f"Error: HTTP {response.status_code} - {response.text}"
            
    except requests.RequestException as e:
        return False, f"Request error: {str(e)}"
    except json.JSONDecodeError:
        return False, f"Error parsing response: {response.text}"
    except Exception as e:
        return False, f"Unexpected error: {str(e)}"

def send_file(recipient: str, media_path: str) -> Tuple[bool, str]:
    try:
        # Validate input
        if not recipient:
            return False, "Recipient must be provided"
        
        if not media_path:
            return False, "Media path must be provided"
        
        if not os.path.isfile(media_path):
            return False, f"Media file not found: {media_path}"
        
        url = f"{WHATSAPP_API_BASE_URL}/send"
        payload = {
            "recipient": recipient,
            "media_path": media_path
        }
        
        response = requests.post(url, json=payload)
        
        # Check if the request was successful
        if response.status_code == 200:
            result = response.json()
            return result.get("success", False), result.get("message", "Unknown response")
        else:
            return False, f"Error: HTTP {response.status_code} - {response.text}"
            
    except requests.RequestException as e:
        return False, f"Request error: {str(e)}"
    except json.JSONDecodeError:
        return False, f"Error parsing response: {response.text}"
    except Exception as e:
        return False, f"Unexpected error: {str(e)}"

def send_audio_message(recipient: str, media_path: str) -> Tuple[bool, str]:
    temp_ogg_path = None
    try:
        # Validate input
        if not recipient:
            return False, "Recipient must be provided"

        if not media_path:
            return False, "Media path must be provided"

        if not os.path.isfile(media_path):
            return False, f"Media file not found: {media_path}"

        if not media_path.endswith(".ogg"):
            try:
                media_path = audio.convert_to_opus_ogg_temp(media_path)
                temp_ogg_path = media_path
            except Exception as e:
                return False, f"Error converting file to opus ogg. You likely need to install ffmpeg: {str(e)}"

        url = f"{WHATSAPP_API_BASE_URL}/send"
        payload = {
            "recipient": recipient,
            "media_path": media_path
        }

        response = requests.post(url, json=payload)

        # Check if the request was successful
        if response.status_code == 200:
            result = response.json()
            return result.get("success", False), result.get("message", "Unknown response")
        else:
            return False, f"Error: HTTP {response.status_code} - {response.text}"

    except requests.RequestException as e:
        return False, f"Request error: {str(e)}"
    except json.JSONDecodeError:
        return False, f"Error parsing response: {response.text}"
    except Exception as e:
        return False, f"Unexpected error: {str(e)}"
    finally:
        # Clean up the temp .ogg produced by the conversion above. The bridge
        # has already read the file by the time the request returns, so this
        # runs on every exit path (success or error) to avoid leaking temp files.
        if temp_ogg_path and os.path.isfile(temp_ogg_path):
            try:
                os.remove(temp_ogg_path)
            except OSError as e:
                _log(f"Failed to remove temp audio file {temp_ogg_path}: {e}")

def download_media(message_id: str, chat_jid: str) -> Optional[str]:
    """Download media from a message and return the local file path.
    
    Args:
        message_id: The ID of the message containing the media
        chat_jid: The JID of the chat containing the message
    
    Returns:
        The local file path if download was successful, None otherwise
    """
    try:
        url = f"{WHATSAPP_API_BASE_URL}/download"
        payload = {
            "message_id": message_id,
            "chat_jid": chat_jid
        }
        
        response = requests.post(url, json=payload, timeout=120)
        
        if response.status_code == 200:
            result = response.json()
            if result.get("success", False):
                path = result.get("path")
                _log(f"Media downloaded successfully: {path}")
                return path
            else:
                _log(f"Download failed: {result.get('message', 'Unknown error')}")
                return None
        else:
            _log(f"Error: HTTP {response.status_code} - {response.text}")
            return None
            
    except requests.RequestException as e:
        _log(f"Request error: {str(e)}")
        return None
    except json.JSONDecodeError:
        _log(f"Error parsing response: {response.text}")
        return None
    except Exception as e:
        _log(f"Unexpected error: {str(e)}")
        return None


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
