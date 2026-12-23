import os
import sqlite3
import threading
import time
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
        self.no_audio = "the media link has expired"

        def fake_transcribe(paths, on_result, language=None, upgrade=(), wanted=None, on_gigaam_failure=None, not_gigaam=()):
            self.calls.append((list(paths), list(upgrade)))
            for path in list(paths) + list(upgrade):
                on_result(path, "salam", "gigaam")
            return []

        for target, name, value in (
            (asr, "transcribe", fake_transcribe),
            (asr, "gigaam_blocker", lambda: None if self.gigaam_can_run else "low memory"),
            (whatsapp, "download_media", lambda message_id, chat_jid: (None, self.no_audio)),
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

    def test_says_why_there_is_no_audio(self):
        self.store.message("n1", CHAT, media_type="audio")
        self.store.message("n2", CHAT, media_type="audio")
        for reason in ("the bridge is not running", "the media link has expired"):
            self.no_audio = reason
            said = transcribe.transcribe_message("n1", CHAT)
            self.assertFalse(said["success"])
            self.assertEqual(said["message"], f"no audio for 1 voice note(s): {reason}")
            self.assertEqual(transcribe.transcribe_chat(CHAT)["notes"], [f"no audio for 2 voice note(s): {reason}"])

    def test_many_reasons_do_not_bury_the_chat(self):
        reasons = iter(f"odd reason {n}" for n in range(60))
        for n in range(60):
            self.store.message(f"n{n}", CHAT, media_type="audio")
        with mock.patch.object(whatsapp, "download_media", lambda *note: (None, next(reasons))):
            result = transcribe.transcribe_chat(CHAT, limit=60)
        self.assertEqual(result["unavailable"], 60)
        self.assertEqual(len(result["notes"]), 6)
        self.assertEqual(result["notes"][-1], "no audio for 55 voice note(s), for other reasons")

    def test_says_when_the_audio_is_somewhere_this_server_cannot_read(self):
        self.store.message("n1", CHAT, media_type="audio")
        with mock.patch.object(whatsapp, "download_media", lambda *note: ("/not/here/n1.ogg", "")):
            self.assertIn("/not/here/n1.ogg", transcribe.transcribe_message("n1", CHAT)["message"])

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


class SeveralChatsTest(unittest.TestCase):
    """Calls from different chats, or a call repeated after a timeout, run at the same time."""

    def setUp(self):
        self.store = Store(self)
        self.store.chat(CHAT, "Test Contact")
        self.runs = []

        def slow_gigaam(paths, language, on_text):
            for path in paths:
                self.runs.append(os.path.basename(path))
                time.sleep(.05)
                on_text(path, "salam")

        for name, value in (("_gigaam", slow_gigaam), ("gigaam_blocker", lambda: None), ("BACKEND", "auto"),
                            ("LOCK_PATH", os.path.join(self.store.dir, "lock"))):
            patcher = mock.patch.object(asr, name, value)
            patcher.start()
            self.addCleanup(patcher.stop)

    def test_a_note_gigaam_failed_on_keeps_whispers_text(self):
        """Without a mark, every read of the chat would start GigaAM again for this one note."""
        def gigaam(paths, language, on_text):
            for path in paths:
                self.runs.append(os.path.basename(path))
                on_text(path, *((None, "odd audio") if "bad" in path else ("salam",)))

        def whisper(paths, language, on_text):
            for path in paths:
                on_text(path, "hello")

        transcribe.transcribe_messages([])  # adds the columns
        for name in ("bad-new", "bad-whisper", "bad-legacy", "good"):
            self.store.message(name, CHAT, media_type="audio", audio=True)
        self.store.con.execute("UPDATE messages SET transcription='old', transcription_model='whisper' WHERE id='bad-whisper'")
        self.store.con.execute("UPDATE messages SET transcription='old' WHERE id='bad-legacy'")
        self.store.con.commit()
        with mock.patch.object(asr, "_gigaam", gigaam), mock.patch.object(asr, "_whisper", whisper):
            first = transcribe.transcribe_chat(CHAT)
            self.assertEqual(first["notes"], ["GigaAM could not do 3 voice note(s): odd audio"])
            self.assertEqual((first["transcribed"], first["models"]), (2, ["gigaam", "whisper"]))
            self.assertEqual(len(self.runs), 4)
            self.assertEqual(self.store.transcript("bad-new"), ("hello", "whisper after gigaam failed"))
            self.assertEqual(self.store.transcript("bad-whisper"), ("old", "whisper after gigaam failed"))
            self.assertEqual(self.store.transcript("bad-legacy"), ("old", "unknown after gigaam failed"))
            self.assertEqual(transcribe.transcribe_chat(CHAT)["pending_found"], 0)
            keys = [(name, CHAT) for name in ("bad-new", "bad-whisper", "bad-legacy", "good")]
            self.assertEqual(transcribe.transcribe_messages(keys)["notes"], [])
            self.assertEqual(len(self.runs), 4)
            transcribe.transcribe_message("bad-new", CHAT, force=True)  # the user can still ask
            self.assertEqual(self.runs[4:], ["bad-new.ogg"])

    def test_a_note_nobody_could_do_starts_only_whisper_again(self):
        """A damaged file would otherwise load both models at every read of the chat."""
        def step(name):
            def run(paths, language, on_text):
                self.runs += [(name, os.path.basename(path)) for path in paths]
                for path in paths:
                    on_text(path, None, "odd audio")
            return run

        self.store.message("bad", CHAT, media_type="audio", audio=True)
        with mock.patch.object(asr, "_gigaam", step("gigaam")), mock.patch.object(asr, "_whisper", step("whisper")):
            for read in (lambda: transcribe.transcribe_messages([("bad", CHAT)]), lambda: transcribe.transcribe_chat(CHAT),
                         lambda: transcribe.transcribe_message("bad", CHAT)):
                read()
            self.assertEqual(self.runs, [("gigaam", "bad.ogg")] + [("whisper", "bad.ogg")] * 3)
            self.assertEqual(self.store.transcript("bad"), (None, "none after gigaam failed"))
            self.assertFalse(transcribe.transcribe_message("bad", CHAT)["success"])
            self.store.message("older", CHAT, "2026-06-01 09:00:00+00:00", media_type="audio", audio=True)
            self.runs.clear()
            transcribe.transcribe_chat(CHAT, limit=1)  # those nobody has tried come first
            self.assertEqual({name for _, name in self.runs}, {"older.ogg"})
        with mock.patch.object(asr, "_whisper", lambda paths, language, on_text: [on_text(path, "hello") for path in paths] and None):
            transcribe.transcribe_messages([("bad", CHAT)])
        self.assertEqual(self.store.transcript("bad"), ("hello", "whisper after gigaam failed"))

    def test_a_note_nobody_could_do_can_be_asked_for_again(self):
        fail = lambda paths, language, on_text: [on_text(path, None, "odd audio") for path in paths] and None
        self.store.message("n1", CHAT, media_type="audio", audio=True)
        with mock.patch.object(asr, "_gigaam", fail), mock.patch.object(asr, "_whisper", fail):
            said = transcribe.transcribe_message("n1", CHAT)
        self.assertFalse(said["success"])
        self.assertIn("not transcribed; GigaAM could not do 1 voice note(s): odd audio; Whisper could not do", said["message"])
        self.assertEqual(transcribe.transcribe_message("n1", CHAT, force=True)["transcription"], "salam")

    def ask_together(self, *calls):
        results = [None] * len(calls)

        def ask(i, call):
            results[i] = call()

        threads = [threading.Thread(target=ask, args=item) for item in enumerate(calls)]
        for thread in threads:
            thread.start()
        for thread in threads:
            thread.join()
        return results

    def test_each_note_is_transcribed_once(self):
        transcribe.transcribe_messages([])  # adds the columns
        for i in range(4):
            self.store.message(f"n{i}", CHAT, media_type="audio", audio=True)
        self.store.con.execute("UPDATE messages SET transcription='old', transcription_model='whisper' WHERE id='n3'")
        self.store.con.commit()
        results = self.ask_together(*[lambda: transcribe.transcribe_chat(CHAT)] * 3)
        self.assertEqual(sorted(self.runs), ["n0.ogg", "n1.ogg", "n2.ogg", "n3.ogg"])
        self.assertEqual(sum(result["transcribed"] for result in results), 4)
        for result in results:  # a call that found its notes done says so
            others = result["pending_found"] - result["transcribed"]
            self.assertEqual(result["notes"], [f"{others} voice note(s) were transcribed by another call meanwhile"] if others else [])

    def test_a_note_whisper_has_just_done_is_not_done_again(self):
        def slow_whisper(paths, language, on_text):
            self.runs.extend(paths)
            time.sleep(.2)
            for path in paths:
                on_text(path, "salam")

        transcribe.transcribe_messages([])  # adds the columns
        self.store.message("n1", CHAT, media_type="audio", audio=True)
        with mock.patch.object(asr, "gigaam_blocker", lambda: "low memory"), mock.patch.object(asr, "_whisper", slow_whisper):
            self.ask_together(*[lambda: transcribe.transcribe_chat(CHAT)] * 2)
        self.assertEqual(len(self.runs), 1)
        self.assertEqual(self.store.transcript("n1"), ("salam", "whisper"))

    def test_a_forced_one_is_done_again(self):
        self.store.message("n1", CHAT, media_type="audio", audio=True)
        transcribe.transcribe_message("n1", CHAT)
        self.assertTrue(transcribe.transcribe_message("n1", CHAT, force=True)["success"])
        self.assertEqual(self.runs, ["n1.ogg", "n1.ogg"])

    def test_the_columns_can_be_added_by_two_at_once(self):
        class LateReader(sqlite3.Connection):
            def execute(self, sql, *args):
                return [(0, "id")] if sql.startswith("PRAGMA table_info") else super().execute(sql, *args)

        transcribe._connect().close()
        connect = sqlite3.connect
        with mock.patch.object(sqlite3, "connect", lambda *args, **kwargs: connect(*args, factory=LateReader, **kwargs)):
            transcribe._connect().close()


if __name__ == "__main__":
    unittest.main()
