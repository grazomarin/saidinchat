"""Print one chat for a day or a time range, oldest first, with voice notes transcribed inline.

    uv run read_chat.py "<chat name or JID>" [--day today|yesterday|YYYY-MM-DD]

The first line says whether the bridge is receiving and how fresh the stored messages are.
"""
import argparse
import os
import sqlite3
import subprocess
import sys
from datetime import date, datetime, time, timedelta

import requests

import transcribe
import whatsapp

# Bridge exit codes that a restart cannot fix; keep in sync with main.go.
EXIT_ADVICE = {
    3: "it is not linked to WhatsApp. In a terminal: cd whatsapp-bridge && ./whatsapp-bridge, "
       "scan the QR code, press Ctrl+C, then systemctl --user start whatsapp-bridge",
    4: "WhatsApp rejected the build as outdated. Run whatsapp-bridge/update.sh",
}
EPOCH = "CAST(strftime('%s', timestamp) AS INTEGER)"


def _rows(sql, params=()):
    con = sqlite3.connect(whatsapp.MESSAGES_DB_PATH, timeout=10)
    try:
        return con.execute(sql, params).fetchall()
    finally:
        con.close()


def _ago(seconds):
    for size, unit in ((86400, "days"), (3600, "h"), (60, "min")):
        if seconds >= size:
            return f"{int(seconds // size)} {unit} ago"
    return "just now"


def bridge_status():
    """One line: whether the bridge is receiving, and when the last message was stored."""
    try:
        reply = requests.get(f"{whatsapp.WHATSAPP_API_BASE_URL}/status", timeout=2).json()
        if reply.get("connected") and reply.get("logged_in"):
            state = "connected."
        else:
            state = "running but NOT connected to WhatsApp. Try: systemctl --user restart whatsapp-bridge."
    except (requests.RequestException, ValueError):
        try:
            shown = subprocess.run(
                ["systemctl", "--user", "show", "whatsapp-bridge", "-p", "ActiveState", "-p", "ExecMainStatus"],
                capture_output=True, text=True,
            ).stdout
        except OSError:
            shown = ""
        unit = dict(line.split("=", 1) for line in shown.splitlines() if "=" in line)
        active = unit.get("ActiveState", "unknown")
        if active in ("active", "activating"):
            state = "starting, not answering yet."
        else:
            advice = EXIT_ADVICE.get(int(unit.get("ExecMainStatus") or 0))
            state = f"DOWN: {advice or f'the service is {active}. Try: systemctl --user start whatsapp-bridge'}."
    last = _rows(f"SELECT MAX({EPOCH}) FROM messages")[0][0]
    if last is None:
        return f"Bridge: {state} No messages stored."
    stored = f"{datetime.fromtimestamp(last):%Y-%m-%d %H:%M} ({_ago(datetime.now().timestamp() - last)})"
    return f"Bridge: {state} Last message stored {stored}."


def _twin(jid):
    """The same contact's other JID (phone number or LID), from the bridge's session store."""
    user, _, server = jid.partition("@")
    columns = {"lid": ("lid", "pn", "s.whatsapp.net"), "s.whatsapp.net": ("pn", "lid", "lid")}.get(server)
    if not columns:
        return None
    here, there, other_server = columns
    session_db = os.path.join(os.path.dirname(whatsapp.MESSAGES_DB_PATH), "whatsapp.db")
    try:
        con = sqlite3.connect(f"file:{session_db}?mode=ro", uri=True, timeout=10)
        try:
            row = con.execute(f"SELECT {there} FROM whatsmeow_lid_map WHERE {here}=?", (user,)).fetchone()
        finally:
            con.close()
    except sqlite3.Error:
        return None
    return f"{row[0]}@{other_server}" if row else None


def resolve_chat(query):
    """(name, jids) for a chat name, part of one, or a JID. Raises LookupError unless exactly one chat matches."""
    chats = _rows("SELECT jid, name FROM chats ORDER BY last_message_time DESC")
    if "@" in query:
        matches = [c for c in chats if c[0] == query] or [(query, query)]
    else:
        wanted = query.strip().casefold()
        if not wanted:
            raise LookupError("Give a chat name or JID.")
        matches = [c for c in chats if wanted in (c[1] or "").casefold()]
        matches = [c for c in matches if c[1].casefold() == wanted] or matches
    found = {}
    for jid, name in matches:
        twin = _twin(jid)
        found.setdefault(min(jid, twin or jid), (name, [jid, twin] if twin else [jid]))
    if not found:
        raise LookupError(f"No chat matches {query!r}.")
    if len(found) > 1:
        listing = "\n".join(f"  {name} ({jids[0]})" for name, jids in list(found.values())[:15])
        raise LookupError(f"Several chats match {query!r}. Pass the JID of one:\n{listing}")
    return next(iter(found.values()))


def time_range(day="today", since=None, until=None):
    """(start, end, label), bounds in epoch seconds. A day runs between local midnights."""
    try:
        if since or until:
            start = datetime.fromisoformat(since).timestamp() if since else 0
            end = datetime.fromisoformat(until).timestamp() if until else datetime.now().timestamp() + 60
            return int(start), int(end), f"{since or 'start'} to {until or 'now'}"
        today = date.today()
        wanted = {"today": today, "yesterday": today - timedelta(days=1)}.get(day) or date.fromisoformat(day)
    except ValueError:
        raise LookupError("Dates must be today, yesterday, YYYY-MM-DD, or an ISO-8601 time for since/until.")
    start = datetime.combine(wanted, time.min).timestamp()
    end = datetime.combine(wanted + timedelta(days=1), time.min).timestamp()
    return int(start), int(end), wanted.isoformat()


def read_chat(chat, day="today", since=None, until=None, transcribe_voice=True):
    status = bridge_status()
    name, jids = resolve_chat(chat)
    start, end, label = time_range(day, since, until)
    rows = _rows(
        f"SELECT timestamp, sender, content, is_from_me, chat_jid, id, media_type FROM messages "
        f"WHERE chat_jid IN ({','.join('?' * len(jids))}) AND {EPOCH} >= ? AND {EPOCH} < ? "
        f"ORDER BY {EPOCH}, id",
        (*jids, start, end),
    )
    voice = [(row[5], row[4]) for row in rows if row[6] == "audio"]
    summary, notes = f"{len(rows)} messages", []
    if voice:
        summary += f", {len(voice)} voice notes"
    if voice and transcribe_voice:
        result = transcribe.transcribe_messages(voice)
        notes = result["notes"]
        if result["transcribed"]:
            summary += f", {result['transcribed']} transcribed now ({', '.join(result['models'])})"
        if result["unavailable"]:
            summary += f", {result['unavailable']} with no audio available"
    lines = [status, f"Chat: {name} | {label} | {summary}"] + [f"Note: {note}" for note in notes]
    for timestamp, sender, content, is_from_me, chat_jid, message_id, media_type in rows:
        message = whatsapp.Message(datetime.fromisoformat(timestamp), sender, content, is_from_me,
                                   chat_jid, message_id, media_type=media_type)
        lines.append(whatsapp.format_message(message, show_chat_info=False).rstrip("\n"))
    return "\n".join(lines if rows else lines + ["No messages in this range."])


def main():
    parser = argparse.ArgumentParser(description=__doc__.splitlines()[0])
    parser.add_argument("chat", help="chat name, part of it, or a JID")
    parser.add_argument("--day", default="today", help="today, yesterday or YYYY-MM-DD (default: today)")
    parser.add_argument("--since", help="ISO-8601 start time; with --until it replaces --day")
    parser.add_argument("--until", help="ISO-8601 end time")
    parser.add_argument("--no-transcribe", action="store_true", help="show cached transcripts only")
    args = parser.parse_args()
    try:
        print(read_chat(args.chat, args.day, args.since, args.until, not args.no_transcribe))
    except LookupError as error:
        sys.exit(str(error))


if __name__ == "__main__":
    main()
