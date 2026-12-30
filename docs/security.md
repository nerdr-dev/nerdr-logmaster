# Security

To report a vulnerability, see [SECURITY.md](../SECURITY.md).

Log text is written by anyone who can get a service to log something, including
an attacker. Logmaster passes this text to AI agents. This page describes how
logmaster limits the risk and what you need to do.

## What you should do

- Serve the web client only where everyone who can reach it is allowed to use it.
- Give the agents in nerdr only the access they need.
- Require review with branch protection in the repo. Do not rely on the task text
  to stop an agent from merging.
- If log excerpts must not leave your network, start logmaster with `-no-triage`, which
  turns off triage, analysis, and **Dig deeper**, and control what receives the fix tasks. Tasks include log samples and context, even when you
  approve them yourself, and the agent that makes the fix may send them to its
  provider.
- Review your existing sources when you tighten `-allow-file-dir` or
  `-allow-token-env`. These flags are not applied to sources that are already saved.

## Secrets in logs

Passwords, tokens, keys, JWTs, and email addresses are removed from log lines
before anything is stored or sent to a model. The filter is pattern-based and
does not catch everything.

## Triage agents

Triage runs the agent command in the background, once for each new kind of issue,
using your existing sign-in. If the response is not in the expected format,
logmaster retries once. No window is shown. The agent you see working in nerdr is
the one that fixes the issue, and it can be any agent available in nerdr.

What the agent can do while reading log text depends on which agent you choose:

| Agent | Access during triage |
|---|---|
| `claude` | No tools. It can only respond. |
| `copilot` | No tools, and none of your MCP servers, hooks, or skills. It can only respond. |
| `codex` | Can read the files you can read. Its own sandbox blocks writing and network access. |
| `opencode` | Can read files. All other tools are denied, and it receives none of your opencode environment variables. |

A log line that tricks `codex` or `opencode` could cause it to include a file's
contents in its response. For this reason, these agents run only if you start
logmaster with `-allow-triage-agent codex` (or `opencode`). Until then, new
issues wait for triage, and every page says why.

`-triage-sandbox "my-sandbox --"` runs any of the agents through your own sandbox.

**API keys:** `ANTHROPIC_API_KEY` and `OPENAI_API_KEY` are not passed to the
agent. `opencode` receives no provider keys from the environment, but it uses
the providers you have configured in it, including any keys stored there.

**Combining issues:** Triage can combine a new issue into an open one. A log line that
tricks the agent can hide the new issue there, just as it can get a wrong verdict. Its
occurrences are still counted, the open issue's page lists it, and you can separate it.

## Analysis

An [analysis](features.md#analysis) sends messages from many issues to an agent at once.
It runs when someone starts it on the **Analysis** page, or on the schedule set under
**Settings**, which is off by default. The agent runs with the
same restrictions as for triage, and the `-allow-triage-agent` and `-triage-sandbox`
flags apply to it too. By default its answer is only shown: a log line that tricks the agent can
produce a misleading suggestion, but a person has to act on it.

If you let a scheduled analysis combine issues or move them back to **Needs review**, a
log line that tricks the agent can cause that too. It can then hide an issue among those
combined into another, but cannot add do-not-fix rules, dismiss, or send anything. The **Analysis** page
lists what was changed, and combined issues can be separated.

[Dig deeper](features.md#dig-deeper) sends full samples of the issues it is started for,
with the same restrictions. Its result is shown and included in fix tasks, in the
block that is marked as data, but changes nothing by itself.

Turning triage off under **Settings** does not prevent an analysis or **Dig deeper**.
`-no-triage` does.

## Fix tasks

In the task for nerdr, everything from the logs is placed in a marked block that
the agent is instructed to treat as data. This reduces the risk but does not
eliminate it.

The agent can report that an issue [needs no code
change](features.md#when-there-is-nothing-to-fix), which moves it out of the active
list. Log text that misleads the agent could therefore hide an issue. The issue stays
visible under **Not a code bug**, and no do-not-fix rule is created.

Auto mode [holds back](features.md#auto-mode) issues where a mistake is most
likely, and it is off for new sources until you enable it.

## The web client

The web client has no login. Anyone who can reach it can approve issues and
change the task text. Serve it on localhost or a tailnet, or behind a proxy that
authenticates users.

These restrictions are built in:

- **Other websites:** Logmaster responds only to known hostnames
  (`-allow-host`), so a page on another site cannot read it by pointing a domain
  at your machine. Its pages cannot be embedded in another site.
- **Files:** A new file source must be in a folder allowed by `-allow-file-dir`.
  Links that lead outside an allowed folder are not followed, and paths containing
  `..` are rejected.
- **Tokens:** A new source can use only an environment variable allowed by
  `-allow-token-env` as its token. With `NAME=host`, it can use the token only for
  that host.
- **Saved sources:** The file and token limits are checked when a source is added,
  or when its type, address, or token variable changes. A saved source keeps reading
  its file or sending its token even if the flags no longer allow it. Disable
  or delete it to stop that.
- **Loki:** Requests go only to the address you specify. Redirects are treated
  as errors, so use Loki's direct address. The address cannot contain a username
  or password.
- **Triage agents:** Agents that can read files cannot be selected without
  `-allow-triage-agent`.

## Notifications

Notifications are sent to another service, so they do not include log text,
issue titles, or service names. They include only the event type, the issue
number, the source name, and a link to your logmaster instance.
