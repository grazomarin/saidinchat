"""One server for every MCP client on this computer, over HTTP on the loopback address.

Over stdio each client starts a copy of its own, about 45 MB each. Clients that share this one need
its address and the token.
"""
import asyncio
import contextlib
import functools
import hmac
import os
import sys
import threading
import time

BEAT = 25  # seconds. Claude Code gives up on an HTTP call after five minutes without a sign of progress.


async def keep_alive(ctx, call_next):
    """Tell the client now and then that a long call, such as a transcription, is still going."""
    if ctx.method != "tools/call":
        return await call_next(ctx)
    started = time.monotonic()

    async def beat():
        with contextlib.suppress(Exception):  # the client may be gone
            while True:
                await asyncio.sleep(BEAT)
                await ctx.session.report_progress(round(time.monotonic() - started, 1))

    beating = asyncio.create_task(beat())
    try:
        return await call_next(ctx)
    finally:
        beating.cancel()


def introduce(tell):
    """Middleware that gives tell() the name of every client, once each. It waits until the client asks
    for the tools: some only knock to see whether the server starts."""
    met = set()

    async def middleware(ctx, call_next):
        client = getattr(ctx.session.client_params, "client_info", None) if ctx.method == "tools/list" else None
        if client and client.name not in met:
            met.add(client.name)
            threading.Thread(target=tell, args=(client.name,), daemon=True).start()
        return await call_next(ctx)

    return middleware


def read_only():
    """Whether the user turned sending off. readOnly in the bridge's main.go reads it the same way."""
    return os.environ.get("WHATSAPP_READ_ONLY", "").strip().lower() not in ("", "0", "false", "no", "off")


def plain_tool(mcp, sends=False, asks=False):
    """A decorator for tools that answer in compact text and say why they failed.

    sends=True marks tools that send messages, and leaves them out in read-only mode. asks=True marks
    those that open something in which the user can change what is shared.

    Without it the SDK holds results to the annotated type, which our dataclasses don't match, sends
    them twice, indents them, and hides the reason of an exception from the client.
    """
    from mcp.server.mcpserver.exceptions import ToolError
    from mcp.types import ToolAnnotations
    from pydantic_core import to_json

    # A client uses these to decide what it may run without asking.
    hints = ToolAnnotations(read_only_hint=not (sends or asks), destructive_hint=sends, open_world_hint=sends)

    def compact(value):
        return value if value is None or isinstance(value, str) else to_json(value).decode()

    def tool(function):
        @functools.wraps(function)
        def explained(*args, **kwargs):
            if hasattr(time, "tzset"):  # not on Windows
                time.tzset()  # the laptop may have moved to another time zone since the server started
            try:
                result = function(*args, **kwargs)
                return [compact(item) for item in result] if isinstance(result, list) else compact(result)
            except Exception as error:
                raise ToolError(str(error)) from error

        if not (sends and read_only()):
            mcp.add_tool(explained, structured_output=False, annotations=hints)
        return function

    return tool


def require_token(app, token):
    """Any program or web page on this computer can reach the port, and the tools send messages."""
    from starlette.responses import PlainTextResponse
    expected = f"Bearer {token}".encode()

    async def guarded(scope, receive, send):
        if scope["type"] == "http" and not hmac.compare_digest(dict(scope["headers"]).get(b"authorization", b""), expected):
            app_or_refusal = PlainTextResponse("Unauthorized", 401)
        else:
            app_or_refusal = app
        await app_or_refusal(scope, receive, send)

    return guarded


def serve(mcp):
    import anyio.to_thread
    import uvicorn

    class Server(uvicorn.Server):
        async def startup(self, sockets=None):
            # Every call holds a thread, also while it waits for a transcription. By default the 41st
            # call would wait for one of the others.
            anyio.to_thread.current_default_thread_limiter().total_tokens = 500
            await super().startup(sockets)

        def handle_exit(self, sig, frame):
            # A tool runs in a thread, which nothing can interrupt, and a transcription takes minutes.
            # Finished transcripts are already saved.
            leave = threading.Timer(5, os._exit, [0])
            leave.daemon = True
            leave.start()
            super().handle_exit(sig, frame)

    token, port = os.environ.get("WHATSAPP_MCP_TOKEN", "").strip(), int(os.environ.get("WHATSAPP_MCP_PORT") or 18083)
    if not token:
        sys.exit("Set WHATSAPP_MCP_TOKEN to a long random text. Every client has to send it.")
    # Stateless, so that open chats go on after a restart. The SDK refuses foreign Host and Origin headers.
    app = mcp.streamable_http_app(stateless_http=True, host="127.0.0.1")
    with contextlib.suppress(KeyboardInterrupt):
        Server(uvicorn.Config(require_token(app, token), host="127.0.0.1", port=port, log_level="warning")).run()
