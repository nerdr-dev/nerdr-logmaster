# Features

## Sources

A source is a Loki server or a log file. Add and edit sources under **Sources**.

- **Signing in to Loki:** Use a bearer token, or a username with the token as the
  password (basic authentication, as used by Grafana Cloud). The token is read from
  an environment variable and never stored.
- **Testing:** **Test (last hour)** tests the current form settings. It shows the
  kinds of errors it finds and the repos they would be fixed in, without storing or
  sending anything. Test a new source before you save it, since logmaster starts
  reading it immediately.
- **Ignoring lines:** A source can list text strings and `/patterns/`; matching
  lines are dropped. Only the first line of an entry is checked, not the stack trace
  below it.
- **Catching up:** You can limit how many hours back a Loki source reads, so old
  errors are not triaged and sent as new after extended downtime. A source that is
  behind has a **Jump to now** button under **Sources**, which skips unread logs.

## Grouping

The same error is listed once, even when IDs, numbers, times, and names in its text
vary. In a JSON line, both the message and the `error` or `err` field count, so two
different errors both logged as "request failed" are kept separate.

## Triage

An agent (`claude`, `copilot`, `codex`, or `opencode`) triages each new kind of
error once. The verdict is one of:

- **Code bug:** A change in the code would fix it.
- **Operational:** The cause is outside the code, such as a network outage.
- **Not an error:** Expected behavior that is logged as an error.
- **Unsure:** The log does not contain enough information.

Choose the agent and model under **Settings**. There, you can also describe in your
own words how your logs should be evaluated, and add to those instructions for each
source.

The **Triage** page shows what the agent is working on, what is waiting, failed runs
and when they will be retried, and recent runs with their verdicts and token counts.
If triage does not run, new errors stay under **Waiting for triage**, where you can
still approve or reject them.

[Security](security.md#triage-agents) explains how each agent is run.

## The error list

- **Approve** sends the error to be fixed.
- **Reject** adds it to the do-not-fix list.
- **Mark as fixed** is for an error you fixed yourself.
- **Dismiss** is for a one-off.

The last two do not create a rule, so the error returns if it occurs again.

You can search the list, filter it by source and verdict, sort it by occurrences in
the last 24 hours, and act on multiple errors at once. The **& next** buttons on an
error's page take you straight to the next error. Errors containing text you specify
under **Settings** are highlighted.

Each error sample is stored with the lines its stream logged just before the error.
These lines are used during triage and included in the fix task. Each sample also
links to the surrounding logs.

## Do not fix

When a new error resembles one you rejected, the agent flags it. If you confirm, the
error is added to the existing rule so the agent recognizes its wording from then
on. If you reject it instead, it gets its own rule.

Under **Do not fix**, you can export the list as a JSON file and import it into
another logmaster instance. Rules match where service names are the same. A
source-specific rule applies to the source with the same name, or to all sources if
no matching source exists.

## Choosing repos

One source can cover multiple repos. Logmaster determines the repos for an error by
checking these in order:

1. A label on the log stream
2. The source's service-to-repo mapping
3. The source's default repos
4. A repo in nerdr with the same name as the service
5. The triage agent's choice among nerdr's repos, if the log indicates which one

The last two work only when nerdr receives tasks. When there are multiple repos,
nerdr opens one tab with all of them. You can change the repos when you approve an
error.

In the web client, you select from the repos available in nerdr. If nerdr cannot be
reached, you type the names.

## Auto mode

Auto mode sends code bugs to be fixed without asking. It is on by default, but sends
nothing from a source until you allow auto mode on that source's page.

Under **Settings**, you set the **Minimum level** and **Minimum occurrences** for
auto mode. By default, it acts on error level and above, seen at least once. You can
also limit how many fixes are in progress at a time and how many tasks are sent per
hour. **Shadow mode** only shows what auto mode would have sent.

Auto mode never sends:

- errors that return after a fix
- errors the agent is unsure about
- errors that resemble something you rejected
- errors whose repo was chosen only by the triage agent, unless you allow it

An error's page explains what is preventing auto mode from sending it.

## Where fixes go

Under **Settings**, you choose what receives approved errors: nerdr, a folder of
[task files](task-files.md) for another client, or nothing.

## Notifications

Logmaster can send notifications to a webhook (Slack, Discord, ntfy, or your own)
when:

- an error needs review
- an error returns after a fix
- a fix fails or is closed without merging
- a fix is merged
- a source cannot be read, or can be read again

You choose which events to send. A notification contains the event type, the error
number, the source name, and a link, with nothing from the logs.

## Log search

Under **Logs**, you can filter by time, text, and level, or write LogQL directly for
Loki. Buttons let you select a recent time range in minutes or hours, and JSON lines
can be formatted for readability.

## Deleting old errors

Logmaster can delete errors a set number of days after they were last seen. This
applies to errors that are not code bugs, match a rule, or were dismissed. Deletion
is off until you set the number of days. Fixed errors are kept so that any error
that returns is recognized as a regression.

## Moving the setup

Under **Settings**, you can export sources and settings as a JSON file and import it
into another logmaster instance. The file contains no secrets. Before anything is
saved, logmaster shows what will change and asks you to confirm.

An import cannot silently start anything new:

- A source that is new, or would read from a different location, is imported
  disabled.
- An import never enables a disabled source.
- A source loses auto mode if the import changes what it reads or sends. This also
  applies when the task template or triage instructions under **Settings** change.

You cannot search the logs of a disabled Loki source.
