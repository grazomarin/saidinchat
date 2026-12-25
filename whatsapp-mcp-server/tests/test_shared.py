"""The server as its clients meet it: one shared process over HTTP, or one process per client over stdio."""
import asyncio
import contextlib
import os
import shutil
import signal
import socket
import subprocess
import sys
import tempfile
import threading
import time
import unittest
from dataclasses import dataclass
from datetime import datetime
from unittest import mock

import httpx2
from mcp import Client
from mcp.client.stdio import StdioServerParameters, stdio_client
from mcp.client.streamable_http import streamable_http_client
from mcp.server import MCPServer
from mcp.types import Implementation

import shared

HERE = os.path.dirname(os.path.dirname(os.path.abspath(__file__)))
TOKEN = "test-token"

# The real server with two slow tools added, and a store of its own, so nothing real is read or sent.
SERVER = """
import os, sys, time
sys.path.insert(0, {here!r})
import main, shared, whatsapp
whatsapp.MESSAGES_DB_PATH = {db!r}
whatsapp.WHATSAPP_API_BASE_URL = "http://127.0.0.1:9/api"
shared.BEAT = .2

@main.tool
def slow(seconds: float) -> str:
    time.sleep(seconds)
    return "slept"

@main.tool
def broken() -> str:
    raise ValueError("no such thing")

shared.serve(main.mcp)
"""


def free_port():
    with socket.socket() as s:
        s.bind(("127.0.0.1", 0))
        return s.getsockname()[1]


class Server:
    """The shared server in a process of its own, with one invented contact."""

    def __init__(self, test):
        from tests.store import Store
        self.store = Store(test)
        self.store.chat("15550001@s.whatsapp.net", "Test Contact")
        self.port = free_port()
        self.url = f"http://127.0.0.1:{self.port}/mcp"
        self.start()
        test.addCleanup(self.kill)

    def start(self):
        code = SERVER.format(here=HERE, db=self.store.db)
        self.log = tempfile.TemporaryFile("w+")
        self.process = subprocess.Popen([sys.executable, "-c", code], cwd=tempfile.gettempdir(), stderr=self.log,
                                        env=os.environ | {"WHATSAPP_MCP_TOKEN": TOKEN, "WHATSAPP_MCP_PORT": str(self.port)})
        for _ in range(400):
            with contextlib.suppress(OSError), socket.create_connection(("127.0.0.1", self.port), .1):
                return
            time.sleep(.05)
        raise AssertionError("the server did not start")

    def said(self):
        self.log.seek(0)
        return self.log.read()

    def kill(self):
        if self.process.poll() is None:
            self.process.kill()
        self.process.wait()

    @contextlib.asynccontextmanager
    async def client(self, mode):
        async with httpx2.AsyncClient(headers={"Authorization": f"Bearer {TOKEN}"}, timeout=30) as http:
            async with Client(streamable_http_client(self.url, http_client=http), mode=mode) as client:
                yield client

    def post(self, method="ping", params=None, timeout=30, **headers):
        body = {"jsonrpc": "2.0", "id": 1, "method": method, "params": params or {}}
        headers = {"Accept": "application/json, text/event-stream"} | headers
        return httpx2.post(self.url, json=body, headers=headers, timeout=timeout).status_code


class SharedServerTest(unittest.IsolatedAsyncioTestCase):
    async def test_chats_that_share_it(self):
        """With clients of both protocol generations, and more calls waiting than the SDK has threads for."""
        server = Server(self)
        for mode in ("legacy", "auto"):
            async with server.client(mode) as one, server.client(mode) as two:
                with self.subTest("a slow call holds up nobody else and keeps saying that it is still going", mode=mode):
                    beats = []

                    async def on_progress(progress, total, message):
                        beats.append(progress)

                    slow = asyncio.create_task(one.call_tool("slow", {"seconds": 3}, progress_callback=on_progress))
                    waiting = [asyncio.create_task(one.call_tool("slow", {"seconds": 3})) for _ in range(45)]
                    await asyncio.sleep(1)
                    started = time.monotonic()
                    reply = await two.call_tool("search_contacts", {"query": "Test"})
                    self.assertLess(time.monotonic() - started, 1)
                    self.assertIn("Test Contact", reply.content[0].text)
                    self.assertFalse(slow.done())
                    self.assertEqual({reply.content[0].text for reply in await asyncio.gather(slow, *waiting)}, {"slept"})
                    self.assertGreaterEqual(len(beats), 3)
                    self.assertEqual(beats, sorted(set(beats)))

                with self.subTest("a tool that fails says why", mode=mode):
                    reply = await one.call_tool("broken", {})
                    self.assertTrue(reply.is_error)
                    self.assertEqual(reply.content[0].text, "Error executing tool broken: no such thing")

    async def test_open_chats_go_on_after_a_restart(self):
        server = Server(self)
        async with server.client("legacy") as old, server.client("auto") as new:
            for client in (old, new):
                await client.call_tool("search_contacts", {"query": "Test"})
            with self.assertRaises(Exception):  # an open stream per chat would hold up every restart
                async with new.listen(tools_list_changed=True):
                    pass
            started = time.monotonic()
            server.process.terminate()
            await asyncio.to_thread(server.process.wait, 10)
            self.assertLess(time.monotonic() - started, 2)
            self.assertEqual(server.said(), "")
            await asyncio.to_thread(server.start)
            for client in (old, new):
                self.assertIn("Test Contact", (await client.call_tool("search_contacts", {"query": "Test"})).content[0].text)

    def test_stops_quickly_during_a_slow_call(self):
        server = Server(self)

        def ask():
            with contextlib.suppress(httpx2.HTTPError):
                server.post("tools/call", {"name": "slow", "arguments": {"seconds": 60}}, Authorization=f"Bearer {TOKEN}")

        asking = threading.Thread(target=ask)
        asking.start()
        time.sleep(1)
        self.assertTrue(asking.is_alive())
        started = time.monotonic()
        server.process.terminate()
        server.process.wait(20)
        self.assertLess(time.monotonic() - started, 8)
        asking.join(5)
        self.assertEqual(server.said(), "")

    @unittest.skipIf(sys.platform == "win32", "Windows cannot send Ctrl+C to one child")
    def test_control_c_is_an_ordinary_stop(self):
        server = Server(self)
        server.process.send_signal(signal.SIGINT)
        server.process.wait(10)
        self.assertEqual(server.said(), "")

    def test_who_gets_in(self):
        server, key = Server(self), {"Authorization": f"Bearer {TOKEN}"}
        for headers in ({}, {"Authorization": "Bearer wrong"}, {"Authorization": TOKEN}, {"Authorization": "Bearer"}):
            self.assertEqual(server.post(**headers), 401, headers)
        self.assertEqual(server.post(**key), 200)
        for version in ({}, {"MCP-Protocol-Version": "2026-07-28"}):
            self.assertEqual(server.post(**version), 401)
            # A web page, even one that knows the token, and a page that points its own name at this computer.
            self.assertEqual(server.post(**key, **version, Origin="https://example.com"), 403)
            self.assertEqual(server.post(**key, **version, Host="example.com"), 421)
        if shutil.which("ss"):
            listening = subprocess.run(["ss", "-ltnH", f"sport = :{server.port}"], capture_output=True, text=True).stdout
            self.assertEqual([line.split()[3] for line in listening.splitlines()], [f"127.0.0.1:{server.port}"])


class KeepAliveTest(unittest.IsolatedAsyncioTestCase):
    async def test_beats_in_time_and_only_while_the_call_runs(self):
        self.assertLess(shared.BEAT, 150)  # half of the five minutes that Claude Code waits

        async def answer(ctx):
            await asyncio.sleep(0)
            return "answer"

        self.assertEqual(await shared.keep_alive(mock.Mock(method="tools/call"), answer), "answer")
        await asyncio.sleep(0)
        self.assertEqual(asyncio.all_tasks(), {asyncio.current_task()})


class PlainToolTest(unittest.IsolatedAsyncioTestCase):
    @unittest.skipUnless(hasattr(time, "tzset"), "Windows has no TZ setting")
    async def test_follows_the_computer_into_another_time_zone(self):
        mcp = MCPServer("test")

        @shared.plain_tool(mcp)
        def hour() -> str:
            return datetime.fromtimestamp(0).astimezone().strftime("%H %z")

        self.addCleanup(time.tzset)
        async with Client(mcp) as client:
            for zone, expected in (("UTC", "00 +0000"), ("Asia/Tokyo", "09 +0900")):
                with mock.patch.dict(os.environ, TZ=zone):
                    self.assertEqual((await client.call_tool("hour", {})).content[0].text, expected)

    async def test_answers_are_compact_text_sent_once(self):
        mcp = MCPServer("test")
        tool = shared.plain_tool(mcp)

        @dataclass
        class Person:
            name: str

        @tool
        def people() -> list[dict]:
            return [Person("Aygün"), Person("Bob")]

        @tool
        def nobody() -> dict:
            return None

        async with Client(mcp) as client:
            reply = await client.call_tool("people", {})
            self.assertEqual([part.text for part in reply.content], ['{"name":"Aygün"}', '{"name":"Bob"}'])
            self.assertIsNone(reply.structured_content)
            self.assertFalse((await client.call_tool("nobody", {})).is_error)


class StartTest(unittest.IsolatedAsyncioTestCase):
    def test_does_not_start_shared_without_a_token(self):
        for token in (None, "", "  "):
            env = {k: v for k, v in os.environ.items() if k != "WHATSAPP_MCP_TOKEN"} | {"WHATSAPP_MCP_PORT": str(free_port())}
            if token is not None:
                env["WHATSAPP_MCP_TOKEN"] = token
            run = subprocess.run([sys.executable, os.path.join(HERE, "main.py"), "--http"], env=env,
                                 capture_output=True, text=True, timeout=30)
            self.assertNotEqual(run.returncode, 0)
            self.assertIn("WHATSAPP_MCP_TOKEN", run.stderr)

    async def tools(self, **settings):
        env = {k: v for k, v in os.environ.items() if not k.startswith("WHATSAPP_")} | settings
        command = StdioServerParameters(command=sys.executable, args=[os.path.join(HERE, "main.py")], env=env)
        async with Client(stdio_client(command)) as client:
            return {tool.name: tool.annotations for tool in (await client.list_tools()).tools}

    async def test_read_only_leaves_out_every_tool_that_sends(self):
        everything = await self.tools()
        sends = {name for name, hints in everything.items() if hints.destructive_hint}
        self.assertEqual(sends, {"send_message", "send_file", "send_audio_message"})
        self.assertEqual({name for name, hints in everything.items() if not hints.read_only_hint}, sends | {"choose_chats"})
        self.assertEqual(set(await self.tools(WHATSAPP_READ_ONLY="1")), set(everything) - sends)
        self.assertEqual(set(await self.tools(WHATSAPP_READ_ONLY="0")), set(everything))

    async def test_still_works_over_stdio(self):
        server = StdioServerParameters(command=sys.executable, args=[os.path.join(HERE, "main.py")])
        async with Client(stdio_client(server)) as client:
            names = {tool.name for tool in (await client.list_tools()).tools}
        self.assertLessEqual({"read_chat", "list_messages", "send_message", "transcribe_chat"}, names)
        self.assertEqual(len(names), 16)


class NameOfTheAgentTest(unittest.IsolatedAsyncioTestCase):
    """The bridge's page for linking says which agent has connected."""

    async def connect(self, server, name="claude-code"):
        async with Client(server, client_info=Implementation(name=name, version="1")) as client:
            await client.list_tools()
            await client.list_tools()

    async def test_the_bridge_hears_every_name_once(self):
        heard = []
        server = MCPServer("test", middleware=[shared.introduce(heard.append)])
        for name in ("claude-code", "claude-code", "codex-mcp-client"):
            await self.connect(server, name)
        for _ in range(100):
            if len(heard) == 2:
                break
            await asyncio.sleep(.01)
        self.assertEqual(sorted(heard), ["claude-code", "codex-mcp-client"])

    async def test_the_agent_does_not_wait_for_it(self):
        started = time.monotonic()
        await self.connect(MCPServer("test", middleware=[shared.introduce(lambda name: time.sleep(3))]))
        self.assertLess(time.monotonic() - started, 2)


if __name__ == "__main__":
    unittest.main()
