# Security policy

## Reporting a vulnerability

Please report security problems privately with
[Report a vulnerability](https://github.com/nerdr-dev/nerdr-logmaster/security/advisories/new)
on the repository's Security tab, or by email to
[contact@nerdr.app](mailto:contact@nerdr.app). Do not open an issue or a pull
request for them, since those are public.

A good report has:

- the logmaster version (`logmaster version`) and your OS
- the steps to reproduce the problem
- what an attacker can do with it

Leave real log lines and tokens out of it.

## Supported versions

Only the latest [release](https://github.com/nerdr-dev/nerdr-logmaster/releases)
gets security fixes. Update to the newest one before you report.

## What is in scope

logmaster reads log text that others may have written, and hands it to
agents. Problems such as these are in scope:

- log text that makes logmaster run a command, send a task it should have
  held back, or leave the marked block it stands in within a task
- a web page that can read or change logmaster through your browser
- a source set up in the web client that reads files, or sends environment
  variables, outside what logmaster was started to allow
- tokens or credentials stored, shown or sent where they should not be

The web client has no login, by design: that whoever can reach it can use it
is not a vulnerability. The redaction of secrets goes by patterns and does
not catch everything; a kind of secret it misses is welcome as an issue,
with a made-up value.

[Security](docs/security.md) describes how logmaster limits these risks.

## What happens next

logmaster is maintained by a few people in their spare time, so there is no
fixed response time. We will answer as soon as we can, work out a fix with
you, and publish it with a GitHub security advisory.
