# Keep it running

The bridge receives messages only while it runs. After a break it catches up on text, but photos and voice notes may be gone from WhatsApp's servers after some weeks.

Link your account once in a terminal first ([README](../README.md#install)). Then stop the bridge with Ctrl+C and let your system start it.

The bridge ends with an exit code that says whether a restart can help:

| Code | Meaning | What to do |
|---|---|---|
| 1 | Something went wrong | The last lines of its output say what. Then start it again |
| 3 | Not linked, or logged out by WhatsApp | Start it in a terminal and scan the QR code |
| 4 | WhatsApp no longer accepts this version | Update it, see below |

If WhatsApp bans the account for a time, the bridge stays offline until the ban is over and says until when. Do not restart it during that time.

## Linux

Save this as `~/.config/systemd/user/whatsapp-bridge.service` and put your own path in both lines:

```ini
[Unit]
Description=WhatsApp bridge
After=network-online.target

[Service]
WorkingDirectory=/full/path/to/whatsapp-bridge
ExecStart=/full/path/to/whatsapp-bridge/whatsapp-bridge
Restart=always
RestartSec=5
RestartPreventExitStatus=3 4

[Install]
WantedBy=default.target
```

```bash
systemctl --user enable --now whatsapp-bridge
```

To keep it running while you are logged out, run `loginctl enable-linger`.

## macOS

Save this as `~/Library/LaunchAgents/whatsapp-bridge.plist` with your own path. The author has no Mac, so please report if something is off.

```xml
<?xml version="1.0" encoding="UTF-8"?>
<!DOCTYPE plist PUBLIC "-//Apple//DTD PLIST 1.0//EN" "http://www.apple.com/DTDs/PropertyList-1.0.dtd">
<plist version="1.0"><dict>
  <key>Label</key><string>whatsapp-bridge</string>
  <key>WorkingDirectory</key><string>/full/path/to/whatsapp-bridge</string>
  <key>ProgramArguments</key><array><string>/full/path/to/whatsapp-bridge/whatsapp-bridge</string></array>
  <key>RunAtLoad</key><true/>
</dict></plist>
```

```bash
launchctl bootstrap gui/$(id -u) ~/Library/LaunchAgents/whatsapp-bridge.plist
```

## Windows

In **Task Scheduler**, create a task that runs `whatsapp-bridge.exe` when you log on, with the `whatsapp-bridge` folder in **Start in**. The author has not tried this either.

## Update

```bash
git pull
cd whatsapp-bridge && go build -o whatsapp-bridge .
```

Then restart the bridge and your assistant, always both: they have to be of the same version.

WhatsApp turns away versions that are too old. If the newest version of this project is refused too, run `whatsapp-bridge/update.sh` (Linux and macOS). It fetches the newest [whatsmeow](https://github.com/tulir/whatsmeow), the library that talks to WhatsApp, and keeps it only if the tests pass. If `git pull` later complains about `go.mod` and `go.sum`, run `git checkout go.mod go.sum` first.

## Back up, or start over

Everything is in the store folder. Stop the bridge before you copy it, and treat the copy like the original: it holds your messages and your login.

To link again, for example with another phone, stop the bridge, remove the device in WhatsApp and delete `whatsapp.db` in the store folder. Your messages are in `messages.db` and stay.

## One server for many sessions

Every open session of your assistant starts its own copy of the Python server, about 45 MB each. If you keep many open, run one for all of them:

```bash
WHATSAPP_MCP_TOKEN="a long random text" uv --directory whatsapp-mcp-server run main.py --http
```

It listens on `http://127.0.0.1:18083/mcp`, on this computer only (`WHATSAPP_MCP_PORT` changes the port), and refuses anyone without the token. In Claude Code:

```bash
claude mcp remove --scope user whatsapp
claude mcp add --scope user --transport http whatsapp http://127.0.0.1:18083/mcp --header "Authorization: Bearer <token>"
```

The settings for voice notes and read-only mode now belong where you start this server, not in your assistant's configuration. With systemd, use a second user service with `Restart=always`, `KillMode=mixed` and the token in an `EnvironmentFile`.

Open sessions carry on after a restart. If it cut a transcription short, asking again picks up where it ended.
