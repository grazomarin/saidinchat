"""On-demand transcription of WhatsApp voice notes, cached in the messages table.

`transcription` holds the text and `transcription_model` what wrote it. The bridge
never writes either column.
"""
import os
import sqlite3
from collections import Counter

import asr
import whatsapp


# Ends the transcription_model of a note that GigaAM tried and could not do, so that reading the chat again
# does not start GigaAM for it again. Every model name with "gigaam" in it is final.
GIGAAM_FAILED = " after gigaam failed"
NO_TEXT_YET = "none" + GIGAAM_FAILED  # Whisper has not managed it either
# Whisper does not get such a note again by itself, because every read of the chat would wait that long for it.
WHISPER_TOO_SLOW = "none after whisper took too long"


def _missing(text, model):
    """Whether a note has no transcript. That of a note without speech is empty."""
    return not text and (model or "none").startswith("none")


def _connect():
    con = whatsapp.connect(timeout=10)
    columns = {row[1] for row in con.execute("PRAGMA table_info(messages)")}
    for column in ("transcription", "transcription_model"):
        if column not in columns:
            try:
                con.execute(f"ALTER TABLE main.messages ADD COLUMN {column} TEXT")
            except sqlite3.OperationalError as e:
                if "duplicate column" not in str(e):  # another call has just added it
                    raise
    con.commit()
    return con


def _query(sql, params=()):
    con = _connect()
    try:
        return con.execute(sql, params).fetchall()
    finally:
        con.close()


def _audio_path(message_id, chat_jid, filename):
    """The note's audio, from the copy the bridge already saved or a fresh download, or None and why not."""
    if filename:
        # Same layout as downloadMedia in the bridge's main.go.
        saved = os.path.join(os.path.dirname(whatsapp.MESSAGES_DB_PATH), chat_jid.replace(":", "_"), filename)
        if os.path.isfile(saved):
            return saved, ""
    path, reason = whatsapp.download_media(message_id, chat_jid)
    if path and not os.path.isfile(path):
        return None, f"the bridge saved it as {path}, which this server cannot read"
    return path, reason


def transcribe_messages(keys, language=None, force=False):
    """Transcribe the voice notes among keys [(message_id, chat_jid)] that need it.

    A note needs it when it has no transcript, or when GigaAM can run and did not
    write the one it has. Each transcript is saved as it arrives, so a run that is
    cut short resumes where it stopped.
    """
    con = _connect()
    try:
        can_upgrade = asr.gigaam_blocker() is None
        fresh, upgrade, owner, unavailable, failed, skipped = [], [], {}, Counter(), set(), []
        for message_id, chat_jid in keys:
            row = con.execute(
                "SELECT filename, transcription, transcription_model FROM messages "
                "WHERE id=? AND chat_jid=? AND media_type='audio'",
                (message_id, chat_jid),
            ).fetchone()
            if not row:
                continue
            filename, text, model = row
            done = (bool(text) or model not in (None, NO_TEXT_YET)) and not force
            if done and ("gigaam" in (model or "") or not can_upgrade):
                if _missing(text, model):
                    skipped.append(message_id)
                continue
            path, reason = _audio_path(message_id, chat_jid, filename)
            if not path:
                if not done:
                    unavailable[reason] += 1
                continue
            owner[path] = (message_id, chat_jid)
            (upgrade if done else fresh).append(path)
            if model == NO_TEXT_YET and not force:
                failed.add(path)

        failed_before, models, done_elsewhere = set(failed), [], []

        def wanted(path):
            row = con.execute("SELECT transcription, transcription_model FROM messages WHERE id=? AND chat_jid=?",
                              owner[path]).fetchone()
            if not row:  # the user has stopped sharing the chat
                return False
            text, model = row
            if force or ("gigaam" not in (model or "") if path in upgrade else not text and model in (None, NO_TEXT_YET)):
                return True
            (skipped if _missing(text, model) else done_elsewhere).append(path)
            return False

        def save(path, text, model):
            con.execute("UPDATE main.messages SET transcription=?, transcription_model=? WHERE id=? AND chat_jid=?",
                        (text, model + GIGAAM_FAILED if path in failed else model, *owner[path]))
            con.commit()
            models.append(model)

        def gigaam_failed(path):
            failed.add(path)
            if path in upgrade:
                con.execute("UPDATE main.messages SET transcription_model=COALESCE(transcription_model, 'unknown') || ? "
                            "WHERE id=? AND chat_jid=?", (GIGAAM_FAILED, *owner[path]))
            else:
                con.execute("UPDATE main.messages SET transcription_model=? "
                            "WHERE id=? AND chat_jid=? AND transcription IS NULL AND transcription_model IS NULL",
                            (NO_TEXT_YET, *owner[path]))
            con.commit()

        def whisper_too_slow(path):
            con.execute("UPDATE main.messages SET transcription_model=? WHERE id=? AND chat_jid=? AND transcription IS NULL",
                        (WHISPER_TOO_SLOW + GIGAAM_FAILED if path in failed else WHISPER_TOO_SLOW, *owner[path]))
            con.commit()

        notes = [f"no audio for {count} voice note(s): {reason}" for reason, count in unavailable.most_common(5)]
        if len(unavailable) > 5:
            shown = sum(count for _, count in unavailable.most_common(5))
            notes.append(f"no audio for {unavailable.total() - shown} voice note(s), for other reasons")
        if owner:
            notes += asr.transcribe(fresh, save, language=language, upgrade=upgrade, wanted=wanted,
                                    on_gigaam_failure=gigaam_failed, not_gigaam=failed_before,
                                    on_whisper_timeout=whisper_too_slow)
        if done_elsewhere:
            notes.append(f"{len(done_elsewhere)} voice note(s) were transcribed by another call meanwhile")
        if skipped:
            notes.append(f"{len(skipped)} voice note(s) skipped, because an earlier try took too long. "
                         "transcribe_message with force=true tries again")
        return {"transcribed": len(models), "unavailable": unavailable.total(), "models": sorted(set(models)), "notes": notes}
    finally:
        con.close()


def transcribe_message(message_id, chat_jid, language=None, force=False):
    """Transcribe one voice note. Returns the cached text unless force=True."""
    row = _query("SELECT media_type FROM messages WHERE id=? AND chat_jid=?", (message_id, chat_jid))
    if not row:
        return {"success": False, "message": "message not found"}
    if row[0][0] != "audio":
        return {"success": False, "message": f"not a voice message (media_type={row[0][0] or 'text'})"}
    result = transcribe_messages([(message_id, chat_jid)], language, force)
    text, model = _query("SELECT transcription, transcription_model FROM messages WHERE id=? AND chat_jid=?",
                         (message_id, chat_jid))[0]
    if _missing(text, model):
        problem = [] if result["unavailable"] else ["not transcribed"]
        return {"success": False, "message": "; ".join(problem + result["notes"])}
    return {"success": True, "transcription": text, "model": model,
            "cached": result["transcribed"] == 0, "notes": result["notes"]}


def transcribe_chat(chat_jid, limit=50, language=None):
    """Transcribe the voice notes in a chat that still need it, newest first.

    Covers the person's other chat id, and skips copies the read tools hide."""
    whatsapp.refuse_negative(limit=limit)
    redo = "OR COALESCE(transcription_model, '') NOT LIKE '%gigaam%'" if asr.gigaam_blocker() is None else ""
    jids = whatsapp.person_jids(chat_jid)
    copies, copy_params = whatsapp.not_a_copy(jids)
    keys = [(row[0], row[1]) for row in _query(
        f"SELECT id, chat_jid FROM messages WHERE chat_jid IN ({','.join('?' * len(jids))}) AND media_type='audio' "
        f"AND (COALESCE(transcription, '') = '' AND COALESCE(transcription_model, ?) = ? {redo}) AND {copies} "
        "ORDER BY transcription IS NOT NULL, transcription_model IS NOT NULL, CAST(strftime('%s', timestamp) AS INTEGER) DESC LIMIT ?",
        (*jids, NO_TEXT_YET, NO_TEXT_YET, *copy_params, min(limit, whatsapp.MAX_ROWS)),
    )]
    answer = {"success": True, "pending_found": len(keys), **transcribe_messages(keys, language)}
    if not _query(f"SELECT 1 FROM messages WHERE chat_jid IN ({','.join('?' * len(jids))}) LIMIT 1", jids):
        answer["notes"] = [*answer["notes"], whatsapp.nothing("No messages of this chat.", chat_jid)]
    elif note := whatsapp.missing_note(chat_jid):  # it may be a voice note
        answer["notes"] = [*answer["notes"], note]
    return answer
