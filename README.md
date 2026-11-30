# teams-status

A tiny status page that shows whether I'm on a Microsoft Teams call, for anyone
on the local network to see in a browser, also installable as a PWA app on their phone.

It's one static Go binary with no dependencies and no config file. It runs an
embedded MQTT broker that [teams-for-linux](https://github.com/IsmaelMartinez/teams-for-linux)
publishes to, and serves a live web page that updates the moment the state changes.

```
Laptop                               Server (LAN)
teams-for-linux  ── MQTT :1883 ───▶  teams-status ── HTTP :8080 ──▶ browsers / phones
```

The page shows:

- **On a call** (red), with camera and microphone state when Teams reports them
- Otherwise your Teams presence: Available, Busy, Away, Do not disturb, and so on
- **Offline** when Teams isn't running, and **Status unavailable** when the
  server can't be reached (this is especially useful when running as a PWA).
  The goal is to ensure that nobody sees a stale "On a call" screen.
- A small raw JSON dump (hidden) of everything Teams is reporting, for debugging

## Files

| File | What it is |
|---|---|
| `main.go` | Broker, state store and web server |
| `index.html` | The status page (embedded into the binary) |
| `sw.js` | Service worker for the installable app (embedded) |
| `icon-192.png`, `icon-512.png` | App icons (embedded) |
| `icon.svg` | Editable source for the icons |

## Build

Requires Go 1.22 or newer (only on the machine you're building on).

A nice `build.sh` script generates the `teams-status` binary, ready for deployment onto your server.

Change the GOARCH definition to `GOARCH=arm64` to use it on a Raspberry Pi or any other kind of ARM server.

The result is a single static binary with everything embedded; copy it to the server:

```bash
scp teams-status server:
```

To change the icons, edit `icon.svg`, re-render both sizes, and rebuild:

```bash
rsvg-convert -w 512 -h 512 icon.svg -o icon-512.png   # from librsvg2-bin
rsvg-convert -w 192 -h 192 icon.svg -o icon-192.png
```

Keep icons full-bleed (no transparent corners) with the important part in the
middle 80%, since Android crops them into its own shape.

## Running `teams-status`

### Run as a systemd service

Install the binary somewhere system-wide:

```bash
sudo install -m 0755 teams-status /usr/local/bin/teams-status
```

Create `/etc/systemd/system/teams-status.service`:

```ini
[Unit]
Description=Teams call status page and MQTT broker
After=network-online.target
Wants=network-online.target

[Service]
# HTTP only: serve the page directly on the network
ExecStart=/usr/local/bin/teams-status -listen :8080
# Behind Caddy (HTTPS): only reachable through the proxy
#ExecStart=/usr/local/bin/teams-status -listen 127.0.0.1:8080
# Add -allow-from <laptop-ip> to either line to accept MQTT only from your laptop

Restart=on-failure
RestartSec=5

# Runs as a throwaway unprivileged user; no account to create
DynamicUser=yes

# Hardening: the service needs nothing but the network
NoNewPrivileges=yes
ProtectSystem=strict
ProtectHome=yes
PrivateTmp=yes
PrivateDevices=yes
ProtectKernelTunables=yes
ProtectKernelModules=yes
ProtectControlGroups=yes
RestrictAddressFamilies=AF_INET AF_INET6
RestrictNamespaces=yes
LockPersonality=yes
MemoryDenyWriteExecute=yes
CapabilityBoundingSet=
SystemCallArchitectures=native

[Install]
WantedBy=multi-user.target
```

Uncomment the `ExecStart` line that matches your setup and comment out the
other one. Then enable and start it:

```bash
sudo systemctl daemon-reload
sudo systemctl enable --now teams-status
```

Check that it's running and watch its log:

```bash
systemctl status teams-status
journalctl -u teams-status -f
```

To update, copy the new binary over the old one and restart:

```bash
sudo install -m 0755 teams-status /usr/local/bin/teams-status
sudo systemctl restart teams-status
```

The service keeps no files: state lives in memory and is rebuilt within seconds
of teams-for-linux reconnecting after a restart.

### Run from crontab

If you don't have / don't like systemd, you can add plop the `teams-status` binary
file down somewhere on your machine, and add the following to your crontab:

```
@reboot screen -S teams-status -d -m /home/user/teams-status -listen :8080
```

## Configure teams-for-linux (laptop)

Edit the teams-for-linux config file, creating it if it doesn't exist:

| Install type | Path |
|---|---|
| deb / rpm / AppImage | `~/.config/teams-for-linux/config.json` |
| Snap | `~/snap/teams-for-linux/current/.config/teams-for-linux/config.json` |
| Flatpak | `~/.var/app/com.github.IsmaelMartinez.teams_for_linux/config/teams-for-linux/config.json` |

```json
{
  "mqtt": {
    "enabled": true,
    "brokerUrl": "mqtt://192.168.1.50:1883",
    "topicPrefix": "teams"
  },
  "media": {
    "microphone": { "speakingIndicator": true }
  }
}
```

Replace `192.168.1.50` with the server's address. `speakingIndicator` is
optional; it adds reliable mute/speaking detection. If the file already has
settings, add these blocks alongside them and check the JSON is still valid
(`python3 -m json.tool config.json`), because invalid JSON is ignored silently.

Quit teams-for-linux completely (from the tray icon, or `pkill -f teams-for-linux`)
and start it again.

## Command-line flags

| Flag | Default | Purpose |
|---|---|---|
| `-mqtt` | `:1883` | Address the MQTT broker listens on |
| `-listen` | `:8080` | Address the web page is served on |
| `-prefix` | `teams` | Must match `topicPrefix` in the teams-for-linux configuration file |
| `-allow-from` | *(any)* | Only accept MQTT connections from this IP, e.g. your laptop |

## Deployment Option 1: HTTP only (simplest)

Run the binary on the server:

```bash
./teams-status
```

and open `http://<server-ip>:8080` from any device on the network. That's all, folks!

On an Android phone you can use Chrome's menu → **Add to Home screen** to get
an icon. Over plain HTTP this is only a shortcut: it opens in a regular Chrome
tab with the address bar, and some launchers put a small Chrome badge on the icon.

## Option 2: HTTPS behind Caddy, or some other reverse proxy (recommended for phones)

Browsers only treat a page as an installable app when it's served over HTTPS
with a certificate they trust. With a real domain and Caddy using a DNS
challenge (needed because the server isn't reachable from the internet), point
a name such as `status.example.com` at the server's LAN address and add:

```
status.example.com {
    reverse_proxy localhost:8080
}
```

Then, run the binary so the page is only reachable through Caddy:

```bash
./teams-status -listen 127.0.0.1:8080
```

No extra Caddy settings are needed **if your server is publicly accessible**. If you're like me,
and keep your server off of the internet, you can use one of the Caddy plugins to respond to the
ACME challenge of LetsEncrypt via (for example) the Route53 plugin DNS challenge, which gives you
a fully valid HTTPS certificate without needing to ever put the server online. You will, of course,
also need to set up some local DNS server (like [PiHole](https://pi-hole.net/), or
[Blocky](https://0xerr0r.github.io/blocky/)) to do the name →  IP address mapping.

The live MQQT updates (the events sent from Teams itself) are sent directly to the `teams-status` program
on the HTTP port 1883 (not through Caddy).

On the phone, open `https://status.example.com` in Chrome and choose **Install** (not *Create shortcut*).

### What do you gain by adding HTTPS to the deployment?

- **A real-looking app.** It gets its own entry in the app drawer and the recent-apps
  switcher, and uninstalls like any other app.
- **Full screen display.** No address bar; the system status bar takes on the sign's
  color, turning red when you're on a call.
- **A clean icon.** Your icon fills Android's icon shape, with no Chrome badge.
- **Opens instantly, even offline.** The service worker keeps a copy of the
  page, so the app opens straight away and shows "Status unavailable" if the
  server can't be reached. A pre-existing live status is never cached.
- **A "Keep screen on" feature.** A button that stops the screen from sleeping while the
  app is open, which is useful for an old phone or tablet used as a door sign. Browsers
  only allow this on secure pages.

If you change the icon later, uninstall and reinstall the app, since Android
caches the icon at install time.

## Security

The broker accepts connections from anyone on the network, but:

- **Nobody can control Teams through it.** teams-for-linux accepts remote
  commands (mute, camera, raise hand) on `<prefix>/command`; this broker refuses
  every publish to that MQTT topic, and to anything outside the prefix.
- **Status spoofing is possible** from other devices on the network, which would
  only change what the `teams-status` page shows. To secure this, give your laptop/machine
  a fixed IP and run `teams-status` with `-allow-from <laptop-ip>`.
- **The page is public to your network.** Anyone who can reach the port that `teams-status`
  is serving the HTTP page on can whether you're on a call. Bind it to a specific address or
  firewall the port if the server is accessible from an untrusted network.

## Endpoints

| Path | Returns |
|---|---|
| `/` | The status page |
| `/api/state` | Current state as JSON, one key per MQTT topic |
| `/events` | Server-Sent Events stream with the full state on every change |

`/api/state` is handy for scripts, e.g.
`curl -s http://server:8080/api/state | jq '."in-call".value'`.

## Troubleshooting

- **Page stays on "No status yet".** teams-for-linux isn't reaching the broker.
  Check `brokerUrl`, that teams-for-linux was fully restarted, and that the
  server's firewall allows port 1883. Rejected connections (when `-allow-from` is specified)
  are logged by `teams-status`.
- **"On a call" never appears.** Open *Everything Teams is reporting* at the
  bottom of the page and check the topic names; the page expects `in-call` and
  `status`. Older teams-for-linux versions may use different names.
- **Chrome only offers "Create shortcut".** The page isn't on trusted HTTPS, or
  the icons are missing. Check the certificate in the browser and that both
  `/icon-192.png` and `/icon-512.png` load without errors.
