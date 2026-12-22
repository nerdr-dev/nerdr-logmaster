# logmaster

[![CI](https://github.com/nerdr-dev/nerdr-logmaster/actions/workflows/ci.yml/badge.svg)](https://github.com/nerdr-dev/nerdr-logmaster/actions/workflows/ci.yml)
[![License: Apache 2.0](https://img.shields.io/badge/license-Apache_2.0-blue.svg)](LICENSE)

Logmaster reads logs, finds errors, has an agent triage which of them are
bugs in the code, and sends those you approve to [nerdr](https://nerdr.app),
which fixes them.

- **Sources:** Loki and log files. One source can watch many repos. Loki is signed in to with a bearer token, or with a user name and the token as password (basic sign-in, as Grafana Cloud takes it); the token is read from an environment variable and never stored.
- **Repos:** For each error the repos to fix it in come from a label of the log stream, else from the source's map of services to repos, else from the source's default, else from the service's name when nerdr has a repo of that name. When none of them gives one, the triage agent chooses among nerdr's repos, if the log shows which. The last two need nerdr to be what takes the tasks: with a task folder, or nothing, the triage agent is not asked for a repo. nerdr makes one tab with all of them, and you can change them when you approve. Wherever repos are named in the web client they are chosen from those nerdr has; while nerdr cannot be reached, their names are typed.
- **Grouping:** The same error is listed once, though IDs, numbers, times and names in its text vary. In a JSON line both the message and the `error`/`err` field count, so that two errors logged under the same "request failed" are two.
- **Triage:** An agent (`claude`, `copilot`, `codex` or `opencode`) triages each new kind of error: a code bug, operational, not an error, or unsure. Under **Settings** you can say in your own words how it is to judge your logs, and add to that for each source.
- **Error list:** You approve (the error goes to nerdr) or reject (the error goes into the do-not-fix list). An error you fixed yourself is marked as fixed, and a one-off is put away: neither makes a rule, and both come back if the error does. The list is searched, filtered on source and triage, ordered by how often an error was seen the last 24 hours, and many can be decided on at a time. Errors that contain a text you name under **Settings** are highlighted.
- **Do not fix:** The agent looks in the list and says so when a new error looks like a rejected one. You confirm, and the error is added to that rule: the agent knows its wording too from then on. Rejecting it instead makes a rule of its own.
- **Auto mode:** Sends code bugs to nerdr without asking. On by default; turn it off in the settings to approve each error yourself, or use the shadow mode to see what it would take. It takes nothing below the level, or seen fewer times, than the settings say: errors and worse, seen once, until you change it.
- **Testing a source:** "Test: read the last hour" on a source's page shows what the form as it stands would give: the kinds of error, and the repos each would be fixed in. Nothing is stored or sent. Do it before you save a new source, which is read at once.
- **Without nerdr:** Under **Settings** you choose what takes an approved error: nerdr, a folder of task files for another client, or nothing. See [Task files](#task-files).
- **Triage page:** Under **Triage** you see what the agent judges now, what waits for it, with those it failed on and when they are tried again, and its last runs with verdict and tokens. The page reads itself anew and changes nothing.
- **Sharing the do-not-fix list:** The list is exported as a JSON file under **Do not fix**, and taken in by another logmaster there, so that others hold back the same errors. A rule fits where the services are named the same; one for a source applies to the source of the same name, or to all sources where there is none.
- **Lines to pass over:** A source can name texts and `/patterns/` whose lines are dropped before anything is made of them. They are tried on the line an entry begins with, not on the lines of a stack under it.
- **Context:** The lines a stream logged just before an error are kept with its samples, and go to triage and into the task. Each sample links to the logs around it.
- **Notices:** A webhook (Slack, Discord, ntfy or your own) is told when an error waits for you, came back after its fix, could not be sent, or a source can no longer be read. A notice names what happened, the error's number and the source, and nothing from the logs.
- **Keeping:** Errors that are done with (not code bugs, under a rule, put away) can be deleted a number of days after they were last seen. Off until you set it. Fixed errors are kept, so that one that comes back is known as a regression.
- **Log search:** Filter on time, text and level, or write LogQL directly. A stretch back from now is chosen at a click, and a JSON line can be set out to be read.
- **Going through the list:** Each decision on an error's page has an "and the next" beside it, which takes you on to the next error that waits.
- **Why auto mode waits:** An error's page says what keeps auto mode from it: seen too few times, no repo named, the hour's share sent, and so on.
- **Far behind:** A Loki source can be set to read at most so many hours back, so that the errors of a long stop are not judged and sent as new, and a source that is behind can be moved to now under **Sources**.
- **The setup as a file:** Under **Settings** the sources and settings are exported as a JSON file and taken in by another logmaster. No secret is in it. What a file would change is shown first, and stored when you confirm it. A source that is new, or would read from another place, comes in disabled, and no file enables one that is disabled here. One changed in what it reads or sends loses its auto mode, also when it is the task template or triage instructions of the settings that change. The logs of a disabled Loki source are not searched.
- **Is it well:** `logmaster doctor` says what is missing where it runs, and `/healthz` answers 200 when all is well and 503 with what is wrong.

## Install

On Linux or macOS:

```sh
curl -fsSL https://raw.githubusercontent.com/nerdr-dev/nerdr-logmaster/main/install.sh | sh
```

or with Go 1.27 or newer,
`go install github.com/nerdr-dev/nerdr-logmaster/cmd/logmaster@latest`. The
binaries are also on the
[releases page](https://github.com/nerdr-dev/nerdr-logmaster/releases).
The script puts `logmaster` in `~/.local/bin`; `LOGMASTER_INSTALL_DIR` names
another folder, and `LOGMASTER_VERSION=v0.1.0` a release other than the latest.

For triage you need `claude`, `copilot`, `codex` or `opencode`, signed in, and
for fixes [nerdr](https://nerdr.app) or another client that takes
[task files](#task-files).

## Run

```sh
logmaster -listen 127.0.0.1:8377 -nerdr-folder ~/develop
```

The folder nerdr runs for can also be set in the web client, under
Settings, and changed there while logmaster runs. One given at the
start stands whatever the setting says.

Every task is for the nerdr of the folder it was approved with, and the
folder cannot be changed while tasks are with nerdr or wait to be sent.
Coming from an earlier version, start logmaster the first time with the
folder you used before: the tasks that are with nerdr are taken to be
of that one, and one that was approved and not yet sent is to be
approved again.

Open the address in a browser and add a source under **Sources**.

| Flag | Environment variable | Default | |
|---|---|---|---|
| `-listen` | `LOGMASTER_LISTEN` | `127.0.0.1:8377` | The address the web client is served on |
| `-db` | `LOGMASTER_DB` | `~/.local/share/logmaster/logmaster.db` | The database file |
| `-nerdr-folder` | `LOGMASTER_NERDR_FOLDER` | (none) | The folder nerdr runs for. When not given, the one set under Settings in the web client; with neither, nothing can be sent |
| `-nerdr-bin` | `LOGMASTER_NERDR_BIN` | `nerdr` | The nerdr command |
| `-triage-sandbox` | `LOGMASTER_TRIAGE_SANDBOX` | (none) | A command the triage agent is started through, such as `my-sandbox --` |
| `-allow-triage-agent` | `LOGMASTER_ALLOW_TRIAGE_AGENT` | (none) | The triage agents with tools that may be chosen under Settings, comma separated: `codex`, `opencode`; `*` for any |
| `-no-triage` | | off | Never run an agent for triage: every new error goes to the error list not triaged |
| `-allow-file-dir` | `LOGMASTER_ALLOW_FILE_DIR` | `/var/log` | The folders a file source may be set up to read in, comma separated; `*` for any |
| `-allow-token-env` | `LOGMASTER_ALLOW_TOKEN_ENV` | those named `LOGMASTER_…` | The environment variables a source may be set up to send as its token, comma separated: `NAME`, or `NAME=host` for that server alone; `*` for any |
| `-allow-host` | `LOGMASTER_ALLOW_HOST` | (none) | Names the web client is reached by, besides `localhost`, the machine's own name and addresses in numbers |

### Is something missing

```sh
logmaster doctor            # with the same flags and environment as the service
logmaster backup copy.db    # a whole copy of the database, also while it runs
```

`doctor` looks, as the user and with the PATH it is run with, at what
takes the tasks (nerdr answers for the folder; the task folder can be
written to; `gh` is signed in when pull requests are looked up), at the
triage agent's command and at each source, and says what is missing. It
sends nothing and asks no agent. Run it as the service does to see what
the service sees: `systemd-run --user --pty -p EnvironmentFile=$HOME/.config/logmaster/env logmaster doctor`.

`GET /healthz` gives the same in short for what watches the program:
`{"ok":true,…}` with 200, or 503 with `wrong` listing what is.

The program was called loggmaster before. The `LOGGMASTER_` variables are
still read where the `LOGMASTER_` one is not set, and a database at
`~/.local/share/loggmaster/loggmaster.db` is still used while there is none
at the new path. The service file now reads `~/.config/logmaster/env`: move
an env file you have in `~/.config/loggmaster/`, and write the names in it
as `LOGMASTER_`. An old name there loses to the new name the service file
sets, so a `LOGGMASTER_NERDR_FOLDER` left in it would be passed over for
the service file's folder.

**Logmaster must be started outside nerdr**, as a systemd service for
example (`deploy/logmaster.service`). nerdr's API refuses programs that
nerdr itself started, so from a terminal or an agent in a nerdr tab
logmaster gets no contact. A nerdr must be running for the folder.

**Triage runs the agent as a command in the background**, as nerdr does:
one run per new kind of error, with the sign-in you already have in the
command. No window is shown: the answer is read by logmaster, and the
agent you see working is the one nerdr starts in the fix tab, which can be
any agent nerdr has. No API key in the environment is used: an
`ANTHROPIC_API_KEY` or `OPENAI_API_KEY` is not passed on to the agent, and
`opencode` gets no provider's key from the environment at all. `opencode`
uses the providers you set up in it, a key you stored there included.

Log text is written by whoever gets the service to log something, so what
the triage agent has at hand while it reads matters:

- `claude` and `copilot` run with no tools (`claude -p --tools ""`;
  `copilot` shown no tool it has, in a home of its own with none of your
  MCP servers, hooks or skills). Whatever a log line says, they can only
  answer.
- `codex` and `opencode` cannot be run so. `codex` is held by its own
  sandbox, read only and with no network: it can read the files you can
  read, and a log line that talks it round can get that into the answer.
  `opencode` is denied all but reading files (`OPENCODE_PERMISSION`), gets
  nothing of your own opencode environment, and the same goes for it.
  So neither runs unless logmaster is started with
  `-allow-triage-agent codex` (or `opencode`): until then new errors
  wait for triage, and every page says why.
- `-triage-sandbox "my-sandbox --"` starts whichever agent you chose
  through your own sandbox, as `command` does for an agent in nerdr.

The command must be in the service's `PATH`, which is often shorter than
your shell's, and you must be signed in to it as the same user. When
triage does not run, new errors stay under "Waiting for triage", and can
be approved and rejected from there. You choose the agent and model under
Settings.

**The web client has no login.** Serve it only on an address whose network
you trust: `127.0.0.1`, or a Tailscale address.

## One installation per place

Run one logmaster at home and one at work, each beside its own nerdr and
with its own database. Logs, rules and errors are then never mixed, and
work logs do not leave the work network (other than the excerpts the agent
sends to its provider for triage: turn triage off if that is not allowed).

## Security

- Secrets (passwords, tokens, keys, JWTs) and email addresses are removed
  from the log lines before anything is stored or sent to a model. The
  filter goes by patterns and does not catch everything.
- Log text may be written by an attacker. In the task for nerdr, all that
  comes from the logs stands in a marked block that the agent is told to
  read as data. That lowers the risk and does not remove it: give the
  agents in nerdr only the access they need, and let "never merge" be
  held by branch protection in the repo, not by the task text alone.
- Auto mode never takes errors that came back after a fix, errors the agent
  is unsure of, or errors that look like something you rejected. Nor
  does it send to a repo that only the triage agent named, which it
  reads out of log text, until you allow that in the settings.
- The web client has no login. It answers only when asked by a name it
  is known by (`-allow-host`), so that a page of another site cannot
  read it through a name of its own made to point here. And it cannot
  be used to read what the program can: a file source is set up only in
  the folders of `-allow-file-dir`, and only the environment variables
  of `-allow-token-env` are sent as tokens; with `NAME=host` a token
  goes to that server alone. A file in one of the folders is opened
  within it each time it is read, so a link that leads out of the
  folder is not followed, and a path with `..` in it is refused. Loki
  is asked at the address given and nowhere else: an answer that sends
  the request on is an error, so give the address Loki itself is at.
  An address holds no user name or password. A triage agent that can
  read files is not to be chosen there without `-allow-triage-agent`.
  No page is shown inside a page of another site. Still: whoever reaches the client can
  approve errors and change the task text, so serve it only where those
  who reach it may (localhost, a tailnet), or behind a proxy that asks
  who they are.
- A new source is not allowed auto mode until you say so on its page.
- A notice goes to another service: it holds no log text, no title and no
  service name, only the kind of event, the error's number, the source's
  name and a link to this logmaster.

## Task files

With a folder as what takes the tasks, each approved error is written
there as `logmaster-inc-N-M-code.task.json`, whole or not at all:

```json
{
  "logmaster_task": 1,
  "id": "logmaster-inc-12-1-k7qd",
  "branch": "handle-missing-address-in-checkout-12-k7qd",
  "repos": ["api"],
  "task": "An error was found in the logs of prod …",
  "agent": "claude",
  "created": "2026-12-21T17:42:00Z",
  "status_file": "logmaster-inc-12-1-k7qd.status.json"
}
```

The branch is called what the triage agent, or you when you approve the
error, would call it, with the error's number, `-try2` for a second attempt, and
a short random code at the end, so that no other branch has its name. The files
go by the numbers and the code alone.

The client that takes a task makes the fix on the branch named, in each
repo, and says what became of it in the status file beside the task,
which it writes anew as the work goes on:

```json
{
  "state": "open",
  "prs": [{"repo": "api", "url": "https://github.com/acme/api/pull/7", "state": "merged", "ci": "success"}]
}
```

`state` is `taken` or `open` while it is worked on, and `failed` or
`closed` when the client gave up: the error then comes back to be
decided. A pull request is `open`, `merged` or `closed`; the error is
fixed when one is merged and none is open. Each pull request is to have
its `url` and `state`, and its `repo`, which may be left out when the
task has one repo: a status that lacks any of them, or names two pull
requests for one repo, is not read at all.
The folder is read every 20 seconds.

With **Look the pull request up on GitHub** on, logmaster asks `gh` for
the pull request of the task's branch itself, in repos named
`owner/name`, and the client need not say when the fix is merged.
A task of several repos is then not done until GitHub has answered for
each of them.

The folder is made when you choose it, and never after: if it is gone,
moved or not mounted, the tasks wait and nothing is written.

A task file that cannot be read is said at the top of every page and
by `/healthz`. Its task stays as it is until the file is put right or
taken away, since what is not seen is not taken as given up; the other
tasks are followed as before.

The files of a task that is over, merged or given up, are moved to
`done/` in the folder within the hour, so that the folder holds the
tasks under way. Do not take a task's files away before that.

The log text in a task is data about the error, set apart in the task
between two marker lines: a client is to treat it so, as the task says.

## From an earlier version

The database is brought up to date when logmaster starts. Two things
change by themselves:

- JSON lines that have both a message and an `error`/`err` field get a new
  fingerprint. Such errors show up as new ones, and a do-not-fix rule made
  for the old fingerprint no longer keeps them away by itself: the agent
  says so when a new one looks like a rejected error, and you confirm.
- Before the database is changed for a new version, a whole copy of it
  as it was is written beside it, as `logmaster.db.before-vN-DATE`, and
  the log says so. To go back, stop logmaster, put the copy in the
  database's place and run the earlier program. A database of a later
  version is not opened by an earlier program. The copies are yours to
  delete.
- The sources you have go on reading what they read. A source you add
  or point elsewhere is held to `-allow-file-dir` and
  `-allow-token-env`: a log file outside `/var/log`, or a token in a
  variable not named `LOGMASTER_…`, needs the flag.
- If you reach the web client by a name (not `localhost`, not an
  address in numbers, not the machine's own name), give the name with
  `-allow-host` or as this logmaster's address under Settings.
- A new source is no longer allowed auto mode by itself.
- `codex` and `opencode` triage only with `-allow-triage-agent`. If you
  use one of them, start logmaster with the flag: until then new errors
  wait for triage.
- Triage takes the gravest errors first, then those seen most.
- Auto mode no longer sends warnings. Set "Lowest level it takes" to
  Warning in the settings to have it as before.

## Development

```sh
make build    # ./logmaster
make test
make all      # every platform of a release, in dist/
```

A release is made by pushing a tag: `git tag v0.1.0 && git push origin v0.1.0`.

`internal/logs` normalizes and fingerprints, `internal/source` reads from
Loki and files, `internal/store` is SQLite, `internal/triage` runs the
agent, `internal/nerdr` talks to `nerdr api`, `internal/engine` ties it
together, and `internal/web` is the web client.

## Contact

Email [contact@nerdr.app](mailto:contact@nerdr.app), or
[open an issue](https://github.com/nerdr-dev/nerdr-logmaster/issues) for bugs
and feature requests. For security problems, see [SECURITY.md](SECURITY.md).

## License

[Apache License 2.0](LICENSE)
