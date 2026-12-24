"""The demo people run before they link an account: a store the tools can read, with nothing real in it."""
import os
import subprocess
import sys
import tempfile
import unittest
from unittest import mock

import asr
import read_chat
import whatsapp
from demo import demo

HERE = os.path.dirname(os.path.dirname(os.path.abspath(__file__)))


class DemoTest(unittest.IsolatedAsyncioTestCase):
    def test_the_tools_read_the_invented_chat(self):
        with tempfile.TemporaryDirectory() as folder:
            demo.build(folder)
            heard = lambda paths, on_result, **k: [on_result(p, os.path.basename(p), "whisper") for p in paths] and []
            with mock.patch.object(whatsapp, "MESSAGES_DB_PATH", os.path.join(folder, "messages.db")), \
                    mock.patch.object(asr, "transcribe", heard):
                out = read_chat.read_chat("nora", day="yesterday")
        self.assertIn("6 messages, 3 voice notes, 3 transcribed now", out)
        self.assertIn("From: Me: Got it", out)
        self.assertIn('From: Nora (bike shop): [audio', out)
        self.assertIn('"nora-1.ogg"', out)

    def test_prints_every_alphabet_into_a_pipe(self):
        """On Windows a pipe or a file gets an encoding that has neither emoji nor most alphabets."""
        with tempfile.TemporaryDirectory() as folder:
            demo.build(folder)
            run = subprocess.run([sys.executable, os.path.join(HERE, "read_chat.py"), "nora", "--day", "yesterday", "--no-transcribe"],
                                 capture_output=True, env=os.environ | {"WHATSAPP_STORE": folder, "PYTHONIOENCODING": "cp1252"})
        self.assertEqual(run.returncode, 0, run.stderr)
        self.assertIn("a lot \U0001f605", run.stdout.decode("utf-8"))

    async def test_serves_the_chat_without_the_tools_that_send(self):
        from mcp import Client
        from mcp.client.stdio import StdioServerParameters, stdio_client
        command = StdioServerParameters(command=sys.executable, args=[os.path.join(HERE, "demo", "demo.py"), "--mcp"],
                                        env=dict(os.environ))
        async with Client(stdio_client(command)) as client:
            self.assertNotIn("send_message", {tool.name for tool in (await client.list_tools()).tools})
            chats = (await client.call_tool("list_chats", {})).content
            for tool, arguments in (("list_messages", {}), ("get_last_interaction", {"jid": demo.NORA}), ("read_chat", {"chat": "Omar"})):
                self.assertNotIn("Bridge:", (await client.call_tool(tool, arguments)).content[0].text)
        self.assertEqual(len(chats), 1)
        self.assertIn("Nora (bike shop)", chats[0].text)


if __name__ == "__main__":
    unittest.main()
