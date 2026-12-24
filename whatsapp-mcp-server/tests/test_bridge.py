"""What the server sends to the bridge, and what it makes of the answers. A stand-in bridge answers."""
import json
import os
import socket
import threading
import time
import unittest
from http.server import BaseHTTPRequestHandler
from socketserver import TCPServer
from unittest import mock

import main
import read_chat
import whatsapp
from tests.store import Store


class FakeBridge:
    """Answers every call with `status` and `body`, and keeps the Authorization header of each."""

    def __init__(self, test):
        self.seen, self.asked, self.status, self.body = [], [], 200, {"success": True, "message": "ok", "path": "/some/file"}

        class Handler(BaseHTTPRequestHandler):
            def answer(handler):
                self.asked.append((handler.path, handler.rfile.read(int(handler.headers.get("Content-Length") or 0)).decode()))
                self.seen.append(handler.headers.get("Authorization"))
                body = self.body if isinstance(self.body, bytes) else json.dumps(self.body).encode()
                handler.send_response(self.status)
                handler.send_header("Content-Length", str(len(body)))
                handler.end_headers()
                handler.wfile.write(body)

            do_GET = do_POST = answer

            def log_message(handler, *args):
                pass

        server = TCPServer(("127.0.0.1", 0), Handler)
        serving = threading.Thread(target=server.serve_forever, kwargs={"poll_interval": .05})
        serving.start()
        for stop in (server.server_close, serving.join, server.shutdown):
            test.addCleanup(stop)
        patcher = mock.patch.object(whatsapp, "WHATSAPP_API_BASE_URL", f"http://127.0.0.1:{server.server_address[1]}/api")
        patcher.start()
        test.addCleanup(patcher.stop)


class TokenTest(unittest.TestCase):
    def setUp(self):
        self.store = Store(self)
        self.bridge = FakeBridge(self)
        self.address = whatsapp.WHATSAPP_API_BASE_URL
        patcher = mock.patch.object(read_chat, "_service", dict)
        patcher.start()
        self.addCleanup(patcher.stop)
        self.file = self.store.message("n1", "15550001@s.whatsapp.net", media_type="audio", audio=True)

    def token(self, text):
        with open(os.path.join(self.store.dir, "api-token"), "w") as f:
            f.write(text)

    def calls(self):
        return {
            "text": lambda: whatsapp.send_message("15550001", "hello")[1],
            "file": lambda: whatsapp.send_file("15550001", self.file)[1],
            "voice": lambda: whatsapp.send_audio_message("15550001", self.file)[1],
            "download": lambda: main.download_media("n1", "15550001@s.whatsapp.net")["message"],
            "status": read_chat.bridge_status,
        }

    def test_an_unreadable_token_is_no_token(self):
        with open(os.path.join(self.store.dir, "api-token"), "wb") as f:
            f.write(b"\xff\xfe\x00")
        whatsapp.send_message("15550001", "hello")
        self.assertEqual(self.bridge.seen, [None])

    def test_every_call_carries_the_token_that_is_in_the_store_now(self):
        for name, call in self.calls().items():
            with self.subTest(name):
                self.bridge.seen.clear()
                self.token("first\n")
                call()
                self.token("second")
                call()
                os.remove(os.path.join(self.store.dir, "api-token"))
                call()
                self.token("")
                call()
                self.assertEqual(self.bridge.seen, ["Bearer first", "Bearer second", None, None])

    def test_the_name_of_the_agent(self):
        self.token("first")
        whatsapp.tell_bridge_agent("claude-code")
        self.assertEqual((self.bridge.asked, self.bridge.seen), ([("/api/agent", '{"name": "claude-code"}')], ["Bearer first"]))
        with mock.patch.object(whatsapp, "WHATSAPP_API_BASE_URL", "http://127.0.0.1:9/api"):
            whatsapp.tell_bridge_agent("claude-code")  # nobody there, and nobody has to know

    def test_neither_a_proxy_nor_a_netrc_file_comes_between(self):
        proxy = FakeBridge(self)  # last, so it holds the address of the "bridge"; the real one goes back below
        address = whatsapp.WHATSAPP_API_BASE_URL.removesuffix("/api")
        netrc = os.path.join(self.store.dir, "netrc")
        with open(netrc, "w") as f:
            f.write("default login someone password something\n")
        self.token("first")
        environment = {name: address for name in ("http_proxy", "HTTP_PROXY", "all_proxy", "ALL_PROXY")}
        with mock.patch.dict(os.environ, environment | {"NETRC": netrc, "no_proxy": "", "NO_PROXY": ""}), \
                mock.patch.object(whatsapp, "WHATSAPP_API_BASE_URL", self.address):
            for name, call in self.calls().items():
                with self.subTest(name):
                    self.bridge.seen.clear()
                    call()
                    self.assertEqual((self.bridge.seen, proxy.seen), (["Bearer first"], []))

    def test_a_refusal_says_that_the_two_use_different_store_folders(self):
        self.bridge.status, self.bridge.body = 401, b"Unauthorized\n"
        for name, call in self.calls().items():
            with self.subTest(name):
                said = call()
                self.assertIn("do not share the same store folder", said)
                self.assertIn("WHATSAPP_STORE", said)
                self.assertNotIn("DOWN", said)


class MissingMessagesTest(unittest.TestCase):
    """While the bridge is not connected, an answer about messages may lack the newest, so it says so."""

    def setUp(self):
        self.store = Store(self)
        self.store.chat("15550001@s.whatsapp.net", "Nora")
        self.store.message("m1", "15550001@s.whatsapp.net", content="from yesterday")
        self.service = {}
        patcher = mock.patch.object(read_chat, "_service", lambda: self.service)
        patcher.start()
        self.addCleanup(patcher.stop)

    def answers(self):
        """The first line of each answer, and all the rest."""
        found = [main.list_chats(), main.list_messages(), main.get_last_interaction("15550001")]
        nothing = [main.list_chats(query="Omar"), main.list_messages(query="Omar"), main.get_last_interaction("15559999"),
                   main.read_chat("Omar"), main.read_chat("15559999@s.whatsapp.net")]
        lines = [[str(item) for item in answer] if isinstance(answer, list) else (answer or "").splitlines()
                 for answer in found + nothing]
        for answer in lines[:3]:
            self.assertIn("from yesterday", answer[-1])
        for answer in lines[-2:]:
            self.assertIn("No chat matches", answer[-1])
        return lines

    def check_warning(self, words):
        for answer in self.answers():
            self.assertTrue(answer[0].startswith(f"Bridge: {words}"), answer)
            self.assertIn("Last message stored 2026-07-01", answer[0])
            self.assertFalse([line for line in answer[1:] if "Bridge:" in line], answer)

    def test_nothing_is_added_while_it_is_connected(self):
        FakeBridge(self).body = {"connected": True, "logged_in": True}
        for answer in self.answers():
            self.assertNotIn("Bridge:", " ".join(answer))
        self.assertEqual(len(main.list_chats()), 1)
        self.assertEqual(main.read_chat("Omar"), "No chat matches 'Omar'.")

    def test_nothing_has_arrived_yet(self):
        FakeBridge(self).body = {"connected": True, "logged_in": True}
        self.store.con.executescript("DELETE FROM messages; DELETE FROM chats")
        for answer in (main.list_chats()[0], main.list_messages(), main.get_last_interaction("15550001"), main.read_chat("Nora")):
            self.assertTrue(answer.startswith("Bridge: connected. No messages stored yet. After linking, "), answer)

    def test_not_connected_to_whatsapp(self):
        FakeBridge(self).body = {"connected": False, "logged_in": True}
        self.check_warning("running but NOT connected")

    def test_another_store_folder(self):
        FakeBridge(self).status = 401
        self.check_warning("running, but it refuses this server")

    def test_something_else_on_its_port(self):
        bridge = FakeBridge(self)
        for bridge.body in (b"<html>", ["a", "list"], "text"):
            self.check_warning("DOWN")

    def test_not_running_or_not_answering(self):
        with socket.create_server(("127.0.0.1", 0)) as silent:
            url = f"http://127.0.0.1:{silent.getsockname()[1]}"
            with mock.patch.object(whatsapp, "WHATSAPP_API_BASE_URL", url):
                started = time.monotonic()
                self.assertIn("from yesterday", main.list_messages())
                self.assertLess(time.monotonic() - started, 4)
        with mock.patch.object(whatsapp, "WHATSAPP_API_BASE_URL", url):
            self.check_warning("DOWN")
            self.service = {"ActiveState": "failed", "ExecMainStatus": "3"}
            self.check_warning("DOWN: it is not linked")

    def test_the_demo_has_no_bridge(self):
        with mock.patch.object(read_chat, "bridge_status", lambda: "Demo: an invented chat."):
            for answer in self.answers():
                self.assertNotIn("Demo:", " ".join(answer))


class DownloadTest(unittest.TestCase):
    def setUp(self):
        self.store = Store(self)

    def said(self):
        reply = main.download_media("n1", "15550001@s.whatsapp.net")
        self.assertFalse(reply["success"])
        return reply["message"]

    def test_gives_the_path(self):
        FakeBridge(self)
        self.assertEqual(main.download_media("n1", "15550001@s.whatsapp.net"),
                         {"success": True, "message": "Media downloaded successfully", "file_path": "/some/file"})

    def test_expired_only_when_whatsapp_says_that_the_file_is_gone(self):
        bridge = FakeBridge(self)
        bridge.status = 500
        for code, gone in ((403, True), (404, True), (410, True), (500, False), (429, False)):
            bridge.body = {"success": False, "message": "Failed to download media: failed to download media: "
                                                        f"download failed with status code {code}"}
            said = self.said()
            self.assertEqual("expired" in said, gone, said)
            self.assertIn(str(code), said)

    def test_passes_on_any_other_reason(self):
        bridge = FakeBridge(self)
        bridge.status, bridge.body = 500, {"success": False, "message": "Failed to download media: not a media message"}
        self.assertEqual(self.said(), "Failed to download media: not a media message")
        bridge.body = b"<html>something else on this port</html>"
        self.assertIn("HTTP 500", self.said())
        bridge.status = 200
        self.assertIn("something else on this port", self.said())

    def test_a_network_error_comes_without_the_address_of_the_file(self):
        bridge = FakeBridge(self)
        bridge.status, bridge.body = 500, {"success": False, "message": (
            'Failed to download media: failed to download media: Get "https://mmg.example/v/t62.7117-24/1_n.enc?ccb=11-4&oh=01_Q5": '
            "dial tcp: lookup mmg.example: no such host")}
        self.assertEqual(self.said(), "Failed to download media: failed to download media: dial tcp: lookup mmg.example: no such host")

    def test_a_bridge_that_is_not_running_or_not_answering(self):
        with socket.create_server(("127.0.0.1", 0)) as silent:
            url = f"http://127.0.0.1:{silent.getsockname()[1]}"
            direct = whatsapp.direct
            with mock.patch.object(whatsapp, "WHATSAPP_API_BASE_URL", url), \
                    mock.patch.object(whatsapp, "direct", lambda *a, **k: direct(*a, **k | {"timeout": .3})):
                said = self.said()
                self.assertIn("did not answer in time", said)
        with mock.patch.object(whatsapp, "WHATSAPP_API_BASE_URL", url):
            said = self.said()
        self.assertIn("the bridge is not running", said)
        self.assertNotIn("expired", said)


if __name__ == "__main__":
    unittest.main()
