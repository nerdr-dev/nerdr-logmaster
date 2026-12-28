# Upgrading

Logmaster updates the database on startup. Before changing the database for a new
version, it writes a full copy (`logmaster.db.before-vN-DATE`) next to the original
and logs a message.

**To roll back,** stop logmaster, replace the database with the copy, and run the
earlier version. An earlier version cannot open a database from a later version.
Logmaster does not delete these copies, so remove them when you no longer need them.

## What to check

**Flags you may need**

- **File sources and tokens:** Existing sources keep working. A new source, or an
  existing source you point elsewhere, needs `-allow-file-dir` for a file outside
  `/var/log` and `-allow-token-env` for a token variable whose name does not start
  with `LOGMASTER_`.
- **Hostname:** If you access the web client using a hostname other than `localhost`
  or the machine's own hostname, pass it with `-allow-host` or set it as the public
  URL under **Settings**. IP addresses always work.
- **`codex` and `opencode`:** These agents only run triage when enabled with
  `-allow-triage-agent`. Until you add the flag, new issues wait for triage.

**The nerdr folder**

Start logmaster the first time with the same folder you used before. Tasks already in
nerdr are assumed to belong to that folder. An issue that was approved but not yet
sent must be approved again.

**What behaves differently**

- **Errors are now called issues** in the web client and in notifications, and the
  verdict **Not an error** is called **Expected behavior**. Links, exported files, and
  the database keep their old names and still work.
- **Known issues may show up as new.** JSON lines with both a message and an `error`
  or `err` field are grouped differently. A do-not-fix rule made for the old grouping
  no longer applies automatically: the agent flags the match, and you confirm.
- **Auto mode is off for new sources** until you enable it on the source's page.
- **Auto mode no longer sends warnings.** Set **Minimum level** to Warning under
  **Settings** to include them again.
- **Issues that need manual action have their own list.** New operational issues that
  someone has to act on go to **Needs manual action**. Issues the agent is unsure
  about go to **Needs review**; in version 0.2.0 they went to **Needs manual
  action**. Issues triaged before the upgrade stay where they are; use
  **Move to Needs manual action** or **Retriage** on those you want there. If you
  receive notifications for issues that need review, you also receive them for these.
- **A merged fix is watched before the issue counts as fixed.** Set **When a fix is
  merged** to **Mark as fixed right away** under **Settings** to keep the old behavior.
  Issues already marked as fixed stay fixed.
- **Daily counts start with the upgrade.** The **Analysis** page can look 90 days back,
  but only the last 14 days are known from before.
- **The agent in nerdr can report that no code change is needed.** The issue then moves
  to **Not a code bug** or **Needs manual action** with the cause. The instructions for
  this are added to every task, also when you have your own task template.
- **Triage processes the most severe issues first,** then the most frequent.

## From loggmaster

The program used to be called loggmaster, with two Gs.

- **Service:** The service file now reads `~/.config/logmaster/env`. Move your env
  file there from `~/.config/loggmaster/`, and change the `LOGGMASTER_` prefix on its
  variables to `LOGMASTER_`.
- **Variables:** A `LOGGMASTER_` variable is still read when the corresponding
  `LOGMASTER_` variable is not set. The service file sets some of the new variables
  itself, and those take precedence. An old `LOGGMASTER_NERDR_FOLDER`, for example,
  is ignored in favor of the folder set in the service file.
- **Database:** `~/.local/share/loggmaster/loggmaster.db` is still used as long as
  there is no database at the new path.
