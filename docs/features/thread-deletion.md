# Deleting a thread for good

Nano can remove one thread permanently: its transcript, its records in every
Nano store, and the provider's transcript files. It exists for privacy. It
cannot be undone, so it takes two steps by two different parties: an agent
asks, and the operator approves.

After a deletion Nano serves nothing of the thread: no list, pane, search or
API returns it. Two things can still sit in Nano's database files until those
are compacted: the words of its messages, in order, inside the search index,
and stale copies of its rows in unused space. See "Compacting after
deletions".

## How it runs

1. **An agent files a request.**
   `POST /api/v1/thread-deletions` with `{"thread": "<exact id>"}`. The id is a
   catalog thread id, a native thread id or a hosted thread id, in full; a
   prefix or a name is refused. Nano counts what the deletion would remove and
   holds the request. Nothing is deleted. The response names the request and
   its `approvalPage`.
2. **The operator approves that request.** The page at
   `/thread-deletions/<request id>` shows the thread's current name, its ids,
   the counts and what stays. The operator types the Nano password, the one set
   at `http://127.0.0.1:7690/security`. There is no API call that approves.
3. **Nano runs it** behind the page, without a restart. The page and
   `GET /api/v1/thread-deletions/<request id>` report the status and, once
   done, the counts removed.

One approval covers one request. A request expires after 24 hours. Approval is
refused when the thread changed after the request was filed (file a new one),
and while the thread is in use: it has a live session in Nano (close the
thread first), a prompt sent to it has not finished, or, for a thread Nano
does not hold, a prompt has no reply in a file that changed in the last 30
minutes. A live session must be closed first because its provider process
could write to the transcript file again after the deletion.

## What keeps agents out

Agents use the local listener without signing in. The password is what
separates the operator from them: no agent is given it, wrong guesses are
limited to five in fifteen minutes, and changing it takes the current
password. The guard starts when the operator sets a password: until then
nothing can be approved, and whoever reaches the local page first sets it.
The limit on wrong guesses is one window for everyone on the local listener,
so a local process that guesses wrong five times also pauses the operator for
fifteen minutes. This guards Nano's own interface. It does not stop a process
that edits Nano's files directly; agents on the same machine run as the same
user.

## What is one thread

The id resolves to the whole conversation:

- every hosted record of it, and every native session id those records held;
- its catalog thread, and the provider's subagent sessions below it. A Claude
  subagent also counts by sitting in the session's folder.

Separate threads are listed and kept: a thread it launched through Nano, and a
fork, which began as a copy of its earlier messages. Prompts and mail it sent
to other threads belong to those threads and stay; the request counts them.

A request is refused when a transcript in the thread's folder belongs to a
thread that also has files in another session: two Claude subagents with the
same id in two sessions, or a stray file whose rows name another session. The
catalog holds such files as one thread, and deleting it would remove the other
session's files. The same rule refuses a thread with an old-layout Claude
subagent file kept outside the session's folder.

## What is removed

| Where | What |
| --- | --- |
| Catalog (`history.sqlite`) | The thread and source rows, every transcript generation, parser state, its search index entries, its name row |
| Hosted store (`nano_threads.sqlite`) | The hosted record, native id claims, operations and their final answers, queued prompts, attachment, metadata and permission events |
| Mail | Mail addressed to the thread |
| Heartbeat | Its heartbeat, with events and wake log |
| Pins, feedback, stars | Its pins and their read counts, notes filed from it, its star and bucket place |
| `thread-names.json` | Its name record |
| Claude shim spool | Its spool file |
| Provider folder | The transcript files Nano reads for it and its subagents; for Grok the summary file beside the update stream |

In each SQLite store the rows are deleted with `secure_delete` on, so SQLite
overwrites the bytes they held, and the store's write-ahead log is emptied
afterwards. Catalog rows go in short batches that yield to other writers, but
new transcript text is not indexed while one thread's rows are going.

A table is covered when it names its thread in a column called
`hosted_thread_id`, `target_hosted_thread_id`, `recipient_hosted_id`,
`native_thread_id` or `thread_id`, or hangs off such a table by a cascading
foreign key. The server lists any other link beside its store
(`threadDeleteStores`).

## The record

`thread-deletes.jsonl` in the data directory keeps one line per step: the
request, the start and the completion, with the request id, the thread's ids,
the time and the row counts. It never holds a name, a title or message text.
A deletion that stopped part-way shows as interrupted; a new request for the
same thread finds what is left from this record and finishes it.

## Compacting after deletions

Two kinds of bytes outlive a deletion inside Nano's database files. Nothing in
Nano reads either; only someone reading the raw file could.

- **Search index words.** A search index only marks a deleted message as
  deleted. Its words, each with its position, stay in the index's stored
  segments until the index is rewritten, so most of the text of an indexed
  message could be rebuilt from the raw file.
- **Stale copies.** SQLite can leave a copy of an old row in unused space of a
  page when it reorganizes that page during ordinary writes. No deletion can
  find those copies.

Compaction clears both. Do it once after a batch of deletions, with Nano
stopped, using `sqlite3` 3.43 or newer (an older one refuses to open these
tables). On `history.sqlite`:

```sh
sqlite3 history.sqlite "
INSERT INTO conversation_search_literal_fts(conversation_search_literal_fts) VALUES('optimize');
INSERT INTO conversation_search_terms_fts(conversation_search_terms_fts) VALUES('optimize');
INSERT INTO conversation_search_literal_fts(conversation_search_literal_fts) VALUES('optimize');
INSERT INTO conversation_search_terms_fts(conversation_search_terms_fts) VALUES('optimize');
VACUUM;"
```

Each index is optimized twice on purpose: a first run can merely finish a merge
that was already under way and that copied a word before its message was
deleted; the second run then removes it, and costs nothing when the first left
the index clean. Then run `sqlite3 <file> 'VACUUM;'` on `nano_threads.sqlite`
and the smaller stores. `VACUUM` rewrites the file, so it needs free disk of
about twice the file's size, and a large catalog takes a while.

## Limits

- **What other threads hold.** A thread that received a prompt or mail from
  the deleted one keeps it, and a pin it placed in another thread or a
  heartbeat script it created stays, each with its id and the name it had.
- **Ids in logs.** The server log and the restart log keep ids of the thread,
  and the log can hold its name where an old error mentioned it.
- **Working-folder caches.** The catalog caches workspace settings by working
  folder, not by thread. Those rows stay, and with them the folder's path.
- **The provider's other files.** Nano removes only the transcript files it
  reads. The provider may keep more: for Claude the prompt history file, the
  session's side folder of saved tool output, file history and todo files; for
  Codex its own databases.
- **Old copies.** Backups and leftovers of Nano's stores made before the
  deletion still hold the thread: deploy and maintenance backups, failed
  migration copies and legacy files in the data directory, and any backup
  outside Nano.
- **The disk.** A deleted file's blocks stay on disk until reused, and file
  system snapshots keep them longer.
