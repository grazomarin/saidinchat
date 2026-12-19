"""The read tools against a synthetic store: names, a person's two chat ids, and times."""
import unittest
from datetime import datetime

import whatsapp
from tests.store import Store

PHONE = "15550001@s.whatsapp.net"
LID = "99990001@lid"
GROUP = "120363000000000001@g.us"


def local(stored):
    return datetime.fromisoformat(stored).astimezone().strftime("%Y-%m-%d %H:%M:%S")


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
                      ("99990002@lid", "", "Beta"),
                      ("15550003@s.whatsapp.net", "Gamma Address Book", "")])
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
        self.store.message("g1", GROUP, "2026-07-03 09:00:00+00:00", "from the address book", sender="99990001")
        self.store.message("g2", GROUP, "2026-07-03 09:01:00+00:00", "from a push name", sender="99990002")
        self.store.message("g3", GROUP, "2026-07-03 09:02:00+00:00", "from a stranger", sender="99990009")
        out = whatsapp.list_messages(chat_jid=GROUP, include_context=False)
        self.assertIn("From: Test Contact: from the address book", out)
        self.assertIn("From: ~Beta: from a push name", out)
        self.assertIn("From: 99990009: from a stranger", out)

    def test_times_are_shown_in_local_time_and_ordered_by_instant(self):
        # 23:30 at UTC-7 is later than 05:00 at UTC+4 on the next day's date.
        self.store.message("west", LID, "2026-07-03 23:30:00-07:00", "written at UTC-7")
        self.store.message("east", LID, "2026-07-04 05:00:00+04:00", "written at UTC+4")
        out = whatsapp.list_messages(chat_jid=LID, include_context=False)
        self.assertLess(out.index("written at UTC-7"), out.index("written at UTC+4"))  # newest first
        self.assertIn(f"[{local('2026-07-03 23:30:00-07:00')}]", out)
        self.assertEqual(whatsapp.get_chat(LID).last_message, "written at UTC-7")

    def test_search_contacts_finds_an_address_book_entry_without_a_chat(self):
        found = whatsapp.search_contacts("gamma")
        self.assertEqual([(c.name, c.phone_number) for c in found], [("Gamma Address Book", "15550003")])

    def test_search_contacts_lists_a_person_once(self):
        found = whatsapp.search_contacts("Test Contact")
        self.assertEqual(len(found), 1)
        self.assertEqual(found[0].phone_number, "15550001")


if __name__ == "__main__":
    unittest.main()
