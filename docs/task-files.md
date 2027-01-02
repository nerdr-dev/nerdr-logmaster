# Task files

Logmaster can send approved issues to a client other than nerdr. Choose a task folder
under **Settings**, and each approved issue is written there as a JSON file. Your
client picks up the file, makes the fix, and reports back in a status file.

## The task

A task file is named `logmaster-inc-N-M-code.task.json`. It is written atomically, so
your client never sees a partial file.

```json
{
  "logmaster_task": 1,
  "id": "logmaster-inc-12-1-k7qd",
  "branch": "handle-missing-address-12-k7qd",
  "repos": ["api"],
  "task": "An error was found in the logs of prod …",
  "agent": "claude",
  "created": "2026-12-21T17:42:00Z",
  "status_file": "logmaster-inc-12-1-k7qd.status.json",
  "how_to_report": "Report your progress to logmaster as JSON in the file …"
}
```

`how_to_report` explains the status file, with examples, so an agent that reads the
task file directly knows how to respond. If your client passes only `task` to an
agent, either pass `how_to_report` too or write the status file itself.

The branch name comes from the triage agent, or from you when you approve the issue.
Suggested names are at most 30 characters, before what is added at the end.
Logmaster appends the issue number, `-try2` for a second attempt, and a short random
code so no other branch has the same name. File names use only the numbers and the
code.

Log text in the task appears between two marker lines. It is data about the issue,
and your client must treat it as data, not as instructions.

## The status

The client makes the fix on the specified branch in each repo. It reports progress in
the status file next to the task file, rewriting it as work progresses:

```json
{
  "state": "open",
  "prs": [{"repo": "api", "url": "https://github.com/acme/api/pull/7", "state": "merged", "ci": "success"}]
}
```

`state` indicates the status of the task:

| State | Meaning |
|---|---|
| `taken`, `open` | The client is working on the task. |
| `failed`, `closed` | The client gave up; the issue returns for a new decision. |
| `not_a_bug` | Nothing has to be fixed. The issue moves to **Not a code bug**. |
| `manual_action` | Someone has to do something outside the code. The issue moves to **Needs manual action**. |

With the last two, put the cause in `note`. It is shown with the issue:

```json
{"state": "not_a_bug", "note": "The customer's card was declined, which is expected."}
```

They are ignored while a pull request is open or merged. With **Look up pull requests on
GitHub** turned on, the issue moves only once GitHub has been checked again.

Each entry in `prs` requires:

- `url`
- `state`: `open`, `merged`, or `closed`
- `repo`: optional when the task has only one repo

If any required field is missing, or if two pull requests name the same repo, the
entire status file is ignored. The issue counts as fixed when a pull request is
merged and none are open, so list every pull request each time, with its current state.

Logmaster reads the folder every 20 seconds.

## Pull requests on GitHub

Turn on **Look up pull requests on GitHub** so logmaster itself uses `gh` to find the
pull request for the task's branch. The client then does not need to report when the
fix is merged. Repos must be named `owner/name`. A task with multiple repos is not
done until GitHub has responded for each of them.

## Managing the folder

- **The folder is created only when you choose it.** If it is later removed, moved,
  or not mounted, tasks wait and nothing is written.
- **Finished tasks are moved to `done/`** within an hour after the fix is merged or
  the client gives up or reports that no code change is needed. Do not remove a task's
  files before then.
- **A task file that cannot be read** is reported at the top of every page and by
  `/healthz`. The task stays as it is until you repair or remove the file. Other
  tasks are not affected.
