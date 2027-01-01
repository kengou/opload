<div align="center">

<img src="docs/images/icon.png" width="112" alt="">

# Opload

**Approve 1Password once a day, not every ten minutes.**

A macOS menu bar app that keeps your 1Password secrets in memory for your terminal,
scripts and AI coding agents, and shows you who read them.

<picture>
  <source media="(prefers-color-scheme: dark)" srcset="docs/images/popover-dark.png">
  <img src="docs/images/popover-light.png" width="340" alt="The Opload popover: secrets are loaded, forgotten in 14 hours, and were read 86 times so far">
</picture>

</div>

## What it does

- **One approval.** Opload loads all the secrets you chose in one go and keeps
  them for 24 hours, or for as long as you set. Your tools get them without
  another prompt.
- **Only in memory.** Opload writes no secret value to disk or to the keychain.
- **Only your list.** Tools get the secrets on your list and nothing else. Adding one
  in the app asks for Touch ID.
- **You see who read what.** Opload logs who asked for a secret, such as `claude`,
  `deploy.py` or you.
- **Gone when you want.** Opload forgets everything with a click, when the time is
  up and, if you like, when the screen locks or the Mac sleeps. A shell that already
  uses a secret keeps it until you close it.

<div align="center">
<picture>
  <source media="(prefers-color-scheme: dark)" srcset="docs/images/today-dark.png">
  <img src="docs/images/today-light.png" width="480" alt="The Today screen: when each secret was loaded and read, and which program read it">
</picture>
</div>

## Install

There is no download yet, so you build the app yourself. You need:

- macOS 26 or later
- the [1Password app](https://1password.com/downloads/mac/) in Applications
- Xcode and Go 1.27 or later

1. In 1Password, switch on **Settings > Developer > Integrate with 1Password SDKs**.
   Some versions call it "Integrate with other apps".

2. Build and install:

   ```bash
   git clone https://github.com/kengou/opload.git
   cd opload
   make app-install
   ```

3. Open Opload and choose **Secrets > Add from 1Password**. Enter your account, which
   is the name at the top of 1Password's sidebar, then pick a secret and give it a
   name such as `GITHUB_TOKEN`.

4. Choose **Connect your terminal**, then **Create link**. This puts the `opload`
   command into `~/.local/bin`. Add this line at the end of `~/.zshrc`, or of
   `~/.bash_profile` for bash:

   ```bash
   export PATH="$HOME/.local/bin:$PATH"; eval "$(opload env)"
   ```

If 1Password asks again after every build, sign the app with
[your own certificate](docs/development.md#signing).

## Use it

Every secret becomes a shell function with its name in lower case. Nothing is loaded
until you use one:

```bash
github_token                      # sets $GITHUB_TOKEN in this shell
gh repo list

curl -H "Authorization: Bearer $(github_token)" https://api.github.com/user
```

For scripts and other programs:

```bash
opload get GITHUB_TOKEN           # prints one value, for $(...)
opload shell                      # a shell with every secret set
```

After you add a secret, close and reopen the terminals and programs that should use it.
[Coding agents](docs/reference.md#in-coding-agents) differ in how they get your secrets:
have yours run `opload check $(opload-list)` to see what works.

Also useful:

| Command | What it does |
|---|---|
| `opload-warm` | Sets every secret in this shell at once |
| `opload reload` | Fetches every secret again, for example after you changed one in 1Password |
| `opload audit --since 24h` | Shows who read what |
| `opload agent stop` | Forgets everything and stops the background process |
| `opload doctor` | Finds out what is wrong |

All commands are in the [reference](docs/reference.md).

## Settings

On the Settings screen, or in the terminal:

```bash
opload config set OPLOAD_CACHE_TTL 12h
opload agent stop                 # settings apply when the agent starts again
```

| Setting | Value | Default |
|---|---|---|
| `OPLOAD_ACCOUNT` | the name at the top of 1Password's sidebar | |
| `OPLOAD_CACHE_TTL` | how long secrets are kept, such as `45m` or `12h` | `24h` |
| `OPLOAD_CLEAR_ON` | when to forget them early: `off`, `lock`, `sleep` or `lock,sleep` | `off` |

## How it works

A small background process, the **agent**, is the only one that talks to 1Password.
It uses 1Password's official SDK and the 1Password app, where you approve the
request. Your shells and the menu bar app ask the agent.

```
 terminal, scripts, AI agents ──► opload ──► agent ──► 1Password app
                                               │
 Opload in the menu bar ───────────────────────┘
```

## Is it safe?

Opload trades some protection for fewer prompts. Know what you get:

- While secrets are loaded, **any program running as you can read the ones on your
  list**, without a prompt. It works like `ssh-agent`, but hands out the values.
- Approving 1Password's prompt opens your **whole account** to the agent for about ten
  minutes. The agent still gives out only what is on your list.
- The log helps you understand what happened. It is not proof, because programs
  running as you can change it.

[Security](docs/security.md) has the details. Please report a vulnerability
[privately](SECURITY.md).

## Uninstall

Choose **Quit and forget secrets** in the app's menu, then delete:

- `/Applications/Opload.app` and the link `~/.local/bin/opload`
- the `opload` line in your shell file
- `~/.config/opload` (your list and settings) and `~/.local/state/opload` (the log)

Your 1Password items stay as they are.

## More

- [Reference](docs/reference.md): commands, settings, files, log, exit codes
- [Security](docs/security.md): what is protected and what is not
- [Development](docs/development.md): build, sign, test

[MIT](LICENSE). Opload is not made or endorsed by 1Password. "1Password" is a
trademark of its owner.
