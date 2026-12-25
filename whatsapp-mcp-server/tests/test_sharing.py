"""The agent sees only the chats that the user shares."""
import json
import os
import sqlite3
import unittest
from datetime import datetime
from unittest import mock

import requests

import main
import read_chat
import transcribe
import whatsapp
from tests.store import Store

NORA, MUM = "100000000000002@lid", "100000000000003@lid"
PN, TEAM = "15550103@s.whatsapp.net", "120363000000000001@g.us"


class Sharing(unittest.TestCase):
    def setUp(self):
        self.store = Store(self)
        nobody = mock.patch.object(whatsapp, "WHATSAPP_API_BASE_URL", "http://127.0.0.1:1/api")  # not a bridge that runs here
        nobody.start()
        self.addCleanup(nobody.stop)
        for jid, name in ((NORA, "Nora (client)"), (MUM, "Mum")):
            self.store.chat(jid, name)
            self.store.message(f"M{jid[14]}", jid, "2026-12-20 10:00:00+00:00", f"words of {name}")
        self.store.session([(MUM.split("@")[0], "15550102"), (NORA.split("@")[0], "15550103")],
                           [("15550102@s.whatsapp.net", "Mum", ""), ("15550103@s.whatsapp.net", "Nora (client)", ""),
                            ("15550104@s.whatsapp.net", "Dentist", "")])

    def share(self, mode, *jids):
        with sqlite3.connect(whatsapp.MESSAGES_DB_PATH) as con:
            con.execute("CREATE TABLE IF NOT EXISTS sharing (id INTEGER PRIMARY KEY CHECK (id = 1), mode TEXT NOT NULL)")
            if "shared" not in {row[1] for row in con.execute("PRAGMA table_info(chats)")}:
                con.execute("ALTER TABLE chats ADD COLUMN shared INTEGER")
            con.execute("INSERT OR REPLACE INTO sharing VALUES (1, ?)", (mode,))
            con.execute(f"UPDATE chats SET shared = jid IN ({','.join('?' * len(jids))})", jids)
        con.close()

    def everything(self):
        """What the reading tools say, as one text."""
        answers = [main.list_chats(), main.list_messages(), main.search_contacts("n"), main.search_contacts("m"), main.search_contacts("1555"),
                   main.get_chat(MUM), main.get_contact_chats("15550102"), main.get_last_interaction("15550102"),
                   main.get_direct_chat_by_contact("15550102")]
        for chat in ("Mum", MUM):
            try:
                answers.append(read_chat.read_chat(chat, day="2026-12-20"))
            except LookupError as error:
                answers.append(str(error).replace(repr(chat), ""))  # which says what was asked for
        return "\n".join(map(str, answers))

    def test_stores_of_earlier_bridges_show_everything(self):
        self.assertIn("words of Mum", self.everything())
        self.assertIn("Dentist", str(main.search_contacts("dent")))

    def test_only_shared_chats_are_seen(self):
        self.share("chosen", NORA)
        said = self.everything()
        self.assertIn("words of Nora", said)
        for hidden in ("Mum", "15550102", MUM, "Dentist"):
            self.assertNotIn(hidden, said)
        self.assertIn("chats", said)
        with self.assertRaisesRegex(LookupError, "whatsapp-bridge chats"):
            read_chat.read_chat("Mum")

    def test_a_newest_message_that_is_missing_is_not_passed_over_in_silence(self):
        """The phone keeps it back when a chat is added. An older one must not pass for the newest."""
        self.share("chosen", NORA)
        self.store.con.execute("CREATE TABLE passed_over (chat_jid TEXT, id TEXT, sender TEXT, from_me BOOLEAN, at INTEGER, deleted BOOLEAN DEFAULT 0)")
        for chat in (NORA, MUM):
            self.store.con.execute("INSERT INTO passed_over (chat_jid, id, at) VALUES (?, 'M2', ?)", (chat, int(datetime.fromisoformat("2026-12-24T10:41:00+00:00").timestamp())))
        self.store.con.commit()
        ask = {"list_messages": lambda: main.list_messages(chat_jid=NORA), "of a person": lambda: main.list_messages(sender_phone_number="15550103"),
               "searched": lambda: main.list_messages(chat_jid=NORA, query="nowhere"),
               "list_chats": main.list_chats, "chat": lambda: main.get_chat(NORA), "contact": lambda: main.get_contact_chats("15550103"),
               "direct": lambda: main.get_direct_chat_by_contact("15550103"), "last": lambda: main.get_last_interaction("15550103"),
               "voice notes": lambda: main.transcribe_chat(NORA),
               "read_chat": lambda: read_chat.read_chat("Nora", day="2026-12-24"),
               "read_chat since": lambda: read_chat.read_chat("Nora", since="2026-12-20")}
        without = {"before": lambda: main.list_messages(chat_jid=NORA, before="2026-12-21T00:00:00+00:00"),
                   "read_chat of an earlier day": lambda: read_chat.read_chat("Nora", day="2026-12-20"),
                   "chats only": lambda: main.list_chats(include_last_message=False)}
        note = "not here yet. The phone has to be online"
        for name, tool in {**ask, **without}.items():
            with self.subTest(name):
                self.assertNotIn(note, str(tool()))
        for known, tools, says in (("GONE", ask, self.assertIn), ("GONE", without, self.assertNotIn), ("M2", ask, self.assertNotIn)):
            self.store.con.execute("UPDATE passed_over SET id = ?", (known,))
            self.store.con.commit()
            for name, tool in tools.items():
                with self.subTest(name, known=known):
                    says(note, str(tool()))
        self.store.con.execute("UPDATE passed_over SET id = 'GONE'")
        self.store.con.execute("INSERT INTO passed_over (chat_jid, id, at) SELECT chat_jid, 'EARLIER', at - 6 * 86400 FROM passed_over")
        self.store.con.commit()
        said = str(main.list_messages(chat_jid=NORA))
        self.assertIn("1 message of this chat, from 2026-12-18", said)
        self.assertIn(note, said)
        self.assertNotIn("2026-12-18", str(main.list_chats()))
        for name in ("list_chats", "chat", "contact", "direct"):
            with self.subTest(name, older="in its place"):
                self.assertNotIn("words of Nora", str(ask[name]()))
        self.store.con.execute("DELETE FROM messages")  # all of them are still on their way
        self.store.con.commit()
        self.assertIn("have to come from the phone first", read_chat.read_chat("Nora"))
        for name, tool in ask.items():
            with self.subTest(name, saved=0):
                self.assertNotIn(note, str(tool()))
        self.store.message("NEXT", NORA, "2026-12-25 10:00:00+00:00", "x")
        for deleted, says in ((0, self.assertIn), (1, self.assertNotIn)):  # by its sender
            self.store.con.execute("UPDATE passed_over SET deleted = ?", (deleted,))
            self.store.con.commit()
            says("2 messages of this chat, from 2026-12-18", read_chat.read_chat("Nora", since="2026-12-01"))
            self.assertEqual("x", main.get_chat(NORA).last_message)

    def note(self, chat, id, at, sender=""):
        self.store.con.execute("CREATE TABLE IF NOT EXISTS passed_over (chat_jid TEXT NOT NULL, id TEXT NOT NULL, sender TEXT NOT NULL, from_me BOOLEAN NOT NULL, at INTEGER NOT NULL, deleted BOOLEAN NOT NULL DEFAULT 0, PRIMARY KEY (chat_jid, id))")
        self.store.con.execute("INSERT INTO passed_over VALUES (?, ?, ?, 0, ?, 0)", (chat, id, sender, int(datetime.fromisoformat(at + "+00:00").timestamp())))
        self.store.con.commit()

    def test_share_everything_and_nothing_has_come(self):
        """After a choice the user shares everything. 50 messages of Mum are known and on their way."""
        for i in range(50):
            self.note(MUM, f"X{i}", f"2026-12-24T10:{i:02}:00")
        self.store.con.execute("DELETE FROM messages WHERE chat_jid = ?", (MUM,))
        self.store.con.commit()
        self.share("all", NORA, MUM)
        for name, said in {"list_messages": main.list_messages(chat_jid=MUM), "last": main.get_last_interaction("15550102"),
                           "read_chat": read_chat.read_chat("Mum", since="2026-12-01"), "get_chat": main.get_chat(MUM), "chats": main.list_chats()}.items():
            with self.subTest(name):
                self.assertRegex(str(said), "come from the phone|not here yet")

    def test_no_chat_given(self):
        self.share("chosen", NORA)
        self.note(NORA, "GONE", "2026-12-24T10:41:00")
        said = main.list_messages()
        self.assertIn("not here yet", said)

    def test_person_in_a_group(self):
        """Nora's last message is in the team group, and missing. Her chat has an older one."""
        self.store.chat(TEAM, "Team")
        self.store.message("T1", TEAM, "2026-12-01 10:00:00+00:00", "old", sender="100000000000002")
        self.share("chosen", NORA, TEAM)
        self.note(TEAM, "GONE", "2026-12-24T10:41:00", NORA)
        for name, said in {"last": main.get_last_interaction("15550103"), "messages": main.list_messages(sender_phone_number="15550103")}.items():
            with self.subTest(name):
                self.assertIn("not here yet", said)

    def test_two_ids_nothing_saved_under_one(self):
        self.store.chat(PN, "Nora")
        self.share("chosen", NORA, PN)
        self.note(PN, "GONE", "2026-12-24T10:41:00")  # newer than what is under the LID
        for name, said in {"messages": main.list_messages(chat_jid=NORA), "chat": main.get_chat(NORA), "last": main.get_last_interaction("15550103")}.items():
            with self.subTest(name):
                self.assertIn("not here yet", str(said))

    def test_two_ids_newer_under_the_other(self):
        self.store.chat(PN, "Nora")
        self.store.message("P1", PN, "2026-12-01 10:00:00+00:00", "older")
        self.share("chosen", NORA, PN)
        self.note(PN, "GONE", "2026-12-10T10:41:00")  # M2 of 20 December is newer and here
        said = main.get_chat(NORA)
        self.assertIn("words of Nora", said.last_message)

    def test_read_chat_cut(self):
        for i in range(20):
            self.store.message(f"N{i}", NORA, f"2026-12-22 10:{i:02}:00+00:00", "x" * 200)
        self.share("chosen", NORA)
        self.note(NORA, "GONE", "2026-12-21T10:00:00")
        with mock.patch.object(whatsapp, "ANSWER_LIMIT", 3000):
            said = read_chat.read_chat("Nora", since="2026-12-19T00:00:00+00:00")
            rest = said.rsplit("since=", 1)[1].split(" ")[0]
            all_said = said
            for _ in range(20):
                said = read_chat.read_chat("Nora", since=rest)
                all_said += said
                if "Left out" not in said:
                    break
                rest = said.rsplit("since=", 1)[1].split(" ")[0]
        self.assertIn("1 message of this chat, from 2026-12-21", all_said)

    def test_still_on_their_way(self):
        """The phone sleeps. Nora writes, and that message arrives live."""
        self.store.con.execute("DELETE FROM messages")
        self.store.con.commit()
        self.share("chosen", NORA)
        for i in range(50):
            self.note(NORA, f"X{i}", f"2026-12-24T10:{i:02}:00")
        self.store.message("NEXT", NORA, "2026-12-25 10:00:00+00:00", "x")
        said = main.list_messages(chat_jid=NORA)
        self.assertIn("50 messages of this chat, from 2026-12-24", said)
        self.assertIn("may still come", said)

    def test_context_of_the_last_one(self):
        self.share("chosen", NORA)
        self.note(NORA, "GONE", "2026-12-24T10:41:00")
        self.assertIn("not here yet", main.get_message_context("M2", chat_jid=NORA).note)
        self.assertIsNone(main.get_message_context("M2", after=0, chat_jid=NORA).note)

    def test_an_empty_answer_says_that_chats_may_not_be_shared(self):
        self.store.con.execute("DELETE FROM messages WHERE chat_jid = ?", (NORA,))
        self.store.con.commit()
        ask = {"list_messages": lambda: main.list_messages(query="Mum"), "of a chat": lambda: main.list_messages(chat_jid=MUM),
               "list_chats": lambda: main.list_chats(query="Mum"), "contacts": lambda: main.search_contacts("Mum"),
               "last": lambda: main.get_last_interaction("15550102"), "chat": lambda: main.get_chat(MUM),
               "direct": lambda: main.get_direct_chat_by_contact("15550102"), "of a contact": lambda: main.get_contact_chats("15550102"),
               "voice notes": lambda: main.transcribe_chat(MUM)}
        for name, tool in ask.items():
            with self.subTest(name):
                self.assertNotIn("shares only", str(tool()))
        self.share("chosen", NORA)
        for name, tool in ask.items():
            with self.subTest(name):
                self.assertIn("The user shares only 1 chat with you.", str(tool()))
                self.assertIn("choose_chats", str(tool()))
        self.assertIn("have to come from the phone first", read_chat.read_chat("Nora"))
        for tool in (lambda: main.list_messages(chat_jid=NORA), lambda: main.get_last_interaction("15550103"), lambda: main.transcribe_chat(NORA)):
            self.assertIn("have to come from the phone first", str(tool()))
            self.assertNotIn("choose_chats", str(tool()))
        self.store.message("NEW", NORA, "2026-12-01 10:00:00+00:00", "x")
        self.assertNotIn("from the phone first", read_chat.read_chat("Nora"))
        for said in (read_chat.read_chat("Nora"), str(main.list_messages(chat_jid=NORA, query="nowhere"))):
            self.assertNotIn("from the phone first", said)
            self.assertNotIn("choose_chats", said)

    def test_nothing_is_seen_before_the_choice(self):
        self.share("asking")
        said = self.everything()
        for hidden in ("words of", "Mum", "Nora", "Dentist"):
            self.assertNotIn(hidden, said)
        self.assertIn("has not chosen", said)

    def test_a_mode_of_a_later_version_shows_nothing(self):
        self.share("some day")
        self.assertNotIn("words of", self.everything())

    def test_everything_can_be_shared(self):
        self.share("all")
        self.assertIn("words of Mum", self.everything())

    def test_a_locked_store_is_not_taken_for_one_that_shares_everything(self):
        self.share("chosen", NORA)
        with sqlite3.connect(whatsapp.MESSAGES_DB_PATH) as con:
            con.execute("BEGIN EXCLUSIVE")
            with self.assertRaisesRegex(sqlite3.OperationalError, "locked"):
                whatsapp.connect(timeout=0)
        con.close()

    def test_voice_notes_are_transcribed_in_shared_chats_only(self):
        for jid in (NORA, MUM):
            self.store.message(f"V{jid[14]}", jid, "2026-12-20 11:00:00+00:00", media_type="audio")
        self.share("chosen", NORA)
        asked = []
        with mock.patch.object(transcribe, "_audio_path", lambda message_id, *_: (asked.append(message_id), (None, "not here"))[1]):
            transcribe.transcribe_messages([("V2", NORA), ("V3", MUM)])
        self.assertEqual(asked, ["V2"])
        con = whatsapp.connect()
        self.assertEqual(con.execute("PRAGMA secure_delete").fetchone()[0], 1)
        con.close()
        con = transcribe._connect()
        try:
            con.execute("UPDATE main.messages SET transcription = 'hello', transcription_model = 'x' WHERE id = 'V2'")
            con.commit()
        finally:
            con.close()
        self.assertIn("hello", read_chat.read_chat("Nora", day="2026-12-20", transcribe_voice=False))

    def test_the_agent_can_open_the_list(self):
        for status, said, expected in (
                (200, {"result": "open"}, "has not chosen yet"),
                (200, {"result": "open", "unmarked": True}, "not marked in it"),
                (200, {"result": "closed"}, "nothing has changed"),
                (200, {"result": "enough"}, "do not ask for it again"),
                (200, {"result": "no browser"}, "whatsapp-bridge chats"),
                (200, {"result": "chosen", "shared": 1}, "shares 1 chat with you now."),
                (200, {"result": "chosen", "shared": 3, "added": True}, "3 chats with you now. The phone sends"),
                (200, {"result": "chosen"}, "all chats, new ones too"),
                (404, "404 page not found", "older version"),
                (401, "Unauthorized", "WHATSAPP_STORE"),
                (503, "The bridge is being stopped", "did not work: The bridge is being stopped"),
                (500, "There are no chats yet", "There are no chats yet")):
            answer = requests.Response()
            answer.status_code, answer._content = status, (said if isinstance(said, str) else json.dumps(said)).encode()
            with self.subTest(said), mock.patch.object(whatsapp, "direct", return_value=answer) as asked:
                self.assertIn(expected, main.choose_chats(["Mum"]))
                self.assertEqual(asked.call_args.kwargs["json"], {"add": ["Mum"], "wait": 45})
        for error, expected in ((requests.ConnectionError(), "not running"), (requests.ReadTimeout(), "did not answer")):
            with self.subTest(expected), mock.patch.object(whatsapp, "direct", side_effect=error):
                self.assertIn(expected, main.choose_chats())
                self.assertIn("whatsapp-bridge chats", main.choose_chats())
        self.assertIn("not running", main.choose_chats())  # nothing listens at port 1


if __name__ == "__main__":
    unittest.main()
