# Known issues

Findings from code reviews that are not fixed yet.
Each entry scores likelihood and impact from 1 to 10.

## Sessions

### spot-gc can remove a session a terminal is about to finish
- Where: `vm/startup.sh` (`spot-gc`), `session.go` (`finish`)
- Scores: likelihood 2, impact 6
- spot-gc checks the exit marker, then removes the clean worktree.
  A terminal that claims the marker between those steps finds the worktree gone and reports an error instead of the exit status.
  Nothing is lost: gc removes only sessions without changes or commits.

### Descendants that ignore SIGTERM can outlive an interrupted `spot run`
- Where: `vm/startup.sh` (`spot-exec`)
- Scores: likelihood 3, impact 6
- After a dropped connection spot-exec sends SIGTERM to the command's process group and SIGKILL 10 seconds later.
  When the group's leader exits within those 10 seconds, spot-exec ends and stops the watcher before the SIGKILL,
  so a descendant that ignored SIGTERM keeps running.

### Only the Mac that started a dedicated session knows which VM it is on
- Where: `dedicated.go` (`markDedicated`, `dedicatedID`)
- Scores: likelihood 2, impact 3
- The record lives in `~/.config/spot/dedicated/` on that Mac.
  From another Mac, `spot ls` shows the VM without its session, and `spot attach <name>` looks on the shared VM;
  `spot attach <name> --dedicated <id>` finds it.

### The stale-VM cleanup can finish a session someone resumes at the same time
- Where: `cleanup.go` (`cleanStale`)
- Scores: likelihood 1, impact 5
- The sweep only touches a dedicated VM stopped for over 7 days, and it takes about two minutes.
  A `spot attach` of that session during those minutes finds the session finishing, and the VM may be deleted under it.
  Uncommitted changes still keep the VM.

### Only the Mac that started a dedicated session cleans up its stale VM
- Where: `cleanup.go` (`dedicatedSession`)
- Scores: likelihood 2, impact 3
- The sweep needs the session's record and the repository's top level.
  A stale VM known only on another Mac, or whose repository moved, stays until `spot rm --dedicated <id>`.

## Forwarding

### An attach killed by SIGKILL keeps its forwards while its terminal stays attached
- Where: `forward.go` (`startForwarding`)
- Scores: likelihood 4, impact 3
- The SSH master ends when spot dies, but only after its last channel closes.
  The tmux client in the same terminal survives spot, so the cua-driver forward lasts until that terminal detaches,
  just as it would with spot alive.

## Credentials

### A token minted during the first run after an upgrade can carry the old key's id
- Where: `auth.go` (`keyTokenSource.Token`)
- Scores: likelihood 3, impact 6
- A key stored before key ids were recorded gets its id file on first use.
  If `spot auth` replaces the key at that very moment, the first-use write can record the old key's id after the new one,
  and tokens of the old key count as current until they expire (at most an hour).

### A key stored in a keychain other than the login keychain is no longer found
- Where: `keychain_darwin.go` (`loadKey`)
- Scores: likelihood 3, impact 6
- spot reads only `login.keychain-db`.
  An earlier spot stored the key in the default keychain; when that was another keychain, run `spot auth` again with a new key.

## Budget guard

### Overlapping deliveries can stop the VM for an old period
- Where: `budgetguard/guard.go` (`guard`)
- Scores: likelihood 2, impact 6
- Two notifications handled at the same time both read the metadata before either writes.
  An over-budget notification of the old period can then stop the VM after a newer period was recorded.
  The VM stays stoppable and startable; spot up starts it again.
