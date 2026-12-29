# Installation and configuration

## Install

Install the latest release on Linux or macOS:

```sh
curl -fsSL https://raw.githubusercontent.com/nerdr-dev/nerdr-logmaster/main/install.sh | sh
```

This puts `logmaster` in `~/.local/bin`. Two environment variables customize the
install:

- `LOGMASTER_INSTALL_DIR` sets a different folder.
- `LOGMASTER_VERSION=v0.1.0` installs a specific release instead of the latest.

With Homebrew:

```sh
brew install nerdr-dev/tap/logmaster
```

With Go 1.27 or newer, you can also run:

```sh
go install github.com/nerdr-dev/nerdr-logmaster/cmd/logmaster@latest
```

Binaries are also available on the
[releases page](https://github.com/nerdr-dev/nerdr-logmaster/releases).

## Run as a service

**Start logmaster outside nerdr.** nerdr's API refuses calls from programs started
by nerdr itself, so logmaster cannot connect from a terminal or an agent in a nerdr
tab. A nerdr instance must be running for the folder.

On Linux, a systemd user service works well. Copy
[`deploy/logmaster.service`](../deploy/logmaster.service) to
`~/.config/systemd/user/`, adjust the paths, and start it:

```sh
systemctl --user enable --now logmaster
```

Put secrets such as `LOGMASTER_LOKI_TOKEN=…` in `~/.config/logmaster/env`, which
the service reads.

The triage agent command must be in the service's `PATH` (which is often shorter
than your shell's), and you must be signed in to the agent as the same user.

## The nerdr folder

Logmaster sends tasks to the nerdr instance running for a specific folder. Specify
the folder with `-nerdr-folder`, or set it under **Settings**, where you can change
it while logmaster is running. The flag takes precedence over the setting.

Each task belongs to the folder it was approved with. You cannot change the folder
while tasks are in nerdr or waiting to be sent.

## Flags

Each flag except `-no-triage` can also be set as an environment variable.

| Flag | Environment variable | Default | |
|---|---|---|---|
| `-listen` | `LOGMASTER_LISTEN` | `127.0.0.1:8377` | Address to serve the web client on |
| `-db` | `LOGMASTER_DB` | `~/.local/share/logmaster/logmaster.db` | Database file path |
| `-nerdr-folder` | `LOGMASTER_NERDR_FOLDER` | (none) | Folder nerdr runs for. If unset, uses the folder under **Settings**. If neither is set, nothing can be sent to nerdr. |
| `-nerdr-bin` | `LOGMASTER_NERDR_BIN` | `nerdr` | Command used to run nerdr |
| `-no-triage` | | off | Never run an agent, for triage, analysis, or **Dig deeper**. New issues go to the issue list untriaged. |
| `-triage-sandbox` | `LOGMASTER_TRIAGE_SANDBOX` | (none) | Wrapper command for running the triage agent, such as `my-sandbox --` |
| `-allow-triage-agent` | `LOGMASTER_ALLOW_TRIAGE_AGENT` | (none) | Agents with tools allowed for triage: `codex`, `opencode`, or `*` for any |
| `-allow-file-dir` | `LOGMASTER_ALLOW_FILE_DIR` | `/var/log` | Folders that new or changed file sources may read from, or `*` for any |
| `-allow-token-env` | `LOGMASTER_ALLOW_TOKEN_ENV` | names starting with `LOGMASTER_` | Environment variables a new or changed source may send as its token: `NAME`, `NAME=host` to restrict it to one host, or `*` for any |
| `-allow-host` | `LOGMASTER_ALLOW_HOST` | (none) | Hostnames used to reach the web client, besides `localhost`, the machine's own hostname, and IP addresses |

Separate multiple values in the `-allow-…` flags with commas. [Security](security.md)
explains what these flags protect against and why sources that are already saved
are not affected when you tighten `-allow-file-dir` or `-allow-token-env`.

## Check that it works

```sh
logmaster doctor
```

`doctor` checks the nerdr connection or task folder, the triage agent command, and
each source, and reports what is missing. If pull requests are looked up on GitHub,
it also checks that `gh` is signed in. It sends nothing and calls no agent.

Run it as the same user and with the same flags and environment as the service to see
what the service sees:

```sh
systemd-run --user --pty -p EnvironmentFile=$HOME/.config/logmaster/env logmaster doctor
```

For monitoring, `GET /healthz` returns 200 with `{"ok":true,…}` when everything is
healthy, and 503 with the problems listed in `wrong` otherwise.

## Back up

```sh
logmaster backup copy.db
```

This writes a complete copy of the database and is safe while logmaster is running.

## Home and work

Run a separate logmaster instance in each environment, alongside its own nerdr
instance and database. Logs, rules, and issues are never mixed.

Log excerpts can still leave the work network in two ways: triage sends them to the
triage agent's provider, and fix tasks include them, so the agent that makes the fix
may send them to its provider. If that is not allowed, turn triage off and control
what receives and handles the fix tasks.
