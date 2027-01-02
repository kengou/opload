# Security

Opload exists so that you are asked less often. That has a price, and this page says
what it is. To report a vulnerability, see [SECURITY.md](../SECURITY.md).

## In short

| Opload protects against | Opload does not protect against |
|---|---|
| Secrets in files, shell history and the keychain | A program running as you that reads a secret on your list |
| A program that wants a secret you did not put on the list | A program running as you that changes the list file before 1Password's first approval after a start |
| A person at your locked Mac, with `OPLOAD_CLEAR_ON=lock` | Malware that controls your user account |

## What an approval opens

1Password approves a process, not a single secret. When you approve the prompt, the
agent can read your **whole account** for about ten minutes of use. Then 1Password asks
again, the next time the agent needs it.

Opload contacts 1Password only for a request that needs it, never on a timer. If a
prompt appears that nobody asked for, deny it.

## Who can read the secrets

The agent's socket is in a directory that only your user can open. Any program running
as you can ask the agent for every secret on your list, without a prompt, until the
time is up. That holds even while the 1Password app is locked. With `lock`, the agent
answers no such request while the screen is locked.

Without a prompt, such a program can also:

- see your account name, the names of your secrets and, while 1Password's approval lasts,
  of your vaults, items and fields
- remove an entry, rename it, give it another secret from your list, or undo your own edits
  to the file
- change your settings for the next start, such as `OPLOAD_CLEAR_ON`
- make the agent forget, cancel or stop. Stopping it is not in the log

The agent gives out nothing that is not on its list, and a running agent adds nothing to
it without your yes. The next section says what happens when the agent starts.

## Changes to your list

If the agent simply followed the list file, a program could write a reference into it and
read a secret you never chose.

- The agent reads the file once after each start, when 1Password first lets it in. After
  that, it works with the list in its memory, and a change to the file has no effect.
- A new secret then needs Touch ID, your Apple Watch or your login password. The question
  shows the item's title as it is in 1Password, not as the file calls it. For a changed
  file and for `opload init`, it also shows the field and the vault.
- When the file changes, the app says so in the menu bar window and on the Secrets screen
  within about a minute, and so does `opload agent status`. You get no notification.
  **Put it back** restores the file, and all edits in it are lost. **Use the changed file**
  accepts it, and asks you if a secret is new. Without the app, run `opload agent stop` to
  start again with the file as it is.

**What is left:** whatever is in the file when 1Password first lets the agent in is on the
list, without a question. That includes

- a change made while no agent was running, or before you approved 1Password's prompt
- a change that the app showed you and that you did not put back before a restart

So look at the list before you approve a prompt you did not expect, and put back changes
you did not make.

## Memory

Opload keeps values only in the agent's memory. Core dumps are switched off. The memory is
not locked, so macOS may move parts of it to its swap file. Go cannot overwrite memory on
demand, so forgetting means that the agent lets go of a value and no longer gives it out.

A shell that has set a variable keeps it until you close the shell, whatever the agent
forgets.

## Forgetting on lock or sleep

`OPLOAD_CLEAR_ON`, or the switches on the Settings screen. Both are off by default.

- **`lock`**: forgets when the screen locks, and refuses to give out or load secrets
  until you unlock. With the app running, it also forgets when you switch to another user,
  but it refuses requests only while the screen is locked.
- **`sleep`**: with the app running, forgets before the Mac sleeps. Without it, the
  agent forgets after waking, before it answers the first request.

The lock state comes from an undocumented macOS value, which another program running as
you can probably change. So `lock` protects against a person at your Mac, not against a
program. If a macOS update removes this value, the agent no longer notices the lock and
cannot warn you, so [test it](development.md#testing-lock-and-sleep) after every update.

## The log

The log is a file that your user can write, and a program can choose its name. Use it to
understand what happened, not as proof.

## The signature

The agent loads 1Password's library. macOS normally refuses a library from another
developer, so `opload` is signed with an exception
(`com.apple.security.cs.disable-library-validation`) and a rule that allows only
1Password's developer team (`2BUA8C4S2C`). The menu bar app has neither: it never talks
to 1Password and never receives a value.

Only a build signed with [your own certificate](development.md#signing) gets macOS's
hardened runtime, which makes it harder for another program to get into the agent's
process. The default build does not have it.

## Updates

[Sparkle](https://sparkle-project.org) updates the app. It is the only library from others in
the menu bar app, and the only part of it that goes online: it asks GitHub for a newer version
when you click, and daily if you agreed to that.

- Nothing is installed without your click.
- The list of versions, its texts and the download must be signed with a key that is only on
  the developer's Mac. Someone who takes over the GitHub account cannot send you an update.
- Sparkle's installer packages, partial updates and helper services are switched off or left
  out.

## Not supported

- **Service accounts:** 1Password's SDK signs them in with code it compiles in memory.
  Allowing that would weaken the process that holds your secrets.
- **1Password Connect:** the SDK does not support it.
