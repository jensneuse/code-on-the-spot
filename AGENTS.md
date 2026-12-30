# Repository instructions

`spot` is a Go CLI for the Mac that runs coding agents (Claude Code, Codex, agy, opencode) and builds on one GCP Spot VM.
`README.md` describes what it does, the setup and the security model; read it before changing behavior.

## Workflow

When asked for a change, do all of this without asking again:

1. Make the change, with tests for testable behavior.
2. Update the docs in the same change (see below).
3. Run `make check` (gofmt, `go vet`, shellcheck, the tests of both modules, a build) and fix every finding.
4. Rebuild the binary with `make install` (not plain `go build`: an unsigned binary brings back the Keychain prompts) and check the change live with `spot` when it touches the VM, sessions or the terminal.
5. Commit with explicit paths (never `git add -A`) and push to `main`.

CI (`.github/workflows/ci.yml`) runs `make check` on Linux and macOS for every push and pull request.

## Debugging

Start from the Mac's log, then look at the VM the session runs on.

- `~/.config/spot/log/spot.log` (and `.1`, `.2`): one line per event with `pid` and `cmd`.
  `grep 'pid=<pid>'` follows one terminal; `msg="ssh attach"` and `msg="ssh over the attach"` hold ssh's own errors,
  `msg="port forward failed"` and `msg="port taken on the Mac"` explain missing ports,
  `msg="iap tunnel dropped, reconnecting"` shows network drops.
- The shared VM (`spot`) and one dedicated VM per `--dedicated` session (`spot-<id>`, IDs from `spot ls`).
  Every other command takes `--dedicated <id>` to talk to one, for example `spot status --dedicated d1a2b3` or `spot ssh --dedicated d1a2b3`.
  `~/.config/spot/dedicated/<repo>/<session>` holds the session's VM ID and the repository's top level on the Mac; each VM has its own `ssh_config*`.
- `spot status` shows the VM, disk, running jobs and tmux sessions.
  `spot ssh tmux ls` lists the sessions; tmux session names are `<repo>-<session>`, and `<repo>-<session>~<harness>-<n>` for harnesses next to its own.
- On the VM, per repository in `/data/work/<repo>/.spot/`: `<session>.json` (state), `history.jsonl` (starts and removals),
  `.exit`, `.finishing` and `.stopped` markers, `uploads/`, `outbox/`,
  and `conversations/<tmux session>` (the conversation ID each harness had open last, which a resume uses).
  `msg="link opened"` in the Mac's log records each ⌘-clicked file, and `cmd=link` lines show what iTerm passed.
  `msg="outbox download"` in the Mac's log records each file that arrived.
  `spot-info <repo>` prints the sessions with their conversation IDs and transcripts.
- `/run/spot/agents/<pane>` holds each harness's reported state (`working` or `idle`), which the idle watchdog reads.
- `spot ssh spot-disk` lists what fills the disks; `/run/spot/disk/<conversation>` holds the level (85 or 95) its hook last told a conversation.
- VM logs: `/data/spot-idle.log` (idle decisions and stops, disk cleanup), `journalctl -t spot-gc` (session cleanup),
  `/var/log/spot-startup.log` (the boot script), `journalctl -u ssh` (sshd); read them with `spot ssh`.
- Ports: `spot ssh ss -Hltnp` lists what listens on the VM and which process owns it;
  on the Mac, `lsof -nP -iTCP -sTCP:LISTEN | grep ssh` lists the forwards.
  Sessions share the VM's ports: two sessions that start the same server on the same port collide,
  and a Mac port can be forwarded by only one attached terminal at a time.
- Stops and starts of the VM: `gcloud compute operations list --filter='targetLink~instances/spot'` or the audit log.

## Layout

- `main.go`: commands and help text.
- `session.go`: agent sessions (start, attach loop, resume, finish, removal) and the harness command lines.
- `adopt.go`, `conversations.go`: `spot adopt`, which moves a conversation and the working tree from the Mac into a new session;
  `conversations.go` knows where each harness keeps its conversations.
- `drop.go`: the attach's terminal input, which uploads files dropped onto the terminal.
- `outbox.go`: downloads what `spot-send` on the VM puts in the session's outbox.
- `link.go`: `spot link`, which iTerm runs for a ⌘-click in a spot pane; it copies the clicked VM file to the Mac and opens it.
- `browser.go`: opens links on the Mac that programs on the VM pass to `spot-browser` (`BROWSER`) or that `spot-click` finds under a click.
- `secrets.go`: `spot secret`, global and per-repository API keys in the Keychain that reach the VM's RAM on every connect.
- `harnessconfig.go`: `spot sync-config`, which copies the harnesses' safe configuration to the VM.
- `clipboard*.go`: copies images from the Mac's clipboard to the VM's X clipboard (`Xvfb :99`) while attached, for Ctrl-V.
- `forward.go`: per-attach SSH master, port forwarding, `spot open`, the cua-driver socket.
- `run.go`, `git.go`: `spot run` snapshots and the VM's git mirrors.
- `vm.go`, `gcp.go`: creating, starting and stopping the VM, SSH config, network and firewall checks.
- `replaced.go`: lets the new binary do the Keychain work for a `spot` that was running when it was rebuilt.
- `auth.go`, `iap.go`, `keychain_*.go`: the service account key, access tokens and the IAP tunnel.
- `vm/startup.sh`: the VM's startup script (installs, `spot-term`, `spot-send`, `spot-browser`, `spot-click`, `spot-info`, `spot-disk`, `spot-conversations`, `spot-exec`, `spot-run`, `spot-idle`, `spot-gc`, `spot-prune`).
- `dedicated.go`: dedicated VMs, one per `--dedicated` session.
- `cleanup.go`: the daily background `spot sweep`, which finishes and deletes dedicated VMs stopped for over 7 days.
- `helpers.go`: harnesses next to a session's own, each its own tmux session `<repo>-<name>~<harness>-<n>`.
- `iterm.go`: spot's iTerm2 Dynamic Profile (`⌘D`, `⌘⇧D`, `⌘T` open `spot pick`) its ⌘-click command, and the pane records in `~/.config/spot/iterm/`.
- `log.go`: the rolling log.
- `budgetguard/`: the budget guard Cloud Run function, a module of its own.

## Rules

- `vm/startup.sh` runs at every boot; a change reaches the VM at its next start (`spot restart`).
  Installs inside the `version=` block run once per version: raise it when that block changes.
- Docs describe the code in the same commit: `README.md` for behavior, commands and security,
  the help text in `main.go` for commands, `KNOWN_ISSUES.md` for open issues (format at its top).
  A fix that removes a known issue deletes its entry.
- In Markdown, start a new line after every sentence.
- Tests assert full values with `assert.Equal`; no substring or fuzzy matching when the exact value is knowable.
- Error strings are lowercase without closing punctuation; messages for people go through `a.say`.
- Values read back from the VM end up in shell commands: validate them, and quote with `shellQuote`.
- Never commit binaries, credentials, `.env` files or `/docs/` (ignored; it holds private notes).
- Never put the user's project ID, email or other private details into code, docs, commits or requests to outside services.
