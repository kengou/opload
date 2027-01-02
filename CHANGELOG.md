# Changelog

The top version here is the version of the app. Its text goes on the release page and into
the update window.
Keep each point on one line: GitHub shows line breaks.

## 1.0.1

A small security fix.

- The `opload` command stops reading when the agent's answer is larger than 16 MB, so a faulty agent can't fill your Mac's memory

## 1.0.0

The first release.

- One approval in 1Password loads your secrets, and the agent keeps them in memory for up to 24 hours
- A log of every program that read a secret
- Forgets everything with a click, when the time is up and, if you like, when the screen locks or the Mac sleeps
- Updates from **About Opload**, only with your click
