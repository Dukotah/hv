# Security policy

## Reporting a vulnerability

Please report security problems privately through GitHub's
[private vulnerability reporting](https://github.com/Dukotah/hv/security/advisories/new)
(the **Security** tab → **Report a vulnerability**). Do not open a public issue.

Include what you found, how to reproduce it, the platform (Linux, WSL, Windows,
macOS) and the hv version or commit. You should get an acknowledgement within a
week. Fixes are released as soon as they are ready, and reporters are credited
unless they ask not to be.

Only the latest release is supported.

## Verifying releases

Release archives are listed in `checksums.txt`, which is signed keylessly with
cosign by the release workflow; each archive also has an SPDX SBOM and a GitHub
build-provenance attestation. [docs/VERIFY.md](docs/VERIFY.md) shows how to
check them with `cosign verify-blob` and `gh attestation verify`.

## Threat model

hv runs coding agents on your behalf, so anything that can talk to hv can, in
effect, type into your agents. The design assumes **other local users and remote
machines are untrusted; your own user account is trusted.** hv does not defend
against code already running as you.

### The daemon control channel

A per-user daemon owns the agents' terminals. Clients talk to it over a local
channel that only your account can open:

- **Linux, macOS, WSL:** a unix socket at `$XDG_RUNTIME_DIR/hv/hv.sock`, or
  `$TMPDIR/hv-<uid>/hv.sock` when `XDG_RUNTIME_DIR` is unset. The directory is
  forced to mode `0700` and the socket to `0600` (the directory carries the
  restriction because some systems ignore modes on socket inodes). The uid in
  the fallback path stops two users colliding; if another user owns that
  directory, hv cannot tighten it and refuses to start. A leftover socket is
  replaced only after a connect to it fails, and a non-socket file at that path
  is never removed.
- **Windows:** a named pipe `\\.\pipe\hv-<your account SID>` created with a
  protected DACL that grants access to your account and `SYSTEM` only (the
  library's default ACL is not used). Remote (SMB) clients are rejected, and a
  client checks that an existing pipe is owned by you or `SYSTEM` before
  trusting it, so another account cannot squat the name.
- `HV_INSTANCE=<name>` runs a second, separate daemon with its own socket or
  pipe, under the same rules.

There is no network listener and no authentication beyond these OS
permissions. For remote use, SSH to the machine and run `hv attach`.

### Skip permission prompts (`skip_permissions`)

The settings screen (`,`) and the config file's `skip_permissions` start new
Claude Code agents with `--dangerously-skip-permissions`, so they run tools
without asking first. It is **off by default** because it removes the agent's
own safety prompts: an agent that misreads a task, or follows instructions
injected through a file or web page it reads, can then edit, delete or run
anything your account can. Turn it on only for agents working on code you can
afford to lose, ideally in a sandbox or container. It affects new agents only.

### Hooks edit your agent's settings file

`hv hooks install` adds entries to Claude Code's settings file
(`~/.claude/settings.json`, or the file given with `-path`) so the agent runs
`hv agent-hook` on state changes. Those entries run as you, inside your agent,
on every matching event. hv:

- writes only entries carrying its own version marker, and never overwrites,
  reorders or removes anything it did not write;
- keeps a backup of the original file (`settings.json.hv.bak`) on its first
  rewrite;
- writes hook state as small files under your user cache directory
  (`HV_HOOK_STATE_DIR` to override).

To inspect or remove them:

```sh
hv hooks status      # installed and current? exit 0 yes, 1 no
hv hooks diff        # print the file install would write; changes nothing
hv hooks uninstall   # remove exactly the entries hv wrote
```

If `hv` on your `PATH` is replaced by something malicious, the hook runs it;
protect the install location as you would any binary your shell runs.

### Pasted text

Bracketed-paste markers inside pasted text are stripped before the paste
reaches an agent, so pasted content cannot end the paste early and inject
keystrokes (including Enter). Bypasses of this are in scope.

### In scope

Anything that lets another user or a remote party reach the control channel,
read or type into an agent, read hook or queue state, or makes hv modify files
it should not. Also: paste-injection bypasses, and hv running a program other
than the one configured.

### Out of scope

What an agent itself does with the permissions you give it, and attacks that
require already running code as your user.
