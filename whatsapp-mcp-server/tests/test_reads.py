"""The read tools against a synthetic store: names, a person's two chat ids, and times."""
import os
import subprocess
import sys
import time
import unittest
from unittest import mock

import whatsapp
from tests.store import Store

PHONE = "15550001@s.whatsapp.net"
LID = "99990001@lid"
GROUP = "120363000000000001@g.us"


class ReadsTest(unittest.TestCase):
    def setUp(self):
        self.store = Store(self)
        # One person under two ids: old messages under the phone number, newer under the LID.
        self.store.chat(PHONE, "Test Contact")
        self.store.chat(LID, "99990001")
        self.store.chat(GROUP, "Test Group")
        self.store.session(
            lids=[("99990001", "15550001")],
            contacts=[(PHONE, "Test Contact", "Testy"),
                      (LID, "", "Testy LID"),
                      ("99990002@lid", "", "Beta"),
                      ("15550003@s.whatsapp.net", "Gamma Address Book", ""),
                      ("99990004@lid", "", "~Fox"),
                      ("99990005@lid", "", "Echo", "Echo Shop"),
                      ("99990006@lid", "Əli Nümunə", ""),
                      ("99990008@lid", "İnci Qılınc", "")])
        self.store.message("old", PHONE, "2026-07-01 09:00:00+00:00", "under the phone number")
        self.store.message("new", LID, "2026-07-02 09:00:00+00:00", "under the LID")

    def test_list_chats_without_last_message(self):
        chats = whatsapp.list_chats(include_last_message=False)
        self.assertEqual({c.jid for c in chats}, {PHONE, LID, GROUP})

    def test_list_messages_by_either_id_covers_both_chats(self):
        for jid in (PHONE, LID):
            out = whatsapp.list_messages(chat_jid=jid, include_context=False)
            self.assertIn("under the phone number", out, jid)
            self.assertIn("under the LID", out, jid)

    def test_list_messages_by_sender_phone_number_covers_the_lid(self):
        out = whatsapp.list_messages(sender_phone_number="15550001", include_context=False)
        self.assertIn("under the LID", out)

    def test_get_chat_by_phone_number_reports_the_latest_message(self):
        chat = whatsapp.get_chat(PHONE)
        self.assertEqual(chat.last_message, "under the LID")
        self.assertEqual(chat.name, "Test Contact")

    def test_get_direct_chat_by_contact_reports_the_latest_message(self):
        chat = whatsapp.get_direct_chat_by_contact("15550001")
        self.assertEqual(chat.last_message, "under the LID")

    def test_get_last_interaction_by_either_id(self):
        for jid in (PHONE, LID, "15550001"):
            self.assertIn("under the LID", whatsapp.get_last_interaction(jid), jid)

    def test_get_last_interaction_matches_the_sender_in_a_group(self):
        self.store.message("g1", GROUP, "2026-07-03 09:00:00+00:00", "said in the group", sender="99990001")
        self.assertIn("said in the group", whatsapp.get_last_interaction(PHONE))

    def test_get_contact_chats_by_phone_number_includes_the_group(self):
        self.store.message("g1", GROUP, "2026-07-03 09:00:00+00:00", "said in the group", sender="99990001")
        jids = {c.jid for c in whatsapp.get_contact_chats(PHONE)}
        self.assertIn(GROUP, jids)
        self.assertIn(LID, jids)

    def test_group_senders_are_named_from_the_contact_store(self):
        # An old bridge fallback named some one-to-one chats after my own number.
        self.store.chat("99990002@lid", "99990099")
        self.store.chat("99990009@lid", "99990099")
        senders = [("99990001", "from the address book"), ("99990002", "from a push name"),
                   ("99990004", "from a marked push name"), ("99990005", "from a business"),
                   ("99990009", "from a stranger")]
        for minute, (sender, text) in enumerate(senders):
            self.store.message(f"g{minute}", GROUP, f"2026-07-03 09:0{minute}:00+00:00", text, sender=sender)
        out = whatsapp.list_messages(chat_jid=GROUP, include_context=False)
        self.assertIn("From: Test Contact: from the address book", out)
        self.assertIn("From: ~Beta: from a push name", out)
        self.assertIn("From: ~Fox: from a marked push name", out)
        self.assertIn("From: ~Echo Shop: from a business", out)
        self.assertIn("From: 99990009: from a stranger", out)
        self.assertEqual(whatsapp.get_chat("99990009@lid").name, "99990009")
        self.assertEqual([c.name for c in whatsapp.search_contacts("99990009")], ["99990009"])

    def test_a_message_under_both_ids_is_listed_once(self):
        # History sync once filed some messages under the phone number that live
        # delivery had already stored under the LID.
        # The two paths recorded times up to seconds apart.
        self.store.message("dup", PHONE, "2026-07-02 10:00:00-07:00", "stored twice")
        self.store.message("dup", LID, "2026-07-03 03:00:09+10:00", "stored twice")
        for context in (False, True):
            out = whatsapp.list_messages(chat_jid=LID, include_context=context)
            self.assertEqual(out.count("stored twice"), 1, context)

    def test_the_lid_copy_is_the_one_shown(self):
        # The LID copy is the one whose media the bridge downloaded.
        self.store.message("dupvoice", PHONE, "2026-07-02 10:00:00+00:00", media_type="audio")
        self.store.message("dupvoice", LID, "2026-07-02 10:00:05+00:00", media_type="audio")
        # A later phone-number message, whose context reaches back to the copy.
        self.store.message("later", PHONE, "2026-07-02 11:00:00+00:00", "later words")
        for context in (False, True):
            out = whatsapp.list_messages(chat_jid=PHONE, include_context=context)
            self.assertIn(f"Chat JID: {LID}", out, context)
            self.assertNotIn(f"Message ID: dupvoice - Chat JID: {PHONE}", out, context)

    def test_rows_that_differ_in_type_or_by_minutes_are_both_shown(self):
        self.store.message("t1", PHONE, "2026-07-02 10:00:00+00:00", "same words")
        self.store.message("t1", LID, "2026-07-02 10:00:00+00:00", "same words", media_type="image")
        self.store.message("t2", PHONE, "2026-07-02 11:00:00+00:00", "other words")
        self.store.message("t2", LID, "2026-07-02 11:02:00+00:00", "other words")
        for context in (False, True):
            out = whatsapp.list_messages(chat_jid=LID, include_context=context)
            self.assertEqual(out.count("same words"), 2, context)
            self.assertEqual(out.count("other words"), 2, context)

    def test_a_copy_is_shown_when_its_twin_is_unknown(self):
        # No LID mapping for this number, as when the session store cannot be read.
        self.store.chat("15550005@s.whatsapp.net", "Unmapped")
        self.store.chat("99990005@lid", "99990005")
        self.store.message("u1", "15550005@s.whatsapp.net", "2026-07-02 10:00:00+00:00", "unmapped words")
        self.store.message("u1", "99990005@lid", "2026-07-02 10:00:00+00:00", "unmapped words")
        for context in (False, True):
            out = whatsapp.list_messages(chat_jid="15550005@s.whatsapp.net", include_context=context)
            self.assertIn("unmapped words", out, context)

    def test_the_same_message_in_another_persons_chat_hides_nothing(self):
        self.store.chat("99990007@lid", "99990007")
        self.store.message("s1", PHONE, "2026-07-02 10:00:00+00:00", "identical words")
        self.store.message("s1", "99990007@lid", "2026-07-02 10:00:00+00:00", "identical words")
        for context in (False, True):
            out = whatsapp.list_messages(chat_jid=PHONE, include_context=context)
            self.assertIn("identical words", out, context)

    def test_context_keeps_different_chats_messages_that_share_an_id(self):
        for jid, day in (("15550002@s.whatsapp.net", "02"), ("15550003@s.whatsapp.net", "04")):
            self.store.chat(jid, jid)
            self.store.message("X1", jid, f"2026-07-{day} 10:00:00+00:00", "shared words")
        for context in (False, True):
            self.assertEqual(whatsapp.list_messages(include_context=context).count("shared words"), 2, context)

    def test_module_self_check(self):
        whatsapp._self_check()

    def test_another_message_with_the_same_id_is_not_hidden(self):
        # Senders choose message ids, so an id alone does not make a copy.
        self.store.chat("99990007@lid", "99990007")
        self.store.message("same-id", PHONE, "2026-07-02 10:00:00+00:00", "only under the phone number")
        self.store.message("same-id", "99990007@lid", "2026-07-02 10:00:00+00:00", "someone else's")
        for context in (False, True):
            out = whatsapp.list_messages(chat_jid=PHONE, include_context=context)
            self.assertIn("only under the phone number", out, context)
            out = whatsapp.list_messages(include_context=context)
            self.assertIn("only under the phone number", out, context)
            self.assertIn("someone else's", out, context)

    def test_times_are_shown_in_local_time_and_ordered_by_instant(self):
        with mock.patch.dict(os.environ, {"TZ": "Asia/Dubai"}):
            time.tzset()
            self.addCleanup(time.tzset)
            self._check_times()

    def _check_times(self):
        # 23:30 at UTC-7 is later than 05:00 at UTC+4 on the next day's date.
        self.store.message("west", LID, "2026-07-03 23:30:00-07:00", "written at UTC-7")
        self.store.message("east", LID, "2026-07-04 05:00:00+04:00", "written at UTC+4")
        out = whatsapp.list_messages(chat_jid=LID, include_context=False)
        self.assertLess(out.index("written at UTC-7"), out.index("written at UTC+4"))  # newest first
        self.assertIn("[2026-07-04 10:30:00]", out)
        self.assertEqual(whatsapp.get_chat(LID).last_message, "written at UTC-7")

    def test_search_contacts_finds_an_address_book_entry_without_a_chat(self):
        found = whatsapp.search_contacts("gamma")
        self.assertEqual([(c.name, c.phone_number) for c in found], [("Gamma Address Book", "15550003")])

    def test_search_contacts_lists_a_person_once(self):
        # "test" matches the phone-number chat, its contact row, and the LID's push name.
        found = whatsapp.search_contacts("test")
        self.assertEqual([(c.name, c.phone_number) for c in found], [("Test Contact", "15550001")])

    def test_search_contacts_ignores_case_beyond_ascii(self):
        found = whatsapp.search_contacts("əli")
        self.assertEqual([c.name for c in found], ["Əli Nümunə"])
        # Azerbaijani pairs İ with i and I with ı.
        for query in ("inci", "QILINC", "qilinc"):
            self.assertEqual([c.name for c in whatsapp.search_contacts(query)], ["İnci Qılınc"], query)


class SearchTest(unittest.TestCase):
    def setUp(self):
        self.store = Store(self)
        self.store.chat(PHONE, "Test Contact")
        self.store.message("t1", PHONE, content="İclas SAAT ikidə")
        self.store.message("t2", PHONE, content="100% sure", timestamp="2026-07-01 09:01:00+00:00")
        self.store.message("v1", PHONE, media_type="audio", timestamp="2026-07-01 09:02:00+00:00")

    def found(self, query):
        return [m_id for m_id in ("t1", "t2", "v1")
                if any(text in line for text in {"t1": ["SAAT"], "t2": ["100%"], "v1": ["voice note", "deposit"]}[m_id]
                       for line in (whatsapp.list_messages(query=query, include_context=False) or "").splitlines())]

    def test_ignores_case_in_every_alphabet_and_takes_signs_literally(self):
        self.assertEqual(self.found("iclas saat"), ["t1"])
        self.assertEqual(self.found("0%"), ["t2"])
        self.assertEqual(self.found("_"), [])

    def test_finds_what_was_said_in_a_voice_note(self):
        self.assertEqual(self.found("deposit"), [])  # no note was ever transcribed: the column does not exist yet
        self.store.con.execute("ALTER TABLE messages ADD COLUMN transcription TEXT")
        self.store.con.execute("UPDATE messages SET transcription = 'She takes the Deposit in cash' WHERE id = 'v1'")
        self.store.con.commit()
        self.assertEqual(self.found("deposit in"), ["v1"])


class SettingsTest(unittest.TestCase):
    """The bridge reads the same two settings (storeDir and restPort in main.go)."""

    def paths(self, **settings):
        env = {k: v for k, v in os.environ.items() if not k.startswith("WHATSAPP_")} | settings
        here = os.path.dirname(os.path.dirname(os.path.abspath(__file__)))
        code = "import whatsapp; print(whatsapp.MESSAGES_DB_PATH); print(whatsapp.WHATSAPP_API_BASE_URL)"
        return subprocess.run([sys.executable, "-c", code], cwd=here, env=env, capture_output=True, text=True, check=True).stdout.split("\n")[:2]

    def test_where_the_messages_and_the_bridge_are(self):
        db, url = self.paths()
        self.assertTrue(os.path.normpath(db).endswith(os.path.join("whatsapp-bridge", "store", "messages.db")))
        self.assertEqual(url, "http://127.0.0.1:8090/api")
        db, url = self.paths(WHATSAPP_STORE="elsewhere", WHATSAPP_BRIDGE_PORT="18090")
        self.assertEqual(db, os.path.join("elsewhere", "messages.db"))
        self.assertEqual(url, "http://127.0.0.1:18090/api")


if __name__ == "__main__":
    unittest.main()
