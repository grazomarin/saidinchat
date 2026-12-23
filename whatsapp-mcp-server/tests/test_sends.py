import tempfile
import unittest
from unittest import mock

import requests

import whatsapp


class SendTest(unittest.TestCase):
    """Nothing is sent: the call to the bridge is replaced."""

    def setUp(self):
        file = tempfile.NamedTemporaryFile(suffix=".ogg")
        self.addCleanup(file.close)
        self.sends = {
            "text": lambda: whatsapp.send_message("15550001", "hello"),
            "file": lambda: whatsapp.send_file("15550001", file.name),
            "voice": lambda: whatsapp.send_audio_message("15550001", file.name),
        }
        self.payloads = {
            "text": {"recipient": "15550001", "message": "hello"},
            "file": {"recipient": "15550001", "media_path": file.name},
            "voice": {"recipient": "15550001", "media_path": file.name},
        }

    def test_passes_on_what_the_bridge_answers(self):
        for kind, send in self.sends.items():
            with self.subTest(kind), mock.patch.object(requests, "post") as post:
                post.return_value = mock.Mock(status_code=200, json=lambda: {"success": True, "message": "Message sent"})
                self.assertEqual(send(), (True, "Message sent"))
                self.assertEqual(post.call_args.kwargs["json"], self.payloads[kind])
                post.return_value = mock.Mock(status_code=500, text="Not connected")
                self.assertEqual(send(), (False, "Error: HTTP 500 - Not connected"))

    def test_gives_up_on_a_silent_bridge_without_inviting_a_second_send(self):
        for kind, send in self.sends.items():
            with self.subTest(kind), mock.patch.object(requests, "post", side_effect=requests.ReadTimeout) as post:
                sent, answer = send()
                self.assertFalse(sent)
                self.assertIn("may still have been sent", answer)
                # The bridge itself may take 75 seconds for a text.
                self.assertGreater(post.call_args.kwargs["timeout"][1], 75)

    def test_a_bridge_that_is_not_running_is_a_plain_error(self):
        with mock.patch.object(requests, "post", side_effect=requests.ConnectTimeout("no route")):
            self.assertEqual(whatsapp.send_message("15550001", "hello"), (False, "Request error: no route"))


if __name__ == "__main__":
    unittest.main()
