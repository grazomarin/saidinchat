import os
import sqlite3
import subprocess
import unittest
from datetime import date, datetime, time, timedelta, timezone
from unittest import mock

import requests

import read_chat
import transcribe
from tests.store import Store

PHONE = "15550001@s.whatsapp.net"
LID = "99990001@lid"
DAY = date(2026, 7, 1)


def at(hours):
    """A stored timestamp `hours` after local midnight of DAY, written in UTC like a foreign offset."""
    local = datetime.combine(DAY, time.min).astimezone() + timedelta(hours=hours)
    return local.astimezone(timezone.utc).isoformat(sep=" ")


class ReadChatTest(unittest.TestCase):
    def setUp(self):
        self.store = Store(self)
        self.store.chat(PHONE, "Test Contact")
        self.transcribed = []

        def fake_transcribe(keys, language=None, force=False):
            self.transcribed.append(list(keys))
            for message_id, _ in keys:
                self.store.con.execute("UPDATE messages SET transcription='salam' WHERE id=?", (message_id,))
            self.store.con.commit()
            return {"transcribed": len(keys), "unavailable": 0, "models": ["gigaam"], "notes": []}

        transcribe._query("SELECT 1")  # adds the transcript columns
        for target, name, value in (
            (transcribe, "transcribe_messages", fake_transcribe),
            (read_chat, "bridge_status", lambda: "Bridge: connected."),
        ):
            patcher = mock.patch.object(target, name, value)
            patcher.start()
            self.addCleanup(patcher.stop)

    def test_prints_the_day_oldest_first_with_transcripts_inline(self):
        self.store.message("m2", PHONE, at(10), media_type="audio", audio=True)
        self.store.message("m1", PHONE, at(9), "first", from_me=True)
        self.store.message("m3", PHONE, at(11), "last")
        lines = read_chat.read_chat("Test Contact", day="2026-07-01").splitlines()
        self.assertEqual(lines[0], "Bridge: connected.")
        self.assertIn("3 messages", lines[1])
        self.assertIn("1 transcribed now (gigaam)", lines[1])
        self.assertTrue(lines[2].endswith("From: Me: first"))
        self.assertIn('"salam"', lines[3])
        self.assertTrue(lines[4].endswith("last"))
        self.assertEqual(self.transcribed, [[("m2", PHONE)]])

    def test_a_day_runs_from_local_midnight_to_local_midnight(self):
        self.store.message("before", PHONE, at(-0.5), "previous day")
        self.store.message("early", PHONE, at(0.5), "just after midnight")
        self.store.message("late", PHONE, at(23.5), "just before midnight")
        self.store.message("after", PHONE, at(24.5), "next day")
        out = read_chat.read_chat("Test Contact", day="2026-07-01")
        self.assertIn("just after midnight", out)
        self.assertIn("just before midnight", out)
        self.assertNotIn("previous day", out)
        self.assertNotIn("next day", out)

    def test_a_contact_stored_under_two_ids_reads_as_one_chat(self):
        session = sqlite3.connect(os.path.join(self.store.dir, "whatsapp.db"))
        session.execute("CREATE TABLE whatsmeow_lid_map (lid TEXT PRIMARY KEY, pn TEXT UNIQUE NOT NULL)")
        session.execute("INSERT INTO whatsmeow_lid_map VALUES ('99990001', '15550001')")
        session.commit()
        session.close()
        self.store.message("m1", PHONE, at(9), "under the phone number")
        self.store.message("m2", LID, at(10), "under the other id")
        out = read_chat.read_chat("Test Contact", day="2026-07-01")
        self.assertIn("under the phone number", out)
        self.assertIn("under the other id", out)

    def test_a_message_under_both_ids_is_read_once(self):
        self.store.session(lids=[("99990001", "15550001")])
        self.store.message("dup", PHONE, at(9), "stored twice")
        self.store.message("dup", LID, at(9), "stored twice")
        out = read_chat.read_chat("Test Contact", day="2026-07-01")
        self.assertEqual(out.count("stored twice"), 1)
        self.assertIn("1 messages", out)

    def test_a_voice_note_under_both_ids_is_transcribed_from_the_lid_copy(self):
        self.store.session(lids=[("99990001", "15550001")])
        self.store.message("dupvoice", PHONE, at(9), media_type="audio", audio=True)
        self.store.message("dupvoice", LID, at(9), media_type="audio", audio=True)
        read_chat.read_chat("Test Contact", day="2026-07-01")
        self.assertEqual(self.transcribed, [[("dupvoice", LID)]])

    def test_several_matching_chats_are_listed_instead_of_guessed(self):
        self.store.chat("120363000000000001@g.us", "Test Contact and friends")
        self.store.chat("15550002@s.whatsapp.net", "Another Test Contact")
        with self.assertRaises(LookupError) as raised:
            read_chat.resolve_chat("contact")
        self.assertIn("120363000000000001@g.us", str(raised.exception))
        self.assertEqual(read_chat.resolve_chat("test contact")[0], "Test Contact")

    def test_bad_input_is_a_lookup_error(self):
        for kwargs in ({"day": "last friday"}, {"since": "noon"}):
            with self.assertRaises(LookupError):
                read_chat.read_chat("Test Contact", **kwargs)
        self.store.chat("15550009@s.whatsapp.net", None)
        with self.assertRaises(LookupError):
            read_chat.resolve_chat("")

    def test_can_skip_transcription(self):
        self.store.message("m1", PHONE, at(10), media_type="audio", audio=True)
        out = read_chat.read_chat("Test Contact", day="2026-07-01", transcribe_voice=False)
        self.assertEqual(self.transcribed, [])
        self.assertIn("(voice note, no transcript)", out)


class BridgeStatusTest(unittest.TestCase):
    def setUp(self):
        self.store = Store(self)
        self.store.chat(PHONE, "Test Contact")
        self.store.message("m1", PHONE, "2026-07-01 09:00:00+00:00", "hi")

    def status(self, api, systemctl=""):
        ran = subprocess.CompletedProcess([], 0, stdout=systemctl)
        with mock.patch.object(requests, "get", api), mock.patch.object(subprocess, "run", return_value=ran):
            return read_chat.bridge_status()

    def test_connected(self):
        reply = mock.Mock(json=lambda: {"connected": True, "logged_in": True})
        line = self.status(lambda *a, **k: reply)
        self.assertTrue(line.startswith("Bridge: connected."))
        self.assertIn("Last message stored 2026-07-01", line)

    def test_running_but_cut_off_from_whatsapp(self):
        reply = mock.Mock(json=lambda: {"connected": False, "logged_in": True})
        self.assertIn("NOT connected", self.status(lambda *a, **k: reply))

    def test_down_explains_the_exit_code(self):
        def refused(*a, **k):
            raise requests.ConnectionError()
        line = self.status(refused, "ActiveState=failed\nExecMainStatus=4\n")
        self.assertIn("DOWN", line)
        self.assertIn("update.sh", line)
        self.assertIn("Last message stored 2026-07-01", line)
        self.assertIn("scan the QR code", self.status(refused, "ActiveState=failed\nExecMainStatus=3\n"))
        self.assertIn("systemctl --user start", self.status(refused, "ActiveState=inactive\nExecMainStatus=0\n"))

    def test_down_with_no_service_says_how_to_start_the_bridge_by_hand(self):
        def refused(*a, **k):
            raise requests.ConnectionError()
        line = self.status(refused, "LoadState=not-found\nActiveState=inactive\nExecMainStatus=0\n")
        self.assertIn("DOWN", line)
        self.assertIn("whatsapp-bridge folder", line)
        self.assertNotIn("systemctl", line)

    def test_down_without_systemd_still_answers(self):
        def refused(*a, **k):
            raise requests.ConnectionError()
        with mock.patch.object(requests, "get", refused), \
                mock.patch.object(subprocess, "run", side_effect=FileNotFoundError()):
            line = read_chat.bridge_status()
        self.assertIn("DOWN", line)
        self.assertNotIn("systemctl", line)


if __name__ == "__main__":
    unittest.main()
