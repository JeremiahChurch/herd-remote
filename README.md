# herd-remote

A tiny phone-friendly web control surface for [herdr](https://herdr.dev) sessions, on both
herdr-core (the `hc` server behind the Herdr desktop app) and herdr classic (the `herdr` TUI
server).

Spawn a new agent session in any folder, see which sessions are **idle / working /
blocked**, read a session's screen, and do the minimal interactions that matter from
your phone: approve/deny a prompt, interrupt a hang, `/clear`, send a prompt, rename,
or kill a session. Built for the case where you're away from the keyboard and a Codex,
Claude, Hermes, or Muse session is stuck waiting on you.

It's a single Go binary that shells out to the `hc` and `herdr` CLIs (and the `herd-spawn`
helper). No daemon of its own beyond an HTTP server; herdr does the work.

## Two backends: herdr-core and herdr classic

Both servers can run on the same machine at once, and herd-remote shows both.

- **Session list** - one list. Each card carries a `core` (herdr-core) or `classic` tag, plus
  the machine for a remote session. herdr-core lists its own connected machines (`hc machine
  ls`); their terminals are addressed `machine/t7`. A server that is down only adds a warning
  line, so the other one's sessions stay visible.
- **What counts as a session** - on herdr-core, a live terminal running an agent: one that
  reports its status (Claude reports as `claude-code`), or a known agent program. A terminal
  whose agent exited back to its shell drops off the list.
- **Detail view** - works the same on both. On herdr-core:
  - read is `hc read`, screen only. `hc read` has no color output, so herdr-core sessions show
    plain text. Reading history from a full-screen agent would scroll it under someone typing in
    the desktop app, so herd-remote never asks for history there.
  - prompt is `hc send --force` (it answers a dialog you are looking at; hc still waits for an
    unsent draft in the desktop app).
  - keys go through `hc keys` with the same server-side allowlist. herdr-core also gets
    **Shift+Tab** in the key picker: hc sends a real back-tab, so it cycles Claude's permission
    mode, which herdr classic cannot.
  - rename types the agent's own `/rename` (refused while busy) and sets the terminal label
    `herd.name`. The desktop app's tab shows the agent's title, so it follows the rename.
  - kill is `hc kill` then `hc rm`, so no finished terminal is left behind.
- **Spawn** - a **Runs in** picker chooses herdr-core (the default) or herdr classic, and the
  machine row lists that backend's machines. herdr-core spawns run
  `hc run --bg --no-parent --cwd <dir> [--on <machine>] [--name <name>]` with explicit
  commands, since shell aliases like `ccd` are not available there:
  `claude --dangerously-skip-permissions [--model M] [--name <label>]` and
  `codex --yolo --no-daemon --no-alt-screen [-m M] [-c model_reasoning_effort=E]`. Like the desktop app's own tabs, the
  agent runs inside your login shell (so your PATH applies) and the shell stays open after the
  agent exits. Each spawn carries a fresh `herdr.space` label: a bare `hc run` terminal stays
  hidden in the Herdr desktop app, and the label makes the app open a new space for it, named
  after the folder. herdr-core spawns Claude and Codex; Hermes and Muse stay on herdr classic.
  Pick herdr classic for boxes that only run it (the R740 dev boxes). That picker passes
  `herd-spawn --classic`, so it stays on classic when the helper defaults to core.
- **Resume** follows the Runs in choice for Claude and Codex; Hermes and Muse resume on herdr
  classic.

## Push alerts

herd-remote can tell your phone, through a Home Assistant webhook, when an agent needs you or
finishes a turn.

- **Needs you** - a session turns blocked (a permission prompt or a question), or reports an
  error on herdr-core, and stays that way for 3 seconds.
- **Finished** - a session leaves working for idle or done and stays out of working for 8
  seconds, so a pause between tool calls is not a finish. One alert per turn: the next one needs
  a fresh working spell. A rename from the phone runs as a short turn of its own and sends nothing.
- herdr-core is followed live through `hc events`. herdr classic has no event stream, so it is
  read from the 5-second listing the name sync uses; a turn shorter than that is still caught
  when herdr marks it `done` (finished and not looked at yet), but not when someone was watching
  the pane.
- Sessions open when the server starts send nothing until they change. herd-remote's own test
  sessions (named `hrtest-*`) never alert.

Each alert is a JSON POST to the URL in `~/.config/herd-remote/ha_webhook_url` (mode 0600; the
URL is never logged):

```json
{"title": "<session name> needs you",
 "message": "<machine>, <folder>\n<the agent's status note, or the last line or two on screen>",
 "url": "http://10.10.69.99:8787/?b=hc&id=t7",
 "tag": "herd-hc-t7"}
```

The title ends in `needs you` or `finished`. The link opens that session's detail view (after
the login page, if the phone is logged out). The tag names the session (`herd-hc-t7`; a remote or
herdr classic session adds a short hash so two never share one), so a newer alert for it can
replace the older one on the phone. With no webhook file, alerts are off and everything else
runs. The bell in the session list header turns alerts off and on for the server (it writes or
removes `~/.config/herd-remote/alerts_off`); `HERD_REMOTE_ALERTS=0` turns them off for good.

## What it does

- **Session list** - every agent-bearing pane, colored by status, blocked ones first
  (blocked pulses red). Auto-refreshes.
- **Search and sort** - the box above the list matches the herdr name, the agent's own
  session name (a Claude `/rename` or ai-title, a Codex thread name, read from the pane's
  terminal title), the folder, the agent and the machine. The picker beside it orders cards
  inside each status section by sidebar order (default), recent activity, name or folder,
  and the phone remembers the choice.
- **Name sync** - a herdr panel follows its agent's session name. Claude, Codex and Muse
  write that name into the terminal title, so a `/rename` typed in the agent relabels the
  herdr workspace, agent and pane within about 10 seconds (herdr only takes lowercase slugs for
  agent names, so the agent label reads `my-task` where the workspace says `My task`). Only a
  change counts: panels
  open when the server starts keep their names until their agent's name next changes, and a
  name typed straight into herdr stays until then too. A workspace holding more than one
  agent keeps its own name. Automatic names count as changes too: a Codex thread's
  generated name, or a Claude session's ai-title when it was started without a name, relabel
  the panel. A Claude started by herd-spawn keeps its label, because `--name` outranks
  the ai-title. Hermes keeps its `/title` out of the terminal title, so herdr
  cannot see it. Turn the sync off with `HERD_REMOTE_NAME_SYNC=0`.
- **Rename (✎)** renames the session itself: it types the agent's own command
  (`/rename <name>` for Claude, Codex and Muse, `/title <name>` for Hermes) and labels the
  herdr panel at the same time. A working or blocked session is refused, so the command
  never queues behind a turn or answers a question. If herdr's labels fail twice after the
  session took the name, the phone says so rather than reporting a full rename.
- **Detail view** - live scrollback (last ~50 lines, polled) plus control buttons:
  - `Enter` (approve default), `Esc` (deny/cancel), `C-c` (kick a hang)
  - `▲ ▼` to navigate a Codex approval menu, `y` / `n` / `1` `2` `3` for direct answers
  - `/clear`, free-text prompt box, rename, and close (kill).
  - a **command / key picker** (dropdown) for less-common inputs (`/compact`, `/context`,
    `/usage`, `Space`, `Tab`, `Backspace`) so the button grid stays small. Its
    contents follow the agent: Hermes gets `/queue`, `/steer`, `/busy queue`,
    `/compress`, and `/reasoning <level>` in place of the Claude/Codex set. Codex gets
    its own set too (see Codex notes).
  - a **Queue** button beside Send on Hermes sessions. It sends `/queue <your text>`,
    which hands Hermes the prompt for its next turn instead of interrupting the one
    already running - the phone equivalent of not talking over it.
  - scrollback reads `--source recent`, so you can scroll well past the visible screen.
  - a **⧉ Copy** toggle freezes the scrollback into a plain read-only textarea (native,
    well-behaved mobile text selection) and **pauses polling** so nothing shifts under your
    finger while you select. Tap **✓ Done** to return to the live colored view.
  - the agent's full-width input-box rules (`───`/`━━━`) are collapsed to a short divider
    so the prompt line stays near the bottom instead of wrapping off-screen on a phone.
- **Spawn** - optional session name, pick a folder under `$HOME` (filterable), optional
  first prompt, and a **model dropdown that also picks the agent** (Claude: Opus/Sonnet/
  Fable/Haiku via Claude Code's aliases, which always resolve to the newest model in
  each family; Codex: read live from codex's own `~/.codex/models_cache.json`, plus a
  reasoning-effort picker with that model's levels; Hermes: one entry, since it reads
  model and reasoning from `~/.hermes/config.yaml`; Muse: read live from Muse's own
  model catalog in `~/.local/share/muse/model-catalog/`, plus an effort picker with that
  model's levels). New models appear without a herd-remote release. One **Launch** button, tinted
  to the chosen agent. The spawn name is passed to Claude's own `--name` so it shows
  inside Claude too, not just in herdr. After spawning it jumps straight into the new
  session and clears the form.
- **Resume** - lists past sessions read straight from disk (Claude
  `~/.claude/projects/*/<uuid>.jsonl`, titled by its `/rename` name (`custom-title`),
  else the `ai-title` record, else its last prompt; Codex
  `~/.codex/session_index.jsonl`, with folder and last activity from each thread's
  rollout file; Hermes `~/.hermes/state.db`, minus cron runs; Muse
  `~/.local/share/muse/session-index.db`, minus empty, forked and subagent sessions),
  most-recent first, filterable by folder/name/prompt and by a **Claude / Codex / Hermes / Muse**
  segmented toggle. The list holds the ~200 most recent sessions; paste a session id (or
  a whole `claude --resume <id>` command, or an id prefix of 8+ characters) into the
  filter to find any session on disk, however old. Tap one to relaunch it (`claude --resume <id>` / `codex resume <id>` /
  `hermes --resume <id>` / `muse resume <id>`) in a fresh herdr workspace, in the folder
  the session ran in.

## Remote machines

herdr 0.9 can save SSH machines (`herdr machine add <ssh-host> --label "Shop PC"`).
herd-remote picks up every **enabled** saved machine on its own - no config here.

- **Session list** shows sessions from this box and every saved machine. A remote
  session carries a yellow machine tag (local ones carry none). If a machine doesn't
  answer within a few seconds its sessions are left out and a "unreachable" line says so,
  so an offline machine never blanks the list.
- **Detail view** works the same on a remote session: scrollback, keys, prompts, rename
  and kill all go through `herdr --machine <id> ...`, over herdr's own SSH link.
- **Spawn** gets a Local / <machine> picker once a machine is saved. Picking a machine
  lists that machine's folders and launches with that machine's own `herd-spawn`. Both go
  over plain `ssh <target>` (herdr doesn't forward helper scripts), so the machine needs
  `~/.local/bin/herd-spawn` and an SSH key this box can use non-interactively. The Launch
  button flags an agent CLI the machine doesn't appear to have.
- **Resume** is local only: it reads this box's session files.

Pane and workspace ids are per herdr server (both machines can have a `w2:p1`), so every
session call carries `?machine=<id>`; the server only accepts ids of enabled saved
machines.

## Hermes notes

Hermes works like the other two, with a few differences worth knowing:

- **Install the herdr plugin once:** `herdr integration install hermes`. That is what
  makes a Hermes pane report idle/working/blocked, so it shows up in the session list at
  all - and it's what herd-spawn waits on before typing a seed prompt.
- **Seed prompts are typed, not passed.** Hermes' REPL takes no positional first prompt
  (`-q`/`-z` are non-interactive one-shots), so herd-spawn waits for the session to come
  up and then types it in.
- **Submitting takes a separate Enter.** `herdr pane run` writes the text and the Enter
  in one go; Hermes reads that as a paste, so the Enter lands as a newline and the prompt
  sits unsent. Prompts to a Hermes pane are sent as `pane send-text` followed by a
  `send-keys Enter`, which is what actually submits.
- Sessions launch in Hermes' classic REPL (its default without `--tui`): line-based
  output reads far better through the phone's scrollback than a full-screen TUI.

## Muse notes

Muse (Meta's terminal coding agent, checked against 1.4.14) launches through
`herd-spawn -a muse`, which turns on herd-msg mail for that session.

- **No plugin to install.** Muse ships its own herdr hook, so its panes report
  idle/working/blocked on their own.
- **Submitting works like Claude and Codex.** `herdr pane run` writes the text and the
  Enter in one go and Muse submits it, so phone prompts take the default path.
- **Effort** is passed as `--reasoning-effort`. Muse also has `none` and `minimal`, but
  herd-spawn accepts only `low` through `ultra`, so the phone offers that range. A blank
  model or effort means Muse's own default from `~/.config/muse/settings.json`.
- The command picker carries Muse's own commands: `/effort <level>`, `/model`, `/status`,
  `/usage` (which also shows context), `/stop`, `/questions` and `/quit`.
- Resume lists each session as `name: title`, where the name is Muse's session name
  (`lemon-photon`) and the title is its generated description or first prompt. The
  resumed workspace is labeled with the session name.

## Codex notes

Codex 0.166 changed three things that matter from a phone:

- **Full-screen by default.** Its TUI now takes the alternate screen, so a herdr pane has
  no scrollback, and the composer sits under ~40 blank rows. `herd-spawn` adds
  `--no-alt-screen` to every Codex launch and resume, which restores the old inline layout
  (set `HERD_CODEX_ALT_SCREEN=1` to opt out). A Codex you start by hand in herdr is still
  full-screen unless you pass the flag yourself.
- **Ctrl-C is a menu now.** Mid-turn it asks: `1` cancel the task, `2` leave it running in
  the background and exit, `3` stop it and exit. At an idle prompt it exits at once.
  `Esc` still interrupts in one tap. The phone's C-c toast spells this out.
- **Padded composer.** The input box is shaded by padding each line to full width. The
  scrollback view trims trailing padding, squeezes the footer's right-aligned gap, and
  keeps at most one blank line in a row, so the box stays a few lines tall.

The command picker for Codex has `/quit` (with a confirm), `/stop` and `/ps` for the
background terminals an interrupted turn leaves running, `/status`, `/compact`, `/diff`,
`/review`, `/recap`, `/usage`, `/clear`, `/model`, `/fast`, `/plan`, plus the keys `F2`
(warnings), `Ctrl+T` (transcript pager) and `q` (close the pager).

All control keys are validated against an allowlist server-side, so the HTTP surface
can only send known-safe tokens to a pane.

## Security model

- Binds `127.0.0.1` only. It is **not** on the LAN until you expose it.
- LAN reachability comes from the existing `expose-port`/WSLExpose hop
  (`10.10.69.99:PORT -> 127.0.0.1:PORT`), which is **house-LAN only, never the tailnet**.
  `herd-remote-expose.service` re-applies that hop at every boot (see below).
- **Device lock:** scope the `WSL-Expose <port>` Windows firewall rule to your two
  fixed device IPs (see below). That is the real "only my phone + laptop" enforcement,
  done at the firewall before traffic reaches the app.
- **App auth:** one shared password -> a 30-day HMAC-signed HttpOnly cookie
  ("super long login session"). Password comes from `HERD_REMOTE_PASSWORD` or
  `~/.config/herd-remote/password` (mode 0600).
- **Caveat - plain HTTP:** the LAN hop is unencrypted HTTP, so the password and
  session cookie are visible to anyone who can sniff your LAN. The device-IP
  firewall scope above is the mitigation. If you want encryption, front it with a
  reverse proxy that terminates TLS (or run it behind Tailscale) and set the cookie
  `Secure`. Authenticated users have full terminal authority by design - only give
  the password to people you'd hand a keyboard.

## Quick start

```bash
go build -o herd-remote .
# option A: one-shot installer (build + password + service + expose)
./deploy/setup.sh
# option B: run it manually
HERD_REMOTE_PASSWORD=yourpass ./herd-remote        # http://127.0.0.1:8787
expose-port add 8787                                # publish to the house LAN
```

Then on your phone/laptop: `http://10.10.69.99:8787`

### Boot behavior (why the LAN port needs re-applying)

`setup.sh` installs **two** user units:

| Unit | Role |
|---|---|
| `herd-remote.service` | runs the binary on `127.0.0.1:PORT` |
| `herd-remote-expose.service` | oneshot; re-applies the LAN portproxy once that socket is up |

The second one exists because the `WSLExpose` scheduled task is triggered at Windows
**logon** - before WSL boots and before herd-remote binds. At that point
`wsl-expose.ps1`'s loopback probe finds nothing answering and falls back to its default
`v4tov6 -> ::1:PORT` mapping. herd-remote binds IPv4-only, so that mapping never
connects and the dash is dead on the LAN until someone re-runs `expose-port add` by hand.

`herd-remote-expose.service` waits for the listener plus WSL interop, re-runs the
reconcile so the probe succeeds (`v4tov4 -> 127.0.0.1:PORT`), then verifies the mapping
and retries if the elevated task lags. It is ordered `After=herd-remote.service` and
pulled in by `Wants=`, so it also re-runs on a manual restart.

```bash
systemctl --user status herd-remote-expose      # did boot exposure work?
journalctl --user -u herd-remote-expose -n 20   # why not
systemctl --user restart herd-remote-expose     # re-apply by hand
```

### Lock it to your two devices (recommended)

In an **elevated** PowerShell on Windows (fixed LAN IPs of your phone + laptop):

```powershell
Set-NetFirewallRule -DisplayName 'WSL-Expose 8787' -RemoteAddress '10.10.69.AA','10.10.69.BB'
```

## Config

| Setting | Env | Default |
|---|---|---|
| Listen address | `HERD_REMOTE_ADDR` | `127.0.0.1:8787` |
| Password | `HERD_REMOTE_PASSWORD` | else `~/.config/herd-remote/password` |
| herdr-core backend | `HERD_REMOTE_HC=0` turns it off | on |
| Push alerts | `HERD_REMOTE_ALERTS=0` turns them off | on when the webhook file exists |
| Webhook URL file | `HERD_REMOTE_WEBHOOK_FILE` | `~/.config/herd-remote/ha_webhook_url` |
| Alert link base | `HERD_REMOTE_PUBLIC_URL` | `http://10.10.69.99:8787` |
| Sessions that never alert | `HERD_REMOTE_ALERT_SKIP` (a Go regexp on the name) | `(?i)^hrtest` |
| Name sync | `HERD_REMOTE_NAME_SYNC=0` turns it off | on |

`~/.config/herd-remote/secret` is a generated HMAC key; deleting it logs everyone out.

## API (all under a session cookie except `/api/login`)

Session routes take `?machine=<id>` for a herdr classic machine, or `?backend=hc` for a
herdr-core terminal, whose id is its escaped address (`t7`, `jc-devbox%2Ft7`).

| Method | Path | Purpose |
|---|---|---|
| POST | `/api/login` | `{password}` -> sets cookie |
| GET | `/api/sessions` | list agent sessions |
| GET | `/api/sessions/{pane}/read?lines=N` | screen text |
| POST | `/api/sessions/{pane}/prompt` | `{text}` typed + Enter |
| POST | `/api/sessions/{pane}/key` | `{key}` one allowed control key (`Shift+Tab` on herdr-core only) |
| POST | `/api/sessions/{wid}/rename` | `{label,pane}` agent rename command + herdr labels (409 while busy) |
| POST | `/api/sessions/{wid}/close` | kill workspace (herdr-core: kill and remove the terminal) |
| GET | `/api/folders` | spawn target folders |
| GET | `/api/history?dir=&limit=` | past sessions (all agents) for resume |
| GET | `/api/history?id=` | every session (all agents, no recency cap) whose id starts with `id` |
| POST | `/api/spawn` | `{dir,name,prompt,model,effort,agent,resume,machine,backend,background}`; `backend` is `hc` or `herdr` |
| GET | `/api/machines` | herdr classic machines, and herdr-core's as `hc_machines` |
| GET/POST | `/api/alerts` | push alert state; POST `{enabled}` turns them on or off |

## Requirements

- `hc` (herdr-core 0.1.22 or later), `herdr` and `herd-spawn` on `PATH` (this repo assumes
  `~/.local/bin`). Either server may be missing; its sessions are then left out.
- Go 1.18+ to build.
- `python3` on `PATH` for the Hermes and Muse resume lists - their sessions live in
  WAL-mode SQLite stores, and reading them through python3's stdlib keeps this binary
  dependency-free.
- WSL2 with the WSLExpose hop installed (`expose-port install`) for LAN access.

### Agent launchers (how sessions actually start)

Spawns/resumes run through `herd-spawn`, which launches your agent CLIs. By default it uses
the raw CLIs with full-auto permissions, so **no personal aliases are required**:

| Agent | Env override | Default |
|---|---|---|
| Claude | `HERD_CLAUDE_CMD` | `claude --dangerously-skip-permissions` |
| Codex | `HERD_CODEX_CMD` | `codex --yolo` |

Point these at your own wrapper if you have one - e.g. Jeremiah's boxes use `ccd` / `codexd`
aliases for the same commands:

```bash
export HERD_CLAUDE_CMD='ccd'      # your bypass-perms Claude wrapper
export HERD_CODEX_CMD='codexd'    # your full-auto Codex wrapper
```

These grant the agent full permissions in the spawned session by design - only spawn into
folders you trust, same as running the CLI yourself.

## Messages

Open **Messages** (the ✉ button) in the session list header to watch herd-msg on this
machine and all enabled saved herdr machines. The badge counts indeterminate and dead
messages and turns red when any exist.
A `+` means some machines could not be checked. The view polls every four seconds
while visible and refreshes when the phone returns to the foreground.

Each machine shows its traffic control, one line of counts, then two lists. **Needs
attention** comes first: failed mail that can be resent or dropped, held mail, the rest
of the queue, any session holding unsent mail, and folded health warnings. **Recent**
follows, newest first, 25 rows with a button for the rest. Rows are coloured by state:
green for delivered (sent, injected), amber for waiting (queued, held, outbox, claimed,
injecting) and red for failed (dropped, dead, indeterminate). Each row shows the sender,
recipient, first line and age; addresses are shortened to session names, and the host
only appears on mail between machines. Every other session sits in a folded Sessions
list with its Opt out, Allow or Clear action.

Tap a row for its body, envelope, attempts and state history. Release held mail. Resend or drop stuck mail after
confirmation. Resending an uncertain message may run it twice. The broker rejects
stale resolve timestamps and changed unsent counts rather than acting on an old list.
Clear an offline session after reviewing its unsent count; this drops unsent mail
and removes the mailbox registration without closing the herdr pane. Live sessions
can opt out or allow messages. Detached Codex sessions show their relaunch command.
Stop all traffic and Resume apply to one machine and both ask for confirmation.
Already accepted input cannot be recalled.

Install herd-msg with `make install` in its checkout, or deploy it with
`scripts/deploy.sh '<saved machine label>'` from its build machine. A missing binary,
unreachable machine or unsupported status schema is shown beside that machine;
other machines remain usable. Remote commands use saved SSH targets, batch
authentication and a short timeout. The remote herd-msg path is discovered once per
server process, with the fallback `$HOME/.local/bin/herd-msg`. Restart herd-remote
after moving a remote binary. Messages uses the same password and login cookie as
session controls. This view stores no mailbox settings; actions call herd-msg.

After merging, run `deploy/restart.sh` from the clean main checkout used by the
user service. It builds before replacing the binary, restarts `herd-remote.service`
and checks that the unit is active. Set `GO` to a Go executable if needed. Development
browser checks run a separate build on a spare port with a temporary config folder.

## File viewer

Set `HERD_REMOTE_FILES=1` to serve an optional read-only file viewer at `/files/`.
It is off by default. `HERD_REMOTE_FILES_ADDR` defaults to `127.0.0.1:8790` and
accepts only an IPv4 loopback address and numeric port. Run the companion viewer
separately on that address, with `HFV_PUBLIC_BASE` set to the phone's full viewer
URL, including `/files`. Keep its listener on loopback.

Every viewer request, including images, HEAD and video byte ranges, passes the
same session check as the terminal APIs. A signed-out request receives 401;
log in at `/` first, then reopen the file link. An unavailable viewer returns a
plain 502 page. Cookies and authorization headers never reach the viewer.
The proxy validates Origin against the request's own origin before rewriting
it to the upstream's loopback origin. Direct viewer Host and Origin checks stay
in force. No viewer allow-list or file-opening rules are changed by this proxy.

HTTP and HTTPS URLs in terminal output open in a new tab. Absolute paths under
`$HOME/.claude/herd-briefs` and `$HOME/herd-file-viewer/demo` open through
`/files/view?path=...` when the feature is on. To match a custom viewer allow-list,
set `HERD_REMOTE_FILES_ROOTS` to a JSON array of absolute folders, for example
`["/srv/reports"]`, and give the viewer the same folders with `--allow`.
This setting only selects tappable paths; the viewer always enforces access.
Paths in output from remote machines are interpreted on the viewer's machine.

Validation: `go test ./...` includes Node-based renderer injection tests (Node is
required). To also exercise the real viewer's traversal and byte-range rules,
run `HFV_TEST_VIEWER=/path/to/herd-file-viewer/viewer.py go test ./...` with the
viewer's Python requirements installed.

### Copy Markdown and open its Windows folder

Markdown pages under `/files/view?path=...` have a wrapping toolbar:

- **Copy Markdown** copies the exact source.
- **Copy for Slack** converts headings and strong text to Slack's single-star
  format, keeps task boxes, preserves code, and aligns pipe tables inside code
  fences. Links become `label (https://...)`; Slack's API-only `<url|label>`
  notation is not suitable for ordinary paste. This is a practical conversion,
  not a complete Markdown parser. Reference links and nested lists stay as text.
- **Copy selection as Markdown** converts the last selection in the document.
  It handles basic headings, paragraphs, lists, emphasis, links and code. It does
  not recover the original source spelling or complete table syntax.
- **Copy Windows path** copies the path displayed beside the Linux path.
  `/mnt/c/...` becomes `C:\...`; other paths use
  `\\wsl.localhost\<WSL_DISTRO_NAME>\...`. The distro comes from the server's
  environment. Paths that Windows cannot represent have no Windows button.

Copy uses a selected temporary textarea and `execCommand('copy')` on the button
click. It also tries the secure clipboard API if needed and available. On plain
HTTP, including a numeric `10.x` origin where `navigator.clipboard` is missing,
copy still works. A blocked clipboard exposes a visible textarea for manual copy.
Source loading finishes before the two full-document buttons become enabled.
The script has a fixed content-security-policy hash; document HTML still passes
through the companion viewer's formatting allow-list.

Use **Copy for Slack** for the converted text and **Copy Markdown** when exact
source matters. Real Slack composer formatting remains unverified: the isolated
Shuttle agent opened Slack signed out. No rich HTML copy is offered without that
comparison. Slack preferences may affect whether pasted markup becomes formatting.

**Open folder in Explorer** is available only when using a loopback URL on the
server desktop, such as `http://127.0.0.1:8787/files/view?path=...`, with WSL
interop and `/mnt/c/Windows/explorer.exe` available. The same login cookie protects
`POST /files/open-folder?path=...`. It also requires an exact Origin and browser
same-origin fetch metadata. There is no GET action. The path must be inside
`HERD_REMOTE_FILES_ROOTS` and the companion viewer must accept an independent
HEAD request for it. That retains the viewer's traversal, secret-name, regular-file,
symlink and hard-link checks. The server then passes `/select,` and the Windows
path as separate process arguments, without a shell. It opens Explorer on the
server's Windows desktop and selects the file. It does not open the file itself.

The LAN proxy can hide the client's original address, so a request to a LAN URL
never qualifies as desktop access, including when that URL is opened on the same
PC. Phones see only the copy buttons. Forwarded headers never grant access.
Loopback URLs are appropriate only for a browser on this PC; an SSH-forwarded
loopback session would still open Explorer here. Copy the Windows path when using
a LAN URL. A `file://` link is blocked by browsers from HTTP pages, and a custom
URL protocol would require a Windows registry change. Neither is installed.
File validation and Explorer selection are separate operations; a concurrent
rename can make selection fail. The action has a five-second timeout. Explorer's
usual exit code 1 after dispatch is treated as a sent request, not proof of a
visible window. Existing file access roots, login code and unit files are unchanged.

Additional checks:

```sh
HFV_TEST_VIEWER=/home/jchurch/herd-file-viewer/viewer.py go test -race ./...
go vet ./...
```

`testdata/viewer-browser-check.py` checks real copy and paste, selection, manual
fallback, responsive layout and hidden Explorer controls at 1280 and 390 pixels.
It uses an existing isolated Shuttle session and the opt-in synthetic
`TestViewerWalkthrough` server. The test server never calls password/config
loading or backend watchers. Start the companion viewer on a spare loopback port
with only `testdata/viewer-copy` allowed, then set `HERD_REMOTE_FILES=1`, matching
`HERD_REMOTE_FILES_ROOTS`, `VIEWER_WALKTHROUGH_ROOT`,
`VIEWER_WALKTHROUGH_UPSTREAM=127.0.0.1:18790`, and
`VIEWER_WALKTHROUGH_ADDR=10.255.255.254:18787` before running
`go test -run '^TestViewerWalkthrough$' -v -timeout 30m`. Use a `10.x` address
already assigned on the test machine. `/test-entry` creates a synthetic cookie
in memory, so this test listener must never point at real report roots.

```sh
python3 testdata/viewer-browser-check.py <session-cdp-endpoint> http://10.255.255.254:18787
```

The deployment operator builds the merged checkout and restarts the existing
service. No service is changed during development. Keep a backup of the current
binary before replacement so rollback does not depend on rebuilding old source.
