# Reference

- [The list of secrets](#the-list-of-secrets)
- [Commands](#commands)
- [In your shell](#in-your-shell)
- [Settings](#settings)
- [Files](#files)
- [Log](#log)
- [The menu bar app](#the-menu-bar-app)
- [Starting the agent from a program](#starting-the-agent-from-a-program)
- [Exit codes](#exit-codes)

## The list of secrets

The app's Secrets screen shows it. In the terminal, `opload init` adds entries. Both
write the same file, `~/.config/opload/profile.env`:

```bash
# Jira PAT  [api_credential]
JIRA_PAT=op://Work/abcdefghijklmnopqrstuv2345/credential
GITLAB_TOKEN=op://Work/GitLab/token
```

Each line is a variable name and a
[secret reference](https://developer.1password.com/docs/cli/secret-references/),
`op://<vault>/<item>/[<section>/]<field>`.

- Opload writes the item's ID, so renaming the item in 1Password changes nothing. A
  reference you write by hand may use the title, and then follows it.
- You can edit the file. A running agent uses your change only after you
  [confirm it](security.md#changes-to-your-list).
- After you rename a secret, open a new shell or run `eval "$(opload env)"` again.
- Opload does not add one-time passwords, because they change every 30 seconds. Do not
  write a reference to such a field by hand: it may load the secret that all its codes
  are made from.
- One invalid line makes the whole file fail. The error names the line.
- The file may be a symlink. It can be up to 1 MiB.
- `op run --env-file ~/.config/opload/profile.env -- <command>` reads it too, if you
  have 1Password's own command line tool.

## Commands

| Command | Description |
|---|---|
| `opload init` | Choose a vault and items and add them to the list. `--vault` and `--items` answer in advance, `--plain` asks with numbers |
| `opload env` | Print the shell functions, for `eval` in your shell file |
| `opload env --export` | Print `export NAME='value'` lines, for `eval` |
| `opload get NAME` | Print one value, for `$(...)` |
| `opload shell` | Open a shell with every secret set. Leave it to drop them |
| `opload warm` | Load what is missing or expired into the agent |
| `opload reload` | Load every secret again. One that fails keeps its old value |
| `opload audit` | Show the [log](#log) |
| `opload check $(opload-list)` | Show how the program it runs in [gets your secrets](#in-coding-agents) |
| `opload doctor` | Check the setup and say what to fix |
| `opload config get\|set\|unset\|path` | Read or change the [settings](#settings) |
| `opload agent status\|stop` | Show or stop the agent. It starts again when it is needed |
| `opload agent run` | Run the agent in the foreground |
| `opload agent start --detached` | Start the agent [from a program](#starting-the-agent-from-a-program) |
| `opload paths --json` | Print where the agent and its files are |

`get` and `env --export` refuse to print values to a terminal. `--force` allows it;
with `get` it goes before the name.

If one secret fails, the others still load. `opload-warm`, `opload shell` and
`env --export` name the failed one. `warm` and `reload` only count it, and the reason is
in the agent's own log. If 1Password as a whole does not answer, or the screen is locked,
loading stops.

## In your shell

`eval "$(opload env)"` defines one function per secret and two helpers. It does not
contact 1Password.

| Function | Description |
|---|---|
| `jira_pat` | Sets `$JIRA_PAT` in this shell. Inside `$(jira_pat)` it prints the value |
| `opload-warm` | Sets every secret in this shell |
| `opload-list` | Lists the functions |

- A variable that is set keeps its value. To take over a changed secret, run
  `opload reload` and then `opload-warm`.
- A function that would hide a command or a shell builtin gets a prefix: `TIME`
  becomes `op_time`.
- Names that steer the shell itself, such as `PATH`, `HOME`, `IFS`, `HISTFILE` and
  everything starting with `LD_`, `DYLD_`, `LC_` or `OPLOAD_`, are never set. Such an
  entry is skipped with a warning.
- With `set -x`, all of these functions except `opload-list` show the values.

## In coding agents

| Program | `opload get NAME` | `$(jira_pat)` | `$JIRA_PAT` |
|---|---|---|---|
| Claude Code, in a terminal or in the desktop app | yes | yes | after `opload-warm` |
| Copilot CLI, opencode | yes | no | after `opload-warm` |
| Codex | outside its sandbox | no | after `opload-warm` |

- `opload get NAME` knows a new secret at once.
- Claude Code takes over the functions of your shell when it starts. After you add a
  secret, close it and open it again.
- A program has the variables if you start it in a terminal where you ran `opload-warm`.
  After you add a secret, close the program, run `opload-warm` in a new terminal and
  start the program there. Everything that it starts has the values too, and the log
  shows only that they were loaded, not who used them.
- Codex runs its commands in a sandbox that keeps them from Opload. Allow it to run
  `opload` outside the sandbox, or use the variables.

To see what works in a program, have it run `opload check $(opload-list)`. It reads no
secret. "opload-list: command not found" means that the program has no functions.

## Settings

The agent reads its settings when it starts. Change them in the app, or with
`opload config set` followed by `opload agent stop`. They are kept in
`~/.config/opload/agent.env`. An environment variable of the same name wins over the
file.

| Setting | Description |
|---|---|
| `OPLOAD_ACCOUNT` | The 1Password account: the name at the top of its sidebar, or its ID. Without it, `OP_ACCOUNT` is used |
| `OPLOAD_CACHE_TTL` | How long a secret is kept, such as `45m` or `12h`. Days (`7d`) are not accepted. Default: `24h` |
| `OPLOAD_CLEAR_ON` | Forget early: `off` (default), `lock`, `sleep` or `lock,sleep` |

These are environment variables only:

| Variable | Description |
|---|---|
| `OPLOAD_PROFILE` | Another list file |
| `OPLOAD_VAULT` | The vault `opload init` uses, without asking for one |
| `OPLOAD_RUNTIME_DIR` | Another directory for the agent's socket: an absolute path that only you can open (mode 700). A shell with its own directory has its own agent |
| `OPLOAD_AUDIT_LOG` | Another directory for the log |
| `NO_COLOR` | Ask with numbers instead of the full-screen picker |
| `COLUMNS` | The terminal width, if it is detected wrongly |

An agent works with one list. To use two at the same time, give each its own
`OPLOAD_RUNTIME_DIR`. The app always uses the default locations.

`agent.env` must belong to you, and nobody else may be able to write to it. A bad
value stops the agent from starting; an unknown name only gives a warning.

## Files

| What | Where |
|---|---|
| List of secrets | `~/.config/opload/profile.env` |
| Settings | `~/.config/opload/agent.env` |
| Log | `~/.local/state/opload/access-YYYY-MM-DD.log` |
| Socket and the agent's own log | `$TMPDIR/opload-<uid>/` |
| Link made by "Connect your terminal" | `~/.local/bin/opload` |

`XDG_CONFIG_HOME`, `XDG_STATE_HOME` and `XDG_RUNTIME_DIR` are respected.
`opload paths --json` prints what applies in your shell. No file holds a secret value.

## Log

```bash
opload audit --since 7d --item jira     # who used the Jira token this week
opload audit --since 24h --uncached     # what was fetched from 1Password today
opload audit --errors --json            # failures, for scripts
```

| Filter | Shows |
|---|---|
| `--since 7d` | Newer entries only (`7d`, `24h`, `90m`) |
| `--item NAME` | Secrets whose name contains this |
| `--vault NAME` | Vaults whose name contains this. Entries about choosing and adding a secret have the vault's ID instead |
| `--mode MODE` | One kind of entry, see below |
| `--uncached` | What was fetched from 1Password instead of memory |
| `--errors` | Failures |
| `--json` | One JSON object per line instead of a table |

| Mode | Meaning |
|---|---|
| `get`, `export`, `warm`, `reload` | A secret was read or loaded. `opload-warm` counts as `export` |
| `vaults`, `items`, `fields` | Someone looked for a secret to add |
| `add`, `remove`, `rename` | The list was changed |
| `profile_changed` | Something else changed the list file |
| `use_profile`, `restore_profile` | What you decided about it |
| `clear`, `cancel` | Secrets were forgotten, or a load was cancelled |
| `doctor` | The checks ran |

The log never holds a value. Files are kept for 14 days and dated in UTC. Using a
variable that is already set in a shell is not logged, because the agent does not see
it. Neither is stopping the agent. If the log cannot be written, secrets are still given
out, and `opload doctor` reports it.

### Who asked

The agent asks macOS which process sent the request and follows its parents. The first
of these that fits is shown:

1. a known coding agent: `claude`, `codex`, `gemini`, `cursor-agent`, `aider`,
   `opencode`, `goose`, `amp` or `copilot`
2. `you`, for a command typed into a terminal, or `you via <program>` with a script
   or a tool such as `make` in between
3. another program or app, by its name
4. `launchd job <label>`
5. `unknown`

A program can choose its name, and one that types into your terminal looks like you.
The names help you understand the log. They never decide what is allowed.

In the JSON, `actor` is who asked, `via` the program in between, `context` where it
ran, and `trace` how far the chain of parents could be followed:

- `traced`: to its end
- `partly`: a program in between had already exited. macOS forgets it then, so only the
  programs around it are known
- `untraceable`: the chain broke off, and macOS did not know who the rest belonged to

## The menu bar app

- **Quit Opload** closes only the app. The agent keeps the secrets. **Quit and forget
  secrets** stops the agent too.
- **Cancel** stops a load at once, but cannot close 1Password's prompt. Close it
  yourself; until then, nothing new can be loaded. Approving it loads nothing but still
  [opens the account](security.md#what-an-approval-opens).
- **Notify when a secret is read** is off at first. It shows a notification with the
  program and the names of the secrets, shortened when there are many. It works only while
  the app is running, and a program running as you can prevent it.
- **About Opload** shows the version and what is new, and checks for updates, daily if you
  like. If you build the app yourself, run `git pull` and `make app-install`.
- After an update, the app stops the agent, which is still the old version. The next request
  starts the new one, and 1Password asks once more. Without the app, run
  `opload agent stop`.

## Starting the agent from a program

```bash
opload agent start --detached
```

prints one line of JSON and exits with 0 when `ok` is true, else with 1:

```json
{"ok":true,"pid":4242,"method":"launchd","proto":2}
```

`method` is `launchd`, `direct` or `already_running`. A failure has `error`, usually
`log` with the path of the agent's log, and one of these in `error_code`:

| `error_code` | Meaning |
|---|---|
| `bad_settings` | `agent.env` or a setting is not valid |
| `lock_watch_unavailable` | `OPLOAD_CLEAR_ON` asks for something this system cannot do |
| `start_failed` | Anything else |

A missing account or 1Password app shows up with the first request, not here. The
codes of the socket protocol are in [`wire.go`](../cli/wire.go).

The agent is started through launchd, so that 1Password names opload in its prompt and
not your program. It is started directly when launchd cannot do it, or when its
environment holds something that must not be written to launchd's file, such as
`OPLOAD_PROFILE`.

## Exit codes

| Code | Meaning |
|---|---|
| `0` | Success |
| `1` | It did not work: a secret or the agent failed, `doctor` found a problem, or a value was refused |
| `2` | Wrong usage: unknown command or option, missing argument, nothing selected |
| `130` | Cancelled with Ctrl-C in the picker |

If only some secrets fail, `opload reload` and `opload-warm` return `1`. `opload warm` and
`opload env --export` return `0`, and `opload shell` still opens.
