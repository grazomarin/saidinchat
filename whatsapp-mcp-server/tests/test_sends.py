import socket
import tempfile
import threading
import time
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

    def test_a_missing_answer_does_not_invite_a_second_send(self):
        post = requests.post
        for how in ("silent", "hangs up"):
            for kind, send in self.sends.items():
                with self.subTest(how, kind=kind), socket.create_server(("127.0.0.1", 0)) as bridge, \
                        mock.patch.object(whatsapp, "WHATSAPP_API_BASE_URL", f"http://127.0.0.1:{bridge.getsockname()[1]}"), \
                        mock.patch.object(requests, "post", side_effect=lambda *a, **k: post(*a, **k | {"timeout": 1})) as posted:
                    def answer():
                        connection = bridge.accept()[0]
                        connection.recv(65536)
                        time.sleep(1.5 if how == "silent" else 0)
                        connection.close()

                    answering = threading.Thread(target=answer)
                    answering.start()
                    sent, said = send()
                    answering.join()
                    self.assertFalse(sent)
                    self.assertIn("may still have been sent", said)
                    # The bridge itself may take 75 seconds for a text.
                    self.assertGreater(posted.call_args.kwargs["timeout"][1], 75)

    def test_a_bridge_that_is_not_running_is_a_plain_error(self):
        with socket.create_server(("127.0.0.1", 0)) as gone:
            port = gone.getsockname()[1]
        with mock.patch.object(whatsapp, "WHATSAPP_API_BASE_URL", f"http://127.0.0.1:{port}"):
            sent, said = whatsapp.send_message("15550001", "hello")
        self.assertFalse(sent)
        self.assertIn("Connection refused", said)
        self.assertNotIn("may still", said)


if __name__ == "__main__":
    unittest.main()
