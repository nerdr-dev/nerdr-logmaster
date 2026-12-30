# logmaster

[![CI](https://github.com/nerdr-dev/nerdr-logmaster/actions/workflows/ci.yml/badge.svg)](https://github.com/nerdr-dev/nerdr-logmaster/actions/workflows/ci.yml)
[![License: Apache 2.0](https://img.shields.io/badge/license-Apache_2.0-blue.svg)](LICENSE)

Logmaster finds errors in your logs, identifies which ones are bugs in your code,
and gets them fixed. It reads logs from Loki or files, has an AI agent triage each
new kind of issue, and sends the bugs you approve to [nerdr](https://nerdr.app),
where a coding agent fixes them.

<picture>
  <source media="(prefers-color-scheme: dark)" srcset="docs/images/errors-dark.png">
  <img src="docs/images/errors-light.png" alt="The issue list: each kind of issue on one row, with its source, triage verdict, and number of occurrences">
</picture>

*The screenshots show sample data.*

## How it works

1. **Read.** Logmaster polls your sources and groups log lines for the same error,
   even when IDs, numbers, and times differ.
2. **Triage.** An agent (`claude`, `copilot`, `codex`, or `opencode`) classifies
   each new kind of issue as a code bug, operational, expected behavior, or unsure.
3. **Decide.** You approve an issue to have it fixed, or choose **Do not fix**
   so it is ignored. Auto mode can approve code bugs for you.
4. **Fix.** nerdr opens a tab with the right repos and an agent that works on the
   fix. Logmaster tracks the pull request and tells you if the issue returns after
   the merge.

## Quick start

You need:

- Linux or macOS
- `claude`, `copilot`, `codex`, or `opencode` (installed and signed in) for triage
- [nerdr](https://nerdr.app) for fixes, or another client that accepts
  [task files](docs/task-files.md)

**1. Install** `logmaster` in `~/.local/bin`:

```sh
curl -fsSL https://raw.githubusercontent.com/nerdr-dev/nerdr-logmaster/main/install.sh | sh
```

or with Homebrew: `brew install nerdr-dev/tap/logmaster`.

**2. Start it** with the folder nerdr runs for. Use a regular terminal, not one
inside nerdr: nerdr's API rejects programs started by nerdr.

```sh
logmaster -nerdr-folder ~/develop
```

**3. Add a source.** Open <http://127.0.0.1:8377>, go to **Sources**, and add a
Loki server or a log file. **Test (last hour)** shows what logmaster would find
without storing or sending anything.

If something is not working, run `logmaster doctor` to see what is missing.

> [!WARNING]
> The web client has no login. Serve it only on `127.0.0.1` or another address on a
> network you trust, such as a Tailscale address.

[Installation and configuration](docs/configuration.md) covers other ways to
install, running logmaster as a service, and all the flags.

## What you can do

### Decide on an issue

Each issue page shows what you need to decide: the agent's reasoning, how often
the issue occurs, and samples with the lines logged just before it. You can change
the repos, branch name, and task before sending it.

<picture>
  <source media="(prefers-color-scheme: dark)" srcset="docs/images/error-dark.png">
  <img src="docs/images/error-light.png" alt="An issue page: a bar with arrows and buttons to approve, not fix, or resolve the issue, above its details, the agent's reasoning, and log samples">
</picture>

- **Approve** sends the issue to nerdr.
- **Do not fix** adds a rule, so the issue is ignored from now on. When a new issue
  looks like one you chose not to fix, the agent flags it.
- **Mark as fixed** and **Dismiss** clear the issue without creating a rule. It
  reappears if it is seen again.

### Let auto mode do it

Auto mode sends code bugs to nerdr without asking. It does not act on a source
until you enable auto mode on that source's page, and you set the limits: minimum
log level, how many times an issue must occur, and how many fixes can run at a
time. In shadow mode, it only shows what it would have sent.

### See what fails over time

An analysis looks at many issues together and suggests which have the same cause, which
keep failing, and which may have been misjudged. You can combine issues with the same
cause into one, or send a finding to nerdr to be investigated. It can use its own, larger
model, and run by itself on a schedule.

**Dig deeper** has an agent of your choice look closely at a single issue or a finding.

### Search the logs

Search a source by time, level, and text, or write LogQL directly for Loki.

<picture>
  <source media="(prefers-color-scheme: dark)" srcset="docs/images/logs-dark.png">
  <img src="docs/images/logs-light.png" alt="Log search with fields for source, time, level, text, and LogQL, with matching lines below">
</picture>

### And more

- Send notifications to Slack, Discord, ntfy, or your own webhook.
- Tell the agent in your own words how to evaluate your logs.
- Watch multiple repos from a single source.
- Move settings, sources, and do-not-fix rules to another logmaster instance as
  files.

The [feature guide](docs/features.md) covers all of these.

## Security

Log text can be written by an attacker, and logmaster passes it to AI agents. Key
safeguards include:

- Passwords, tokens, keys, and email addresses are removed before anything is
  stored or sent to a model. The filter is pattern-based and **does not catch
  everything**.
- `claude` and `copilot` triage without tools. `codex` and `opencode` can read
  files and run only if you allow them when starting logmaster.
- In a fix task, log text is placed in a marked block that the agent is instructed
  to treat as data.

Give the agents in nerdr only the access they need, and use branch protection to
control what gets merged.

Log excerpts leave logmaster in two ways: triage and analysis send them to their
agent's provider, and each fix task includes them, so the agent that makes the fix may
send them to its provider. If your logs must not leave your network, start logmaster
with `-no-triage`, which turns off triage, analysis, and **Dig deeper**, and control what receives
and handles the fix tasks.

Read [Security](docs/security.md) before using logmaster on logs that matter. To
report a vulnerability, see [SECURITY.md](SECURITY.md).

## Documentation

| | |
|---|---|
| [Installation and configuration](docs/configuration.md) | Installation, running as a service, flags, and health checks |
| [Features](docs/features.md) | Sources, repos, triage, auto mode, rules, and notifications |
| [Security](docs/security.md) | Safeguards for agents, log text, and the web client |
| [Task files](docs/task-files.md) | Using a client other than nerdr |
| [Upgrading](docs/upgrading.md) | Changes when upgrading from an earlier version |

## Development

```sh
make build    # ./logmaster
make test
make all      # every platform of a release, in dist/
```

| Package | |
|---|---|
| `internal/source` | Reads from Loki and files |
| `internal/logs` | Normalizes and fingerprints log lines |
| `internal/store` | SQLite database |
| `internal/triage` | Runs the triage agent |
| `internal/nerdr` | Talks to `nerdr api` |
| `internal/engine` | Ties everything together |
| `internal/web` | Web client |

To create a release, push a tag: `git tag v0.1.0 && git push origin v0.1.0`.

## Contact

[Open an issue](https://github.com/nerdr-dev/nerdr-logmaster/issues) for bugs
and feature requests, or email [contact@nerdr.app](mailto:contact@nerdr.app).

## License

[Apache License 2.0](LICENSE)
