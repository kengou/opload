# Development

`cli/` is a Go module: the `opload` command and its agent. `app/` is a Swift package: the
menu bar app. The app contains the command and talks to the agent over a socket.

You need macOS 26, Xcode and Go 1.27 or later. `make check` also needs `golangci-lint`
and `govulncheck`. Run `make` in the top folder and Go tools in `cli/`.

```bash
make check         # everything below except building the app
make test          # Go tests
make app-test      # Swift tests
make lint vet vuln # linters and known vulnerabilities
make app           # build, sign and check Opload.app in this folder
make app-install   # the same, then copy it to /Applications
```

After installing, run `opload agent stop`, or the old agent keeps running. The app does it
itself only when the version changed.

## Signing

Without a certificate the build is signed ad hoc, and 1Password may ask again after each
build. With your own certificate it usually recognises the new build. Find its SHA-1 and
put it into a file `local.mk` next to the `Makefile`, which git ignores:

```bash
security find-identity -v -p codesigning
echo 'CODESIGN_IDENTITY ?= <SHA-1>' > local.mk
```

[Security](security.md#the-signature) explains what the command is signed with.

To publish a build, log in to Apple's notary service once with
`xcrun notarytool store-credentials opload-notary`, then run `make app-notarize`.

## Releases

The top heading of [CHANGELOG.md](../CHANGELOG.md) is the version of the app. For a new one:

1. Add a heading such as `## 1.1.0` with what is new, and merge it to `main`.
2. On `main`, run `make release`. It builds and notarizes the app on your Mac and uploads it
   as a draft. This needs the certificate, Apple's notary login, the update key and `gh`.
3. Check the draft on GitHub and publish it. That also creates the tag `v1.1.0`, and the
   installed apps offer the update from then on.

[Sparkle](https://sparkle-project.org) installs the updates. The apps accept only what is
signed with the update key, whose private half is in your keychain. It is made once, after a
first `make app`:

```bash
app/.build/artifacts/sparkle/Sparkle/bin/generate_keys --account opload
```

The public half belongs in `app/Info.plist` as `SUPublicEDKey`. Keep a copy of the private
one (`generate_keys --account opload -x <file>`): without it, everyone has to download the
next version by hand. A fork needs its own key and its own `SUFeedURL`.

## Only the command

The command also works without the app. It needs cgo, so Xcode's command line tools:

```bash
make install INSTALL_DIR="$HOME/bin"   # an existing folder on your PATH that you can write to
opload config set OPLOAD_ACCOUNT "My Team"
opload init
```

Do not use this next to the app. Two copies can become two versions.

## End-to-end tests

`make test` runs them against a simulated 1Password. To use the real one, take an account
and a vault made for tests, for example `Opload E2E`, with these two Login items and
nothing else:

| Title | Password |
|---|---|
| `E2E plain` | `dummy-plain-value` |
| `E2E special` | `dummy $HOME 'one' "two" \three äö€` |

**On another Mac** with Apple silicon, macOS 26, Remote Login and the 1Password app, signed
in and with the SDK setting on. It needs no developer tools. Name the account and the vault:

```bash
cli/e2e-remote.sh user@test-mac "My Test Account" "Opload E2E"
```

**On this Mac**, with the installed app and its account:

```bash
APP=/Applications/Opload.app/Contents/Helpers/opload
OPLOAD_TEST_BIN=$APP OPLOAD_TEST_ACCOUNT="$($APP config get OPLOAD_ACCOUNT)" \
  OPLOAD_TEST_VAULT="Opload E2E" go -C cli test -run '^TestE2E$' -count=1 -v .
```

Stay at the screen: 1Password asks for approval, and macOS asks three times for Touch ID or
your password, each time for up to a minute.

The tests have their own settings, list and agent. They stop if the vault holds anything
else, and read no other vault. That is a rule of the tests: 1Password's approval still
covers the whole account. They do not cover the app's windows or forgetting on lock and
sleep.

## Testing lock and sleep

Do this after a macOS update, because the lock state is undocumented. The test has its own
directories and leaves your agent alone. Use a test item, and run all of it in one new
terminal window in this folder.

1. Start an agent that forgets on lock. Expect `2 fetched`, and both entries fresh:

   ```bash
   D=$(mktemp -d /tmp/opload-lock.XXXXXX); mkdir -m 700 "$D/rt" "$D/audit" "$D/cfg"
   go -C cli build -o "$D/opload" .
   printf 'A=op://VAULT/ITEM/FIELD\nB=op://VAULT/ITEM/OTHER\n' > "$D/profile.env"   # your test item
   export OPLOAD_ACCOUNT="My Team"                                              # your account
   export OPLOAD_RUNTIME_DIR=$D/rt OPLOAD_AUDIT_LOG=$D/audit
   export OPLOAD_PROFILE=$D/profile.env XDG_CONFIG_HOME=$D/cfg OPLOAD_CLEAR_ON=lock
   "$D/opload" warm
   "$D/opload" agent status
   ```

2. Run this, lock the screen with Ctrl-Cmd-Q within 15 seconds, and unlock after 30:

   ```bash
   ( sleep 20; "$D/opload" get A > "$D/while-locked.txt" 2>&1 ) &
   ```

3. Expect a refusal because the screen is locked, both entries `not cached`, and a line that
   ends in `(screen_lock)`:

   ```bash
   cat "$D/while-locked.txt"; "$D/opload" agent status; grep cleared "$D/rt/agent.log"
   ```

4. For sleep, run this and choose Apple menu > Sleep. Wake the Mac after 30 seconds:

   ```bash
   "$D/opload" agent stop; export OPLOAD_CLEAR_ON=sleep; "$D/opload" warm
   ```

5. Expect both entries `not cached` and a line that ends in `(sleep)`:

   ```bash
   "$D/opload" agent status; grep cleared "$D/rt/agent.log" | tail -1
   ```

6. Clean up and close the window:

   ```bash
   "$D/opload" agent stop; rm -rf "$D"
   ```

## Where things are

| In `cli/` | |
|---|---|
| `agent.go`, `agentclient.go`, `wire.go` | the agent, its socket and its reply codes |
| `start.go`, `startconfig.go`, `launch_darwin.go` | starting it |
| `onepassword*.go`, `sdkcall.go` | everything that talks to 1Password |
| `config.go`, `secretlist.go`, `touchid/` | the list, its copy in memory, and the question before it grows |
| `initcmd.go`, `ui.go`, `picker.go`, `addsecret.go`, `removesecret.go`, `renamesecret.go`, `refs.go` | choosing and changing entries |
| `shellemit.go` | the code your shell evaluates. Every value in it must be quoted |
| `settings.go`, `configcmd.go`, `paths.go` | settings and file locations |
| `clear.go`, `lockpolicy.go`, `lockwatch*.go` | forgetting, cancelling, lock and sleep |
| `audit.go`, `audit_query.go`, `caller*.go` | the log and who asked |
| `doctor.go`, `doctor_agent.go` | the checks |

| In `app/` | |
|---|---|
| `Sources/OploadKit` | the models: no windows, fully tested |
| `Sources/OploadApp` | the windows |
| `icon/make-icon.swift` | draws the icon: `swift app/icon/make-icon.swift` |

`cli/testdata/wire` holds one example of every reply of the agent. The Go tests and the Swift
tests both check against it, so the two sides cannot drift apart.

To redraw the pictures of the README, run the app tests with a folder for them. They use
made-up secrets:

```bash
OPLOAD_SNAPSHOT_DIR=/tmp/opload-pictures make app-test
```

## Pull requests

`.github/changes.sh` decides which macOS jobs a pull request needs. If a job starts to read a
file outside its own folder, add that file there.

## Licenses

Opload is under the [MIT license](../LICENSE). `make app` collects the licenses of the
libraries inside the command into `ThirdPartyLicenses.txt`. If you pass on only the command,
add the output of `app/licenses.sh`.
