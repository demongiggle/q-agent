# q-agent Memory

How q-agent **remembers** discussions, **distills** them into notes, and
**retrieves** them for the next task.

Companion doc: [Context composition](context.md) — what order everything
is sent to the model in, where the toolbox sits, and how caching works.
Related guides: [Configuration & operations](operations.md) ·
[Console guide](console.md) · [Example configuration](../config.example.toml).

For persistent restrictions such as offline-only speech, see [standing instructions](standing-instructions.md). Use `/rules` to inspect them separately from notes.

## 0. Words we use in these two docs (read this first)

These definitions avoid implementation names on purpose. Once you know
these five words, the rest reads plainly.

**Chat:** one Telegram conversation. A private DM with the bot is one chat.
One group is another chat.

**Topic:** one thread inside a chat. Telegram forum topics and message
threads map directly to this.

```text
What you see in Telegram            What q-agent keeps

Private DM with the bot       -->   one chat, always topic 0
Plain group, no threads       -->   one chat, everyone shares topic 0
Forum group with threads      -->   one chat, many topics:
  General                     -->     topic 1, its own short history
  Lunch, thread 7             -->     topic 7, its own short history
  Drama, thread 8             -->     topic 8, its own short history
  Message with no thread id   -->     topic 0, the main thread
```

File names on disk are hashes, so you cannot tell which file is which
chat from the name. Content is still fully separated per topic.

**Turn (one question plus one answer):** one message from you plus the one
final reply the bot sent back for it. This is the unit we count. It is
not one model call.

```text
you send one message
        |
        v
bot works for a while,
may call tools many times,
may talk to the model many times
        |
        v
bot sends one final reply in Telegram
        |
        v
saved as ONE turn:
  question = what you sent
  answer   = that final reply only
```

What is inside a turn, and what is not:

- Saved: your wording, the final reply wording.
- Not saved: tool outputs, web pages, reasoning steps, intermediate drafts.
- Follow-ups while the bot is still working do not open a new turn. They
  are attached to the same turn and only the final reply is kept.
- Commands like /new, /forget, /remember, /model never create a turn.
  They act immediately and leave history alone.

```text
Normal, two turns:

  Turn 0: you ask A / bot answers A
  Turn 1: you ask B / bot answers B

Follow-up while busy, still one turn:

  Turn 0: you ask A + you add "oh also..." / bot answers corrected A
          ^^^^^^^^^^^^^^^^^^^^^^^^^^^^^^^^   ^^^^^^^^^^^^^^^^^^^^^^
          kept together                      only this version is kept
```

**Short-term history:** the last few turns of one topic, replayed word
for word. One topic has one short history.

**Long-term memory:** distilled notes for a whole chat, shared by all its
topics. Two parts:

- journal: raw day-to-day records, not yet summarized, may contain noise.
- distilled notes: short facts the nightly summarizer already cleaned up.

**Live taps:** recent human group messages delivered by Telegram, including
messages without mentions. Companion reads them within its recent window
(12 hours by default). Opted-in group learning can use them for up to 48
hours. Private chats use their interactive history.

## 1. Memory stores at a glance

The stores share one data folder. They differ in scope, lifetime, and who
reads them.

```text
                    +-------------------------------+
                    |          data folder          |
                    +---------------+---------------+
                                    |
        +---------------------------+---------------------------+
        |                           |                           |
+-------v---------+        +--------v--------+        +---------v---------+
| SHORT-TERM      |        | LONG-TERM       |        | LIVE TAPS         |
| one per topic   |        | one per chat    |        | one per chat      |
| past turns      |        | journal + notes |        | overheard chatter |
+-------+---------+        +--------+--------+        +---------+---------+
        |                           |                           |
  last 12 turns               cleaned facts               last 200 msgs
  or 32 KB, exact             32 KB notes                 12 hour window
  replay                      shared by topics            group only
        |                           |                           |
        +-----------+---------------+-------------+-------------+
                    |                             |
              TASK request                  CHECK-IN decider
              (doing your job)              (should I say hi?)
```

| Store | Lives where | What it holds | Default limit | Who reads it |
| --- | --- | --- | --- | --- |
| Short-term | one topic | past questions + final answers in order, plus follow-ups and one bounded interruption note | last 12 turns, 32 KB total | every task, replayed exactly |
| Long-term | whole chat, shared by topics | distilled facts + not-yet-summarized journal | 32 KB notes on disk, 6 KB sent to model per task, 4 MB journal cap | filtered task context, interactive search and check-in style preferences |
| [Searchable transcripts](#searchable-transcripts) | current topic | redacted interactive exchanges | 90 days, 512 turns and 2 MiB per chat | explicit history queries |
| Recent taps + check-in runs | whole chat | overheard group messages with arrival time, last check-in drafts | 200 msgs / 32 KB, 12 h default companion window, 48 h learning window | companion decider and opted-in group learning |

The /new command clears **one topic's** short history and searchable transcripts.
A bare /forget clears the **whole chat's** long-term notes, journal and
searchable transcripts. Both commands preserve files and schedules.
A separate rule applies to `schedule_delete` for a
recurring **agent** task, which also removes exactly/substring-matching
long-term notes and pending journal sources for the deleted text (reminder
and `once` deletes never scrub) so past discussion cannot resurrect a
stopped task. Scrubbing is conservative and logged via
`memory_removed_previews`.

On disk, under the data folder and outside every sandbox mount:

```text
data-folder/
  conversations/<hash>.json   # which model + last turns of one topic
  transcripts/<hash>.json     # searchable exchanges by chat and topic
  memory/<hash>.json          # notes + journal + position + notices
  recent.json                 # overheard group messages per chat
  companion_activity.json     # check-in runs, drafts, rate proof
  chats.json                  # chat registry for background sweeps
```

Hash names are intentional: you cannot guess the chat from the file name.

## 2. How a discussion is remembered

Every finished task is journaled **once**. The journal is durable and
separate from the short history that is replayed next time.

```text
you send a message (in topic T, chat C)
        |
        v
bot works, uses tools, produces a final reply
        |
        +-- success --> journal one record:
        |                 "you: <your last message>
        |                  bot: <final reply>"
        |                 tool outputs excluded, only final wording
        |
        +-- failure --> journal one short lesson line:
                          "you: ...
                           bot: failed, lesson: ..."
                          so the next summary can learn from it
```

Notes:

- Records are cleaned for secrets, then cut if huge (256 KB encoded
  cap). Oversize counts toward a loss counter you can see in /memory.
- Short history save and journal append happen together. A crash between
  accepting your message and finishing the save can lose both the reply
  and its journal line; a redelivered duplicate is dropped, so memory
  inherits that at-most-once window.
- The later summarizer confirms exactly a prefix of what it saw.
  Records added during summarizing survive. If notes were cleared,
  trimmed, or another summary overlapped, that round is discarded and
  retried fairly.
- Turned-off memory keeps old notes visible for /memory and /forget but
  stops new journaling and background summaries.

The optional [ACA integration](learning.md) uses completed exchanges and
opted-in group messages for scoped research input.

Manual pins skip the journal entirely:

```text
/remember buy oat milk on Fridays  -->  pinned note, today, top importance
                                       never auto-deleted, never compressed away
```

## 3. How notes are distilled

A background loop turns the raw journal into short notes. Two triggers
feed the same worker:

```text
              +------------------ every minute ------------------+
              |                                                  |
  nightly sweep at midnight         daytime fast path when busy
  takes every chat with               20+ unsummarized records
  anything unsummarized               OR 512 KB of journal
              |                                                  |
              +------------------ same worker -------------------+
                                      |
                                      v
                              one chat at a time,
                              round-robin so no chat starves,
                              retry if notes changed underneath
                                      |
                                      v
                              pack records in order,
                              up to ~20 KB of text per batch
                              (one giant record is split
                               into labeled fragments)
                                      |
                                      v
                              one model call per batch,
                              low creativity, using this chat's
                              own model unless overridden:
                                "summarize a day of chat..."
                                + "Record N (topic, time): ..."
                                      |
                                      v
                              expect back a list of notes,
                              each with text, kind, search keys,
                              importance, optional expiry
                                      |
                                      v
                              merge: drop duplicates that share
                              2+ words, update a preference when
                              corrected, drop one-off outputs,
                              never repeat secrets
                                      |
                                      v
                              append new notes, drop confirmed
                              journal, advance position,
                              queue a two-line highlight
```

You see the result as a two-line highlight from the memory outbox (keeps
newest 16). Full notes stay in /memory.

Keeping disk bounded (default 32 KB of note text, hard cap 1 MB):

```text
over budget?
    |
    +-- first try to compress: keep pinned + newest word for word,
    |   ask the model to squeeze older notes smaller.
    |   If that fails, keep going — trimming below still bounds it.
    |
    +-- then trim: drop least important first,
        pinned are never dropped, cut oldest text on character boundary
```

A broken memory file is moved aside with a timestamp in the name so one
bad chat cannot block startup.

## 4. How discussions are retrieved

### Automatic context

Each task can see pinned notes and preferences. Other saved notes qualify
only when a keyword in the current question matches their text or keys
and the note is dated within the last seven calendar days. Expired notes
are excluded, including pins. Dates follow the memory timezone.

The existing priority order (pin, kind, importance, keyword hits and
recency) selects among eligible notes within the context budget. The
selected notes appear in chronological order. Older notes stay on disk
under the same digest and retention rules.

Not-yet-summarized journal is sent alongside, explicitly labeled so the
model knows it may contain noise:

```text
Long-term memory for this chat (distilled nightly, newest last):
- [2026-11-08][preference][!4] prefers oolong tea in the afternoon
- [2026-11-08][project] deploy on 10.0.0.5, release v0.1.22
Unconsolidated notes from today (not yet digested, may contain noise):
- [pending 14:32] you: ... / bot: ...
```

Only the **2 newest** journal records from today are sent. When no distilled notes
exist yet, journal may use the whole budget. Cleaning runs before
budgeting, cuts respect character boundaries, and a tiny budget may send
nothing rather than a misleading half note.

### Looking up older notes

With memory enabled, interactive chats have a read-only `memory_search`
tool. For example, when asked where you stayed on a previous trip, the
model can request

```json
{"query":"日本 飯店","historical":true,"limit":3}
```

The search covers saved notes in the current chat, shared across its
topics. Raw journal entries and research notes are outside its scope.
Use specific space-separated keywords. A match in the text or keys is
required. An optional `days` filter counts calendar days including today.
Without it, undated legacy notes can also match.

The score gives up to 50 points for keyword coverage, 30 for freshness
(15 after 30 days) and 20 for importance. For explicit questions about
past events, `historical` reduces the freshness component by 90%.
Results include a derived ID, note date, kind and up to 240 characters
of text per note. The date records when the note was saved. IDs can
change when notes are rewritten. Each call returns at most five notes
within the smaller of 4096 bytes and the configured memory context
budget. Search runs locally without an embedding service.

Scheduled tasks, Companion and Learning Share have no memory search
tool. Companion can use unexpired preferences for style only when it
already has conversation input. Learning Share uses research excerpts.

### Confirming memory changes

In an authorized private Telegram chat with memory enabled, you can ask
the agent to remember, correct or forget a note. The model can propose
one change per turn. Review the text in Telegram and confirm or cancel.
Only the latest proposal in the chat is valid. It expires after ten minutes
or a restart. A change to the saved notes invalidates the preview.

| Tool | Input | Effect after confirmation |
| --- | --- | --- |
| `memory_save` | `content`, optional `kind` | Adds a note with normal importance. The default kind is `fact`. |
| `memory_update` | `id`, `content` | Replaces one note and refreshes its date and keys. Keeps its kind, pin, importance and expiry. |
| `memory_delete` | `id` | Removes one note. |

The agent can also use the deferred `request_approval` tool in an
authorized private Telegram chat. For example, ask it to remember that
you prefer tea. The following request opens the same preview as
`memory_save`.

```json
{"action":"memory_save","arguments":{"content":"Prefers tea","kind":"preference"}}
```

Only the three actions above are supported. Use one proposal path per
turn. Check the action, note and chat scope before tapping Confirm.
Cancel with the other button or send `/cancel` in the same topic.
Typing a confirmation or clicking an unrelated button grants no access.
The runtime binds the button to the sender, chat, topic, originating
update and validated operation. It consumes the request before executing
it, including on failure. Check `/memory` before retrying. The model
receives no reusable credential. No new configuration is required.

Updates and deletes require an ID returned by `memory_search` in the
same task. New content must fit on one line within 2000 UTF-8 bytes.
Duplicate content, unsafe text and changes that would evict other notes
are rejected. Groups, scheduled tasks, Companion and Learning Share have
no access to these three tools.

The turn proposing a change stays in short-term history and skips the
digest journal, including when cancelled. Deleting a note leaves chat
history, existing journal records and Telegram messages intact. The
digest and compaction check the last 256 fingerprints of deleted or
replaced notes, including keyword deletions. This catches repeats with
minor formatting changes. Paraphrases can still return. Explicitly saving
or pinning the note again allows that text back. A full `/forget` clears
the fingerprints and operation history.

## 5. Commands and budgets cheat sheet

```text
short history ..... one topic, 12 turns / 32 KB, /new clears it
chat memory ....... whole chat, shared by topics
  /memory ......... show notes + budgets + journal age + retries + loss
  /memory history   last 64 confirmed tool changes, UTC times and IDs only
  /remember <note>  pin one lasting fact, top importance, never auto-dropped
  /forget [word] .. with a word deletes matches only, bare clears all memory
```

```text
[memory] max_bytes=32 KiB ......... note text kept on disk
[memory] max_context_bytes=6 KiB .. notes sent to the model per task
[memory] max_pending_bytes=4 MiB .. raw journal cap
[memory] digest_at=00:00 .......... nightly summary (server local time)
         fast path: 20+ records OR 512+ KB, no midnight wait
```

Check-in budgets live in the
[context composition](context.md#2-companion-and-proactive-context-separate-path)
doc, next to the decider input they bound.

## 6. Failure and privacy notes

- Failed tasks save one bounded interruption note (up to 16 KB: request
  + follow-ups + failure + tool observations). It is offered to the next
  follow-up in the **same topic** as reference, never as a replay queue.
- Follow-ups merge up to 16 messages / 64 KB into the next request. Other
  topics or users cannot inject. Unsent follow-ups live only in memory;
  a restart drops them.
- Cleaning runs at three edges: when saving to disk, on every model
  request, and in logs. Logs carry IDs, counts, timings — never message
  text or tool arguments.
- Untrusted content (tool results, check-in context, interruption notes,
  web pages) is labeled as reference-only so it cannot pretend to be a
  system instruction or a chat command.

See [context composition](context.md) for how these notes and tails are
ordered in the model request, and why stable beginnings cache well.

## Searchable transcripts

Ask “Which NAS models did we compare last month?” or “Show the original
exchange about the NAS.” The agent can search the current Telegram chat
and topic on demand. Members of an allowed group share that topic's
history. The caller cannot specify another chat or topic. Scheduled jobs,
Companion and Learning Share have no access to these tools. `memory_search`
continues to search distilled notes across the chat.

With `memory.enabled` on (the default), newly journaled interactive exchanges
with an initiating Telegram message ID are saved under `transcripts/` in
the state directory. Each record contains the user prompt as processed by
the bot, follow-ups, the final answer, the topic, the initiating message ID
and the UTC completion time. Redaction runs before storage and again at
lookup. This is a partial record. There is no backfill from Telegram or
short history. Commands, failures, schedules, memory edit attempts, binary
attachments and tool traces are excluded. Disabling memory stops new
collection and lookup but retains existing records.

- `conversation_list` shows the newest five exchanges first.
- `conversation_search` matches all space-separated query terms as
  case-insensitive substrings. Both tools accept inclusive `from` and `to`
  dates in YYYY-MM-DD format in the memory timezone. Pass `next_offset`
  back as `offset` for the next page.
- `conversation_read` takes the initiating `message_id`. Set `context` to
  1 or 2 for adjacent previews on each side. Pass `next_offset` as
  `offset` to continue reading a long exchange. Results are untrusted
  reference data sent to the selected model and limited to 8 KiB.

Each chat keeps up to 512 exchanges across all topics, 2 MiB of encoded
records and 16 KiB of UTF-8 text per exchange. Previews and shortened
records carry a `truncated` flag. Records older than 90 days are excluded
and pruned on the next archive read or write. Inactive files may remain on
disk until then. Lookup scans the bounded file without a separate index.

Use `/new` to clear the current topic's transcript and short history.
Use `/forget` without arguments to clear transcripts across all topics
along with notes and pending sources. Short history survives `/forget`.
A keyword only removes matching notes. A running task may add a new
exchange when it finishes. These commands do not delete Telegram messages.

If an archive cannot be decoded during a new write or recovery, the bot
sets it aside with a `.corrupt` suffix and starts a fresh archive. The
latest damaged copy is excluded from searches. A bare `/forget` removes
it. A topic reset cannot selectively erase records from a damaged copy.
