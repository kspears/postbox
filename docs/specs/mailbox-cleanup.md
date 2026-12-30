# Mailbox cleanup

Status: In progress. Approved by Kevin 2026-12-29. The replay (milestone 1) is done and triage
(milestone 2) went live on 2026-12-30
Date: 2026-12-30
Summary: The mail server keeps an Inbox tidy in one of two ways: triage, which does each day what
the scheduled `postbox-mcp` runs do now, following the owner's saved instructions; or cleanup, which
files old newsletters and notifications in a folder and never uses Trash.

## Problem and goals

Some mailbox owners never clean up. Thousands of messages collect in the Inbox, and an owner who
uses only a desktop or phone mail app, mostly to look something up, has to search through them. Kevin
keeps his own mailboxes tidy with Claude through `postbox-mcp` (`mail-mcp.md`), but that needs a
Claude account, a connector, a scheduled task and written instructions per person, and moves at
most 200 messages a day.

There are two features here, for two kinds of owner. A mailbox has at most one of them on.

- **Triage** replaces the scheduled `postbox-mcp` runs with one the server makes itself. It is built
  first, for Kevin's own mailboxes, and is right when it does what those runs do. See "Triage".
- **Cleanup** is for an owner who has no instructions and wants none. Everything in this spec
  outside "Triage" is about cleanup.

Setting either up must be simple enough to do for a relative over the phone:

| Owner | What they do | What an admin does |
|---|---|---|
| Wants a say | In Postbox Settings: edits starter instructions in plain English and turns triage on | Nothing |
| Wants a say but never opens Postbox | Says what they want | Types it on their mailbox page in the admin UI and turns triage on |
| Wants no setup | Nothing, and never opens Postbox | Turns automatic cleanup on in the admin UI |

Neither needs a Claude account, a connector or an app password made by hand.

Goals of cleanup:

1. **Ask me first.** An owner sees old bulk mail grouped by sender and moves it a sender at a time.
2. **Automatic.** Once switched on, old bulk mail leaves the Inbox every night with nothing for
   the owner to do, whichever mail app they use.
3. An admin can switch automatic cleanup on for a mailbox whose owner never opens Postbox.
4. Automatic cleanup never deletes. What it moves stays searchable in a "Auto-archive" folder.
5. Any run can be undone, and moving a message back to the Inbox is a lasting correction.
6. Claude can sort the senders that rules cannot, as an option for each mailbox.

Success: an admin switches automatic cleanup on for such a mailbox in the admin UI after seeing how
many messages would move. The next morning the Inbox holds recent mail, mail from people and
anything else protected; a search in Apple Mail still finds a year-old newsletter.

This spec covers `kspears/postbox` (the engine, the page, Settings), `kspears/mailstack` (the
switch, the account API) and `kspears/iac` (configuration).

## Non-goals

Out of scope for good, for cleanup:

- Deleting mail, or moving it to Trash. Postbox's ordinary Delete does that, and triage.
- Filtering at delivery. New mail always reaches the Inbox first.
- Showing an admin any sender, subject or content from someone's mailbox. Admins see counts.
- Sending message bodies or attachments to Claude. This holds for triage too, unless the replay
  shows that subjects are not enough and Kevin agrees to more.

Deferred:

- Expiring mail out of "Auto-archive". It counts toward the 10 GiB mailbox limit, whose 90% alarm
  already exists.
- Cleaning folders other than the Inbox.
- A choice of folder name, age or time of day per mailbox.
- Automatic unsubscribing.
- Archive and Delete buttons on the Clean up page. One destination keeps undo and crash recovery
  simple.

## Triage

### What it does

Once a day, and whenever the owner asks, the server goes through the new mail in the Inbox and
leaves, trashes, junks, files or unsubscribes from each message, as the scheduled runs do.

1. It reads the saved instructions in force, as `get_instructions` gives them. They stay the owner's
   own words, saved in Postbox or the admin UI, or by Claude and then accepted there (below), and no rule
   of any owner's is in the code.
2. The server's own rules come first and nothing overrides them. A message that is flagged or
   answered stays, and so does one the owner moved back. This is per message: an unflagged reply in a
   flagged conversation is judged like any other.
3. Claude judges every other message it has not judged, and once more those it judged unread that have
   been read since, because an instruction can turn on whether mail was read. A run takes the oldest
   200. The first reaches back to a day before triage was switched on, never into older mail.
4. The server checks each answer. A folder that was not offered, an action that does not exist, a
   message answered twice or not at all: the message stays.
5. Moves and unsubscribes go through the same code as `postbox-mcp`'s tools, so the daily limits, the
   activity log, undo, the kept mark and the Inbox summary are the ones that exist today. The
   summary's note lists the new mail that was left.

Because `postbox-mcp` keeps its locks and connection pool in memory and must be the only instance,
triage runs inside that process. Its password comes from mailctl, as cleanup's does.

What was left is marked with a keyword, `$TriageLeft` or, when it was unread, `$TriageLeftUnread`. A
message with no usable answer, or past the day's limits, gets neither, and the next run tries it
again; one Claude answers unusably for on its own is marked as left once it is 3 days old. A batch
with an unusable answer is asked about again in halves, so one message cannot hold up the rest. Mail already left is not judged again when the instructions change.

Unsubscribing is on from the start: the message must offer one-click unsubscribe and pass
`postbox-mcp`'s checks. A sender unsubscribed from in the last 30 days is not asked again, since mail
can go on for some days after.

A run that fails before it did anything, because the mail server or Claude could not be reached, is
tried again 6 times over about 3 hours, then reported. "Run now" does not wait for the next try. A
run stops between batches of 10 when the server shuts down or triage is switched off, which it looks
for after judging and every 15 seconds.

### The switch and the account API

An admin switches triage on for a mailbox on its page in the admin UI, or with `mailctl triage`. The
page lists the last 14 runs with their time, counts and any problem, and has "Run now". Runs start
daily at `POSTBOX_TRIAGE_TIME`, one mailbox after another.

mailctl keeps the switch in its table `triage` and each mailbox's last 14 reports in `triage_runs`,
which stay when triage is switched off. It refuses a report dated over 30 days ago or 5 minutes ahead.
The calls, on the account API's listener:

| Path | Input | Success |
|---|---|---|
| `/v1/triage/list` | none | Each mailbox that is on: `address`, `since`, `requested` ("Run now"), `last_run` |
| `/v1/triage/password` | `address` | `secret`; `409 not_enabled` when off, `429 too_many_issued` past 4 in a UTC day |
| `/v1/triage/report` | `address`, `time`, `moved`, `kept`, `problem` | `{}` |

- They carry a key of their own, not the one Postbox has, and no mailbox password. **The security
  cost** is the one described under cleanup's "Access to a mailbox with nobody signed in", with
  `postbox-mcp`'s container in place of Postbox's: whoever takes it over can read, move and delete mail
  in every mailbox whose triage is on, and cannot send.
- The app password is named "Daily triage", can delete and cannot send. `postbox-mcp` holds it in memory
  only. Revoking it in any way switches triage off, and switching triage off revokes it.
- `problem` is empty or one of `no_instructions`, `sign_in_refused`, `password_limit`, `mail_unavailable`,
  `claude_unavailable`, `daily_limit`, `mailbox_full` and `internal`, so a report can carry nothing from
  a message.
- Without `POSTBOX_ACCOUNT_API_URL`, `postbox-mcp` makes no daily runs.

### Setting it up, in Postbox or the admin UI

Status: asked for by Kevin 2026-12-30. Built, not released.

Postbox's Settings gains a section headed "Daily triage", shown when mailctl answers
`/v1/triage/status`. A Postbox with no account API, an older mailctl or no triage key shows nothing.
The admin UI's mailbox page gains the same instructions box in its "Daily triage" section, for people
who never open Postbox. Both edit the same text.

1. **Instructions.** A text box holds the instructions in force. With none saved it holds the starter
   text below, ready to edit, and nothing is in force until someone presses "Save". Saved text is in
   force at once. Under the box: "Last changed by you on <date>", or by an admin's name.
2. **What leaves the server.** Beside the switch, always visible: "Claude, by Anthropic, sorts your
   new mail by these instructions once a day. It is sent each message's sender and subject, your
   instructions, your folder names and what was done with that sender's recent mail, never a message's
   text. Whoever runs your mail server can read and
   change the instructions."
3. **The switch.** "Turn on" and "Turn off". In Postbox, turning on needs the password entered in the
   last 10 minutes, as making an app password does, because it gives the server standing access to
   the mailbox. Off does not. The section shows the last run's time, counts and any problem.
4. **Text Claude suggests.** Text Claude saves through its connector waits. The section shows it beside
   the text in force, with the lines that differ, moved ones included, marked, and "Accept" and "Discard". In the admin UI the
   suggestion stands in a box of its own, with "Use these instead" and "Discard suggestion".
5. **A message in the Inbox** when the instructions change without the owner, filed by `postbox-mcp`,
   unread, with a link to this section (`<POSTBOX_PUBLIC_URL>/#triage`):
   - "New cleanup rules are waiting for you", when Claude suggests a text. The link only opens the
     section, behind the usual sign-in; nothing is accepted without pressing "Accept" there.
   - "Your cleanup rules were changed", at the end of the next daily run that reaches the mailbox after
     an admin saved a text, with the admin's address. The text is in force already. While triage is off
     there is no run, so none comes until it is on.

   Neither quotes the instructions, since a message Claude read may have prompted them. A new notice
   sends the one of its kind before it to Trash. No run and no tool acts on a notice.

The starter text names no folder, since triage files only into folders that exist:

> - Keep mail from people, and anything that needs a reply or an action from me.
> - Keep bills, receipts, appointments, travel and security alerts.
> - Move ads and marketing to Trash, and unsubscribe from them.
> - Move shipping updates and social media notifications to Trash.
> - Move political and campaign mail I did not sign up for to Junk. Never unsubscribe from it.

A note under the box says how to file mail: "To file mail in a folder, make the folder first, then
write, for example: File receipts into Receipts."

#### Where the instructions live

In mailctl's store, one text per mailbox, with who changed it and when, and at most one suggestion
waiting. Until now they were messages in the mailbox, in force once flagged. The admin UI has no way
into a mailbox and must not get one, so text it can edit has to live outside. The cost: the text
is in the store and its backups, which mail encryption does not cover, and an admin can read it.

- **Rules for the text**, checked by mailctl whoever saves: at most 5,000 characters, invisible
  characters dropped. Text from Claude may hold no web address, which `postbox-mcp` checks; people may
  type one.
- **Two people at once.** A save names the version it was based on and is refused when the text or
  the waiting suggestion has changed since, so nobody's change is lost unseen.
- **`postbox-mcp`.** Where it has the triage key, `get_instructions` and the daily run read the store,
  and `update_instructions` leaves a suggestion there. Claude is told that one waits, never its text,
  as now. Without the key it keeps instructions in the mailbox, as `mail-mcp.md` describes.
- **Moving over.** The first time `postbox-mcp` looks at a mailbox whose store entry is empty, it
  copies the flagged text there as in force, and newer unflagged text as the suggestion. For a mailbox
  whose triage is on this happens within a minute of the start, not at the next run. The messages stay
  in the mailbox, and flagging them no longer does anything. With triage off, the copy waits for the
  first `get_instructions`. The text shows as copied, not as the owner's, since who wrote it is not known.
- **An older mailctl** answers `404 not_found` to the read below (a current one says `409 not_enabled` of a mailbox that is not
  active), and `postbox-mcp` keeps to the mailbox and the flag.
- **The change log** records who changed or suggested a text, not the text.

**The owner's calls** carry Postbox's key and the mailbox's own password, checked and throttled as
today's are:

| Path | Input | Success |
|---|---|---|
| `/v1/triage/status` | `address`, `password` | `on`; `last_run` (`time`, `moved`, `kept`, `problem`) when there is one; `instructions` (`version`, and when saved `text`, `changed`, `changed_by`); `suggestion` (`text`, `time`) when one waits. Every triage call of the owner's is `404 not_found` with no triage key |
| `/v1/triage/set` | `address`, `password`, `on` | `{}`; `409 limit_reached` with 10 app passwords in use |
| `/v1/triage/instructions` | `address`, `password`, `text`, `version` | `{}`, and any suggestion is gone; `409 changed`; `400 text_too_long` |
| `/v1/triage/discard` | `address`, `password`, `version` | `{}`; `409 changed` |

**`postbox-mcp`'s calls** carry the triage key and work for any active mailbox:

| Path | Input | Success |
|---|---|---|
| `/v1/triage/instructions/read` | `address` | `known` (false until something was saved or copied), `text`, `changed`, `changed_by`, `suggested`, the waiting suggestion's time |
| `/v1/triage/instructions/suggest` | `address`, `text` | `{}` |
| `/v1/triage/instructions/copy` | `address`, `text`, `changed`, `suggestion`, `suggested` | `{}`; does nothing when `known` |

The owner's calls give Postbox's container no new power: with a mailbox's password it can already make
an app password. The triage key can now read every mailbox's instructions and suggest new ones, and set
them only for a mailbox that never had any. It cannot replace text a person saved.

### Why Claude judges every message here

Cleanup sorts mostly by rule. Triage cannot: the instructions are free text, and they turn on what a
message is, not only on who sent it. One sends a charity's appeals to Trash and keeps its news.
Another keeps security alerts while they are unread. A rule learned from a sender's past would
break both. The server's part is therefore the safety rules and limits.

### What Claude sees

The instructions, the names of the folders mail can be filed in, and for each message: sender,
subject (redacted as `postbox-mcp` redacts it), when it arrived, whether it is unread, whether it has
attachments, whether it offers one-click unsubscribe, whether the owner has ever written to its sender,
and what was done with the sender's last 5 messages in the past 30 days, from the activity log: subject,
choice and reason, or that the owner moved it back. No message text.

The history was added after the first replay, which had none and made the same choice for 73% of 240
messages: most of the rest was mail it kept that the runs had always trashed. In a replay the history
of a message ends when it arrived, so the choice it is compared with is never shown.

The scheduled runs can read the text, so this is where the two may differ: an appeal whose subject
does not say so, or phishing that only its links give away. The replay measures how often.

At most 25 messages go in a request. The model is `claude-sonnet-5-6`, with structured output. The
replay below used 116,000 input and 19,000 output tokens for 14 days of two mailboxes, about $0.42 at
list prices, so about $0.90 a month for both. `claude-haiku-5-5` would be about $0.05.

### Differences from the scheduled runs, on purpose

- It never creates a folder and never changes the instructions. The owner does both through Claude.
- An instruction to clear old mail out of a folder is not Claude's to carry out, since triage shows
  it the Inbox only. The server reads two forms of line itself: `Move mail older than 30 days from
  <folder> to Trash` and `In the <folder> folder, move messages older than 30 days to Trash`. It moves
  the oldest 50 a run and skips flagged and answered mail and what the owner put back. The line
  must be an item of a list, not indented, with nothing below that belongs to it, in a list that
  stands first or right under a `#` heading. One that says anything more, or stands anywhere else, is not carried out,
  and the summary says so, because it may be a condition the server cannot read. Two sentences may follow: "Never move
  flagged messages there", which the server keeps to anyway, and "This is the one exception to working
  in the Inbox only". The server does not see a condition given elsewhere in the instructions, such as
  in a separate item or a heading above.
- Messages the owner moved back in the last 30 days are shown to Claude as examples with that sender's
  new mail, before what was done with the sender's other mail. The instructions change only when the owner changes them.

### The replay

`postbox-triage replay <mailbox>` is the test of whether triage can take over. It judges the mail
the scheduled runs have already dealt with and compares: what the activity log says was moved, and
is still where it was put, and what the runs left in the Inbox. It reports the share of messages
with the same choice, then each difference with both reasons, worst first: mail it would trash or
junk that the runs kept or filed.

- It only reads. An app password with neither permission is enough, so the mail server itself
  refuses it any move.
- It sends Anthropic what "What Claude sees" lists, and nothing else.
- Flags are as they are now. A message unread at the time and read since is judged as read.
- Runs before the instructions last changed followed other ones, so the report also gives the share
  for mail that arrived since.
- Mail the owner deleted or moved by hand is not in it, nor are moves out of other folders.

Results on 2026-12-30, 14 days of mail in Kevin's two mailboxes, one run each:

| Version | Model | Same choice | Would trash or junk what was kept or filed |
|---|---|---|---|
| No sender history | `claude-haiku-5-5` | 176 of 240 (73%) | 2 |
| With sender history | `claude-haiku-5-5` | 214 of 240 (89%) | 4 |
| With sender history | `claude-sonnet-5-6` | 225 of 240 (94%) | 2 |

The rules Claude is told were changed after reading the first run's differences on this same mail, so
the last two may be flattering. Kevin took 94% as enough on 2026-12-30: every move can be undone, so
triage goes live on it and is tuned on live mail. Kevin switches the scheduled runs off when it does.

## Users and flows

### The Clean up page (ask me first)

1. "Clean up" in Postbox's folder pane opens the page. Postbox reads the Inbox and shows
   "Checking your Inbox…" until it is done.
2. The page lists senders with movable mail, most messages first. A row shows the sender's name
   and address, how many messages, how many were read, the newest date, and up to three
   subjects. A row opens to list its messages.
3. Each row has "Move to Auto-archive", and a menu with "Always clean up this sender" and "Never clean
   up this sender". Rows can be ticked and acted on together.
4. After an action the row goes and a notice says how many messages moved, with "Undo".
5. "Recent cleanups" at the foot of the page lists runs from the last 30 days, each with its
   time, its count and "Undo".

This page needs no account API and works on any supported mail server.

### Automatic cleanup, from Postbox

Settings gains a section headed "Automatic cleanup", shown only when the account API is
configured. It offers "Off", "Only senders I choose" (those marked "Always clean up") and "All old
newsletters and notifications". Choosing either of the last two shows the count and the senders
that the first run would move, and "Turn on". It needs the password confirmed in the last 10
minutes, as app passwords do. Clearing a "never" is done here too, from a list of the owner's
choices.

### Automatic cleanup, from the admin UI

For an owner who does not use Postbox.

1. The mailbox page (`/mailboxes/edit`) gains a section headed "Automatic cleanup" with its state
   and a "Check mailbox" button. An admin cannot choose "Only senders I choose", which needs the
   owner's choices.
2. "Check mailbox" asks Postbox for a trial run that moves nothing, with Claude's sorting if its box
   is ticked. It leaves the mode as it is, and lapses after an hour without a result. The section
   shows "Checking…" until the admin reloads and the result is in: "3,120 of 4,012 Inbox messages
   would move to Auto-archive."
3. "Turn on" starts it. The first run starts within 5 minutes and later runs are nightly.
4. While on, the section lists the last 14 runs with their time, count and any problem, with "Turn
   off". Turning off moves nothing back.
5. "Undo last run" puts back what the newest run moved, for an owner who calls and asks. Postbox does
   it at its next minute's look at the account API.

Every admin can do this for every mailbox, as with password resets today. The change log records
who did it.

### What the owner sees in another mail app

- A folder named "Auto-archive" beside their other folders.
- One message in the Inbox after the first run, From name "Mail cleanup", subject "Your Inbox was
  tidied". It says how many messages moved and where, that nothing was deleted, that moving a
  message back to the Inbox keeps that sender there, and who to ask to turn it off (an admin). No
  later run sends a message.

### Correcting it

Moving a message from "Auto-archive" back to the Inbox marks its sender "never clean up" at the next
run. This works in mail apps that move or copy on the server. An app that downloads the message and
uploads it again drops the keyword, and the message can be moved again; "Never clean up this sender"
is the way out. Undoing a run puts its messages back and protects those messages, not
their senders.

## Rules

### What can move

A message can move only if every one of these holds:

- It is in the Inbox, arrived (IMAP internal date) more than 14 days ago, and is not `\Deleted`: a
  mail app that copies and expunges may have moved it already.
- No message of its conversation in the Inbox is flagged, has an attachment, or arrived in the
  last 14 days.
- The owner has not replied in the conversation (`\Answered`, or a message in Sent that names it).
- The owner has never written to its sender's address, judged from the To, Cc and Bcc of all sent
  mail. Postbox's collected addresses are not enough: they miss mail sent from other apps since
  the first sign-in.
- Its sender is not at the mailbox's own domain.
- It carries none of `$CleanupKept`, `$CleanupMoved`, `$MailMCPKept` and `$MailMCPMoved`. In the
  Inbox, either tool's "Moved" keyword means the owner moved it back.
- Its sender is not marked "never clean up".
- It has a kind (below) that the mode in use moves.

"Sent mail" is every folder that has the Sent role or one of the names Postbox knows for it, such as
"Sent Messages", since a mail app may have used another folder. If one cannot be opened or a message
in it cannot be read, or there is no such folder at all, nothing moves and the run is recorded as
failed. The existing `SentRecipients` and `AnsweredIn` treat a missing folder as empty, so the engine
needs strict versions.

Flags and keywords are read again just before each batch, and a conversation flagged or answered
since the run began is left alone.

A header that cannot be read or parsed makes a message unmovable.

| Kind | How it is told | Ask me first | Only senders I choose | All old mail |
|---|---|---|---|---|
| Chosen | The sender is marked "always clean up" | Listed | Moves | Moves |
| Discussion | `List-Post` present with a value other than `NO`, or `Precedence: list` | Listed | Stays | Stays |
| Bulk | Not discussion, and `List-Unsubscribe` or `List-Id` present, or `Precedence: bulk` | Listed | Stays | Moves; with Claude on, only if Claude says clean (sender or message) |
| Notification | Claude says clean (sender or message), and the sender has 3 or more messages in the Inbox | Listed | Stays | Moves |
| Anything else | | Not listed | Stays | Stays |

The first kind that fits applies. Discussion lists carry mail from people: school, team and family
groups. Services such as GitHub mark their notifications the same way, so those move only once the
owner chooses the sender.

Bulk mail includes receipts, bookings and tickets. Attachments and the 14-day wait protect some of
it; the rest moves and is found by search. Without Claude, notifications that carry no bulk header,
as some order and delivery mail does, stay in the Inbox.

A sender is the address in `From:`, lower-cased. A message with no single From address is not
movable. The `From:` header can be forged; the worst a forgery does is file mail in a searchable
folder.

### How a run works

- One run at a time per mailbox, and at most two across the server. At most 5,000 messages move in
  a run; the rest wait for the next night.
- Three keywords mark messages: `$CleanupMoving` while a batch is in progress, `$CleanupMoved` once
  it is in "Auto-archive", and `$CleanupKept` when it must not move again. No message keeps two.
- Messages move in batches of at most 50. For each batch Postbox records the UIDs, sets
  `$CleanupMoving`, moves them, records the UIDs they got, then swaps the keyword for `$CleanupMoved`.
- After a crash the next run settles `$CleanupMoving` first, and nothing else. In the Inbox, the
  keyword is removed: the message never moved. In "Auto-archive" it becomes `$CleanupMoved`, and its new
  UID joins the unfinished batch. When the batch's record is lost, it is only relabelled.
- A message in the Inbox with `$CleanupMoved` was moved back by the owner: the keyword becomes
  `$CleanupKept`, and its sender is marked "never clean up", once. An owner who later clears that mark
  is not overruled.
- Undo swaps `$CleanupMoved` for `$CleanupKept` in "Auto-archive" first, then moves the messages to the
  Inbox by recorded UIDVALIDITY and UID, in recorded batches. A crash between the two leaves a kept
  message in "Auto-archive", and undo can be run again. A message no longer there is skipped and
  counted.
- "Auto-archive" is a top-level folder, created and subscribed when first needed. An existing folder
  of that name is used, and mail in it without the keyword is never touched.
  If the owner deletes or renames it, the next run makes a new one and undo of older runs reports
  the messages as not found.
- `postbox-mcp` treats `$CleanupKept`, and `$CleanupMoved` in the Inbox, as kept, so neither tool
  moves what the owner put back after the other. It skips messages with `$CleanupMoving`.

### Beside triage and the `postbox-mcp` runs

They do different jobs. Triage, like a `postbox-mcp` run, deals with new mail the same day by the
owner's instructions and uses Trash. Cleanup clears what is left after 14 days into a folder that is
still searched, so a wrong move costs little and rules by sender can do most of it.

A mailbox with triage or scheduled `postbox-mcp` runs leaves automatic cleanup off. Both on
the same mailbox do no harm: whichever moves a message first takes it out of the Inbox, and each
honours what the owner moved back from the other.

## Data and interfaces

### Access to a mailbox with nobody signed in

The Clean up page uses the signed-in session. A nightly run has none, so mailctl gives Postbox an
app password:

- mailctl owns the switch. When a run is about to start, Postbox asks the account API for a password,
  and mailctl creates an app password without "Can send mail". For a nightly run it has "Can delete
  mail", which moving needs. For a check it has neither.
- Postbox holds the nightly password in memory only and uses it until it restarts or the mail server
  refuses it. mailctl issues at most 4 a day per mailbox and keeps that count in its store, so a
  crash loop cannot run on. Past that, runs wait until the next day.
- mailctl records the id of the app password it issued, and a new one replaces only that one. The
  name is "Automatic cleanup", or "Automatic cleanup 2" and so on when the owner uses the name.
- A check's password is revoked in the change that takes its report, or when the check lapses.
- It takes one of the mailbox's 10 app passwords. A mailbox with cleanup on or a check waiting counts
  as holding that slot from the moment it is switched on, whether or not a password exists yet.
- It appears in the owner's and the admin's lists. Every way of revoking it switches cleanup off in
  the same change: by name, by id, "Revoke all", and a password change that revokes app passwords.
  Switching cleanup off revokes it.
- A mailbox that is not `active` gets no password and no runs.

**The security cost.** Today the account API answers only calls that carry the mailbox's own
password. The new calls carry the shared key alone, so someone who takes over the Postbox
container could read, move and delete mail in every mailbox with cleanup on, not only those signed
in. IMAP is open to the internet, so a password taken that way works from anywhere until it is
revoked. It cannot send. It is limited to mailboxes that are checking or on, and every password
issued is in the change log. The way back is to rotate the shared key, switch cleanup off for each
mailbox, and close open connections with `doveadm kick`; the README gains these steps.

### The account API (mailstack)

New paths, with the existing key, listener, JSON and error rules. All but the last carry the key and
no account password. The API refuses every call without a password today, before it looks at the path,
so these need a branch of their own.

| Path | Input | Success |
|---|---|---|
| `/v1/cleanup/list` | none | Each mailbox that is on or has a check waiting: `address`, `mode` (`off`, `chosen`, `all`), `claude`, `check` (the check's id, or empty) |
| `/v1/cleanup/password` | `address`, `check` (or empty) | `secret`; `409 not_enabled` when off or the check has lapsed, `429 too_many_issued` |
| `/v1/cleanup/report` | `address`, `check` (or empty), `time`, `inbox`, `count`, `problem` | `{}`; `404 not_found` for a check that has lapsed |
| `/v1/cleanup/set` | `address`, `password`, `mode`, `claude` | `{}`; `409 limit_reached`. For the owner, checked like today's calls |

`problem` is empty or one of `mailbox_full`, `sign_in_refused`, `sent_unreadable`, `mail_unavailable`
and `internal`. Anything else is refused, so no mail content can reach the admin UI through it.

`store.db` gains a table with, per mailbox: mode, whether Claude may be used, when and by whom it
was set, the check waiting, the issued password's id, today's issue count and the last report. It is
a schema change, so going back to an older admin image needs the store from before the upgrade. The
change log gains `cleanup.set` and `cleanup.password`. Every logged change renders a generation
today and reloads postfix, and only the last 10 are kept. Reports are not logged and need a new
write path that touches the store alone.

Postbox asks `/v1/cleanup/list` every minute. When the API is unreachable no run starts.

### What Postbox stores

In `postbox.db`, per account: sender choices ("always", "never", with who decided: owner or moved
back), Claude's answers, whether the first message was sent, and per run its time, mode and batches
(folders, UIDVALIDITY, UIDs, state). No subjects and no message content. Runs are dropped after 30
days, which is when they stop being undoable; sender choices stay. Losing `postbox.db` loses the
choices and undo, not mail: `$CleanupKept` is in the mailbox.

### Claude (optional)

`POSTBOX_ANTHROPIC_API_KEY` turns the option on. Without it no page mentions Claude. With it, the
switch in Settings and in the admin UI has a tick box, off by default: "Let Claude sort
senders. Sends sender names, addresses and a few subject lines to Anthropic, never message text."
A check uses it too, so its count matches the run.

- Asked once per sender: address, name, whether it is bulk, how many messages and how many read,
  and up to 3 subjects through `postbox-mcp`'s redaction. The answer is `clean`, `keep`, `mixed` or `unsure`,
  and is stored. `unsure` is asked again after 30 days.
- The model is `claude-haiku-5-5`, through Anthropic's Go SDK, with structured output. At most 50
  senders a request and 1,000 a run. An error, refusal or answer that does not fit the schema leaves
  those senders unsorted. With Claude on, mail from a sender that is unsorted, `keep` or `unsure`
  stays.
- Subjects are written by strangers and may try to steer the answer. An answer can only choose
  between leaving mail and filing it in "Auto-archive", and cannot override "What can move".
- It is told to answer `keep` for a sender of sign-in or security alerts, and `mixed` for one that
  sends both clutter and mail worth seeing, such as a school or a charity. A `mixed` sender's
  messages are then judged one at a time from their subjects, at most 500 a run, and only those
  answered `clean` move. Each answer is stored with the message's UID.
- It asks nothing about a sender the owner has written to or marked.
- Estimated cost, from list prices on 2026-12-29: about $0.03 for a 4,000-message backlog and
  $0.01 a month after, per mailbox. Token use is logged per run without addresses.

### Configuration

| Variable | Required | Meaning |
|---|---|---|
| `POSTBOX_CLEANUP_TIME` | no | When nightly runs start, `HH:MM` UTC. Default `11:00`. |
| `POSTBOX_ANTHROPIC_API_KEY` | no | Offers sorting by Claude. |

The Anthropic key is a new SSM parameter, handled like `/mailstack/account-api/key`.

## Edge cases and failure modes

- **Full mailbox.** Dovecot refuses moves into "Auto-archive" at the 10 GiB limit. The run stops and
  reports `mailbox_full`.
- **App password limit.** With 10 already in use, switching on is refused: "This mailbox already
  has 10 app passwords. Revoke one first." The same applies to a check.
- **Refused login.** Postbox asks for one new password. If that is refused too, the run is reported
  as `sign_in_refused` and tried again the next night. Repeated refusals never come fast enough to
  slow other sign-ins from Postbox's address.
- **Mail app connected during a run.** It sees ordinary moves. A message it moves first is not
  found, and is skipped.
- **Switched off during a run.** The batch in progress finishes; no other starts.
- **Search after a large first run.** Dovecot does not index a folder on arrival past 999 new
  messages, so the first search of "Auto-archive" indexes the rest. The time that takes is measured in
  milestone 4; if it is over 10 seconds, the run searches the folder once when it ends.
- **Restored `store.db`.** An older store may bring cleanup back on, as it brings back app passwords.

## Constraints

- No new container and no doveadm access. Both would add more power than this needs.
- The engine reads only headers, flags, dates and structure, never bodies.
- Runs use a connection pool of their own, keyed by address and password as `postbox-mcp`'s is, with
  the header-reading limit on. Webmail's pool leaves that limit off, and a second password for an
  account in it would close the signed-in session's connections.
- One pool call lasts at most 30 seconds, so a scan is split across calls. A 10,000-message Inbox and
  its sent mail are scanned within 60 seconds in the CI stack.
- Process logs hold the mailbox address and counts, never a sender or subject.
- Postbox without the account API keeps the Clean up page and nothing else from this spec.

## Milestones

Each is one or more pull requests, released and used before the next starts.

1. **The replay** (postbox). `postbox-triage`, run on Kevin's two mailboxes against his scheduled runs.
   Nothing moves. Done 2026-12-30.
2. **Triage** (mailstack, then postbox, then iac). The switch, the account API, the daily run. On for
   Kevin's two mailboxes, in place of his scheduled runs.
3. **Triage set up in Postbox and the admin UI** (mailstack, then postbox, then iac). "Setting it up, in Postbox or the admin UI". Tried
   by one relative who writes their own instructions.
4. **Automatic cleanup** (postbox, then mailstack, then iac). Cleanup's rules without Claude, runs,
   undo and corrections, the nightly run and the admin UI's section, on milestone 2's switch and API.
   Tried first for a week on a test mailbox filled with copies of several thousand real messages from
   Kevin's Trash, with their dates kept, since Kevin's Inboxes are too tidy to show much. Then on for
   the relatives who want no setup, one at a time, each after "Check mailbox".
5. **Clean up page** (postbox). The page, and automatic cleanup's section in Postbox Settings, on
   milestone 4's engine.
6. **Claude sorting for cleanup** (postbox, iac). Built after a check of what the rules left behind.
7. **Unsubscribe on the page** (postbox). `postbox-mcp`'s one-click code, moved to a shared package.
   Only when the owner presses it. Not offered for discussion mail: on GitHub it unsubscribes from
   one thread, not the sender. A sender's refusal is shown.

## Acceptance criteria

1. In a test mailbox with every kind of protected message, a run moves only the messages listed as
   movable. There is one test for each line of "What can move".
2. After a run every message that was in the Inbox is in the Inbox or "Auto-archive", with the same
   flags, and Trash is unchanged.
3. Killing Postbox at each step of a batch, then running again, loses no message, and marks no
   sender "never clean up" that the owner did not. The same holds for undo, and with `postbox.db` lost
   between.
4. A message dragged back in Apple Mail (macOS and iOS) is still in the Inbox after the next run,
   with newer mail from its sender.
5. Undo returns every message of a run that is still where it went. The next run moves none of them
   and marks no sender.
6. "Check mailbox" moves nothing, and its count equals what the first run then moves when nothing
   has changed between and the count is under the 5,000 limit.
7. The admin UI and mailctl's store and logs hold no sender or subject from a mailbox.
8. `/v1/cleanup/password` refuses a mailbox that is off and a fifth request in a day. The password it
   gives cannot send, and a check's cannot move or delete.
9. Switching off, or revoking the app password, stops further runs and refuses new logins with it.
10. With Claude on, the request holds no body text, a code in a subject is redacted, and a subject
    that instructs the model moves nothing that is protected.
11. A discussion-list message, and any mail when a sent folder cannot be opened, stays in the Inbox.
12. Search in Apple Mail on macOS and iOS finds a message in "Auto-archive".
13. The replay leaves every message, flag and folder as it was, and works with an app password that
    can neither send nor delete.
14. No request triage or the replay makes holds any message text.
15. An answer from Claude naming a folder that was not offered, or missing a message, moves nothing.
16. A triage run leaves flagged, answered and moved-back mail, judges no message twice unless it was
    unread and has been read, and everything it moved can be restored from the activity log.

17. Instructions saved in Postbox or the admin UI are in force at the next triage run, are what
    `get_instructions` returns, and show in the other place with who changed them. Text Claude saves
    waits until a person saves it, and Claude is never shown it. A save over a newer change is refused.
18. A person with a mailbox, a browser and no Claude account goes from signing in to Postbox to
    triage being on without leaving Settings.
19. Turning triage on from Postbox is refused without a recently entered password, and `/v1/triage/set`
    without the mailbox's own.
20. After the upgrade, a mailbox with flagged instructions has the same text in force and its newer
    unflagged text waiting, with nothing done by hand. Text saved by a person is never replaced by
    the copy.

## Decisions

| Decision | Choice | Why | Decided by |
|---|---|---|---|
| First mailboxes | Kevin's two, by triage | He knows what the result should be | Kevin, 2026-12-29 |
| Test of triage | The same choices as the scheduled runs, by replay before anything moves | It has their log to compare with | Kevin, 2026-12-29 |
| Rules or Claude | The server's rules do most of cleanup's sorting; Claude judges from subjects | To be adjusted as it is tried | Kevin, 2026-12-29 |
| When triage may move mail | At 94% the same choices, without a week more of replays | Moves can be undone, and it is tuned on live mail | Kevin, 2026-12-30 |
| Unsubscribing in triage | On from the start | A wrong one is undone by signing up again | Kevin, 2026-12-30 |
| Model for triage | `claude-sonnet-5-6` | 94% against 89% for `claude-haiku-5-5`, for under $1 a month | Kevin, 2026-12-30 |
| Triage's key | Separate from Postbox's account API key | Webmail's container gains no access to mail of people not signed in | proposed |
| Claude in triage | Judges every message the safety rules leave | The instructions are free text | proposed |
| Modes | Both automatic and ask first | Owners differ in how much say they want | Kevin, 2026-12-29 |
| Switching on for someone who never opens Postbox | The admin UI | Some owners use only a mail app | Kevin, 2026-12-29 |
| Setup for relatives | As simple as possible: instructions typed in Postbox, no connector | Kevin will set it up for several | Kevin, 2026-12-30 |
| Who switches triage on | The owner in Postbox, on and off, with no approval per person; or an admin | It is their mailbox | Kevin, 2026-12-30 |
| What triage may cost | About $5 a month for everyone together | One Anthropic key and its spending limit cover every mailbox; past the limit, runs stop for all until the next month | Kevin, 2026-12-30 |
| Admin edits instructions | Yes, on the mailbox page; same text as Postbox | Relatives who never open Postbox | Kevin, 2026-12-30 |
| Where instructions live | mailctl's store, not the mailbox | The admin UI cannot open mailboxes. Changes the 2026-12 decision in `mail-mcp.md` | Kevin, 2026-12-30 |
| Putting Claude's suggestion in force | A button in Postbox or the admin UI, not flagging a message | Flagging was a chore | Kevin, 2026-12-30 |
| Telling the owner of a change | An Inbox message with a link to the section; the link alone accepts nothing | Owners do not look in Settings by themselves | Kevin, 2026-12-30 |
| Order of the rest | Setup in Postbox, automatic cleanup, then the Clean up page | The relatives never open Postbox, so the page would not reach them | follows from Kevin, 2026-12-30 |
| Paying for Claude | Acceptable if needed | | Kevin, 2026-12-29 |
| Reading message bodies | No; subjects at most | A wrong move costs little here; triage that needs the text stays with `postbox-mcp` | proposed |
| Where automatic mail goes | "Auto-archive", not Trash | Trash is deleted after 180 days and Postbox's search skips it | folder name: Kevin, 2026-12-30; the rest proposed |
| Destinations on the page | "Auto-archive" only | Fewer ways to lose mail or break undo | proposed |
| Expiry of "Auto-archive" | None for now | Nothing is ever lost to a mistake nobody noticed | proposed |
| Wait in the Inbox | 14 days | Time to see it; the clutter is older | proposed |
| Password for nightly runs | Issued by mailctl, kept in memory | No mailbox password at rest, and one switch for both screens | proposed |
| First version without Claude | Yes | In five days of the `postbox-mcp` runs, about three quarters of the mail trashed came from three senders | proposed |

## Open questions

1. Are 14 days in the Inbox and no expiry of "Auto-archive" right?
2. Should any admin be able to switch this on for any mailbox, or is an owner's agreement needed
   for some?
