# logmaster

Logmaster reads logs, finds errors, has an agent triage which of them are
bugs in the code, and sends those you approve to [nerdr](https://nerdr.app),
which fixes them.

- **Sources:** Loki and log files. One source can watch many repos.
- **Repos:** For each error the repos to fix it in come from a label of the log stream, else from the source's map of services to repos, else from the source's default. nerdr makes one tab with all of them, and you can change them when you approve.
- **Grouping:** The same error is listed once, though IDs, numbers, times and names in its text vary.
- **Triage:** An agent (`claude`, `copilot`, `codex` or `opencode`) triages each new kind of error: a code bug, operational, not an error, or unsure.
- **Error list:** You approve (the error goes to nerdr) or reject (the error goes into the do-not-fix list).
- **Do not fix:** The agent looks in the list and says so when a new error looks like a rejected one. You confirm.
- **Auto mode:** Sends code bugs to nerdr without asking. On by default; turn it off in the settings to approve each error yourself, or use the shadow mode to see what it would send.
- **Log search:** Filter on time, text and level, or write LogQL directly.

## Run

```sh
go build -o logmaster ./cmd/logmaster
./logmaster -listen 127.0.0.1:8377 -nerdr-folder ~/develop
```

Open the address in a browser and add a source under **Sources**.

| Flag | Environment variable | Default | |
|---|---|---|---|
| `-listen` | `LOGMASTER_LISTEN` | `127.0.0.1:8377` | The address the web client is served on |
| `-db` | `LOGMASTER_DB` | `~/.local/share/logmaster/logmaster.db` | The database file |
| `-nerdr-folder` | `LOGMASTER_NERDR_FOLDER` | (none) | The folder nerdr runs for. Without it nothing can be sent |
| `-nerdr-bin` | `LOGMASTER_NERDR_BIN` | `nerdr` | The nerdr command |
| `-triage-sandbox` | `LOGMASTER_TRIAGE_SANDBOX` | (none) | A command the triage agent is started through, such as `my-sandbox --` |
| `-no-triage` | | off | Never run an agent for triage: every new error goes to the error list not triaged |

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
  is unsure of, or errors that look like something you rejected.

## Development

```sh
go test ./...
```

`internal/logs` normalizes and fingerprints, `internal/source` reads from
Loki and files, `internal/store` is SQLite, `internal/triage` runs the
agent, `internal/nerdr` talks to `nerdr api`, `internal/engine` ties it
together, and `internal/web` is the web client.
