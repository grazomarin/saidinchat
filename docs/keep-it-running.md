# Keep it running

The bridge receives messages only while it runs. After a break it catches up on text, but photos and voice notes may be gone from WhatsApp's servers after some weeks.

Link your account once in a terminal first ([README](../README.md#install)). Then stop the bridge with Ctrl+C and let your system start it.

The bridge ends with an exit code that says whether a restart can help:

| Code | Meaning | What to do |
|---|---|---|
| 1 | Something went wrong, such as a full disk | The last lines of its output say what. Then start it again. WhatsApp sends again what couldn't be saved |
| 3 | Not linked, or logged out by WhatsApp | Start it in a terminal and link it again |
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
# To turn every kind of sending off:
# Environment=WHATSAPP_READ_ONLY=1

[Install]
WantedBy=default.target
```

```bash
systemctl --user enable --now whatsapp-bridge
```

To keep it running while you are logged out, run `loginctl enable-linger`.

## macOS

Save this as `~/Library/LaunchAgents/whatsapp-bridge.plist` with your own path. If the bridge stops because of a problem, macOS starts it again, at most every ten minutes. It doesn't keep the output, so if the bridge won't stay up, start it in a terminal to see why. I don't have a Mac, so please tell me if something is off.

```xml
<?xml version="1.0" encoding="UTF-8"?>
<!DOCTYPE plist PUBLIC "-//Apple//DTD PLIST 1.0//EN" "http://www.apple.com/DTDs/PropertyList-1.0.dtd">
<plist version="1.0"><dict>
  <key>Label</key><string>whatsapp-bridge</string>
  <key>WorkingDirectory</key><string>/full/path/to/whatsapp-bridge</string>
  <key>ProgramArguments</key><array><string>/full/path/to/whatsapp-bridge/whatsapp-bridge</string></array>
  <key>RunAtLoad</key><true/>
  <key>KeepAlive</key><dict><key>SuccessfulExit</key><false/></dict>
  <key>ThrottleInterval</key><integer>600</integer>
</dict></plist>
```

```bash
launchctl bootstrap gui/$(id -u) ~/Library/LaunchAgents/whatsapp-bridge.plist
```

To turn sending off, add this line before the last one: `<key>EnvironmentVariables</key><dict><key>WHATSAPP_READ_ONLY</key><string>1</string></dict>`.

## Windows

In **Task Scheduler**, create a task that runs `whatsapp-bridge.exe` when you log on, with the `whatsapp-bridge` folder in **Start in**. Then change three defaults that would stop it: under **Conditions**, clear both boxes about battery power, and under **Settings**, clear **Stop the task if it runs longer than** and set it to restart if it fails. I haven't tried this one either.

To turn sending off for a bridge that Windows starts, run `setx WHATSAPP_READ_ONLY 1` once and log in again.

## Update

On Linux and macOS:

```bash
git pull
cd whatsapp-bridge && go build -o whatsapp-bridge .
```

On Windows, stop the bridge first, because a running program can't be replaced:

```powershell
git pull
cd whatsapp-bridge
go build -o whatsapp-bridge.exe .
```

Then restart the bridge and your assistant, always both: they have to be of the same version.

WhatsApp turns away versions that are too old. If the newest version of this project is refused too, run `whatsapp-bridge/update.sh` (Linux and macOS). It fetches the newest [whatsmeow](https://github.com/tulir/whatsmeow), the library that talks to WhatsApp, and keeps it only if the tests pass. On Windows, run `go get go.mau.fi/whatsmeow@latest` and `go mod tidy` in the `whatsapp-bridge` folder, then build again. If `git pull` later complains about `go.mod` and `go.sum`, run `git checkout whatsapp-bridge/go.mod whatsapp-bridge/go.sum` in the project's folder first.

## Back up, or start over

Everything is in the store folder. Stop the bridge before you copy it, and treat the copy like the original: it holds your messages and your login.

To link again, for example with another phone, stop the bridge, remove the device in WhatsApp and delete `whatsapp.db` in the store folder. Your messages and the chats you picked are in `messages.db` and stay. The number has to be the same one, because a store only takes the messages of one account. To switch to another account, stop the bridge, rename the store folder and start it again.

## Use two accounts

Each account needs a bridge with a store folder and a port of its own. Start the second one like this:

```bash
WHATSAPP_STORE="$HOME/whatsapp-second" WHATSAPP_BRIDGE_PORT=8091 ./whatsapp-bridge
```

In PowerShell, run `$env:WHATSAPP_STORE = "$HOME\whatsapp-second"` and `$env:WHATSAPP_BRIDGE_PORT = "8091"` before you start the bridge.

Put the same two settings in front of `./whatsapp-bridge chats` when you want to change which chats of that account are shared.

The commands on its page already include both settings. You only have to change the name `whatsapp` to another one, such as `whatsapp-second`, because your agent already uses the first.

## One server for many sessions

Every open session of your assistant starts its own copy of the Python server, about 70 MB each. If you keep many open, run one for all of them:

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
