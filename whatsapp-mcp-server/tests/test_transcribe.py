import unittest
from unittest import mock

import asr
import transcribe
import whatsapp
from tests.store import Store

CHAT = "15550001@s.whatsapp.net"


class TranscribeMessagesTest(unittest.TestCase):
    def setUp(self):
        self.store = Store(self)
        self.store.chat(CHAT, "Test Contact")
        self.calls = []
        self.gigaam_can_run = True

        def fake_transcribe(paths, on_result, language=None, upgrade=()):
            self.calls.append((list(paths), list(upgrade)))
            for path in list(paths) + list(upgrade):
                on_result(path, "salam", "gigaam")
            return []

        for target, name, value in (
            (asr, "transcribe", fake_transcribe),
            (asr, "gigaam_blocker", lambda: None if self.gigaam_can_run else "low memory"),
            (whatsapp, "download_media", lambda message_id, chat_jid: None),
        ):
            patcher = mock.patch.object(target, name, value)
            patcher.start()
            self.addCleanup(patcher.stop)

    def set_transcript(self, id, text, model):
        transcribe.transcribe_messages([])  # adds the columns
        self.store.con.execute("UPDATE messages SET transcription=?, transcription_model=? WHERE id=?", (text, model, id))
        self.store.con.commit()

    def test_stored_audio_is_transcribed_without_asking_the_bridge(self):
        path = self.store.message("n1", CHAT, media_type="audio", audio=True)
        result = transcribe.transcribe_messages([("n1", CHAT)])
        self.assertEqual(self.calls, [([path], [])])
        self.assertEqual(self.store.transcript("n1"), ("salam", "gigaam"))
        self.assertEqual((result["transcribed"], result["unavailable"]), (1, 0))

    def test_note_without_audio_is_reported_unavailable(self):
        self.store.message("n1", CHAT, media_type="audio")
        result = transcribe.transcribe_messages([("n1", CHAT)])
        self.assertEqual(self.calls, [])
        self.assertEqual((result["transcribed"], result["unavailable"]), (0, 1))

    def test_gigaam_transcript_is_final(self):
        self.store.message("n1", CHAT, media_type="audio", audio=True)
        self.set_transcript("n1", "done", "gigaam")
        transcribe.transcribe_messages([("n1", CHAT)])
        self.assertEqual(self.calls, [])

    def test_other_transcripts_are_redone_only_by_gigaam(self):
        whisper = self.store.message("n1", CHAT, media_type="audio", audio=True)
        legacy = self.store.message("n2", CHAT, media_type="audio", audio=True)
        self.set_transcript("n1", "old", "whisper")
        self.set_transcript("n2", "old", None)
        transcribe.transcribe_messages([("n1", CHAT), ("n2", CHAT)])
        self.assertEqual(self.calls, [([], [whisper, legacy])])
        self.assertEqual(self.store.transcript("n1"), ("salam", "gigaam"))

    def test_other_transcripts_are_kept_while_gigaam_cannot_run(self):
        self.store.message("n1", CHAT, media_type="audio", audio=True)
        self.set_transcript("n1", "old", "whisper")
        self.gigaam_can_run = False
        transcribe.transcribe_messages([("n1", CHAT)])
        self.assertEqual(self.calls, [])
        self.assertEqual(self.store.transcript("n1"), ("old", "whisper"))

    def test_chat_tool_limit_skips_notes_it_would_not_redo(self):
        self.store.message("n1", CHAT, media_type="audio", audio=True)
        self.store.message("n2", CHAT, media_type="audio", audio=True)
        self.set_transcript("n1", "old", "whisper")
        self.gigaam_can_run = False
        self.assertEqual(transcribe.transcribe_chat(CHAT, limit=1)["transcribed"], 1)
        self.assertEqual(self.store.transcript("n2"), ("salam", "gigaam"))
        self.gigaam_can_run = True
        self.set_transcript("n2", "legacy", None)
        self.assertEqual(transcribe.transcribe_chat(CHAT)["transcribed"], 2)

    def test_chat_tool_takes_the_newest_notes_by_instant(self):
        # 23:30 at UTC-7 is later than 05:00 at UTC+4 on the next day's date.
        self.store.message("west", CHAT, "2026-07-01 23:30:00-07:00", media_type="audio", audio=True)
        self.store.message("east", CHAT, "2026-07-02 05:00:00+04:00", media_type="audio", audio=True)
        transcribe.transcribe_chat(CHAT, limit=1)
        self.assertEqual(self.store.transcript("west"), ("salam", "gigaam"))

    def test_chat_tool_covers_the_persons_other_id_and_skips_copies(self):
        lid = "99990001@lid"
        self.store.session(lids=[("99990001", "15550001")])
        self.store.message("copy", CHAT, media_type="audio", audio=True)
        self.store.message("copy", lid, media_type="audio", audio=True)
        self.store.message("newer", lid, "2026-07-02 09:00:00+00:00", media_type="audio", audio=True)
        transcribe.transcribe_chat(CHAT)
        self.assertEqual(self.store.transcript("newer"), ("salam", "gigaam"))
        transcribed = self.store.con.execute(
            "SELECT chat_jid FROM messages WHERE id='copy' AND transcription IS NOT NULL").fetchall()
        self.assertEqual(transcribed, [(lid,)])

    def test_single_message_tool_result(self):
        self.store.message("n1", CHAT, media_type="audio", audio=True)
        self.store.message("t1", CHAT, content="hi")
        self.assertEqual(transcribe.transcribe_message("n1", CHAT)["transcription"], "salam")
        self.assertTrue(transcribe.transcribe_message("n1", CHAT)["cached"])
        self.assertFalse(transcribe.transcribe_message("t1", CHAT)["success"])
        self.assertFalse(transcribe.transcribe_message("missing", CHAT)["success"])

    def test_chat_tool_covers_every_pending_note(self):
        self.store.message("n1", CHAT, media_type="audio", audio=True)
        self.store.message("n2", CHAT, media_type="audio")
        result = transcribe.transcribe_chat(CHAT)
        self.assertEqual((result["transcribed"], result["unavailable"], result["pending_found"]), (1, 1, 2))


if __name__ == "__main__":
    unittest.main()
