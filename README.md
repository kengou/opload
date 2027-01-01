# Opload

Opload is a macOS menu bar app that makes 1Password secrets instantly available
to your development tools, terminals and AI coding agents.

- **Select** secrets from 1Password and give each one an environment variable
  name.
- **Approve** access through 1Password.
- Opload **keeps** the secrets in memory for as long as you choose.
- Your tools **get** them without repeated approval prompts.
- **See** which program read which secret, and **forget** them by hand or
  automatically when the screen locks or the Mac sleeps.

Inside the app is a command, `opload`. Your shells use it, and it also works
without the app.

**How it works:** one long-lived, per-user **agent** is the only process that
talks to 1Password, through the official 1Password SDK and the desktop app.
1Password approves per process, so one process asking for the whole profile
keeps prompts low: a load resolves every missing secret in one call.
Values are cached in agent **memory only**: opload writes no secret value to
disk (no cache file, no keychain entry), and the agent disables core dumps for
itself. Go cannot scrub memory; a dropped value is merely no longer referenced.

**What an approval opens:** approving 1Password's prompt opens your whole
account to the agent process, not only the secrets of your profile, for about
ten minutes of use. After that 1Password asks again by itself, when the agent
next needs it. opload calls 1Password only for a request that needs it, never on
a timer, so no prompt appears that nobody asked for. The agent itself gives out
only the secrets on your list, and asks you with Touch ID before a new one gets
on it (see "The list is kept in memory").

macOS only. 1Password Connect is not supported (the SDK has no support for it),
and the `op` command line tool is neither used nor needed.

## Install

Requires macOS 26 or later for the app, the
[1Password app](https://1password.com/downloads/mac/) in Applications, and to
build it Go 1.27+ and Xcode.

1. In the 1Password app, switch on **Settings > Developer > Integrate with
   1Password SDKs** (some versions call it "Integrate with other apps").
2. Build and install the app:

   ```bash
   make app-install   # builds, signs and copies Opload.app to /Applications
   ```

3. Open Opload, choose **Secrets > Add from 1Password**, and enter your account:
   the name shown at the top of 1Password's sidebar. Then pick a secret and give
   it a name.
4. Choose **Connect your terminal** on the Secrets screen (or in Settings). It
   creates the link `~/.local/bin/opload` to the command inside the app, shows
   the line for your shell, and checks that a new shell finds both:

   ```bash
   export PATH="$HOME/.local/bin:$PATH"; eval "$(opload env)"
   ```

   Put the line at the end of `~/.zshrc`, or for bash of `~/.bash_profile`.
   Opload shows it and does not write to your shell files, and it never replaces
   a file at `~/.local/bin/opload` that is not its own link.

Without a certificate it signs ad hoc, and 1Password may ask again after each
build. To use your own, put `CODESIGN_IDENTITY ?= <its SHA-1>` into a file
`local.mk` next to the `Makefile`; git ignores it. After installing a new build,
run `opload agent stop` once: a running agent keeps executing the old
binary.

**The signature.** The agent loads 1Password's library. `make` signs `opload`
with the entitlement `com.apple.security.cs.disable-library-validation`, without
which the hardened runtime refuses the library, and with a library constraint
that admits only 1Password's team (`2BUA8C4S2C`), so that no other library gets
in that way. The menu bar app itself has neither. 1Password also appears to tie
an approval to the binary's signing identity: with a fixed identifier and your
identity it stays the same across rebuilds, with an ad-hoc signature it does
not.

### Only the command

Without the app, `opload` needs Go 1.27+ with cgo (Xcode's command line tools):

```bash
make install   # builds, signs, installs to ~/dotfiles/bin/opload
```

```bash
opload config set OPLOAD_ACCOUNT "My Team"   # or let `opload init` ask for it
```

(Override the location with `make install INSTALL_DIR=~/bin`.) With the app you
do not need this: a second copy can become another version than the app's.

## In your shell

With the line from "Install" in place, shell startup defines lazy functions
only — no call to 1Password, no prompt. The first time you use a secret, the
agent fetches **every** stale profile entry in one batch, and later uses are
served from agent memory until the TTL ends or the agent forgets them (see "The
agent"). For a secret named `JIRA_PAT`:

```bash
jira_pat                 # resolves via the agent, exports $JIRA_PAT (silent)
echo $JIRA_PAT           # normal env var from now on
curl -H "Auth: $(jira_pat)"                      # or capture inline
curl -H "Auth: $(opload get JIRA_PAT)"           # same, without the stub
```

`opload init` picks a vault and items in the terminal instead of the app; it
writes the same profile, `~/.config/opload/profile.env`.

## Menu bar app

`Opload.app` puts opload in the menu bar (no Dock icon). It shows which secrets
the agent has loaded, loads or clears them, and has a window with today's
activity, the profile's secrets (adding one from 1Password), the audit log,
`doctor`'s checks and the settings. It needs macOS 26 or later.

```bash
make app-install   # builds, signs and copies Opload.app to /Applications
opload agent stop  # the next request starts an agent of the new build
```

Build it with your own identity (`CODESIGN_IDENTITY=...`) or ad hoc
(`CODESIGN_IDENTITY=-`), as under "Install". The embedded `opload` is signed
with the command's identifier `com.opload.cli`, so with a certificate (same
identifier, same team) both have the same designated requirement; ad-hoc
signatures differ whenever the code does.

**First run.** Switch on the 1Password setting under "Install", then set the
account: Settings in the app's window, "1Password account", the name at the top
of 1Password's sidebar. When a load, the Add sheet or `doctor` fails for want of
it, the popover says so and opens Settings. There, "Save and restart agent"
applies it; nothing is loaded and 1Password asks nothing until you do something
that needs it.

- **Quitting.** `Quit Opload` closes the app only: the agent and the loaded
  secrets stay as they are. Without the app, with forgetting on sleep switched
  on, secrets are forgotten after waking instead of before sleep; with
  forgetting on lock switched on, a user switch that does not lock the screen
  does not forget them. `Quit and forget secrets` stops the agent, so the
  secrets are forgotten now; a shell that asks for a secret starts the agent
  again and loads through 1Password.
- **Update**: run both commands above and open Opload again. The link that
  "Connect your terminal" makes leads into the app, so the command is updated
  with it. If you installed the command with `make install` too, update it as
  well or remove it: an older command starts an older agent.
- **Default locations only.** A shell that sets `OPLOAD_RUNTIME_DIR`,
  `OPLOAD_PROFILE`, `OPLOAD_AUDIT_LOG`, `XDG_CONFIG_HOME`, `XDG_STATE_HOME` or
  `XDG_RUNTIME_DIR`, or changes or unsets `TMPDIR`, talks to another agent or
  names another file than the app; `opload doctor` says so, and so does the check
  in "Connect your terminal".
- **Names, never values.** The app has no request that returns a secret value,
  and it never talks to 1Password itself.
- **1Password prompt.** Each new agent asks for one approval. While the agent keeps running, reads come
  from memory until the time limit (`OPLOAD_CACHE_TTL`) runs out or the secrets
  are forgotten. The app starts the agent through launchd when it can, so that
  the prompt is not attributed to the app.
- **Cancel** stops opload's waiting at once, and nothing of the load is kept.
  It cannot close 1Password's prompt: **close it yourself**. Until the prompt is
  answered, closed or given up (about three minutes), everything that needs
  1Password fails with "close the remaining 1Password prompt to continue";
  secrets already loaded stay available. Approving the leftover prompt loads
  nothing, but it does open the account to the agent for about ten minutes, as
  any approval does. The app shows "Loading cancelled" (or "1Password is still
  asking", when a lock, a sleep, Forget or a timeout left the prompt behind) and
  offers no Load until the prompt is gone; it retries nothing by itself.
- **Settings** live in `agent.env` beside the default profile. Change them on
  the Settings screen or with `opload config set|unset`. An environment variable
  wins over the file, and a change applies when the agent next starts; until
  then the app says so and offers "Restart agent".
- **Forget on lock or sleep** is off by default. `OPLOAD_CLEAR_ON` is `off`,
  `lock`, `sleep` or `lock,sleep`; with `lock`, requests that return secrets or
  ask 1Password or you are also refused while the screen is locked (status, clear,
  cancel, remove, rename, putting the profile back and stop still answer).
- **Who asked.** The audit log names a known coding agent (for example
  `claude`), `you` for a command typed into a terminal, `you via <program>`,
  another program or app by its name, `launchd job <label>` or `unknown` (see
  "Audit log"). This is a debugging aid, never an access control.
- **Start at login** is a switch on the Settings screen.
- **Notify when a secret is read** is a switch on the Settings screen, off at
  first; macOS asks once for permission. A banner names the reader and the
  secrets, never a value (also on the lock screen, if macOS shows previews
  there), and a click opens the audit log. There is one per program and burst,
  and none without the app running; the audit log is the complete list. A read
  that was stopped while its answer was being sent may still be announced.
  Notifications are a convenience and no protection: a program of your user can
  prevent them.
- Light and dark follow the system appearance.
- **The icon**, a key dropping into a tray, is drawn by `app/icon/make-icon.swift`
  into the checked-in `app/icon/Opload.icns`; draw it again with
  `swift app/icon/make-icon.swift`.

## The profile

`~/.config/opload/profile.env` (override with `$OPLOAD_PROFILE`) maps env var
names to explicit [secret references](https://developer.1password.com/docs/cli/secret-references/):

```bash
# Jira PAT  [api_credential]
JIRA_PAT=op://Work/abcdefghijklmnopqrstuv2345/credential
GITLAB_TOKEN=op://Work/GitLab/token
```

- `opload init` appends/updates entries. You can edit the file by hand too; a
  running agent uses the change once you say so (see "The list is kept in
  memory"). Re-adding an item updates its existing entry (found by its reference, whatever it is called) instead of
  appending a duplicate. References are
  `op://<vault>/<item ID>/[<section>/]<field>`; vault, section and field use
  their name when it consists only of letters, digits, `-`, `_`, `.` and
  spaces, and their ID otherwise. A title that maps to a reserved variable name
  (see `add` under "The agent") gets an `OP_` prefix, with a note. In a name
  made from a title, `Ä`, `Ö`, `Ü` and `ß` become `AE`, `OE`, `UE` and `SS`. An item whose
  secret field is a one-time password is skipped with a warning.
- An entry can be removed and renamed in the menu bar app or by editing its line.
  After a rename, shells that are open still use the old name: a value they
  already exported stays, but loading it there fails. Open a new shell or run
  `eval "$(opload env)"` again, and change scripts that use the old name. Audit
  log rows written before the rename keep the old name.
- The profile must be a regular file of at most 1 MiB. `init`, `add` and a
  rename refuse a change that would make it larger, and leave it as it is.
- `init` writes through a temporary file and a rename: the directory must be
  writable, a read-only profile is refused, and a symlinked profile stays a
  symlink (the target is rewritten). A symlink whose target does not exist yet
  is written through the link, creating the target.
- The format is **`op run --env-file` compatible**, so the same file also
  works with 1Password's command line tool, if you have it:
  `op run --env-file ~/.config/opload/profile.env -- cmd`.
- Refs that name the item by ID (what `init` writes) mean renaming an item in
  1Password can never silently rename your env var or switch which field gets
  exported; a ref that names the item by title, like `GITLAB_TOKEN` above,
  follows the title.
- A one-time-password reference (`?attribute=otp` or `?attr=otp`; the value `totp` too) is rejected:
  such a code changes every 30 seconds and cannot be cached. Like any invalid
  line, it makes the whole profile fail to load, with the line number. Parse
  errors give the line number and do not show the text left of `=`, except the
  duplicate-entry error, which names an entry that already passed validation on
  an earlier line; a value is quoted only when it starts with `op://`, so a
  plain secret pasted by mistake is not echoed.

## Commands

| Command | Description |
|---------|-------------|
| `opload init` | Pick vault/items (TUI or `--vault`/`--items`), write profile entries |
| `opload env` | Emit lazy function stubs for `eval` (plus `opload-warm`, `opload-list` helpers) |
| `opload env --export` | Emit `export NAME='value'` lines (eager; refuses a TTY) |
| `opload get NAME` | Print one secret value for `$()` capture (refuses a TTY unless `opload get --force NAME`) |
| `opload warm` | Fetch every stale or missing profile secret into the agent now |
| `opload reload` | Re-read every profile secret, whatever its age — run after rotating a secret |
| `opload shell` | Subshell with every profile secret exported; exit to unset |
| `opload agent run` | Run the agent in the foreground |
| `opload agent start --detached` | Start the agent for a program; answers with one line of JSON (see "The agent") |
| `opload agent status` | Show agent pid, start time, profile, TTL and per-secret cache freshness |
| `opload agent stop` | Stop the agent (it restarts on demand) |
| `opload config get\|set\|unset\|path` | Read or edit the agent settings file (see "Agent settings file") |
| `opload paths --json` | Print where the agent and its files are, as one JSON object |
| `opload audit` | Query the agent's activity log (see below) |
| `opload doctor` | Diagnose 1Password app, account, sign-in, signature, settings-file, profile, agent and audit log setup (starts the agent) |

`opload warm`, `reload`, `shell`, `agent run|status|stop` and `doctor` reject
extra arguments (exit 2); `-h` prints usage and does nothing.

`opload paths --json` prints `runtime_dir`, `socket`, `agent_log`, `profile`,
`settings` and `audit_dir` as absolute paths, as this shell resolves them, and
creates nothing.

Helpers defined by `eval "$(opload env)"`:

| Helper | Description |
|--------|-------------|
| `opload-warm` | Fetch every stale or missing profile secret and (re-)export every `$ENV_VAR` into the current shell |
| `opload-list` | List the lazy functions defined in this shell |

Each stub is named after its entry in lower case (`JIRA_PAT` → `jira_pat`).
A name that would collide with a shell keyword, a builtin, a command on your
`PATH` or a function the shell calls by itself (`precmd`, `preexec`, `chpwd`,
...) is defined as `op_<name>` instead (`TIME` → `op_time`, `AWS` →
`op_aws`), with a note on stderr, so the real command keeps working.

Variables opload never exports or unsets include `PATH`, `HOME`, `SHELL`,
`IFS`, `PS0`–`PS4`, `PROMPT`, `RPROMPT`, `RPS1`, `HISTFILE`, `TMPDIR`,
`BASH_ENV`/`ENV`/`ZDOTDIR`, everything starting with `LD_`, `DYLD_`, `LC_` or
`OPLOAD_`, the variables an agent takes over from the shell that starts it, such
as `OP_ACCOUNT` and `XDG_CONFIG_HOME`, and the helpers' own names `__out`,
`__rc`, `__v` (examples, not the full list). Entries with such names are skipped
with a warning; rename them in the profile.

An entry that fails to resolve does not block the rest: `opload env --export`,
`opload-warm` and `opload shell` warn about it on stderr and export everything
else (`opload warm` only fills the agent and reports counts, not names). The
exception is a failure of 1Password as a whole (not approved, no answer, app not
reachable) or a locked screen: the first entry reports it, and the others say
that the batch stopped there. The failed names are treated
differently:

- `opload shell` removes every profile name from the subshell's environment
  first and then sets the resolved ones, so a stale inherited value cannot
  pass as freshly loaded; a failed name is absent. Names opload never
  exports are neither removed nor set.
- `eval "$(opload env --export)"` leaves a failed name with whatever value the
  shell already had.
- `opload-warm` runs `opload env --export` once, unsets the profile variables,
  evals the export lines, and returns 1 if any entry is not exported, naming
  each on stderr (0 when all are; an empty secret counts as not exported). If the export fails
  entirely, nothing is unset and its status is returned. Because it evals the
  export lines, shell tracing (`set -x`) or a DEBUG trap shows them, values
  included.
- `opload reload` re-reads every profile secret in one request. A secret whose
  re-read fails keeps its previously cached value (and its age). It prints
  `agent reload: N refreshed, M failed` and exits 1 when M > 0; if nothing
  could be re-read (not approved, prompt still open) it fails and the cache is
  untouched.

### The list is kept in memory

The file is only where the agent starts. When 1Password lets the agent in, the
agent reads the profile once and keeps that list in memory until it stops. From
then on a change of the file has **no effect**: one approval opens the account
for minutes, and any program could otherwise write a reference into the file and
read a secret you never chose.

- **A new secret needs your yes.** Before the agent adds one, macOS asks for
  Touch ID or your login password, for up to a minute. This holds for "Add from
  1Password", for `opload init` and for a changed file. For the last two the agent
  looks the secrets up in 1Password first, and the question names each with its
  title there, its field and its vault, because the title in the file can lie. A
  secret that 1Password does not have is named by its reference. Many new secrets
  take several questions; one "no" and nothing changes. What is in the file at the
  first approval needs no such question: the approval is the yes.
- **A change is noticed** about once a minute, and whenever the status is asked
  for. The app says "Your profile file was changed outside Opload", `opload
  agent status` and `opload doctor` say it too, and the audit log gets one line
  with the names. macOS does not tell which program it was.
- **You decide** on the Secrets screen. "Put it back" writes the file as the agent
  knows it. "Use the changed file" makes it the list, with Touch ID when that
  brings in a secret; secrets that are no longer on it are forgotten. Until then
  the agent adds, removes and renames nothing. In the terminal, `opload agent
  stop` starts over with the file as it is.
- **What this does not stop.** A change made while no agent runs, or before the
  first approval, is on the list. So is one by a program that also stops the
  agent; you then see 1Password's prompt again, at a moment you did not ask for
  it. Deny it and look at the Secrets screen or the file.

## The agent

- Starts on demand at the first `get`/`warm`/`env --export`/`reload`/`shell`:
  that command spawns it directly, detached from the terminal and with working
  directory `/`; no launchd/systemd setup required. Programs use `opload agent
  start --detached` (below).
  `opload agent run` runs it in the foreground (in the caller's directory) if
  you prefer supervising it yourself.
- Runtime directory (socket, lock, log): `$OPLOAD_RUNTIME_DIR`, else
  `$XDG_RUNTIME_DIR/opload`, else `<temp dir>/opload-<uid>`; it must be an
  absolute path (read by every invocation, so a shell with a different value
  talks to a separate agent). A relative `XDG_RUNTIME_DIR`, `XDG_CONFIG_HOME`
  or `XDG_STATE_HOME` is ignored. opload creates the directory `0700`; an existing directory with
  group/other permission bits is refused, with an error saying to run
  `chmod 700 <dir>` (it is not changed silently).
- **Trust model.** The socket directory is private to your user (`0700`,
  ownership-checked), and any process running as you can talk to the agent and
  obtain every secret on the agent's list, without a new prompt. It cannot obtain
  another secret of your 1Password account: only you put one on the list (see
  "The list is kept in memory", also for what that does not stop). Cached
  values are served until the TTL ends or the agent forgets them, even while the
  1Password app is locked; with `lock` in `OPLOAD_CLEAR_ON`, none are served
  while the screen is locked.
  Same idea as ssh-agent, except that this agent hands out the secret values
  themselves.
- **What else any process of yours can ask for**, also without a new prompt
  while 1Password's authorization lasts:
  - `status`: the profile's path, entry names, vaults and item titles (from the
    profile's comments), and how the file differs from the agent's list; what is
    cached and until when; the last failed read of
    each entry (the error text) and a profile error; what 1Password is asked
    for and by whom, and whether a prompt was left behind; and the agent's pid,
    start time, TTL, audit directory, clear policy, lock watch state, and account
    name; no secret values. `cached_values` is the number of
    values the agent holds in all, expired ones included;
  - `vaults`, `items`, `fields`: the names of your vaults and items (so every
    item title) and the labels and types of an item's fields; no values. To
    answer `fields` and `add` the agent reads the whole item, values included,
    and keeps none of it;
  - `add`: write a new entry to the profile, after you confirmed it with Touch ID
    or your password. It refuses one-time-password fields,
    names over 128 characters and reserved names, and never points an existing
    name at another secret. Reserved are the names opload never exports, those
    of the agent's environment (see "Environment"), those 1Password's own `op`
    tool reads, and some that make other programs run commands, load code or
    trust another server, such as `GIT_SSH_COMMAND`, `PYTHONPATH` or
    `HTTPS_PROXY`. That list covers common cases and is not complete. `add`
    creates a missing directory only for the agent's default profile path;
  - `remove`: delete an entry's line from the profile, with the title comment that
    `init` or `add` wrote directly above it, and forget its value, unless
    another entry has the same reference. It reveals nothing. It takes any name
    up to 4096 characters, as `rename` does for the old one, so that an entry
    whose name is too long for `add` can be corrected.
    A request that is loading secrets or asking 1Password at that moment ends with
    `cleared`; try it again;
  - `rename`: change the name on an entry's line and nothing else. The value
    stays loaded. The new name must be one that `add` accepts and that no other
    entry has;
  - `use_profile`: make the changed file the agent's list, after you confirmed
    every secret that is new in it. Without a new one nobody is asked: the
    change is then only names and removals;
  - `restore_profile`: write the file as the agent knows it, which discards the
    changes in it;
  - `clear`: make the agent forget its cached values;
  - `cancel`: end what the agent is loading or asking 1Password for, for every
    client at once. Each of these requests fails with `cancelled` and gets no
    value, also none that was held, and what it had read is not kept; try it
    again. An `add` that has already written its entry, or found it in the
    profile, still succeeds. `cancel` extends no value's lifetime and
    forgets nothing. Repeated cancels can only delay loads, which a process of
    yours can also do with `clear` and `stop`;
  - `doctor`: run the agent's checks. The reply holds nothing 1Password said;
  - `stop`: end the agent.

  Each `vaults`, `items`, `fields`, `add`, `remove`, `rename`, `use_profile`,
  `restore_profile`, `doctor`, `cancel` and carried-out `clear` request is in the
  audit log; `status` and `stop` are not. Of these, the terminal commands send
  `vaults`, `items`, `fields` and `use_profile` (`init`) and `doctor`; the others
  are there for the menu bar app. Caller names in the log are attribution, never
  permission: the agent allows or refuses nothing because of them.
- Serves secrets from memory for `OPLOAD_CACHE_TTL` (default **24h**; a Go
  duration such as `12h` or `90m`, `7d` is rejected), read once when the agent
  starts, or until it forgets them (with `lock`, it also serves none while the
  screen is locked; see "Forgetting on lock or sleep"). `opload agent status` prints the TTL in effect;
  changing it requires `opload agent stop`. An invalid value is reported when
  an agent would be spawned; it does not affect `agent stop`/`status` or
  requests to a running agent. A value is refetched on first use after the TTL
  has passed (about once a day with the default); whether that asks for
  approval is 1Password's decision.
- About once a minute the agent drops every cached value older than the TTL.
- The first resolve batch-fetches every stale profile entry, in one call.
- 1Password is asked by one request at a time. A call whose request was
  cancelled, cleared, locked out or slept through is left behind and its answer
  thrown away; until it returns, requests that need 1Password fail with
  `prompt_open` and nothing is queued. `opload agent stop` does not wait for it.
- Stops at reboot, at `opload agent stop`, and at logout.
- Replies of the socket protocol carry `proto` and, on failure, `error_code`;
  the codes are listed in `wire.go`.

**Picking up a changed secret:** `opload reload` re-reads every profile secret
into the agent. Shells that already exported a value keep the old one until you
run `opload-warm` there (or `unset NAME; name`).

### Starting it from a program

```bash
opload agent start --detached
```

It prints one line of JSON and nothing else on stdout, and exits 0 when `ok` is
true, 1 when not:

```
{"ok":true,"pid":4242,"method":"launchd","proto":2}
```

`method` is `launchd`, `direct` or `already_running` (this command started
nothing; an agent that already answers is reported before any setting is
checked). A failure has `ok` false, `error_code`, `error`
and usually `log`, the path of the agent log:

| `error_code` | Meaning |
|--------------|---------|
| `bad_settings` | `agent.env` cannot be trusted or read, or a setting has a bad value |
| `lock_watch_unavailable` | `OPLOAD_CLEAR_ON` asks for something this system cannot do |
| `start_failed` | every other cause, such as an older agent that is still running |

A missing account or app is not a start failure: the agent starts, and the first
request that needs 1Password fails with `no_account`, `app_missing` or
`app_unreachable`.

The command starts the agent as a launchd job, so that the 1Password prompt is
opload's. The job's environment is written to
`agent.plist` in the runtime directory, so only these variables may go into it:
`HOME`, `USER`, `LOGNAME`, `PATH`, `TMPDIR`, the three `XDG_*` directories,
`OPLOAD_RUNTIME_DIR`, `OPLOAD_AUDIT_LOG` and variables named like the keys of
`agent.env`, and `OP_ACCOUNT`. `PWD` and a leftover `OPLOAD_OP_BIN` are left
out. The agent is
started directly instead when:

- the starting environment holds any other variable the agent would get (see
  "Environment"), such as `OPLOAD_PROFILE`;
- a value holds a newline, a carriage return or another control character
  (a tab is fine);
- launchd does not bring the agent up (the agent log says so).

`opload agent stop` stops the agent; the launchd label stays loaded, and the
next start through launchd replaces it.

### Environment

The agent gets only these variables. All others are dropped, also when you run
`opload agent run` yourself:

- opload's own: everything starting with `OPLOAD_`;
- 1Password's: `OP_ACCOUNT`;
- user, directories and session: `HOME`, `USER`, `LOGNAME`, `PATH`, `PWD`,
  `TMPDIR`, `XDG_CONFIG_HOME`, `XDG_STATE_HOME`, `XDG_RUNTIME_DIR`.

Proxy and certificate variables are not among them: the 1Password app uses the
network, the agent only talks to that app.

Service accounts (`OP_SERVICE_ACCOUNT_TOKEN`) are not supported: the agent signs
in with the 1Password app. 1Password's SDK signs a service account in with code
that it compiles in memory, and allowing that would weaken the protection of the
process that holds your secrets.

## Agent settings file

`agent.env` holds settings for an agent that no shell gives them to. It is at
`$XDG_CONFIG_HOME/opload/agent.env`, else `~/.config/opload/agent.env`;
`OPLOAD_PROFILE` does not move it.

```bash
opload config set OPLOAD_CACHE_TTL 12h
opload config get OPLOAD_CACHE_TTL    # what the file holds, not the environment
opload config unset OPLOAD_CACHE_TTL
opload config path
```

| Key | Value |
|-----|-------|
| `OPLOAD_CACHE_TTL` | how long the agent keeps a secret, such as `45m` or `24h` |
| `OPLOAD_CLEAR_ON` | `off`, `lock`, `sleep` or `lock,sleep` |
| `OPLOAD_ACCOUNT` | the 1Password account: the name at the top of its sidebar, or its ID. When it is not set, `OP_ACCOUNT` from the environment is taken |

- One `KEY=value` per line; `#` starts a comment line.
- An environment variable of the same name wins over the file. An empty value
  counts as not set.
- The file is read when an agent starts. After a change, run
  `opload agent stop`.
- The file must be a regular file that you own and that group and others cannot
  write, because it says which account the agent asks. If you trust
  its contents, fix the mode:

  ```bash
  chmod 600 ~/.config/opload/agent.env
  ```

- An unknown key only warns (in the agent log and in `opload doctor`). A bad
  value, a malformed line or a known key set twice stops the start. Lines from
  the time of `op` (`OPLOAD_OP_BIN`, `OP_BIOMETRIC_UNLOCK_ENABLED` and so on)
  are unknown keys now: remove them when you like.
- The account is fixed for the life of an agent; after changing it, run
  `opload agent stop`.

## Forgetting on lock or sleep

`OPLOAD_CLEAR_ON` makes the agent forget its cached values by itself. It is off
by default.

| Value | The agent forgets |
|-------|-------------------|
| `off` | only on a manual clear, when a value's TTL ends, or when it stops |
| `lock` | also when the screen locks or, with the menu bar app running, when you switch to another user; it refuses requests while the screen is locked |
| `sleep` | also after the computer slept |
| `lock,sleep` | both |

```bash
opload config set OPLOAD_CLEAR_ON lock,sleep
opload agent stop   # the next request starts an agent with the new value
```

Forgetting means that the agent no longer holds a reference to the values and
no longer serves them. Memory is not scrubbed. Shells that already exported a
value keep it.

- **`lock`:** while the screen is locked, requests that return secrets or ask
  1Password fail with the code `locked`; `status`, `clear`, `cancel`, `remove`,
  `rename` and `stop` still answer.
  Unlock and try again.
- **A dead lock watch** counts as locked: if the agent cannot tell whether the
  screen is locked, the same requests fail with `locked` and say why. It tries
  to set up a new watch once a minute; `opload agent stop` also fixes it (the
  next request starts a fresh agent).
- **A request under way** when a clear arrives gets no secrets or 1Password
  data back. One that still needs them fails with `cleared`, or `locked` while
  the screen is locked; try again. An `add` that has already written its entry,
  or found it in the profile, still succeeds.
- **What `lock` protects against:** the lock state comes from a system key that
  other programs of the same user can probably change. So it protects against a
  person at a locked screen, not against a program already running as you.
- **`sleep`:** the agent by itself acts after waking: it forgets before it
  answers the first request after a sleep. With the menu bar app running, the
  app also sends a clear before the computer sleeps. Without a request, the
  agent forgets within about a minute of waking. `sleep` refuses nothing.
The screen-lock key that macOS posts is undocumented. If a release drops it,
the agent starts as before but no longer notices the lock. Repeat this test
after a macOS update. It uses its own directories, so it does not touch your
agent, but it reads two real secrets: use references of a test item, and expect
1Password's prompt. Run it in a new terminal window, in a checkout of this
repository.

Start an agent with the policy `lock`; expect `2 fetched` and both entries
fresh:

```bash
D=$(mktemp -d /tmp/opload-cp2.XXXXXX); mkdir -m 700 "$D/rt" "$D/audit" "$D/cfg"
go -C cli build -o "$D/opload" .
printf 'A=op://VAULT/ITEM/FIELD\nB=op://VAULT/ITEM/OTHER\n' > "$D/profile.env"   # your test item
export OPLOAD_ACCOUNT="My Team"                                              # your account
export OPLOAD_RUNTIME_DIR=$D/rt OPLOAD_AUDIT_LOG=$D/audit
export OPLOAD_PROFILE=$D/profile.env XDG_CONFIG_HOME=$D/cfg OPLOAD_CLEAR_ON=lock
"$D/opload" warm
"$D/opload" agent status
```

Run the next command, press Ctrl-Cmd-Q within 15 seconds, stay locked for at
least 30 seconds, then unlock:

```bash
( sleep 20; "$D/opload" get A > "$D/while-locked.txt" 2>&1 ) &
```

Then check. Expect a refusal that says the screen is locked, both entries
`not cached`, and a log line ending in `(screen_lock)`:

```bash
cat "$D/while-locked.txt"
"$D/opload" agent status
grep cleared "$D/rt/agent.log"
```

Test sleep on its own:

```bash
"$D/opload" agent stop; export OPLOAD_CLEAR_ON=sleep; "$D/opload" warm
```

Choose Apple menu, Sleep. Wait 30 seconds, wake, unlock, then expect both
entries `not cached` and a line ending in `(sleep)`:

```bash
"$D/opload" agent status
grep cleared "$D/rt/agent.log" | tail -1
```

Clean up, then close that terminal window (it still has the test variables):

```bash
"$D/opload" agent stop; rm -rf "$D"
```

## Fewer prompts

1. **Let the agent live**: 1Password approves per process, and the agent is the
   one process that asks. Don't `agent stop` out of habit.
2. **Let it hold the values** (`OPLOAD_CACHE_TTL`): held values need no prompt,
   also while the 1Password app is locked (with `lock` in `OPLOAD_CLEAR_ON`, not
   while the screen is locked). An approval itself does not last: after about ten
   minutes without use it is gone, and the next load asks again.
3. **Build with `make install`**: with a stable signing identity a rebuild looks
   like the same program.

## Audit log

This is the agent's activity log: one JSON line per secret the agent handled
for a request, with the env var name as the item, the vault from the `op://`
ref, the mode (`get`, `warm`, `export` or `reload`), whether it was a cache hit
and who asked; never secret values. Other lines have these modes:

- `clear`: the agent forgot its values. `source` says what asked (`manual`,
  `screen_lock`, `session` for a switch to another user's session, sent by the
  menu bar app, or `sleep`) and `cleared` how many values it
  dropped. A clear the agent did by itself is logged only when it dropped one,
  and has no caller.
- `cancel`: one line per request. `cancelled` is `true` when it ended at least
  one request that can ask 1Password, else `false`, which `opload audit` shows as
  `cancel (no load)`. The requests it ended have the error `cancelled`.
- `vaults`, `items`, `fields`, `add`, `doctor`: one line per request. `vault`
  and `item_id` are 1Password IDs; `item` (on `add`) is the entry name. An `add`
  that found the entry already in the profile and wrote nothing has `existing`
  `true`, which `opload audit` shows as `add (exists)`.
- `remove`, `rename`: one line per request. `item` is the entry name, for a
  `rename` the new one, with the old one in `old_name`. `removed` or `renamed` is
  `true` when the profile was changed, and only then `vault` holds the vault of
  the entry's reference. `opload audit` shows a `rename` as `OLD → NEW`, and one
  that found nothing to do as `remove (not there)` or `rename (no change)`. A
  failure is logged as its code.
- `profile_changed`: the agent found the profile file changed by something else.
  `change` names the entries. It has no caller, and there is one line per change.
- `use_profile`, `restore_profile`: what was done about it. A `use_profile` has a
  line for each secret it brought in, with its name and vault, else one line. A
  question that you declined, or that nobody answered, has the error
  `not_confirmed`, also on an `add`.
- a request refused because of the screen lock has the error `locked`. A `get` or
  `export` whose lines were already written when a lock, a clear or a cancel
  stopped its reply gets one more line, with the error `locked`, `cleared` or
  `cancelled`: none of its values were sent.

It lives under `~/.local/state/opload/access-YYYY-MM-DD.log` (override:
`$OPLOAD_AUDIT_LOG`, a directory; `$XDG_STATE_HOME/opload` when that is set).
File dates are UTC. Files are kept 14 days; old ones are removed when the
agent next writes on a new day.

- `cached` is `true` when the value came from memory, `false` when this
  request asked 1Password for that entry, and absent when the entry was skipped
  because the batch had already stopped at an earlier entry (the error is
  recorded). It is also absent on the other lines above and on a cached value
  that was withheld. `opload audit --uncached` lists the lines with `cached`
  `false`: the secrets 1Password was asked for. When a call fails as a whole,
  is cancelled or is locked out, only its first entry has a line.
- The summary that `opload audit` prints below its table counts every line
  listed, those with the error `locked`, `cleared` or `cancelled` included: each is
  one of its errors.
- Errors recorded here and in the agent log can include 1Password's error text,
  cleaned and cut (no values).
- `opload-warm` reads are logged with mode `export`.
- Not logged: uses of a variable that is already exported in a shell (the lazy
  function returns it without asking the agent), and `status` and `stop`
  requests.
- The log file is writable by your user. It is a debugging aid, not a
  tamper-evident audit trail.

### Who asked

On macOS the agent asks the kernel which process sent a request and follows its
parents. The line of a request then has these fields; a clear the agent did by
itself has no `actor`, `via`, `context` or `trace`, and its `pid`, `ppid` and
`pname` are the agent's pid, its parent's pid and its parent's name:

- `actor`: who the request is attributed to;
- `via`: the script or program closest to the command, when it is not the actor;
- `context`: where it ran, such as `in iTerm2`, `in tmux`, `over ssh` or
  `launchd job <label>`;
- `trace`: how complete the chain of parents was;
- `pid`, `ppid`: from the kernel, or the client's own when the kernel could not
  be asked; `pname` is always what the client said about its parent.

The `PROCESS` column shows them together, for example
`you via release.sh in iTerm2`, and `opload` for a clear the agent did by
itself. The actor is the first of these that applies:

1. a known coding agent anywhere between the command and the terminal window or
   app: `claude`, `codex`, `gemini`, `cursor-agent`, `aider`, `opencode`,
   `goose`, `amp` or `copilot`;
2. `you`, when the command ran from the shell you type into and still has its
   terminal. A script or program in between shows as `you via <program>`;
3. otherwise a program in the chain, by its name: the outermost one (furthest
   from the command) or, when a program under your shell took the command off
   your terminal, the outermost one that did (`via` names the closest one);
4. an app that ran it without a terminal, by the app's name;
5. `launchd job <label>`, for a background job with no script or program in it;
6. `unknown`.

A script or program that calls itself `you` or `unknown`, or whose name starts
with `you` and a space, is shown with ` (program)`.

| `trace` | Meaning |
|---------|---------|
| `traced` | the chain was followed without a gap |
| `partly` | a parent had exited, or the chain could not be followed to the top, but the terminal, session or app is still known. With the gap between the command and your shell, the actor is never `you` |
| `untraceable` | such a gap with nothing left to place the command (it can still carry a name), nothing in the chain to name (`unknown`), or the kernel could not be asked |

Limits:

- A program that types into your terminal looks like you.
- A tool that runs commands on your terminal, such as `make`, shows as
  `you via <program>`.
- A script typed inside an attached `screen` session is shown under its own
  name, without `you`.
- Any program can choose its name, so names can be faked. They are never used to
  allow or refuse anything.
- A program that names its executable `opload` is taken for the `opload`
  command, so its name is not shown.

```bash
opload audit --since 7d --item jira    # requests that handled the Jira token this week
opload audit --since 24h --uncached    # secrets asked of 1Password in the last day
opload audit --errors --json           # failed requests, for jq/scripts
```

Filters: `--since` (`7d`, `24h`, `90m`), `--item` (env var name substring; for a
`rename` the old name too),
`--vault` (vault substring), `--mode` (`get`, `warm`, `export`, `reload`,
`clear`, `cancel`, `vaults`, `items`, `fields`, `add`, `remove`, `rename`,
`profile_changed`, `use_profile`, `restore_profile`, `doctor`),
`--uncached`, `--errors`. `--json` prints nothing when no entry matches.

## Environment variables

| Variable | Description |
|----------|-------------|
| `OPLOAD_PROFILE` | Profile path (default `~/.config/opload/profile.env`); an agent keeps the one it began with |
| `OPLOAD_VAULT` | Default vault for `opload init` |
| `OPLOAD_ACCOUNT` | 1Password account for the desktop sign-in (agent: read at start) |
| `OPLOAD_CACHE_TTL` | Agent in-memory lifetime per secret (default `24h`; agent: read at start) |
| `OPLOAD_CLEAR_ON` | Forget on lock or sleep: `off` (default), `lock`, `sleep`, `lock,sleep` (agent: read at start) |
| `OPLOAD_RUNTIME_DIR` | Agent socket/lock/log directory override (absolute path) |
| `OPLOAD_AUDIT_LOG` | Audit log directory override (agent: read at spawn) |
| `NO_COLOR` | Force plain numbered prompts, disable the TUI ([no-color.org](https://no-color.org)) |
| `COLUMNS` | Override the detected terminal width |

The profile path (`OPLOAD_PROFILE`, or the `XDG_CONFIG_HOME`/`HOME` default)
is resolved by each `opload` invocation and sent to the agent with every
request. The first one 1Password approves settles it: from then on the agent
refuses a request that names another file, until `opload agent stop`. For two
profiles side by side give each its own `OPLOAD_RUNTIME_DIR`. Fixed for the
agent's lifetime, read when it
starts from the environment of whatever starts it: `OPLOAD_CACHE_TTL`,
`OPLOAD_CLEAR_ON`, `OPLOAD_ACCOUNT`, `OPLOAD_AUDIT_LOG`, `OP_ACCOUNT`,
`PATH` and the rest of the list under
"Environment". Where the environment does not set a key of the agent settings
file, the file's value applies. A relative `OPLOAD_AUDIT_LOG` is made absolute
(against the spawning shell's directory) when the agent is spawned. Run
`opload agent stop` after changing any of them. `opload doctor` compares
the account with the current shell's and warns when they differ (the fix is `opload agent stop`).

## Exit codes

| Code | Meaning |
|------|---------|
| `0` | Success |
| `1` | Runtime error (resolve failed, agent unreachable, doctor FAIL, `reload` with failed entries, `agent start --detached` with `ok` false), a flag value rejected after parsing (`opload audit --since 3x`), a value `config set` refuses, `config get` of a key the file does not set, an empty vault choice |
| `2` | Usage error: unknown command or flag, a missing or unexpected argument (`paths` without `--json`, `agent start` without `--detached`), an unknown `config` subcommand or key, a malformed flag value (`--json=maybe`), or no item selected |
| `130` | Cancelled in the TUI (Ctrl-C) |

## Development

```bash
make check    # vet + lint + vuln + test + app-test
make test     # tests only
make build    # build + sign binary
make app-test # Swift tests of the menu bar app (macOS)
make app      # assemble, sign and verify Opload.app (macOS)
```

### End-to-end tests

`make test` includes them with a simulated 1Password. To run them with the real
one, use a second Mac and a 1Password account made for tests:

1. The Mac needs Apple silicon, macOS 26 or later, Remote Login switched on, and
   the 1Password app in Applications, signed in, with **Settings > Developer >
   Integrate with 1Password SDKs** on. Stay logged in on its screen: 1Password
   asks there for approval, with Touch ID or the password of the account.
2. Create a vault with a name of its own, such as `Opload E2E`, and in it these
   two Login items and nothing else. The username does not matter. Keep nothing
   else in the account.

   | Title | Password |
   |---|---|
   | `E2E plain` | `dummy-plain-value` |
   | `E2E special` | `dummy $HOME 'one' "two" \three äö€` |

3. Run, with the name at the top of 1Password's sidebar and the name of the vault:

   ```bash
   cli/e2e-remote.sh user@test-mac "Tést Account" "Opload E2E"
   ```

   macOS then also asks three times for Touch ID or the password of the Mac: for
   each of the two secrets, and for a profile the tests changed. Each question
   waits one minute.

On this Mac, with the installed app and the account saved in it, step 2 without
its last sentence and this are enough:

```bash
OPLOAD_TEST_BIN=/Applications/Opload.app/Contents/Helpers/opload OPLOAD_TEST_ACCOUNT="$(/Applications/Opload.app/Contents/Helpers/opload config get OPLOAD_ACCOUNT)" OPLOAD_TEST_VAULT="Opload E2E" go -C cli test -run '^TestE2E$' -count=1 -v .
```

The script builds the app here and copies it with the test program to
`~/opload-e2e` on that Mac, which needs no developer tools. The tests keep their
settings, profile and agent in a directory of their own and remove it at the end.

They read secrets of the named vault only. If it holds anything besides the two
items they stop before they read a value, and they fail if the audit log names
another vault. That is a rule of the tests, not of 1Password, whose approval
covers the account, and finding the vault takes the list of all vault names. A
service account could be limited to one vault, but `opload` does not support them
and the tests would miss the sign-in with the 1Password app. An account whose name
has an accent also tests that accents work.

Not covered: the windows of the app, and forgetting on lock or sleep.

### The code

`cli/` is the Go module: the `opload` command and its agent. `app/` is the Swift
package of the menu bar app, which talks to the agent over its socket and has the
command embedded. Run `make` here, and Go tools in `cli/`.

In `cli/`: `config.go` (profile), `agent.go`/`agentclient.go` (in-memory
secret agent + socket protocol), `onepassword.go`/`onepassword_sdk.go`/
`sdkcall.go` (what 1Password is asked, through its SDK, and abandoning a call),
`initcmd.go` (profile builder), `shellemit.go` (injection-sensitive shell
codegen), `ui.go` (TUI/plain pickers), `audit.go`/`audit_query.go` (activity
log), `doctor.go` (diagnostics), `wire.go` (reply codes), `settings.go`/
`configcmd.go` (agent settings file), `paths.go` (file locations),
`start.go`/`startconfig.go`/`launch_darwin.go` (starting the agent),
`lockpolicy.go`/`lockwatch*.go`/`clear.go` (forgetting, cancelling, lock and sleep),
`caller*.go` (who asked), `status.go`, `picker.go`/`addsecret.go`/`refs.go`
(listing and adding entries), `removesecret.go`/`renamesecret.go` (removing and
renaming them), `secretlist.go` (the list kept in memory, and a changed file),
`touchid/` (asking for Touch ID), `doctor_agent.go` (the agent's checks),
`filelock.go`.

## License

MIT, see `LICENSE`. The app also contains the licenses of the libraries that are
built into the command (`Contents/Resources/ThirdPartyLicenses.txt`): `make app`
collects them, and `app/verify-bundle.sh` checks that none is missing. Whoever
passes on only the command has to add that text: `app/licenses.sh` prints it.

opload is not made or endorsed by 1Password. "1Password" is a trademark of its
owner.
