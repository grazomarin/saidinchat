"""Print one chat for a day or a time range, oldest first, with voice notes transcribed inline.

    uv run read_chat.py "<chat name or JID>" [--day today|yesterday|YYYY-MM-DD]

The first line says whether the bridge is receiving and how fresh the stored messages are.
"""
import argparse
import subprocess
import sys
from datetime import date, datetime, time, timedelta

import requests

import transcribe
import whatsapp

# Bridge exit codes that a restart cannot fix; keep in sync with main.go.
EXIT_ADVICE = {
    3: "it is not linked to WhatsApp. In a terminal: cd whatsapp-bridge && ./whatsapp-bridge, "
       "link it with your phone, press Ctrl+C, then systemctl --user start whatsapp-bridge",
    4: "WhatsApp rejected the build as outdated. Update it as in the section Update of docs/keep-it-running.md",
}
EPOCH = "CAST(strftime('%s', timestamp) AS INTEGER)"
NOTHING_YET = "No messages stored yet. After linking, WhatsApp takes some minutes to send the history."
TRANSCRIPT_ROOM = 1000  # characters kept free for a note not transcribed yet, about a minute of speech


def _rows(sql, params=()):
    """Rows of the store. "{status}" in the query stands for that column, or for NULL in an older store."""
    con = whatsapp.connect(timeout=10)
    try:
        return con.execute(sql.replace("{status}", whatsapp.status_column(con, "messages")), params).fetchall()
    finally:
        con.close()


def _ago(seconds):
    for size, unit in ((86400, "days"), (3600, "h"), (60, "min")):
        if seconds >= size:
            return f"{int(seconds // size)} {unit} ago"
    return "just now"


def _service():
    """What systemd says about the bridge, or {} when it does not run as a service here."""
    try:
        shown = subprocess.run(
            ["systemctl", "--user", "show", "whatsapp-bridge", "-p", "LoadState", "-p", "ActiveState", "-p", "ExecMainStatus"],
            capture_output=True, text=True, timeout=2,
        ).stdout
    except (OSError, subprocess.TimeoutExpired):
        return {}
    unit = dict(line.split("=", 1) for line in shown.splitlines() if "=" in line)
    return {} if unit.get("LoadState") == "not-found" else unit


def bridge_status():
    """One line: whether the bridge is receiving, and when the last message was stored."""
    try:
        response = whatsapp.direct("GET", f"{whatsapp.WHATSAPP_API_BASE_URL}/status", headers=whatsapp.bridge_headers(),
                                   timeout=(.5, 2))  # Windows takes two seconds to say that nobody listens
        reply = {} if response.status_code == 401 else response.json()
        if response.status_code == 401:
            state = f"running, but it refuses this server: {whatsapp.other_store()}."
        elif reply.get("connected") and reply.get("logged_in"):
            state = "connected."
        else:
            log = "journalctl --user -u whatsapp-bridge -n 20" if _service() else "its terminal"
            state = f"running but NOT connected to WhatsApp. It may be connecting. If this lasts, the reason is in {log}."
    except (requests.RequestException, ValueError, AttributeError):  # the last two: something else has the port
        unit = _service()
        active = unit.get("ActiveState", "unknown")
        if not unit:
            state = "DOWN. Start it in a terminal, in the whatsapp-bridge folder; it says there if something is wrong."
        elif active in ("active", "activating"):
            state = "starting, not answering yet."
        else:
            advice = EXIT_ADVICE.get(int(unit.get("ExecMainStatus") or 0))
            state = f"DOWN: {advice or f'the service is {active}. Try: systemctl --user start whatsapp-bridge'}."
    last = _rows(f"SELECT MAX({EPOCH}) FROM messages")[0][0]
    if last is None and whatsapp.sharing_note() == whatsapp.NOT_CHOSEN:
        return f"Bridge: {state} {whatsapp.NOT_CHOSEN}"
    if last is None:
        return f"Bridge: {state} {NOTHING_YET}"
    stored = f"{datetime.fromtimestamp(last):%Y-%m-%d %H:%M} ({_ago(datetime.now().timestamp() - last)})"
    return f"Bridge: {state} Last message stored {stored}."


def bridge_problem(status=None):
    """The status line when messages may be missing, because the bridge is not connected or has stored none yet, else None."""
    status = status or bridge_status()
    # The demo puts a line of its own in the place of the status.
    complete = status.startswith("Bridge: connected.") and not status.endswith((NOTHING_YET, whatsapp.NOT_CHOSEN))
    return status if status.startswith("Bridge: ") and not complete else None


def resolve_chat(query):
    """(name, jids) for a chat name, part of one, or a JID. Raises LookupError unless exactly one chat matches."""
    chats = _rows("SELECT jid, name FROM chats ORDER BY CAST(strftime('%s', last_message_time) AS INTEGER) DESC")
    query = query.strip()
    ids = whatsapp.person_jids(query) if "@" in query else []
    matches = sorted((c for c in chats if c[0] in ids), key=lambda c: c[0] != query)  # the name under the id asked for
    if not matches:
        wanted, number = whatsapp._fold(query), whatsapp.bare_number(query)
        if not wanted:
            raise LookupError("Give a chat name or JID.")
        matches = [c for c in chats if wanted in whatsapp._fold(c[1]) or number in (c[1] or "")]
        matches = [c for c in matches if whatsapp._fold(c[1]) == wanted] or matches
    found = {}
    for jid, name in matches:
        twin = whatsapp.twin_jid(jid)
        found.setdefault(min(jid, twin or jid), (name, [jid, twin] if twin else [jid]))
    if not found:
        note = whatsapp.sharing_note()
        raise LookupError(f"No chat matches {query!r}." + (f" {note}" if note and note != whatsapp.NOT_CHOSEN else ""))
    if len(found) > 1:
        listing = "\n".join(whatsapp.inline(f"  {name} ({jids[0]})") for name, jids in list(found.values())[:15])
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


def _fitting(messages, transcribe_voice):
    """The lines of the messages that fit in one answer. Those of one second stay together, even
    when they alone are too long, because `since` can only go on at a full second."""
    lines, used, second = [], 0, 0  # second: where the messages of the current second begin
    for i, message in enumerate(messages):
        if message.timestamp != messages[second].timestamp:
            second = i
        lines.append(whatsapp.format_message(message, show_chat_info=False).rstrip("\n"))
        used += len(lines[-1]) + 1
        if transcribe_voice and message.media_type == "audio" \
                and not whatsapp._get_transcription(message.id, message.chat_jid):
            used += TRANSCRIPT_ROOM
        if second and used > whatsapp.ANSWER_LIMIT:
            return lines[:second]
    return lines


def read_chat(chat, day="today", since=None, until=None, transcribe_voice=True):
    status = bridge_status()
    try:
        name, jids = resolve_chat(chat)
    except LookupError as error:
        raise LookupError("\n".join(filter(None, (bridge_problem(status), str(error))))) from None
    start, end, label = time_range(day, since, until)
    copies, copy_params = whatsapp.not_a_copy(jids)
    rows = _rows(
        f"SELECT timestamp, sender, content, is_from_me, chat_jid, id, media_type, {{status}} FROM messages "
        f"WHERE chat_jid IN ({','.join('?' * len(jids))}) AND {EPOCH} >= ? AND {EPOCH} < ? "
        f"AND {copies} "
        f"ORDER BY {EPOCH}, id",
        (*jids, start, end, *copy_params),
    )
    messages = [whatsapp.Message(datetime.fromisoformat(timestamp), *rest[:5], media_type=rest[5], status=rest[6])
                for timestamp, *rest in rows]
    lines, result, notes = _fitting(messages, transcribe_voice), None, []
    voice = [(m.id, m.chat_jid) for m in messages[:len(lines)] if m.media_type == "audio"]
    if voice and transcribe_voice:
        result = transcribe.transcribe_messages(voice)
        notes = result["notes"]
        lines = _fitting(messages[:len(lines)], False)
        voice = [m for m in messages[:len(lines)] if m.media_type == "audio"]
    summary = f"{len(messages)} messages"
    if len(lines) < len(messages):
        summary += f", first {len(lines)} shown"
    if voice:
        summary += f", {len(voice)} voice notes"
    if result:
        if result["transcribed"]:
            summary += f", {result['transcribed']} transcribed now ({', '.join(result['models'])})"
        if result["unavailable"]:
            summary += f", {result['unavailable']} with no audio available"
    head = [status, f"Chat: {name} | {label} | {summary}"] + [f"Note: {note}" for note in notes]
    tail = [] if rows else ["No messages in this range."]
    if not rows and whatsapp.sharing_note() and not _rows(f"SELECT 1 FROM messages WHERE chat_jid IN ({','.join('?' * len(jids))}) LIMIT 1", jids):
        tail = ["None of its messages are saved yet. If the user has only just shared this chat, they have to come from the phone first."]
    if len(lines) < len(messages):
        rest = f"since={messages[len(lines)].timestamp.astimezone().isoformat()}"
        if until or not since:
            rest += f" until={until or datetime.fromtimestamp(end).astimezone().isoformat()}"
        tail = [f"Left out: {len(messages) - len(lines)} later messages. Continue with {rest}"]
    return "\n".join([whatsapp.inline(line) for line in head] + lines + tail)


def main():
    parser = argparse.ArgumentParser(description=__doc__.splitlines()[0])
    parser.add_argument("chat", help="chat name, part of it, or a JID")
    parser.add_argument("--day", default="today", help="today, yesterday or YYYY-MM-DD (default: today)")
    parser.add_argument("--since", help="ISO-8601 start time; with --until it replaces --day")
    parser.add_argument("--until", help="ISO-8601 end time")
    parser.add_argument("--no-transcribe", action="store_true", help="show cached transcripts only")
    args = parser.parse_args()
    sys.stdout.reconfigure(encoding="utf-8")  # Windows has a narrower one for pipes and files
    try:
        print(read_chat(args.chat, args.day, args.since, args.until, not args.no_transcribe))
    except LookupError as error:
        sys.exit(str(error))


if __name__ == "__main__":
    main()
