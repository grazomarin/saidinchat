# whatsapp-mcp

Lets your AI assistant read your WhatsApp chats, **including the voice notes**.

Ask "what did I miss in the family group yesterday?" and the answer covers what people said as well as what they typed. Voice notes are turned into text on your own computer. It works with Claude, Codex, Cursor and other assistants that support MCP, the common way to give an assistant tools.

![An invented group chat with three voice notes, and an assistant that lists what is still to do, using details that were only spoken](docs/demo.png)

> [!WARNING]
> **This is an unofficial tool.** WhatsApp and Meta did not make it and have no connection to it. It links to your account the way WhatsApp Web does, but WhatsApp's rules do not allow unofficial clients, and WhatsApp can restrict or ban an account for using one. [What to know before you link your account](#before-you-link-your-account).

## Try it first, without an account

You need [uv](https://docs.astral.sh/uv/getting-started/installation/), which brings its own Python.

```bash
git clone https://github.com/grazomarin/whatsapp-mcp.git
cd whatsapp-mcp/whatsapp-mcp-server
uv run demo/demo.py
```

This prints the invented chat from the picture and transcribes its three voice notes on your computer. The first run downloads about 140 MB of packages and a 1.6 GB speech model, which the real thing needs too.

## Install

There are two parts. The **bridge** connects to WhatsApp as a linked device, like WhatsApp Web, and keeps your messages in a folder on your computer. The **MCP server** gives your assistant tools to read them.

**1. Build and start the bridge.** You need [Go](https://go.dev/dl/), no C compiler.

```bash
cd ../whatsapp-bridge
go build -o whatsapp-bridge .
./whatsapp-bridge
```

On Windows: `go build -o whatsapp-bridge.exe .`, then `.\whatsapp-bridge.exe`.

**2. Link your account.** On your phone, open WhatsApp > **Linked devices** > **Link a device** and scan the QR code in the terminal. WhatsApp then sends part of your history, which can take some minutes. Leave the bridge running until no new `History sync` lines appear.

**3. Connect your assistant.** Use the full path to the `whatsapp-mcp-server` folder.

Claude Code:

```bash
claude mcp add --scope user whatsapp -- uv --directory /full/path/to/whatsapp-mcp-server run main.py
```

Codex:

```bash
codex mcp add whatsapp -- uv --directory /full/path/to/whatsapp-mcp-server run main.py
```

Claude Desktop (**Settings > Developer > Edit Config**) and Cursor (`~/.cursor/mcp.json`): add this entry to the ones you have.

```json
{
  "mcpServers": {
    "whatsapp": {
      "command": "uv",
      "args": ["--directory", "/full/path/to/whatsapp-mcp-server", "run", "main.py"]
    }
  }
}
```

If the app does not find `uv`, write its full path (`which uv`, on Windows `where uv`). On Windows, write each `\` in a path as `\\`. Then restart the app.

**4. Ask something.**

- "Read today's chat with Nina and tell me what I still have to do."
- "What did people decide in the football group this week?"
- "Find the voice note where Theo said how much the deposit is."

The bridge must keep running to receive new messages. [Start it with your computer](docs/keep-it-running.md).

## Before you link your account

- **Your account can be restricted or banned, for a time or for good.** WhatsApp makes no exception for personal or read-only use. Most bans that people report follow bulk messages, messages to strangers or automation on a new number, but some people report being locked out after only linking. Do not link a number you cannot afford to lose.
- **Some chats may be missing.** When someone turns on WhatsApp's "Restricted chat" setting, linked devices are shut out of that chat, and this tool cannot tell you that messages are missing.
- **Your assistant sees what it reads.** The messages it opens go to the company behind its model, including what other people wrote to you.
- **Messages can try to give your assistant orders.** Nobody has a complete defence against that. If you only want to read, turn sending off with `WHATSAPP_READ_ONLY=1`, and otherwise let your assistant ask before it sends.
- **The copy on your computer is not encrypted.** It keeps messages that disappeared in WhatsApp or were deleted there. Your assistant sees deleted ones marked as deleted.

[SECURITY.md](SECURITY.md) says what is stored where, and how to report a problem.

## Tools

| Tool | What it does |
|---|---|
| `read_chat` | One chat for a day or a time range, oldest first, voice notes as text |
| `list_messages` | Search messages, captions and transcripts, by person, chat and time |
| `list_chats`, `get_chat` | Your chats, with their last message |
| `search_contacts` | People by name or number, also those you have no chat with |
| `get_direct_chat_by_contact`, `get_contact_chats`, `get_last_interaction` | Where and when you last talked to someone |
| `get_message_context` | What was said before and after a message |
| `transcribe_message`, `transcribe_chat` | Voice notes only |
| `download_media` | Save a photo, video or document and return its path |
| `send_message`, `send_file`, `send_audio_message` | Send. Left out with `WHATSAPP_READ_ONLY=1` |

`read_chat` also works in a terminal, without an assistant:

```bash
uv --directory whatsapp-mcp-server run read_chat.py "Lisbon trip" --day yesterday
```

## Settings

Environment variables. Those marked * must be the same for the bridge and the MCP server.

| Variable | Default | |
|---|---|---|
| `WHATSAPP_READ_ONLY` * | off | `1` turns every kind of sending off |
| `WHATSAPP_STORE` * | `whatsapp-bridge/store` | Full path of the folder for messages, media and login |
| `WHATSAPP_BRIDGE_PORT` * | `8090` | Local port of the bridge |
| `WHATSAPP_EAGER_DOWNLOAD` | on | Save photos, voice notes and files as they arrive, except view-once ones and those in channels. WhatsApp deletes them from its servers after some weeks |
| `WHATSAPP_EAGER_MAX_MB` | `100` | Do not save larger files by themselves |
| `WHATSAPP_TRANSCRIBE_LANG` | any | One language (`es`), or a few to choose from (`es,en`) |

More on [voice notes and languages](docs/voice-notes.md).

## Which systems

The author uses it every day on Linux. On macOS and Windows, the build and the tests run automatically for every change, but nobody has reported daily use yet. [Tell me how it goes](https://github.com/grazomarin/whatsapp-mcp/issues). Transcription needs macOS 14 or later on Apple silicon, 64-bit Windows on Intel or AMD, or Linux. On other machines, everything else works.

## When something does not work

- **`read_chat` says the bridge is DOWN:** start it in a terminal. It says there what is wrong.
- **"WhatsApp rejected this build as outdated":** [update the bridge](docs/keep-it-running.md#update).
- **WhatsApp logged the device out:** start the bridge in a terminal and scan the QR code again. Your stored messages stay.
- **"The bridge and this server do not share the same store folder":** set `WHATSAPP_STORE` to the same full path for both, or for neither. After an update, restart both.
- **Old messages are missing:** WhatsApp sends a new linked device only part of the history.
- **"No audio available" for a voice note:** it is no longer on WhatsApp's servers. The bridge saves new ones as they arrive.

## Licence

[MIT](LICENSE). Not made, supported or approved by WhatsApp or Meta. WhatsApp is a trademark of its owner.
