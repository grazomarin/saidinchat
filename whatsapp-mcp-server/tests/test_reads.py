"""The read tools against a synthetic store: names, a person's two chat ids, and times."""
import os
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
                      ("99990006@lid", "Əli Nümunə", "")])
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
        senders = [("99990001", "from the address book"), ("99990002", "from a push name"),
                   ("99990004", "from a marked push name"), ("99990005", "from a business"),
                   ("99990009", "from a stranger")]
        for minute, (sender, text) in enumerate(senders):
            self.store.message(f"g{minute}", GROUP, f"2026-07-03 09:0{minute}:00+00:00", text, sender=sender)
        out = whatsapp.list_messages(chat_jid=GROUP, include_context=False)
        self.assertIn("From: Test Contact: from the address book", out)
        self.assertIn("From: ~Beta: from a push name", out)
        self.assertIn("From: ~Fox: from a marked push name", out)
        self.assertIn("From: Echo Shop: from a business", out)
        self.assertIn("From: 99990009: from a stranger", out)

    def test_a_message_under_both_ids_is_listed_once(self):
        # History sync once filed some messages under the phone number that live
        # delivery had already stored under the LID.
        # The two paths recorded times up to seconds apart.
        self.store.message("dup", PHONE, "2026-07-02 10:00:00-07:00", "stored twice")
        self.store.message("dup", LID, "2026-07-03 03:00:09+10:00", "stored twice")
        for context in (False, True):
            out = whatsapp.list_messages(chat_jid=LID, include_context=context)
            self.assertEqual(out.count("stored twice"), 1, context)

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
        with mock.patch.dict(os.environ, {"TZ": "Asia/Baku"}):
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


if __name__ == "__main__":
    unittest.main()
