# Contributing

Bug reports, fixes and reports from macOS and Windows are welcome. For a larger change, open an issue first, so that nobody works in vain.

**Never put real messages, names, phone numbers or files from your store folder into an issue, a test or a commit.** Tests use invented people and numbers such as `15550001`.

```bash
cd whatsapp-bridge && go vet ./... && go test ./...
cd whatsapp-mcp-server && uv run python -m unittest
```

No test needs a WhatsApp account. `uv run demo/demo.py` in `whatsapp-mcp-server` gives you an invented chat to try things on.

- Write the test for a changed behaviour first.
- The bridge and the server share a few things: the store folder, the port, the token file, the read-only setting and the tables. Change both sides together.
- To try the bridge without touching your own data, set `WHATSAPP_STORE` to an empty folder and `WHATSAPP_BRIDGE_PORT` to a free port.
