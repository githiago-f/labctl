# labctl

The home lab's admin backend: the login for every lab site, and a JSON API for the lab's own
tasks. Its pages are tabs of [control-pane](https://github.com/githiago-f/control-pane),
described in [panel/](panel/) as a config layer, so changing them means editing JSON.

- **login**: the password is a bcrypt hash in `$HOMELAB_DIR/admin.hash`, set with
  `labctl passwd` (stdin), normally from the desktop via Proton Pass (`lab-rotate`). Changing
  it logs every session out. On lab names the session cookie covers every
  `*.<LAB_DOMAIN>` site; on `https://<LAB_IP>:<ADMIN_IP_PORT>` it is host-only.
- **`/auth/check`**: Caddy's `forward_auth` target (AdGuard and any route with `"login": true`)
  and control-pane's session check.
- **devices**: WireGuard peers (`wg-peer`), with QR codes and config files.
- **settings**: `~/homelab/.env`. Secret values never leave the box, and only keys already in
  the file can be set. Apply re-creates what changed and re-checks AdGuard.
- **tasks**: the ztask board, from every computer's store pushed to the box, as cards in columns (fila,
  fazendo, bloqueado, feito in the last 7 days): drag a card to change its status or its place, click it to edit
  it, `+` to make one; on a phone, hold a card to drag it. The box never writes to a store: a change waits in
  `refs/ztask/inbox` of the store's bare repo (⏳) until that computer's ztask applies it, within a minute when
  it is on. Turn it on there, once: `ztask config set inbox lab` (see [tasks_orders.go](tasks_orders.go)). Only the
  place of the cards is kept here (`$HOMELAB_DIR/ztask/board.json`).
  The board is [SVAR Kanban](https://github.com/svar-widgets/react-kanban) (MIT, [notices](board/THIRD-PARTY-LICENSES.txt)); [board/](board/) only connects it to
  the API. After changing or updating it: `cd board && npm install && npm run build`, and commit what that writes in
  `panel/widgets` and `panel/assets` (the box builds no JavaScript).
- **tv**: the free-to-air channels of the lab's Jellyfin (`$HOMELAB_DIR/iptv`): what is on now, the
  schedule, a monitor, and an importer for the public
  iptv-org catalogue. Everything is taken except the pay-TV restreams listed in
  `iptv/regras.json`, addresses without HTTPS, and the channels, groups and hosts you block. Addresses on
  private networks are never followed when testing. The guide is renewed every 12 h.
  The monitor plays 6 seconds of every channel with the ffmpeg of the `jellyfin` container, as
  Jellyfin does, and wants image and sound: every 6 h when nobody is watching, or with "testar
  agora". A channel that fails two tests in a row (one, when asked by hand) gets another address from the
  catalogue or leaves the TVs, and returns when it plays again.
  Pluto TV's channels reach Jellyfin through `labctl tv-clean` (`TV_CLEAN_URL`): their ad breaks change the
  stream ids and restart the clock, which left the TV stopped. It joins image and sound into one
  stream with a steady clock, without converting anything; the breaks play like the rest.
- **notifications** through the lab's gopush (skipped without it), one topic per subject: `lab-tv` (what the
  monitor changed, and the result of the first round and of those asked by hand), `lab-saude` (a service that stopped or keeps restarting, disk, memory, internet, a
  reboot: told after three minutes, and again when it is over) and `lab-admin` (settings, WireGuard devices,
  password, failed logins, a new LAB_IP). `labctl invite phone work` prints each device's links (single
  use, 15 minutes). Messages about the same thing update one notification. Keys and state: `$HOMELAB_DIR/notify`, root only. It cannot tell that the box is off.
- **sleep**: services that are seldom used stop after a while without requests and start again at the
  next one (`SLEEP`, see [sleep.go](sleep.go)). In the lab: Jellyfin with tv-clean, and gopush. A sleeping service is not a
  health problem; one that cannot wake is.
- **casa**: the house's page ([panel/tabs/casa.json](panel/tabs/casa.json)): cards and charts you arrange by clicking, fed
  by devices over HTTP or MQTT. It is a control-pane *board*, so labctl has no code or API for it: see
  "Measurements from devices", "Modules" and "Boards" in control-pane's README. The modules in
  [panel/modules/](panel/modules/) (`aspirador`, `clima`, `persiana`) are examples and are off; turn one on
  from your own layer, `panel.local/modules/<id>.json`:

      {"enabled": true, "vars": {"URL": "http://127.0.0.1:<port>"}}

  `clima` and `persiana` also need `"mqtt": {"casa": {"url": "mqtt://127.0.0.1:1883"}}` in `panel.local/panel.json`.
  `aspirador` talks to the robot's server, which only takes orders whose `Origin` is its own address: the
  module sends that, after control-pane checked the login and the visitor's Origin. If the robot's server has a
  password, put it in a root-only file and add it to both the source and the action:

      "sources": {"aspirador": {"login": {"url": "${URL}/api/login", "body": {"password": "{password}"}, "passwordFile": "/config/local/aspirador.pass"}}},
      "actions": {"aspirador-ordem": {"login": {…the same…}}}

- `LAB_IP` is kept equal to the box's LAN address (checked every minute).

## API

All of it needs a session; POSTs also need a lab `Origin`. control-pane calls it on loopback
with the visitor's cookie and Origin (`"session": true` sources), so these checks still apply.

| | |
|---|---|
| `GET /api/wireguard` | `{up, peers: [{name, address, publicKey, lastHandshake, transfer}]}` |
| `GET /api/wireguard/config?name=` | `{name, conf, qr}` (qr is SVG) |
| `POST /api/wireguard/add` `{name}` | the new device's `{name, conf, qr}` |
| `POST /api/wireguard/remove` `{name}` | |
| `GET /api/settings` | `[{key, value, secret, set, readonly}]` (secrets have no value) |
| `POST /api/settings` `{values: {KEY: value}, clear: [KEY]}` | `{changed, count}` |
| `POST /api/settings/apply` | `{output}` |
| `GET /api/tasks` | `{tasks: [...], stores: [...], refused: [{store, task, why, ts}]}`: open tasks first by status and priority; `waiting` ones have changes their computer did not apply yet |
| `POST /api/tasks` `{store, id, status, priority, title, description, note, decision, plan}` | changes a task (any of the last seven; texts may be a list of lines); without `id`, `{store, project, title, status, priority, description}` creates one |
| `POST /api/tasks/order` `{column, keys}` | the cards of `next`, `now` or `blocked` from the top, as `store/T-1` |
| `GET /api/tv` | `{installed, ok, unstable, down, checked, guideUpdated, monitor, channels: [{id, name, number, group, url, ok, state, uptime, error, now, next}], groups: [{name, count}], blocked: [{kind, value, name}]}` |
| `GET /api/tv/guide?id=` | `[{start, stop, title, sub, desc}]`, from now on |
| `GET /api/tv/catalog` | what the last import offers: `{total, groups: [{lang, group, count}]}`; with `?lang=&group=`, those channels |
| `POST /api/tv/check` `{}` | starts a test of every channel: `{started}`; follow `monitor` in `GET /api/tv` (`{running, done, testing, finished, ok, total, error, changes: [{time, name, what, ok}]}`) |
| `POST /api/tv/import` `{}` | searches the catalogue: `{added, offered, note}` |
| `POST /api/tv/guide` `{}` | downloads the guide: `{channels, note}` |
| `POST /api/tv/add` `{id}` | `{name, note}` |
| `POST /api/tv/block`, `/api/tv/unblock` `{kind, value}` | kind: `canal` (its id), `grupo` or `host` |

## Run

    go test ./...
    labctl serve     # LISTEN (127.0.0.1:8090), HOMELAB_DIR, WG_DIR, LAB_DOMAIN, ADGUARD_URL, ADMIN_IP_PORT
    docker exec homelab-labctl-1 labctl invite desktop work phone
    labctl tv-clean  # LISTEN (:8097): Pluto TV's channels for Jellyfin, in their own container
    labctl tv-import # what the tv tab's "buscar no catálogo" does
    labctl passwd    # new password on stdin

It is deployed by the home lab setup in
[dev-environment-setup](https://github.com/githiago-f/dev-environment-setup)
(`setup.sh --profile server`). That setup builds it with Docker (host network, NET_ADMIN for
`wg syncconf`) and mounts `panel/` into control-pane.

## License

Copyright (C) 2026 githiago-f

[GNU Affero General Public License v3.0](LICENSE) (AGPL-3.0-only). You may use, change and
share it, but any program that includes it, or a changed version of it, must be published
under the same license with its source code. That also applies when people only use it over
a network (a web service), not only when it is distributed.
