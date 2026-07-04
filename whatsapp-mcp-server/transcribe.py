"""Lazy, on-demand transcription of WhatsApp voice notes via faster-whisper.

Nothing here runs automatically — only when a transcribe_* tool is called — so
the model (and its RAM/CPU) is untouched until you actually ask to read voice.
Results are cached in a `transcription` column so each note transcribes once.
"""
import os
import sqlite3
import sys

from whatsapp import MESSAGES_DB_PATH, download_media

# Chats here are Azerbaijani-dominant. Whisper's auto-detect misfires on short
# clips (a 1-second note gets mislabeled e.g. Portuguese -> gibberish), so force
# a language by default. Override per-call, or globally via the env vars.
DEFAULT_LANG = os.environ.get("WHATSAPP_TRANSCRIBE_LANG", "az") or None
MODEL_NAME = os.environ.get("WHATSAPP_WHISPER_MODEL", "large-v3-turbo")

_model = None


def _log(*a):
    print(*a, file=sys.stderr, flush=True)


def _get_model():
    # ponytail: lazy singleton — the ~1.6GB model loads on first transcription, not import.
    global _model
    if _model is None:
        from faster_whisper import WhisperModel
        _log(f"[transcribe] loading {MODEL_NAME} (cpu/int8)…")
        _model = WhisperModel(MODEL_NAME, device="cpu", compute_type="int8")
    return _model


def _ensure_column():
    con = sqlite3.connect(MESSAGES_DB_PATH)
    try:
        cols = [r[1] for r in con.execute("PRAGMA table_info(messages)")]
        if "transcription" not in cols:
            con.execute("ALTER TABLE messages ADD COLUMN transcription TEXT")
            con.commit()
    finally:
        con.close()


def transcribe_file(path, language=DEFAULT_LANG):
    """Transcribe an audio file to text. Returns (text, detected_language)."""
    model = _get_model()
    segments, info = model.transcribe(path, beam_size=5, vad_filter=True, language=language)
    text = " ".join(s.text.strip() for s in segments).strip()
    return text, info.language


def transcribe_message(message_id, chat_jid, language=DEFAULT_LANG, force=False):
    """Transcribe one voice note and cache it. Idempotent: returns the cached
    text on repeat calls unless force=True. Downloads the audio if needed."""
    _ensure_column()
    con = sqlite3.connect(MESSAGES_DB_PATH)
    try:
        row = con.execute(
            "SELECT media_type, transcription FROM messages WHERE id=? AND chat_jid=?",
            (message_id, chat_jid),
        ).fetchone()
    finally:
        con.close()
    if not row:
        return {"success": False, "message": "message not found"}
    media_type, existing = row
    if media_type != "audio":
        return {"success": False, "message": f"not a voice message (media_type={media_type or 'text'})"}
    if existing and not force:
        return {"success": True, "transcription": existing, "cached": True}

    path = download_media(message_id, chat_jid)
    if not path or not os.path.isfile(path):
        return {"success": False,
                "message": "audio unavailable — the media link has expired; run media-retry to recover it"}

    text, lang = transcribe_file(path, language=language)
    con = sqlite3.connect(MESSAGES_DB_PATH)
    try:
        con.execute("UPDATE messages SET transcription=? WHERE id=? AND chat_jid=?",
                    (text, message_id, chat_jid))
        con.commit()
    finally:
        con.close()
    return {"success": True, "transcription": text, "language": lang, "cached": False}


def transcribe_chat(chat_jid, limit=50, language=DEFAULT_LANG):
    """Transcribe every not-yet-transcribed voice note in a chat (newest first).
    This is the on-demand entry point when opening a chat that has voice."""
    _ensure_column()
    con = sqlite3.connect(MESSAGES_DB_PATH)
    try:
        rows = con.execute(
            "SELECT id FROM messages WHERE chat_jid=? AND media_type='audio' "
            "AND (transcription IS NULL OR transcription='') "
            "ORDER BY timestamp DESC LIMIT ?",
            (chat_jid, limit),
        ).fetchall()
    finally:
        con.close()
    done = unavailable = 0
    for (mid,) in rows:
        r = transcribe_message(mid, chat_jid, language=language)
        if r.get("success"):
            done += 1
        else:
            unavailable += 1
    return {"success": True, "transcribed": done, "unavailable": unavailable, "pending_found": len(rows)}
