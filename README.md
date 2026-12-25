<h1><picture><source media="(prefers-color-scheme: dark)" srcset="docs/logo-dark.svg"><img src="docs/logo.svg" width="40" align="absmiddle" alt=""></picture> saidinchat</h1>

Let your AI agent read the WhatsApp chats you pick, including the voice notes, which get turned into text on your own computer.

> [!NOTE]
> **This is an unofficial tool.** WhatsApp and Meta didn't make it and have nothing to do with it. It links to your account the way WhatsApp Web does, but their rules don't allow unofficial clients, so there's some risk to your account. Please read [what to know first](#before-you-link-your-account) before you link yours.

<picture>
  <source media="(max-width: 600px)" srcset="docs/demo-phone.png">
  <img src="docs/demo.png" alt="On the left, a WhatsApp chat in which a bike shop owner explains in three voice notes what she wants on her website, and changes her mind about the colour. On the right, Claude Code reads that chat and answers with four tasks, notes that the blue stays, and names one thing to ask her.">
</picture>

You ask in the agent you already use, so there's no new app to open. The chat is made up, but the answer is a real one from Claude Code, it's just shortened.

The reason I made this is because of the chats where somebody tells you what they need from you, like a technical group chat or a chat with a client. So let's say your client sends you voice notes about what they want on their website, and you don't feel like going through all of that and then trying to translate it yourself into viable criteria for your AI agent. It's much better to have a good transcription model that feeds straight into your agent, so you can discuss it right there and never leave the conversation.

It's also much easier to give your agent updates, since you can just point at the same chat again and it will see the latest messages.

It even works on that one person in the group who only sends 5-minute voice notes. You still have to answer them though.

## Try it first, without an account

You can see it work before you link anything. You need [uv](https://docs.astral.sh/uv/getting-started/installation/), which brings its own Python.

```bash
git clone https://github.com/grazomarin/saidinchat.git
cd saidinchat/whatsapp-mcp-server
uv run demo/demo.py
```

This prints the chat from the picture and transcribes its three voice notes on your computer. The first run downloads about 140 MB of packages and a 1.6 GB speech model, which you'd need for the real thing anyway.

## How it works

There are two parts, and both run on your computer. The **bridge** connects to WhatsApp as a linked device, like WhatsApp Web, and saves the messages of the chats you pick in a folder. The **MCP server** is the part your agent talks to. When you ask about a chat, it reads the messages from that folder and gives them to your agent in order, with the voice notes as text. It works with Claude, Codex, Cursor and other agents that support MCP, which is the common way to give an agent tools.

A voice note is transcribed the first time your agent reads it. The text is then saved next to the message, so it only has to be done once, and you can search for something that was only ever said out loud.

It's also fine if people mix languages. My own notes usually start off in Azerbaijani and continue in English, so I tried a few speech models on them. [Voice notes and languages](docs/voice-notes.md) has the one I ended up with and when it makes sense for you.

When your agent reads a chat, the answer starts with whether the bridge is connected and when the last message came in. The reason it does that is because otherwise your agent could tell you that nobody wrote today, when really the bridge has been off since yesterday.

## Install

**1. Build and start the bridge.** You need [Go](https://go.dev/dl/) 1.26 or newer, but no C compiler, and [uv](https://docs.astral.sh/uv/getting-started/installation/) for step 3. If you skipped the demo, run `git clone https://github.com/grazomarin/saidinchat.git` and `cd saidinchat/whatsapp-mcp-server` first. Then:

```bash
cd ../whatsapp-bridge
go build -o whatsapp-bridge .
./whatsapp-bridge
```

On Windows it's `go build -o whatsapp-bridge.exe .` and then `.\whatsapp-bridge.exe`. If you only want your agent to read, start the bridge with sending turned off. That's explained at the end of step 3.

**2. Link your account.** A page with a QR code opens in your browser. On your phone, open WhatsApp > **Linked devices** > **Link a device** and scan it. The page then shows whose account it is and asks which of your chats your agent can read. Only those stay on your computer. WhatsApp only sends part of your history, and that can take a few minutes, but you don't have to wait for it.

If the computer has no browser, like a server, the bridge asks for your phone number in the terminal and gives you a code to type on your phone.

**3. Connect your agent.** The page has the finished commands for Claude Code, Codex and other agents, with the right folder already filled in. Leave the bridge running, paste them into a second terminal and start your agent. The page tells you when it's connected, and then you can close it.

<details>
<summary>The commands without the page</summary>

Use the full path to the `whatsapp-mcp-server` folder. The first command downloads what the server needs, so your agent doesn't have to wait for it the first time. After that, run the one for your agent.

```bash
uv --directory /full/path/to/whatsapp-mcp-server sync
claude mcp add --scope user whatsapp -- uv --directory /full/path/to/whatsapp-mcp-server run main.py
codex mcp add whatsapp -- uv --directory /full/path/to/whatsapp-mcp-server run main.py
```

</details>

<details>
<summary>Claude Desktop and Cursor</summary>

Add this entry to the ones you have. In Claude Desktop, the file is under **Settings > Developer > Edit Config**. For Cursor, it's `~/.cursor/mcp.json`.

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

To turn sending off here, add `"env": {"WHATSAPP_READ_ONLY": "1"}` after the `args` line, with a comma in between.

If the app doesn't find `uv`, write its full path (`which uv`, or `where uv` on Windows). On Windows, write each `\` in a path as `\\`. Then restart the app.

</details>

<details>
<summary>Only reading, with every kind of sending turned off</summary>

The setting has to be on in both parts. If the bridge is running, stop it with Ctrl+C first, and start it again like this. If you already added the server, remove it first with `claude mcp remove whatsapp` or `codex mcp remove whatsapp`.

```bash
WHATSAPP_READ_ONLY=1 ./whatsapp-bridge
claude mcp add --scope user whatsapp --env WHATSAPP_READ_ONLY=1 -- uv --directory /full/path/to/whatsapp-mcp-server run main.py
codex mcp add whatsapp --env WHATSAPP_READ_ONLY=1 -- uv --directory /full/path/to/whatsapp-mcp-server run main.py
```

In PowerShell, run `$env:WHATSAPP_READ_ONLY = "1"` before you start the bridge. When it worked, the bridge says at the start that sending is off, and your agent has no `send_message` tool.

</details>

**4. Ask something.** For example, "Read today's chat with Nora and turn it into a task list." If you skipped the demo, the first voice note also downloads the 1.6 GB speech model, so that answer takes a while.

The bridge has to keep running to receive new messages, so you'll probably want to [start it with your computer](docs/keep-it-running.md).

## Choose what your agent can read

You pick the chats once, right after linking. Your agent can only read those and only send to those. The messages of all other chats get deleted from your computer, and what comes in there later isn't saved either. The bridge just remembers what each chat is called, and for its last 50 messages who wrote them and when, but not what they say, so that you can still add the chat later.

If you want to add a chat later, just ask your agent about it, for example "What did Nora write last?". It tells you that it doesn't get that chat and offers to add it. If you say yes, the same list opens in your browser with that chat already ticked, and you confirm it there. You can also say "I want to add another chat to saidinchat", or that you want to take one out. Your agent can only ask, it doesn't get to pick. An agent that's allowed to run commands or use your browser could get around that, so keep an eye on what it does.

You can also open the list yourself. Run this in the `whatsapp-bridge` folder, and the bridge can keep running while you do it:

```bash
./whatsapp-bridge chats
```

On Windows it's `.\whatsapp-bridge.exe chats`. When you add a chat, the bridge asks your phone for about its last 50 messages, so both have to be online for that. When you take one out, its messages get deleted from your computer, and you can't undo that. You could add the chat again, but then you'd only get those 50 or so back, and none that disappeared or got deleted in WhatsApp in the meantime.

You can also share everything, including the chats that start later. That's what **Pick all** does.

Someone new who writes to you isn't in there until you add them, and your agent can't write to a new number either. If you need that, pick all.

## Before you link your account

WhatsApp can restrict or ban your account for using an unofficial tool, even if you only read. I use this on my own account and nothing has happened to it so far, and the developer of the library it's built on says that [just using a bridge like this shouldn't cause a ban](https://docs.mau.fi/bridges/go/whatsapp/authentication.html). Most of the bans that people report came after bulk messages, messages to strangers or automation on a new number. A few people say it happened to them with normal use, and nobody outside WhatsApp knows the odds. So don't link a number you can't afford to lose.

Your agent sees the messages it reads, and so does the company behind its model. That includes what other people wrote to you, so only [pick the chats](#choose-what-your-agent-can-read) where you're fine with that.

Anyone who can message you could also try to put instructions for your agent into a message, and nobody has fully solved that yet. If you only want to read, turn every kind of sending off, which is one of the options under [step 3](#install). If you do want to send, have your agent ask you before it does.

The copy on your computer isn't encrypted. It also keeps messages that disappeared or got deleted in WhatsApp. Your agent sees the ones that were deleted for everyone, marked as deleted. If you use "Delete for me" on your phone, this copy doesn't notice.

[SECURITY.md](SECURITY.md) says what is stored where, and how to report a problem.

## Tools

You don't have to call these yourself. You ask in plain words, and your agent picks the one it needs.

| Tool | What it does | You could ask |
|---|---|---|
| `read_chat` | reads one chat for a day or a time range, oldest first, with voice notes as text | "What did we decide in the backend group this week?" |
| `list_messages` | searches messages, captions and transcripts by person, chat and time | "Find the voice note where Nora talked about the booking form." |
| `list_chats`, `get_chat` | lists the chats you picked with their last message | "Which chats had something new today?" |
| `search_contacts` | finds people by name or number. If you share all chats, also those you have no chat with | "Do I have Nora's number?" |
| `get_direct_chat_by_contact`, `get_contact_chats`, `get_last_interaction` | finds where and when you last talked to someone | "When did I last talk to Nora?" |
| `get_message_context` | shows what was said before and after a message | "What was that about?" |
| `choose_chats` | opens the list in your browser where you pick the chats it gets | "I want to add another chat to saidinchat." |
| `transcribe_message`, `transcribe_chat` | transcribes voice notes only | "Transcribe the last voice note from Nora." |
| `download_media` | saves a photo, video or document and returns its path | "Save the PDF that Nora sent." |
| `send_message`, `send_file`, `send_audio_message` | sends. They're left out with `WHATSAPP_READ_ONLY=1` | "Tell Nora that the new form is online." |

`read_chat` also works in a terminal, without an agent. From the `saidinchat` folder:

```bash
uv --directory whatsapp-mcp-server run read_chat.py "Nora" --day yesterday
```

## What it can't do

It only has what WhatsApp gives to a linked device. A new device gets only part of your history, so older messages will be missing. And when someone turns on WhatsApp's "Restricted chat" setting, linked devices are shut out of that chat, and the tool can't tell you that something is missing there. View-once messages may not show up at all.

WhatsApp also deletes photos and voice notes from its servers after some weeks. The bridge saves new ones as they arrive, but an old voice note may be gone by the time you ask for it.

The transcripts can have mistakes too, for example in names or in clips of a few seconds. So listen to the note yourself before you do something important because of it.

I use it on Linux, so that's where it's tested for real:

| System | Status |
|---|---|
| Linux | This is what I use it on |
| macOS | It builds and the tests pass, but I haven't heard from anyone who uses it there yet. On Apple silicon it needs macOS 14 or later. Intel Macs can't transcribe |
| Windows | Same as macOS. Transcription needs 64-bit Intel or AMD |

If you try it on a Mac or on Windows, [tell me how it goes](https://github.com/grazomarin/saidinchat/issues). On machines that can't transcribe, everything else still works.

## When something fails

| What you see | What to do |
|---|---|
| `read_chat` says the bridge is DOWN | Start it in a terminal. It says there what's wrong |
| "WhatsApp rejected this build as outdated" | [Update the bridge](docs/keep-it-running.md#update) |
| Your agent can't find a chat, or can't send to it | You may not have [picked it](#choose-what-your-agent-can-read). Ask your agent to open the list of chats |
| WhatsApp logged the device out | Start the bridge in a terminal and link it again. Your stored messages and the chats you picked stay |
| "The bridge and this server do not share the same store folder" | Set `WHATSAPP_STORE` to the same full path for both, or for neither. After an update, restart both |
| "No audio available" for a voice note | The reason is in the same answer. Either the bridge isn't running, or the voice note is no longer on WhatsApp's servers |

<details>
<summary>Settings</summary>

These are environment variables. For the bridge, put them in front of the command that starts it. For your agent, add `--env NAME=value` when you add the server, like in the read-only example in [step 3](#install). The ones marked * have to be the same for both.

| Variable | Default | |
|---|---|---|
| `WHATSAPP_READ_ONLY` * | off | `1` turns every kind of sending off |
| `WHATSAPP_STORE` * | `whatsapp-bridge/store` | Full path of the folder for messages, media and login |
| `WHATSAPP_BRIDGE_PORT` * | `8090` | Local port of the bridge |
| `WHATSAPP_LINK` | browser | `terminal` links in the terminal, without opening a page |
| `WHATSAPP_EAGER_DOWNLOAD` | on | `off` turns it off. Save photos, voice notes and files as they arrive, except view-once ones and those in channels. WhatsApp deletes them from its servers after some weeks |
| `WHATSAPP_EAGER_MAX_MB` | `100` | Do not save larger files by themselves |
| `WHATSAPP_TRANSCRIBE_LANG` | any | One language (`es`), or a few to choose from (`es,en`) |

</details>

## Your responsibility

You run this yourself, so how you use it is on you. That includes WhatsApp's terms and the privacy of the people you talk to.

## License

MIT, see [LICENSE](LICENSE). Not affiliated with or endorsed by WhatsApp or Meta. WhatsApp is a trademark of its owner.
