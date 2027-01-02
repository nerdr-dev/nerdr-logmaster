# Features

## Sources

A source is a Loki server or a log file. Add and edit sources under **Sources**.

- **Signing in to Loki:** Use a bearer token, or a username with the token as the
  password (basic authentication, as used by Grafana Cloud). The token is read from
  an environment variable and never stored.
- **Testing:** **Test (last hour)** tests the current form settings. It shows the
  kinds of issues it finds and the repos they would be fixed in, without storing or
  sending anything. Test a new source before you save it, since logmaster starts
  reading it immediately.
- **Ignoring lines:** A source can list text strings and `/patterns/`; matching
  lines are dropped. Only the first line of an entry is checked, not the stack trace
  below it.
- **Catching up:** You can limit how many hours back a Loki source reads, so old
  issues are not triaged and sent as new after extended downtime. A source that is
  behind has a **Jump to now** button under **Sources**, which skips unread logs.

## Grouping

The same error is listed once, as one issue, even when IDs, numbers, times, and
names in its text vary. In a JSON line, both the message and the `error` or `err`
field count, so two different errors both logged as "request failed" are kept
separate.

The same error can still arrive in forms that text alone does not match, such as with
and without a stack trace. Triage [combines](#combining-issues) those: the agent sees
up to 15 open issues from the same source that are fixed in the same repos, and if a new issue has the same
cause as one of them, it is combined into that one. If the agent is unsure, the issue
stays separate.

## Triage

An agent (`claude`, `copilot`, `codex`, or `opencode`) triages each new kind of
issue once. The verdict is one of:

- **Code bug:** A change in the code would fix it.
- **Operational:** The cause is outside the code, such as a network outage. The agent
  also says whether someone has to do something about it.
- **Expected behavior:** Nothing is wrong, even though it was logged as a warning or
  an error.
- **Unsure:** The log does not contain enough information.

Choose the agent and model under **Settings**. There, you can also describe in your
own words how your logs should be evaluated, and add to those instructions for each
source.

The **Triage** page shows what the agent is working on, what is waiting, failed runs
and when they will be retried, and recent runs with their verdicts and token counts.
If triage does not run, new issues stay under **Waiting for triage**, where you can
still approve them or choose **Do not fix**.

The issue list updates by itself every few seconds, so an issue moves to its new list
shortly after triage finishes. While you have issues selected or a bulk action chosen,
the list stays as it is and only the counts update.

[Security](security.md#triage-agents) explains how each agent is run.

Where an issue goes depends on the verdict:

- Code bugs go to **Needs review**, and so do issues the agent is unsure about and
  issues that resemble one you chose not to fix.
- Operational issues that someone has to act on go to **Needs manual action**, and
  so does any issue that resembles one you handled manually.
- Operational issues that pass by themselves, such as a single timeout, and
  expected behavior go to **Not a code bug**.

## Manual action

**Needs manual action** lists the issues that need something done outside the code,
such as renewing a certificate. Fix the cause by hand, describe what you did, and
choose **Done**. The issue moves to **Handled manually**. If it turns out to be a bug
in the code, approve it as usual.

If the same issue is seen again, it returns to **Needs manual action** with your
earlier descriptions, without a new triage run. You can send a notification both when
an issue first needs manual action and when it returns.

A new issue from the same source that is worded differently can also be recognized. The
triage agent sees the titles, messages, and triage reasons of issues you handled
before. If one is the same problem, the new issue goes to **Needs manual action** and
its page shows what you did last time. If the agent is wrong, move the issue to
**Needs review**.

The agent working on a fix can also move an issue here, if it finds that [no code
change is needed](#when-there-is-nothing-to-fix).

Passwords, keys, and email addresses are removed from descriptions as they are from
log lines, but the filter does not catch everything. Descriptions are not included in
notifications or sent to an agent.

You can move an issue between **Needs review** and **Needs manual action** on its page.
An issue under **Fixed** that was not fixed in the code can be moved to **Handled
manually** in the same way, with a description of what you did.

## Analysis

Triage judges one issue at a time. An analysis looks at up to 200 issues together, over
the last 7 to 90 days, and suggests:

- issues that have the same cause and can be [combined](#combining-issues)
- issues that are serious because they keep happening, grow, or return
- issues that may have been misjudged, such as one you dismissed

Start one under **Analysis**: choose a source, a period, and which lists to include.
An analysis you start changes nothing until you act on a finding. One analysis runs at a time, it can
take several minutes, and you can stop it. The last 50 are kept. Deleting a source
deletes the analyses that included it.

An analysis needs more reasoning than triage and runs far less often, so it
has its own **Agent for analysis** and **Model for analysis** under **Settings**. By
default it uses the triage agent with that agent's default model, not the triage model.
It does not count towards the daily triage limit, and it can run when triage is turned
off in **Settings**.

The page also lists the open issues seen on the most days, without using an agent.
Daily counts are kept for 90 days.

### Acting on a finding

- **Dig deeper** has an agent [look closely](#dig-deeper) at the issues of the finding.
- **Send to nerdr for investigation** creates a task with the finding, its issues (the
  main one and up to five others with samples), and the latest closer look at that finding. The agent in nerdr is told to check in the code
  whether the finding holds before it changes anything. For issues with the same cause,
  the ones you select are combined first. Otherwise the task follows one issue, and the
  others are only mentioned in it. From then on it works as any other fix task,
  marked **From analysis** in the issue list with a link back to the finding.
- **Combine selected** combines issues with the same cause without sending them.

### Scheduled analysis

Under **Settings**, an analysis can run by itself every day, every week, or every 30
days. You choose the period and the lists; it covers all sources. It is off by default,
and only suggests unless you turn on one or both of these:

- **Combine issues with the same cause.** Only issues in **Needs review** and **Needs
  manual action** are combined automatically, and only with issues in the same list, so
  none leaves the list it is in. Issues you have separated are not combined
  automatically again, and issues you change while the analysis runs are left alone.
- **Move misjudged issues back to Needs review.** This applies only to issues in **Not a
  code bug**, and at most once for each issue. Issues you dismissed or chose not to
  fix stay where they are. You are notified as for other issues that need review.

The **Analysis** page shows when it runs next and what each run changed. An issue is
included only if it was seen during the period.

## Dig deeper

**Dig deeper** has an agent look closely at one issue, or at all the issues of a finding,
with full samples and the lines logged before them. You find it under each issue in the
list, on an issue's page, and at each finding under **Analysis**. The result gives the
likely cause, the evidence, a next step, and how sure the agent is.

It changes nothing by itself, and it reads the logs only, not your code: send the issue
or finding to nerdr for that. The result is included in the fix task.

Choose **Agent for Dig deeper** and **Model for Dig deeper** under **Settings**. By default
it uses the agent and model for analysis. One closer look runs at a time, the rest wait,
and you can stop them. They do not count towards the daily triage limit. The last 200 are
kept, and those of a deleted issue are deleted with it. A closer look at a finding covers up to
20 issues; the page says when some were left out.

## Combining issues

Triage combines a new issue into an open one with the same cause. You can also combine
issues yourself: from a finding, by selecting them
in a list, or by number on an issue's page. They must be from the same source.

- The combined issues leave the lists. Their occurrences count towards the remaining
  issue, and if one of them is seen after it is fixed, handled, or dismissed, the
  remaining issue returns.
- A fix task includes the combined issues with a sample of each (up to five). Issues
  you combine after you approved it are not added to it, and those you separate after
  that are not taken out of it.
- Choosing **Do not fix** on the remaining issue adds all of them to the rule.
- Auto mode can send an issue that triage combined others into, if all of them are code
  bugs. It does not send one that you or an analysis combined, unless it is triaged again. One it had
  approved but not yet sent goes back to **Needs review** when another issue is combined
  into it or separated from it.
- A page opened before issues were combined cannot approve, dismiss, close,
  retriage, combine, or add do-not-fix rules for the ones it did not show: reload it first.

**Separate** on an issue's page undoes it. Triage and scheduled analyses do not combine
an issue you have separated again.

## The issue list

- **Approve** sends the issue to be fixed.
- **Do not fix** adds a rule, so the issue is ignored from now on.
- **Mark as fixed** is for an issue you fixed yourself.
- **Dismiss** is for a one-off.

The last two do not create a rule. A dismissed issue goes back to triage if it occurs
again, and one marked as fixed returns as a regression if it occurs after the **Rollout
cooldown**, unless a do-not-fix rule now covers it.

**Not a code bug** and **Do not fix** are different things. The first is an agent's
judgment that nothing in the code needs fixing: there is no rule, and the issue stays
in that list if it occurs again. The second is your decision to ignore an issue, even
if it is a code bug. You can leave an issue under **Not a code bug**, unless you want a
rule that helps the agent recognize similar issues.

You can search the list, filter it by source and verdict, sort it by occurrences in
the last 24 hours, and act on multiple issues at once. Issues containing text you
specify under **Settings** are highlighted. Click a highlighted text on an issue to list
all open issues that contain it, whichever view they are in. Fixed, handled, dismissed,
and rejected issues are left out, and so are those combined into another issue.

The bar at the top of an issue's page has arrows to the previous and next issue, and
buttons for what you can do with it. A choice with more to fill in opens above the
details. You can also use the left and right arrow keys. The arrows and the
**& next** buttons follow the list you opened the issue from, with its filter and
sorting.

Each log sample is stored with the lines its stream logged just before the error.
These lines are used during triage and included in the fix task. Each sample also
links to the surrounding logs.

## Do not fix

Choosing **Do not fix** on an issue adds a rule. The issue is ignored until the rule
expires or is deleted.

When a new issue resembles one you chose not to fix, the agent flags it. If you
confirm, the issue is added to the existing rule so the agent recognizes its wording
from then on. If you choose **Do not fix** instead, it gets its own rule.

Under **Do not fix**, you can export the list as a JSON file and import it into
another logmaster instance. Rules match where service names are the same. A
source-specific rule applies to the source with the same name, or to all sources if
no matching source exists.

To save the issues themselves, open **Not a code bug** or **Do not fix** under
**Issues** and choose **Export**. The JSON file has every issue in the list, on all
pages, with the filter you have set. `verdict` is the current verdict, and
`triage_reason` is what triage said. If the agent that was to fix the issue found nothing
to fix, that is in `finding`, and the verdict can differ from what triage concluded. The
do-not-fix rule that covers the issue is included with its reason.

Log samples are left out, but the message of an issue is text from the logs and can be a
whole log line. Reasons, findings, and rules are exported as written. Check the file for
sensitive details before sharing it. It is for reading elsewhere and cannot be imported.

## When an issue is fixed

When a fix is merged, the issue moves to **Merged, watching**. It moves to **Fixed**
when it has not been seen for the **Rollout cooldown** (24 hours by default), counted
from the merge or from the last occurrence, whichever is later. The logs must
also have been read past that time. If part of them was skipped, as when you jump to
now or a file is rotated between two reads, the wait is extended by the time that was
not read. An issue seen later than the cooldown
after the merge returns to **Needs review** as a regression.

To skip the watching, set **When a fix is merged** to **Mark as fixed right away**
under **Settings**. Regressions work the same way.

If you close the nerdr tab before the pull request is merged, the issue returns to
**Needs review** as closed without a fix. Logmaster keeps checking the pull request
every 10 minutes, for up to 30 days after the task was created, and the issue moves on
if it is merged. This requires the `gh` CLI, signed in as the user logmaster runs as.
For task folders, it also requires **Look up pull requests on GitHub**. If a task covers
multiple repos and it is not known what happened in one of them, the pull requests are
not followed and the issue stays in **Needs review**.

## When there is nothing to fix

The agent in nerdr may find that an issue does not need a code change. The task asks
it to report this, with the cause, in its nerdr status line:

- `Not a bug: …` moves the issue to **Not a code bug**.
- `Manual action: …` moves it to **Needs manual action**.

The cause is shown in the list and on the issue's page, and is included in the task if
you approve the issue again. This applies only while there is no open or merged pull
request. The nerdr tab stays open, but logmaster no longer follows it: if you disagree
with the finding, approve the issue again.

If the tab is closed without such a report, the issue returns to **Needs review**, and
its page shows the last status line from the tab.

Passwords, keys, and email addresses are removed from the status line as they are from
log lines, but the filter does not catch everything.

## Choosing repos

One source can cover multiple repos. Logmaster determines the repos for an issue by
checking these in order:

1. A label on the log stream
2. The source's service-to-repo mapping
3. The source's default repos
4. A repo in nerdr with the same name as the service
5. The triage agent's choice among nerdr's repos, if the log indicates which one

The last two work only when nerdr receives tasks. When there are multiple repos,
nerdr opens one tab with all of them. You can change the repos when you approve an
issue.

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

- issues that return after a fix
- issues the agent is unsure about
- issues that resemble something you chose not to fix
- issues that you, or the agent working on a fix, moved to **Needs manual action**,
  until they are triaged again
- issues you combined or separated, until they are triaged again
- issues that resemble one you handled manually
- issues whose repo was chosen only by the triage agent, or that have such an issue
  combined into them, unless you allow it
- issues with one combined into them that is now fixed in another repo

An issue's page explains what is preventing auto mode from sending it.

## Where fixes go

Under **Settings**, you choose what receives approved issues: nerdr, a folder of
[task files](task-files.md) for another client, or nothing.

## Notifications

Logmaster can send notifications to a webhook (Slack, Discord, ntfy, or your own)
when:

- an issue needs review
- an issue needs manual action
- an issue you handled manually returns
- an issue returns after a fix
- a fix fails or is closed without merging
- a fix is merged
- a source cannot be read, or can be read again

You choose which events to send. A notification contains the event type, the issue
number, the source name, and a link, with nothing from the logs.

## Log search

Under **Logs**, you can filter by time, text, and level, or write LogQL directly for
Loki. Buttons let you select a recent time range in minutes or hours, and JSON lines
can be formatted for readability.

## Date and time format

Under **Settings**, you choose how dates are written and whether times use a 24-hour
or a 12-hour (AM/PM) clock. The default is `2026-01-31 14:30`. This applies to the web
client only: log lines, tasks, and exports are not changed. The **From** and **To**
fields under **Logs** follow your browser's language.

## Deleting old issues

Logmaster can delete issues a set number of days after they were last seen. This
applies to issues that are not code bugs, match a rule, or were dismissed. Deletion
is off until you set the number of days. Fixed issues are kept so that any issue
that returns is recognized as a regression. Issues you handled manually are kept with
their descriptions.

## Moving the setup

Under **Settings**, you can export sources and settings as a JSON file and import it
into another logmaster instance. Tokens are named by their environment variable only.
The webhook URL, the public URL, the task receiver, the scheduled analysis, and auto
mode are not exported.
Free text such as queries and task templates is exported as written, so check it for
secrets. Before anything is saved, logmaster shows what will change and asks you to
confirm.

**Export everything** puts the settings, the sources, the do-not-fix rules, and the
issues under **Not a code bug** and **Do not fix** in one file. Import it in the same
place: settings, sources, and rules are imported together or not at all, after you have
confirmed them. The issues are for reading and are not imported. They contain text from
the logs, so check the file before sharing it. For a full copy of one instance, use
`logmaster backup`.

Under **Sources**, you can export the sources alone. Importing that file leaves the
settings as they are.

An import cannot silently start anything new:

- A source that is new, or would read from a different location, is imported
  disabled.
- An import never enables a disabled source.
- A source loses auto mode if the import changes what it reads or sends. This also
  applies when the task template or triage instructions under **Settings** change.

You cannot search the logs of a disabled Loki source.
