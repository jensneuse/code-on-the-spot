# code on the spot

`spot` runs coding agents (Claude Code, Codex, Antigravity, OpenCode) and your builds on one GCP Spot VM instead of your Mac.
Compilation, tests, Docker and the Go build cache stay off the laptop,
the agents keep working while the Mac sleeps or is offline,
and the VM stops itself when nothing is happening.

```
spot claude            # new Claude Code session on the VM, in a git worktree of the current repo
spot attach            # come back to it later, from any terminal
spot run go test ./... # run a command on the VM against your working tree
```

A 16 vCPU / 64 GiB Spot VM costs about $0.16 per hour in `europe-west4`,
and it runs only while you use it.

## How it works

- One Spot VM (`n4-standard-16` in `europe-west4-a` by default) with termination action STOP,
  reached only through SSH inside Google's Identity-Aware Proxy (IAP) tunnel.
  It has no public IP; outbound traffic goes through Cloud NAT.
- A persistent `/data` disk that survives stops, preemption and recreating the VM.
  It holds bare git mirrors, worktrees, `GOCACHE`, `GOMODCACHE`, the golangci-lint and npm caches, and Docker's data.
- 16 GB of swap in `/data/swapfile`, so a memory spike from parallel builds or browser tests slows the VM down instead of killing agents.
  Every boot makes it anew; with less than 26 GB free on `/data` the VM runs without swap.
  When memory runs out anyway, only the process the kernel kills ends, not the rest of its tmux pane (`OOMPolicy=continue`).
- `GOFLAGS=-trimpath` on the VM.
  Without it Go keys build cache entries by each package's absolute directory,
  so every worktree would compile and store the whole repository again.
- Each agent session is a git worktree on the VM with the harness running in tmux.
  Your terminal is only a window into it.
- A systemd timer on the VM powers it off after `idle_minutes` (20) without activity:
  no running `spot run` job, no harness reporting that it works, no keystrokes, and load below 1.5.
  A harness counts as working from its own status reports (the ones `spot-term` passes to iTerm2), including while a background task of it runs.
  Its screen output does not count, since harnesses redraw while they wait; output of other programs in tmux does.
  As a safety net against anything that fakes activity, it also powers off `max_hours` (24) after the last keystroke,
  so unattended agents can work through the night.
- Before every idle power-off, hourly, and within a minute when the boot disk or `/data` is 90% full (at most every 10 minutes),
  `spot-prune` removes empty sessions, Go build cache, golangci-lint cache
  and Docker images created more than 3 days ago that no container uses,
  and the `/tmp/go-build*` directories that killed `go` commands left more than 2 hours ago; the Go module and npm caches stay warm.
  Above 80% use of `/data` it drops build cache entries unused for a day, then 6, then 2 hours, until it is below 80%.
  Above 90%, and while no `spot run` job is running, it empties the build caches and all unused Docker images,
  containers and networks. Docker volumes are kept.
- The agents clean up the rest, see [Disk space](#disk-space).
- The GitHub token from `gh auth token` is copied into `/run` (RAM) on every connect,
  so agents on the VM can fetch, push and open pull requests.
  The VM has no Google service account.

## Commands

```
spot claude|codex|agy|opencode [name] [-- args]  new session: worktree on the VM from HEAD, harness in tmux
spot shell [name] [-- args]                      new session like the above, with a bash shell instead of a harness
spot adopt [harness] [id] [name] [-- args]       move a Claude, Codex or opencode conversation and the working tree to a new session
spot claude|codex|agy|opencode|shell <session>   on an existing session: another harness next to its own, same worktree
spot attach [name] [harness]                     reattach from any terminal; wakes the VM and resumes the conversation
spot close <name> <harness>                      end a harness that runs next to the session's own
spot pick                                        ask what to run in this terminal (the command of spot's iTerm profile)
spot ls                                          sessions of the current repository: running, stopped or exited
spot rm <name>                                   discard a session's worktree and branch on the VM (and its dedicated VM)
spot run [--] <cmd...>                           run a command on the VM against the current working tree
spot open <vm-port> [local-port]                 forward a VM port to the Mac and open it in the browser
spot up | status                                 start or inspect the VM
spot down | restart [--force]                    stop, or stop and start, the VM; refuses while a terminal is attached
spot ssh [cmd]                                   shell on the VM
spot ssh <name>                                  shell in the session's worktree, on its dedicated VM if it has one
spot login claude|codex|agy|opencode             sign a harness in on the VM (once)
spot sync-config                                 copy the harnesses' settings, instructions and skills to the VM
spot secret set <NAME> [--global]                store an API key in the Keychain (prompt, or piped) for this
                                                 repository's sessions, or every session; they get it as $NAME
spot secret rm <NAME> [--global] | ls            remove one, or list their names
spot auth < key.json                             store the service account key in the login Keychain
spot <harness>|shell|adopt --dedicated ...       start the session on a new VM of its own (for benchmarks)
spot <command> --dedicated <id>                  run the command on that dedicated VM (IDs from spot ls)
spot rm --dedicated <id>                         delete a dedicated VM, its disk and everything on it
```

### Sessions

`spot claude` pushes the local `HEAD` to the VM as branch `spot/<name>` (without running local git hooks),
adds a worktree in `/data/work/<repo>/<name>`, copies the git-ignored files listed in `.worktreeinclude` (such as `.env`),
and attaches your terminal to the harness running in tmux.
Session names are letters, digits, `-` and `_`; without one, spot uses the date and time.
Closing the terminal, or `Ctrl-] d`, detaches and leaves the agent running.
The tmux key is `Ctrl-]`, so `Ctrl-b` reaches Claude Code.
The mouse wheel scrolls the session's history in tmux, which keeps the last 50,000 lines.
A drag selects in tmux and copies to the Mac's clipboard (iTerm2 needs Applications in terminal may access clipboard);
hold Option (iTerm2, Ghostty) or Shift while dragging to use the terminal's own selection.

### Several harnesses in one session

More harnesses and shells can run next to the session's own, in the same worktree, each in a terminal of its own:
`spot codex bench` in another terminal tab starts Codex in session `bench` (any harness, or `shell`).
`spot ls` lists them (`bench  running  claude, codex-1`), `spot attach bench codex` comes back to one,
and `spot close bench codex` ends it; closing its terminal only detaches.
The session finishes when the last of them quits.
After the VM restarts, each terminal comes back to its own harness, with the conversation it had open;
shells start fresh, and arguments given to a harness next to the session's own are not kept.
`spot attach bench codex` also brings one back whose terminal was closed when the VM stopped.

In iTerm2 this is built in.
While attached, a spot pane uses spot's iTerm profile `spot` (your profile with three more keys and its own ⌘-click), which spot adds as a Dynamic Profile on the first attach:
`⌘D` splits the pane to the right, `⌘⇧D` splits it below and `⌘T` opens a tab.
The new pane asks what to run there (Claude, Codex, agy, opencode, a shell, or a new session) and attaches to the same session.
In other panes these keys keep their usual meaning; after detaching, the pane goes back to its own profile.
Keys reach the harness as typed on the Mac: tmux passes modified keys such as Shift+Enter on as CSI u,
and Escape goes through without tmux's usual half-second wait.
Harnesses start in yolo mode, without permission prompts: the VM is their sandbox.
That is Claude with `--dangerously-skip-permissions`, Codex with `--dangerously-bypass-approvals-and-sandbox`,
agy and opencode with `--dangerously-skip-permissions`.
They can still reach what spot forwards to the VM: your GitHub token and, while attached, cua-driver on your Mac.
A mode flag of your own after `--` (for example `--permission-mode auto`, `--approve-for-me`, `--mode auto` or `--auto`) replaces it.
Harness notifications reach your terminal as if the harness ran locally: `spot-term` on the VM passes their status reports
(OSC 7501, which iTerm2 3.7 shows and notifies on) and OSC 9 notifications through tmux, which would otherwise drop them.
Files and folders dropped onto an attached terminal reach the harness:
a drop pastes their Mac paths, and spot uploads them over the attach's connection to `/data/work/<repo>/.spot/uploads/<name>/`
and pastes their VM paths instead.
This applies to a paste that consists only of existing absolute paths, inside bracketed paste, which every harness turns on.
Uploads stay outside the worktree and are removed with the session.
The other way, an agent runs `spot-send <path>...` on the VM (the guidance tells it to when you ask for a file on your Mac):
each file, and each folder as a zip, goes to the session's outbox, and the attached terminal downloads it to
`~/Downloads/spot/<repo>/<session>/`, removes it from the VM, and announces it in tmux and as a macOS notification.
Files sent while no terminal is attached arrive at the next attach.
In iTerm2, ⌘-click a path an agent shows, such as the plan it wrote, to open that file on the Mac:
spot finds it on the VM (relative paths in the session's worktree, then in the pane's directory),
copies it to `~/Downloads/spot/<repo>/<session>/links/` and opens the copy.
The copy is read-only, because changes to it would not reach the VM; the next click on the path replaces it.
Web addresses open in the browser as usual.
A terminal opens only the first line of a web address that a program wrapped over several lines, such as agy's sign-in link:
click it without ⌘ to open all of it on the Mac, in any terminal.
Programs that handle the mouse themselves, such as Claude Code and Codex, get that click instead.
Ctrl-V pastes an image from the Mac's clipboard, such as a screenshot taken with ⌃⇧⌘4:
while a terminal is attached, spot copies each image put on the Mac's clipboard to the clipboard of a headless X server on the VM
(`Xvfb :99`, `DISPLAY` set in every session), where Claude Code, Codex, agy and opencode all read it.
Copying anything else on the Mac empties the VM's clipboard; text is never copied, the terminal pastes it.
opencode runs with `--standalone`, a server of its own per session instead of its shared background service.
The harness gets its spot context in `SPOT_*` environment variables (repository, session, branch, VM, worktree, uploads, outbox,
and the conversation ID when spot knows it: Claude's, opencode's and an adopted one's), and the guidance tells it about `spot-info`:
that command prints the current session and every session of the repository on the VM, earlier ones included,
with the conversation IDs and transcript paths that find their work again.
It reads `/data/work/<repo>/.spot/history.jsonl`, where spot records each started and removed session.

When the harness exits, spot moves `spot/<name>` to the worktree's `HEAD`, fetches it into the local branch `spot/<name>`,
and removes the worktree unless it holds uncommitted changes.
A session resumes the conversation it had open last, also after a switch inside the harness (`/clear`, `/resume`):
every minute, `spot-conversations` on the VM records the open conversation of each Claude, Codex and agy
in `/data/work/<repo>/.spot/conversations/`.
Without a record, Claude resumes by the session ID spot chose at launch, and Codex and agy by the most recent conversation in the worktree
(an adopted Codex conversation by its ID).
opencode always resumes by the ID spot chose.
An agent that was working when it was cut off (preemption, `spot restart`, a kill) gets a prompt with the resume that tells it
what happened and to continue; one that was waiting for you resumes silently.
opencode only fills its input with that prompt, so spot presses Enter in its pane.
`spot-term` keeps that on `/data`, as `<tmux session>.working` next to the conversation record, from the harness's own status reports.
`spot shell` runs a login bash in the session instead of a harness.
`exit` ends it like a harness exit, and a resumed session starts a new shell.

| Situation | What happens |
|---|---|
| Network drop or laptop sleep while attached | The agent keeps working on the VM; the terminal notices within about 6 seconds and reconnects by itself within seconds of the network coming back. |
| Terminal closed or Mac restarted | The agent keeps working, like after a detach. `spot attach [name]` reconnects from any terminal. |
| Agent done and nothing else running | After 20 idle minutes the watchdog powers the VM off; sessions become `stopped`. |
| VM preempted while attached | The terminal starts the VM again and resumes the conversation by itself; an agent that was working continues. |
| VM stopped by the idle watchdog while attached | The terminal waits for Enter before waking it, so an open terminal does not undo the idle stop. |
| `spot attach` on a stopped session | Wakes the VM, starts the harness with its resume command and attaches. |
| Harness quit by itself | spot fetches the commits and removes a clean worktree; with uncommitted changes the session stays resumable. If no terminal was attached, the next `spot attach` does it. |
| Session nobody comes back to | The hourly `spot-gc` on the VM removes sessions that are not running and hold nothing (no changes, no commits beyond the base): at once when the harness exited, after 7 days when stopped. Sessions with work stay until `spot attach` collects it or `spot rm` discards it. |
| `spot run` worktree unused for 14 days | Removed by `spot-gc`. |

The exit marker is written only when the harness exits with a status below 128.
A harness killed by a signal (VM shutdown, preemption) leaves none, so its session is resumed rather than finished.

### Moving a conversation to the VM

`spot adopt` continues a conversation from the Mac in a new session: Claude Code, Codex or opencode.
Without an ID it takes the most recently used conversation started in the current directory or the checkout's top level,
of the harness named or of any of them.
It waits until no harness on the Mac has the conversation open, so quit it first:
Claude Code lists its running conversations in `~/.claude/sessions/`, Codex keeps its rollout file open,
and for opencode spot looks for an `opencode` process working in the checkout.
The worktree starts at the local `HEAD` like `spot claude`, then gets the working tree's uncommitted and untracked files
(from the same snapshot as `spot run`): changes arrive unstaged, new files untracked.
The conversation moves to where the harness on the VM finds it, with the checkout's Mac paths rewritten to the worktree's:

- Claude Code: the transcript, with its subagent transcripts and saved tool output, goes to the VM's `~/.claude/projects/` folder for the worktree;
  paths to the transcript's folder are rewritten too.
- Codex: the rollout goes to the same place under the VM's `~/.codex/sessions/`; Codex rebuilds its indexes from it.
- opencode: `opencode session export` on the Mac, `opencode session import` on the VM.

The harness then resumes the conversation by its ID, also when the session is resumed later.
agy conversations cannot move: agy keeps the Mac's directory inside protobuf blobs in its conversation database,
so a moved conversation would keep working in a directory the VM does not have.
The local conversation and working tree stay as they were; resuming the conversation on the Mac as well forks it.
What lives only on the Mac does not move, such as Claude's file checkpoints for `/rewind`, background tasks, local MCP servers and memory.
None of these storage layouts is a documented interface, so a harness update can break `spot adopt` for it.

### Dedicated VM

Benchmarks need CPUs no other session competes for.
`spot claude --dedicated bench` (or any harness, `shell` or `adopt`) creates a new VM for that one session,
`<name>-<id>` with a data disk of its own, of the same machine type and with the same idle stop.
Every `--dedicated` start creates another one, so several can run side by side.
Its first start installs the toolchains like the shared VM's and copies your harness configuration (see below),
and the harnesses need signing in there (the harness asks in the session, or `spot login claude --dedicated <id>`).

`spot ls` lists the dedicated VMs with their IDs, status and session:

```
bench                    running    dedicated VM d1a2b3: spot ssh --dedicated d1a2b3
```

Every other command takes `--dedicated <id>` to work on that VM:
`spot ssh --dedicated d1a2b3` opens a shell in the session's worktree,
and `spot status`, `down`, `run`, `open` and `login` work the same way.
spot remembers which sessions are on which VM (`~/.config/spot/dedicated/`), so `spot attach bench`, `spot ssh bench` and `spot rm bench` need no flag.
Removing the session, by `spot rm` or when the harness exits with everything committed, deletes its VM and data disk.
`spot rm --dedicated <id>` deletes a VM whose session is gone, with everything on it.
A dedicated VM that has been stopped for over 7 days is cleaned up, because its disks keep costing money.
Once a day a spot command starts a background check that starts each such VM whose session this Mac knows,
copies the session's commits into local `spot/<name>`, and deletes the VM when nothing is left uncommitted.
A VM with uncommitted changes is stopped again and checked 7 days later.
Files ignored by `.gitignore` are deleted with the VM.
The next spot command prints what the check did.
The VM is still a Spot VM on a shared host: it removes neighbours among your sessions, not Google's.

### API keys and other secrets

`spot secret set NAME` stores a value for the current repository in the Mac's login Keychain,
and the repository's sessions on the VM get it as the environment variable `NAME`.
With `--global` (`-g`) every session gets it, in any repository; a repository's value wins over a global one of the same name.

```
spot secret set GEMINI_API_KEY                                 # asks for the value, without echo
op read op://Private/TypeSafe/credential | spot secret set TYPESAFE_AI_API_KEY
spot secret set --global OPENAI_API_KEY                        # for every session
spot secret ls                                                 # names and scopes, no values
spot secret rm GEMINI_API_KEY
```

Every spot command copies the global secrets, and those of the repository it runs in, over SSH and through stdin
to `/run/spot/env/global` and `/run/spot/env/<repo>` on the VM:
RAM in the `spot` user's mode 700 `/run/spot`, gone on every stop, never in git or on a command line.
`/run/spot` is a tmpfs that is never swapped out; the memory of programs that hold a secret can be (see [Security](#security)).
`spot secret set` and `rm` copy them at once when the VM is running.
Login shells export them: the harness's, `spot ssh <session>` and `spot run`, which find the repository by `SPOT_REPO`
or by a working directory under `/data/work/<repo>/`.
`SPOT_SECRETS` lists the names, so `spot-info` shows them too,
and the guidance tells agents to use these variables instead of asking for keys or looking for `.env` files,
to reload them in a running harness with `. /etc/profile.d/spot.sh`, never to print them or write them into files that could be committed,
and to ask for a missing key by its `spot secret set` command.
A dedicated VM gets them with the next command that talks to it (`spot attach`, or any command with `--dedicated <id>`).

Tools that read only a `.env` file can still use `.worktreeinclude` (see Sessions), but that copies the file onto the VM's data disk,
where it stays with the worktree; prefer `spot secret` and let the agent write a git-ignored `.env` only when a tool needs one.
Secrets stay out of Google Cloud: the VM has no service account, so Secret Manager would need a credential on the VM
that outlives every key it guards.

### Disk space

A full disk crashes every agent on the VM, and most of what fills it is what agents built, cloned and downloaded.
`spot-prune` (see [How it works](#how-it-works)) deletes only what is safe to delete; the agents are asked to delete the rest:

- spot's guidance on the VM tells them to delete build outputs, logs, clones and extra worktrees as soon as a step is done.
- A hook runs `spot-disk hook` before every tool call of Claude Code and Codex and every model call of agy.
  When the boot disk or `/data` is 85% full, it tells the agent to run `spot-disk`, clean up, and say in its answer what it deleted and left.
  A conversation hears it again after 30 minutes, or from 95% on every 5 minutes.
  opencode gets only the guidance.
- `spot-disk` lists the largest things in the session's worktree, in `/tmp`, and in the folders agents made
  next to the sessions of the repository and in `/data/cache`, which nothing else cleans up.
  Agents delete what they created and generated files in their own worktree, and name the rest to you.
  `spot-disk free` runs `spot-prune` at once.

The hooks are in `~/.claude/settings.json`, `/etc/codex/requirements.toml` (which Codex trusts without asking) and `~/.gemini/config/hooks.json` on the VM.
Harnesses that were running when the VM got them need a restart.
`spot status` shows the use of both disks.

### Harness configuration

When spot creates a VM, and on `spot sync-config`, it copies the harnesses' configuration from the Mac's home to the VM's:
skills, commands, agents and output styles (`~/.claude/`, `~/.codex/prompts` and `skills`, `~/.agents/skills`, `~/.gemini/commands`,
`~/.config/opencode/` agents and commands), Claude Code's `settings.json`, and the global instructions
(`~/.claude/CLAUDE.md`, `~/.codex/AGENTS.md`, `~/.gemini/GEMINI.md`, `~/.config/opencode/AGENTS.md`),
which follow spot's own guidance in the same file on the VM.
Credentials never move, API keys included: each VM signs in with `spot login`,
because a subscription login copied to a second machine can sign the first one out when its token refreshes.
For the same reason spot leaves out hidden files (`.env`, `.git`), files whose names suggest secrets (`auth.json`, `*token*`, `*.pem`),
links that leave the home folder, and the settings that hold secrets or run Mac programs:
`env`, `apiKeyHelper`, `hooks`, `statusLine`, plugins and the like.
Codex's `config.toml` and opencode's `opencode.json` stay on the Mac; they hold MCP servers and provider settings for the Mac.
Files the VM's own installs link into these folders (cua-driver's skill) stay as they are.

### spot run

`spot run` snapshots the working tree (including uncommitted and untracked files, using a copy of the index),
checks it out in a worktree that belongs to the local checkout, and runs the command there with the exit code passed through.
Ignored files (dependencies, build outputs) stay in the worktree, so they stay warm between runs;
untracked files that are not ignored are removed before the next run.
An overlapping run from the same checkout gets a worktree of its own, up to 8 at a time.

### Ports and the Mac's browser

While a terminal is attached, every TCP port from 1024 to 10000 that listens on `127.0.0.1`, `::1` or all interfaces of the VM
is forwarded to the same port on the Mac's `127.0.0.1`,
and tmux shows a line like `spot: VM port 3000 is at http://localhost:3000`.
A Mac port that is already taken is reported and retried; `spot open <vm-port> <local-port>` forwards it elsewhere and opens the browser.

On the VM, `gh browse` and other commands that use `BROWSER` open HTTP and HTTPS links in the Mac's default browser through an attached `spot` terminal, which names the site it opened.
`BROWSER` defaults to `/usr/local/bin/spot-browser` in VM login shells, and you can set it to another browser.
After upgrading, the VM installs the helper on its next boot, and the Mac picks up browser forwarding when you reattach with the rebuilt `spot`.

With [cua-driver](https://github.com/trycua/cua) running on the Mac, the agents on the VM can use the Mac's desktop and Chrome like a local agent:
Claude Code, Codex, agy and opencode on the VM have a `cua-driver` MCP server that talks to the Mac's daemon through the attached terminal's SSH connection.
spot installs the Mac's cua-driver version on the VM, because the proxy refuses a daemon of another version.
The VM has `cosign`, so cua-driver's installer verifies the release's signature as well as its checksum.
An agent can open the forwarded pages in a separate, driver-owned Chrome profile (`browser_prepare` with `allow_launch: true`) without any grant.
spot's guidance on the VM (`~/.claude/CLAUDE.md`, `~/.codex/AGENTS.md`, `~/.gemini/GEMINI.md`, `~/.config/opencode/AGENTS.md`) tells the agents to use that profile
and to use your own profile only when a task needs your signed-in sessions.
To let agents use your own signed-in Chrome profile, run the daemon with `--grant existing-profile`;
`contrib/dev.spot.cua-driver.plist` starts it that way at every login:

```
cua-driver stop
cp contrib/dev.spot.cua-driver.plist ~/Library/LaunchAgents/
launchctl bootstrap gui/$(id -u) ~/Library/LaunchAgents/dev.spot.cua-driver.plist
```

Chrome asks once to allow remote debugging.
Anything running as the agent's user on the VM can then act as you in that browser while a terminal is attached.

## Install

Requirements on the Mac: Go, the Xcode command line tools (spot reads the Keychain through cgo),
`gh` signed in to GitHub, and git.
The one-time project setup below also needs the [gcloud CLI](https://cloud.google.com/sdk/docs/install); spot itself does not.

```
git clone https://github.com/jensneuse/code-on-the-spot && cd code-on-the-spot
make install   # builds and signs ~/.local/bin/spot
```

## GCP setup

spot works as a service account of its own, `spot-cli`, whose custom role holds only the permissions spot uses.
Its key lives in your login Keychain, so spot never needs a gcloud login of yours.
You set the project up once with your own (administrator) gcloud login; spot itself cannot change IAM, the network or the firewall.
Use a project of its own: the setup deletes the default network's permissive firewall rules.
In an organization, the policy `iam.disableServiceAccountKeyCreation` (on by default in organizations created since May 2024)
must allow keys for this project.

1. Create the project, link a billing account and enable the APIs:

   ```
   P=<project-id>; REGION=europe-west4
   gcloud auth login
   gcloud projects create $P
   gcloud billing projects link $P --billing-account=<billing-account-id>
   gcloud services enable compute.googleapis.com iap.googleapis.com iam.googleapis.com --project=$P
   ```

2. Network: outbound access through Cloud NAT, inbound SSH only from Google's IAP range, and none of the default open rules.

   ```
   gcloud compute routers create spot-nat --network=default --region=$REGION --project=$P
   gcloud compute routers nats create spot-nat --router=spot-nat --region=$REGION --project=$P \
     --auto-allocate-nat-external-ips --nat-all-subnet-ip-ranges
   gcloud compute firewall-rules create spot-allow-iap-ssh --network=default --direction=INGRESS \
     --source-ranges=35.235.240.0/20 --target-tags=spot-ssh --allow=tcp:22 --project=$P
   gcloud compute firewall-rules delete default-allow-ssh default-allow-rdp default-allow-icmp default-allow-internal \
     --project=$P --quiet
   ```

3. The service account and its role.
   Each permission maps to a call spot makes: reading, creating, starting, resuming and stopping the VM,
   its metadata (SSH key, startup script), tags and labels, its guest attributes (host keys), removing a public IP,
   the data disk and its label, the default subnet, zone operations (waiting, finding a preemption),
   the project's metadata (the budget flag), checking the NAT router and the firewall rule, and the IAP tunnel,
   and listing VMs (to find the dedicated ones).
   A second role lets it delete VMs and disks, under a condition that allows only the dedicated VMs' names (`spot-dedicated*`).
   It cannot delete the shared VM or its disk, change IAM or the network, or act as another service account
   (the VM runs without one).

   ```
   gcloud iam roles create spotCli --project=$P --title="spot CLI" --stage=GA --permissions=\
   compute.instances.get,compute.instances.list,compute.instances.create,compute.instances.start,compute.instances.resume,\
   compute.instances.stop,compute.instances.setMetadata,compute.instances.setTags,compute.instances.setLabels,\
   compute.instances.getGuestAttributes,compute.instances.deleteAccessConfig,compute.disks.get,compute.disks.create,\
   compute.disks.use,compute.disks.setLabels,compute.subnetworks.use,compute.zoneOperations.get,\
   compute.zoneOperations.list,compute.projects.get,compute.routers.get,compute.firewalls.get,\
   iap.tunnelInstances.accessViaIAP
   gcloud iam service-accounts create spot-cli --display-name="spot CLI" --project=$P
   gcloud projects add-iam-policy-binding $P --role=projects/$P/roles/spotCli \
     --member=serviceAccount:spot-cli@$P.iam.gserviceaccount.com --condition=None
   gcloud iam roles create spotCliDedicated --project=$P --title="spot CLI: delete dedicated VMs" --stage=GA \
     --permissions=compute.instances.delete,compute.disks.delete
   gcloud projects add-iam-policy-binding $P --role=projects/$P/roles/spotCliDedicated \
     --member=serviceAccount:spot-cli@$P.iam.gserviceaccount.com \
     --condition='title=dedicated VMs only,expression=resource.name.extract("/instances/{n}").startsWith("spot-dedicated") || resource.name.extract("/disks/{n}").startsWith("spot-dedicated")'
   ```

4. Write `~/.config/spot/config.json` (the first `spot` command writes it with defaults and asks for `project`):

   ```json
   {
     "project": "<project-id>",
     "zone": "europe-west4-a",
     "name": "spot",
     "machine": "n4-standard-16",
     "disk_type": "hyperdisk-balanced",
     "boot_gb": 50,
     "data_gb": 200,
     "idle_minutes": 20,
     "max_hours": 24
   }
   ```

   The zone must be in the NAT's region.

5. Create a key and hand it straight to spot, which stores it in your login Keychain; the key never touches the disk
   (`CLOUDSDK_CORE_LOG_HTTP=false` keeps it out of gcloud's logs even if you turned HTTP logging on):

   ```
   CLOUDSDK_CORE_LOG_HTTP=false gcloud iam service-accounts keys create /dev/stdout \
     --iam-account=spot-cli@$P.iam.gserviceaccount.com | spot auth
   ```

   `spot auth` accepts only a key of `spot-cli` in the configured project.

   From here on spot needs no gcloud login; you can `gcloud auth revoke` your own account if you like.
   To rotate the key, run the same command again, then delete the old key
   (`gcloud iam service-accounts keys list` / `keys delete` with `--iam-account=spot-cli@$P.iam.gserviceaccount.com`).

6. `spot up` creates the data disk and the VM.
   The first boot installs Go, Node, Docker and the four harnesses (about 5 minutes).
   The harnesses belong to the VM's `spot` user, so their own update prompts work.
7. `spot login claude`, `spot login codex`, `spot login agy` and `spot login opencode` sign the harnesses in on the VM (once; the logins live on the boot disk).

Changing the machine type of an existing VM: `spot down`, then
`gcloud compute instances set-machine-type spot --machine-type=<type> --zone=<zone> --project=$P` with your own login,
and update `machine` in the config.

### Budget guard (optional)

A budget on the billing account, counted before credits, sends its notifications to the Pub/Sub topic `spot-budget`.
The Cloud Run function in `budgetguard/` stops every VM labelled `spot=vm` once spend reaches the budget,
and sets the project metadata key `spot-budget-exceeded`.
While that key is set, `spot up` refuses to start the VM and the idle watchdog powers it off.
It stops the VMs first and then sets the key, so a failure to set the key never leaves the VM running.
The function clears the key with the first notification below the budget, in the next period or after you raise the budget,
and ignores late notifications from older periods.
To start the VMs right after raising the budget, without waiting for the next notification (about every half hour),
remove the key yourself: `gcloud compute project-info remove-metadata --project=$P --keys=spot-budget-exceeded`.
Set it up with your own gcloud login, like the project.

```
P=<project-id>; SA=spot-budget-guard@$P.iam.gserviceaccount.com
gcloud services enable billingbudgets.googleapis.com pubsub.googleapis.com \
  cloudfunctions.googleapis.com run.googleapis.com cloudbuild.googleapis.com --project=$P
gcloud pubsub topics create spot-budget --project=$P
gcloud iam service-accounts create spot-budget-guard --project=$P
gcloud projects add-iam-policy-binding $P --member=serviceAccount:$SA --role=roles/compute.instanceAdmin.v1
# Setting project metadata (the flag) requires acting as the project's service accounts.
gcloud projects add-iam-policy-binding $P --member=serviceAccount:$SA --role=roles/iam.serviceAccountUser
cd budgetguard && gcloud functions deploy spot-budget-guard --gen2 \
  --project=$P --region=europe-west4 --runtime=go127 --source=. --entry-point=Guard \
  --trigger-http --no-allow-unauthenticated --service-account=$SA \
  --set-env-vars=PROJECT=$P --memory=256Mi --max-instances=1
gcloud run services add-iam-policy-binding spot-budget-guard --region=europe-west4 --project=$P \
  --member=serviceAccount:$SA --role=roles/run.invoker
gcloud pubsub subscriptions create spot-budget-guard --project=$P --topic=spot-budget \
  --push-endpoint=<function URL> --push-auth-service-account=$SA
gcloud billing budgets create --billing-account=<billing-account-id> --display-name=spot \
  --budget-amount=100USD --calendar-period=month --credit-types-treatment=exclude-all-credits \
  --threshold-rule=percent=0.5 --threshold-rule=percent=0.9 --threshold-rule=percent=1.0 \
  --notifications-rule-pubsub-topic=projects/$P/topics/spot-budget
```

The budget's currency must match the billing account's.
Test it with `gcloud pubsub topics publish spot-budget --project=$P --message='{"budgetAmount":100,"costAmount":1,"costIntervalStart":"2026-01-01T00:00:00Z"}'`
and read the function's log.

## Security

Every connection between the Mac and the VM is SSH inside Google's IAP TCP tunnel (TLS), authenticated twice:
IAP checks the `spot-cli` service account, SSH checks spot's key and the VM's pinned host key.
Nothing on the VM is reachable from the internet.

- Google Cloud: spot acts only as `spot-cli`, whose custom roles allow the calls listed in the setup and nothing else:
  no deleting besides the dedicated VMs and their disks, no IAM, no network or firewall changes, no acting as a service account.
  Its key is a generic password (service `code-on-the-spot`, account the project id) in the login Keychain.
  spot stores it, so macOS lets only that `spot` binary read it without asking; reading it directly from any other program,
  `security` included, brings up a Keychain prompt. This does not protect against other code running as you that controls
  the `spot` process (it is not built with the hardened runtime).
  `make install` signs `spot` with your Apple development certificate, so macOS recognizes a rebuilt `spot`:
  choose "Always Allow" once per Keychain item after the first signed build, and later builds do not ask again.
  Without such a certificate every build is a different binary to macOS and asks again.
  A free one comes from Xcode: Settings, Accounts, your Apple ID, Manage Certificates, +, Apple Development.
  macOS refuses the Keychain to a `spot` that was already running when its binary was replaced,
  so a terminal that stays attached across a rebuild runs the new binary to refresh the access token and to send the secrets to the VM.
- spot mints one-hour access tokens from the key and caches the current one in `~/.config/spot/token-<project>.json` (mode 600).
  A cached token counts only if it came from the key `spot auth` stored last, so a rotation retires the old key's tokens.
- The SSH ProxyCommand (`spot tunnel`) speaks IAP's TCP tunnel protocol itself, over TLS to `tunnel.cloudproxy.app`.
  It takes a fresh token on every connect and reconnect, so a tunnel survives network drops however long it runs.
  It pings IAP every 2 seconds and replaces a connection that does not answer for 4 seconds.
- The VM has no public IP; Cloud NAT (`spot-nat`) gives it outbound access and allows no inbound connections.
- Firewall: the only ingress rule allows TCP 22 from Google's IAP range `35.235.240.0/20` to VMs tagged `spot-ssh`.
  The setup deletes the default network's rules that open SSH, RDP and ICMP and every port inside the network,
  and spot refuses to create a VM while one of them exists.
- SSH: spot's own ed25519 key is the only key the VM accepts (instance `ssh-keys` reconciled on every connect, `block-project-ssh-keys`, OS Login off).
  Host keys are pinned once per instance: spot reads them from the VM's guest attributes through the authenticated Compute API
  on first contact and connects with `StrictHostKeyChecking yes` and no global known hosts.
- Connections: short commands share one SSH connection keyed by the instance ID.
  Every attached terminal has its own SSH master that carries its port forwards and the browser and cua-driver sockets;
  detaching stops it, which ends every forwarded stream.
  `spot open` has its own connection and checks that the Mac port is free before it opens the browser.
  Port forwards bind to `127.0.0.1` on the Mac.
- Browser requests use a socket in the `spot` user's mode 700 `/run/spot` directory on the VM.
  Any process running as that user can open HTTP and HTTPS links in the Mac's default browser while a terminal is attached.
  The page loads with your signed-in sessions, but nothing of it goes back to the VM.
  spot refuses every other scheme, such as `file:` and the schemes of apps.
- cua-driver: while a terminal is attached, the Mac's daemon socket is forwarded to `/run/spot/cua-<id>.sock`
  and `/run/spot/cua-driver.sock` links to it (mode 600, in the `spot` user's mode 700 `/run/spot`).
  Detaching removes it at once.
  When the connection drops instead (sleep, network loss), sshd closes the VM side after 45 seconds without keepalive replies.
- Session names and session state read back from the VM are validated before they reach a shell command,
  and tmux sessions are addressed by exact name.
- `spot run` stages its snapshot with git hooks and fsmonitor disabled.
  An `origin` URL with a token or password in it is refused instead of being stored in the VM's mirror.
- Credentials on the VM: the GitHub token and the secrets (`spot secret`) live in RAM (`/run/spot`, gone on every stop).
  The secrets are Keychain items that spot creates (service `code-on-the-spot-secrets`, account `global` or the repository's name),
  read like the service account key.
  The harness logins live in the `spot` user's home on the boot disk.
  The VM has no Google service account, so its metadata server hands out no Google credentials.
- The budget guard accepts only authenticated pushes from its own service account.
  It acts on any well-formed message on its topic, so anyone who may publish there (project owners and editors,
  and the billing service) can stop the VM or clear the flag; keep the project to yourself.
- Dropped files: only a paste that consists of nothing but existing paths is uploaded, to the session's upload directory on the VM.
  Anything the harness can read there, it can send on, like the rest of the VM.
- Clicked paths: an agent decides what its links name, so a click never runs a file from the VM.
  Documents and images open in their default app, other text (scripts included) in the default text editor,
  and anything else is only shown in Finder.
  An HTML file opens in the browser, where its scripts run like those of any web page.
- On the Mac, `~/.config/spot` is mode 700; the SSH key, the access token files and the config are mode 600.

Accepted trade-offs:

- The service account key does not expire. Anyone who can run programs as you can run `spot` and so use it
  within the role; it cannot leave the Keychain without a prompt. Rotate it as described in the setup.
- The `spot` user has passwordless sudo and Docker access; the VM is a single-user machine and all sessions share one trust domain.
- The GitHub token is exported as `GH_TOKEN` on the VM so agents can push and open pull requests;
  any code an agent runs there can read it. Use a fine-grained token if that is too broad.
- Secrets are exported to the sessions, global ones to every session on every VM, so any code an agent runs there can read and send them,
  and every session on the same VM can read every repository's file in `/run/spot/env`.
  Store keys scoped to what the agent needs, with spending limits where the provider offers them.
- The VM's swap file is on `/data`, so memory of a program that holds a token or secret, such as its environment, can reach that disk.
  It stays there while the VM is stopped, until the next boot makes the swap file anew.
- While a terminal is attached, every image copied on the Mac reaches the VM's X clipboard, where anything running on the VM can read it.
- Ports forwarded to the Mac are reachable by every account on the Mac (TCP loopback has no owner check); spot assumes a single-user Mac.
- `.worktreeinclude` in the checked-out branch decides which ignored files are copied to the VM.
- Toolchains and harnesses are installed from their latest releases on first boot, over HTTPS, without pinned digests.

Open issues are listed in `KNOWN_ISSUES.md`.

## Debugging

spot logs every command, everything it tells you, attaches and their end, reconnects of the IAP tunnel, port forwards
and the error output of its ssh processes to `~/.config/spot/log/spot.log` (rotated at 10 MB, two old files kept).
Each line carries the process ID and command, so the lines of one terminal can be told apart.
`AGENTS.md` lists where to look on the VM.

## Development

`make check` runs formatting, `go vet`, shellcheck (`brew install shellcheck`) and the tests; CI runs it on Linux and macOS.
`AGENTS.md` holds the instructions for coding agents working on this repository.
