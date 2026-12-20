package history

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"path/filepath"
	"strings"
	"time"
)

// projectionDeleting marks every generation of a thread the operator is
// deleting for good. Readers serve only 'active' and the superseded collector
// takes only 'superseded' and 'abandoned', so a marked generation is hidden at
// once and is removed only by a thread deletion, including one that resumes
// after a crash.
const projectionDeleting = "deleting"

// threadDeleteThreadTables hold rows keyed by thread_id, and
// threadDeleteSourceTables rows keyed by source_file_id. Together with
// supersededProjectionTables, conversation_projections, threads and
// thread_names they are every table that holds one thread's rows.
var (
	threadDeleteThreadTables = []string{
		"conversation_item_aliases",
		"conversation_item_alias_conflicts",
		"thread_sources",
	}
	threadDeleteSourceTables = []string{
		"conversation_parser_checks",
		"source_files",
	}
)

// ThreadDeletionThread is one catalog thread a permanent deletion names.
type ThreadDeletionThread struct {
	ThreadID       string
	Provider       Provider
	NativeThreadID string
	Kind           ThreadKind
	Sources        []ThreadDeletionSource
}

// ThreadDeletionSource is one provider file a deleted thread was read from.
type ThreadDeletionSource struct {
	Path     string
	RootKind RootKind
	RootPath string
}

// ThreadDeletionPlan is the catalog's share of one permanent deletion.
// Threads are deleted: the named threads and every subagent or guardian
// session below them. Forks are separate conversations that began as a copy of
// a deleted thread; they are reported and kept.
type ThreadDeletionPlan struct {
	Threads []ThreadDeletionThread
	Forks   []ThreadDeletionThread
}

// ErrThreadDeletionSharedFile refuses a deletion that would take a transcript
// file from a session that stays. The catalog keys a thread by its native id,
// so files in two sessions that carry the same id are one catalog thread: two
// Claude subagents with the same id, or a stray file in one session's folder
// whose rows name another session.
var ErrThreadDeletionSharedFile = errors.New("a transcript file in this thread's folder belongs to a thread that also has files in another session; deleting it would remove that session's files")

// PlanThreadDeletion resolves exact catalog thread ids or native thread ids.
// It never matches a prefix: a permanent deletion names its thread in full.
func (s *Store) PlanThreadDeletion(ctx context.Context, refs []string) (ThreadDeletionPlan, error) {
	tx, err := s.db.BeginTx(ctx, &sql.TxOptions{ReadOnly: true})
	if err != nil {
		return ThreadDeletionPlan{}, err
	}
	defer tx.Rollback()
	var plan ThreadDeletionPlan
	// named are the threads asked for; found are those reached from them.
	var named, found []ThreadDeletionThread
	seen := map[string]bool{}
	type queued struct {
		thread ThreadDeletionThread
		named  bool
	}
	var queue []queued
	add := func(named bool, query string, args ...any) error {
		rows, err := tx.QueryContext(ctx, query, args...)
		if err != nil {
			return err
		}
		defer rows.Close()
		for rows.Next() {
			var thread ThreadDeletionThread
			if err := rows.Scan(&thread.ThreadID, &thread.Provider, &thread.NativeThreadID, &thread.Kind); err != nil {
				return err
			}
			if seen[thread.ThreadID] {
				continue
			}
			seen[thread.ThreadID] = true
			queue = append(queue, queued{thread: thread, named: named})
		}
		return rows.Err()
	}
	for _, ref := range uniqueStrings(refs...) {
		if err := add(true, `
SELECT id, provider, native_thread_id, kind FROM threads
WHERE id = ? OR native_thread_id = ? ORDER BY id`, ref, ref); err != nil {
			return ThreadDeletionPlan{}, fmt.Errorf("resolve thread for deletion: %w", err)
		}
	}
	for len(queue) > 0 {
		next := queue[0]
		queue = queue[1:]
		thread := next.thread
		if thread.Kind == ThreadFork && !next.named {
			plan.Forks = append(plan.Forks, thread)
			continue
		}
		thread.Sources, err = threadDeletionSourcesTx(ctx, tx, thread.ThreadID)
		if err != nil {
			return ThreadDeletionPlan{}, err
		}
		plan.Threads = append(plan.Threads, thread)
		if next.named {
			named = append(named, thread)
		} else {
			found = append(found, thread)
		}
		if err := add(false, `
SELECT id, provider, native_thread_id, kind FROM threads
WHERE parent_native_id = ? AND provider = ? ORDER BY id`, thread.NativeThreadID, thread.Provider); err != nil {
			return ThreadDeletionPlan{}, fmt.Errorf("list threads below a deleted thread: %w", err)
		}
		// Claude keeps a session's subagent transcripts in a folder named
		// after the session. A transcript there belongs to the session even
		// when its rows fail to name their parent.
		for _, source := range thread.Sources {
			folder := strings.TrimSuffix(source.Path, ".jsonl")
			if source.RootKind != RootClaudeProjects || thread.Kind == ThreadSubagent || folder == source.Path {
				continue
			}
			if err := add(false, `
SELECT t.id, t.provider, t.native_thread_id, t.kind FROM threads t
JOIN thread_sources ts ON ts.thread_id = t.id
JOIN source_files sf ON sf.id = ts.source_file_id
WHERE substr(sf.canonical_path, 1, length(?1)) = ?1 ORDER BY t.id`, folder+"/"); err != nil {
				return ThreadDeletionPlan{}, fmt.Errorf("list threads in a deleted session's folder: %w", err)
			}
		}
	}
	// A thread reached from a named session, whatever its kind, must keep all
	// its files inside a named session's folder.
	var folders []string
	for _, thread := range named {
		for _, source := range thread.Sources {
			if folder := strings.TrimSuffix(source.Path, ".jsonl"); source.RootKind == RootClaudeProjects && thread.Kind != ThreadSubagent && folder != source.Path {
				folders = append(folders, folder+"/")
			}
		}
	}
	for _, thread := range found {
		for _, source := range thread.Sources {
			if source.RootKind != RootClaudeProjects {
				continue
			}
			inside := false
			for _, folder := range folders {
				inside = inside || strings.HasPrefix(source.Path, folder)
			}
			if !inside {
				return ThreadDeletionPlan{}, ErrThreadDeletionSharedFile
			}
		}
	}
	return plan, nil
}

func threadDeletionSourcesTx(ctx context.Context, tx *sql.Tx, threadID string) ([]ThreadDeletionSource, error) {
	rows, err := tx.QueryContext(ctx, `
SELECT sf.canonical_path, sr.root_kind, sr.canonical_root
FROM thread_sources ts
JOIN source_files sf ON sf.id = ts.source_file_id
JOIN source_roots sr ON sr.id = sf.source_root_id
WHERE ts.thread_id = ? ORDER BY sf.canonical_path`, threadID)
	if err != nil {
		return nil, fmt.Errorf("list deleted thread sources: %w", err)
	}
	defer rows.Close()
	var sources []ThreadDeletionSource
	for rows.Next() {
		var source ThreadDeletionSource
		if err := rows.Scan(&source.Path, &source.RootKind, &source.RootPath); err != nil {
			return nil, err
		}
		sources = append(sources, source)
	}
	return sources, rows.Err()
}

// CountThreadDeletionRows reports, per table, the rows DeleteThreads would
// remove for these threads. A table with none is left out.
func (s *Store) CountThreadDeletionRows(ctx context.Context, threads []ThreadDeletionThread) (map[string]int64, error) {
	tx, err := s.db.BeginTx(ctx, &sql.TxOptions{ReadOnly: true})
	if err != nil {
		return nil, err
	}
	defer tx.Rollback()
	counts := map[string]int64{}
	count := func(table, query string, args ...any) error {
		var rows int64
		if err := tx.QueryRowContext(ctx, query, args...).Scan(&rows); err != nil {
			return fmt.Errorf("count %s rows for deletion: %w", table, err)
		}
		if rows > 0 {
			counts[table] += rows
		}
		return nil
	}
	for _, thread := range threads {
		projections, err := threadProjectionIDs(ctx, tx, thread.ThreadID)
		if err != nil {
			return nil, err
		}
		for _, projection := range projections {
			for _, table := range supersededProjectionTables {
				if err := count(table, `SELECT COUNT(*) FROM `+table+` WHERE projection_id = ?`, projection); err != nil {
					return nil, err
				}
			}
		}
		for _, table := range append([]string{"conversation_projections"}, threadDeleteThreadTables...) {
			if err := count(table, `SELECT COUNT(*) FROM `+table+` WHERE thread_id = ?`, thread.ThreadID); err != nil {
				return nil, err
			}
		}
		for _, table := range threadDeleteSourceTables {
			column := "source_file_id"
			if table == "source_files" {
				column = "id"
			}
			if err := count(table, `SELECT COUNT(*) FROM `+table+` WHERE `+column+` IN (
SELECT source_file_id FROM thread_sources WHERE thread_id = ?)`, thread.ThreadID); err != nil {
				return nil, err
			}
		}
		if err := count("threads", `SELECT COUNT(*) FROM threads WHERE id = ?`, thread.ThreadID); err != nil {
			return nil, err
		}
	}
	for _, identity := range threadDeletionIdentities(threads) {
		if err := count("thread_names", `SELECT COUNT(*) FROM thread_names WHERE provider = ? AND native_thread_id = ?`,
			identity.Provider, identity.NativeThreadID); err != nil {
			return nil, err
		}
	}
	return counts, nil
}

func threadDeletionIdentities(threads []ThreadDeletionThread) []ThreadIdentity {
	seen := map[ThreadIdentity]bool{}
	var identities []ThreadIdentity
	for _, thread := range threads {
		identity := ThreadIdentity{Provider: thread.Provider, NativeThreadID: thread.NativeThreadID}
		if !seen[identity] {
			seen[identity] = true
			identities = append(identities, identity)
		}
	}
	return identities
}

type rowQuerier interface {
	QueryContext(ctx context.Context, query string, args ...any) (*sql.Rows, error)
}

func threadProjectionIDs(ctx context.Context, db rowQuerier, threadID string) ([]int64, error) {
	rows, err := db.QueryContext(ctx, `SELECT id FROM conversation_projections WHERE thread_id = ? ORDER BY id`, threadID)
	if err != nil {
		return nil, fmt.Errorf("list deleted thread generations: %w", err)
	}
	defer rows.Close()
	var ids []int64
	for rows.Next() {
		var id int64
		if err := rows.Scan(&id); err != nil {
			return nil, err
		}
		ids = append(ids, id)
	}
	return ids, rows.Err()
}

// ThreadDeletionResult reports the rows one deletion removed, per table, the
// catalog version its last commit published, and whether the write-ahead log,
// which keeps old page images until it is reset, was emptied afterwards.
type ThreadDeletionResult struct {
	Rows           map[string]int64
	CatalogVersion uint64
	LogReset       bool
}

// DeleteThreads permanently removes these threads' catalog rows and
// overwrites the bytes they occupied. Transcript rows go in short batches that
// yield to foreground writers; the thread rows go last, so a deletion that
// stops early is finished by running it again. The caller keeps new
// generations of these threads from starting while it runs.
func (s *Store) DeleteThreads(ctx context.Context, threads []ThreadDeletionThread) (ThreadDeletionResult, error) {
	result := ThreadDeletionResult{Rows: map[string]int64{}}
	add := func(table string, rows int64) {
		if rows > 0 {
			result.Rows[table] += rows
		}
	}
	for _, thread := range threads {
		// A second round finds nothing unless a rebuild that was already
		// running opened a generation behind the first.
		for round := 0; ; round++ {
			projections, err := s.markThreadProjectionsDeleting(ctx, thread.ThreadID)
			if err != nil {
				return result, err
			}
			if len(projections) == 0 {
				break
			}
			if round == 3 {
				return result, fmt.Errorf("thread %s keeps gaining transcript generations; run the deletion again", thread.ThreadID)
			}
			for _, projection := range projections {
				candidate := supersededProjectionCandidate{id: projection, thread: thread.ThreadID, threadDelete: true}
				_, collected, progress, err := s.collectSupersededProjection(ctx, candidate)
				for _, table := range progress.Tables {
					add(table.Table, table.Rows)
				}
				if err != nil {
					return result, fmt.Errorf("delete thread generation %d: %w", projection, err)
				}
				if !collected {
					return result, fmt.Errorf("delete thread generation %d: it left the deleting state", projection)
				}
				remnants, err := s.deleteProjectionRemnants(ctx, projection)
				for table, rows := range remnants {
					add(table, rows)
				}
				if err != nil {
					return result, fmt.Errorf("delete thread generation %d remnants: %w", projection, err)
				}
			}
		}
	}
	version, err := s.deleteThreadRows(ctx, threads, add)
	if err != nil {
		return result, err
	}
	result.CatalogVersion = version
	result.LogReset, err = s.resetWAL(ctx)
	return result, err
}

func (s *Store) markThreadProjectionsDeleting(ctx context.Context, threadID string) ([]int64, error) {
	s.writeMu.Lock()
	defer s.writeMu.Unlock()
	var projections []int64
	err := s.deletionTx(ctx, true, func(tx *sql.Tx) error {
		if _, err := tx.ExecContext(ctx, `UPDATE conversation_projections SET state = ? WHERE thread_id = ?`,
			projectionDeleting, threadID); err != nil {
			return fmt.Errorf("mark thread generations for deletion: %w", err)
		}
		var err error
		projections, err = threadProjectionIDs(ctx, tx, threadID)
		return err
	})
	return projections, err
}

// deleteProjectionRemnants removes rows a rebuild added to a generation after
// its batches had passed. Once the generation row is gone, foreign keys stop
// every other connection from adding more, so this pass is the last one.
func (s *Store) deleteProjectionRemnants(ctx context.Context, projectionID int64) (map[string]int64, error) {
	release, err := s.backgroundWrite(ctx)
	if err != nil {
		return nil, err
	}
	defer release()
	removed := map[string]int64{}
	err = s.deletionTx(ctx, true, func(tx *sql.Tx) error {
		var documents int64
		if err := tx.QueryRowContext(ctx, `SELECT COUNT(*) FROM conversation_search_documents WHERE projection_id = ?`, projectionID).Scan(&documents); err != nil {
			return err
		}
		changed, err := removeConversationSearchForProjectionsTx(ctx, tx, []int64{projectionID})
		if err != nil {
			return err
		}
		if err := updateCollectedConversationSearchStateTx(ctx, tx, changed); err != nil {
			return err
		}
		removed["conversation_search_documents"] = documents
		for _, table := range supersededProjectionTables {
			if table == "conversation_search_documents" {
				continue
			}
			deleted, err := tx.ExecContext(ctx, `DELETE FROM `+table+` WHERE projection_id = ?`, projectionID)
			if err != nil {
				return err
			}
			if removed[table], err = deleted.RowsAffected(); err != nil {
				return err
			}
		}
		return nil
	})
	if err != nil {
		return nil, err
	}
	return removed, nil
}

func (s *Store) deleteThreadRows(ctx context.Context, threads []ThreadDeletionThread, add func(string, int64)) (uint64, error) {
	s.writeMu.Lock()
	defer s.writeMu.Unlock()
	removed := map[string]int64{}
	var version uint64
	err := s.deletionTx(ctx, true, func(tx *sql.Tx) error {
		remove := func(table, query string, args ...any) error {
			deleted, err := tx.ExecContext(ctx, query, args...)
			if err != nil {
				return fmt.Errorf("delete %s rows: %w", table, err)
			}
			rows, err := deleted.RowsAffected()
			removed[table] += rows
			return err
		}
		for _, thread := range threads {
			// Foreign keys are off here, so check by hand that no transcript
			// generation is left pointing at the rows about to go.
			var generations int
			if err := tx.QueryRowContext(ctx, `
SELECT COUNT(*) FROM conversation_projections
WHERE thread_id = ? OR source_file_id IN (SELECT source_file_id FROM thread_sources WHERE thread_id = ?)`,
				thread.ThreadID, thread.ThreadID).Scan(&generations); err != nil {
				return err
			}
			if generations != 0 {
				return fmt.Errorf("thread %s still has %d transcript generations; run the deletion again", thread.ThreadID, generations)
			}
			for _, table := range threadDeleteSourceTables {
				column := "source_file_id"
				if table == "source_files" {
					column = "id"
				}
				if err := remove(table, `DELETE FROM `+table+` WHERE `+column+` IN (
SELECT source_file_id FROM thread_sources WHERE thread_id = ?)`, thread.ThreadID); err != nil {
					return err
				}
			}
			for _, table := range threadDeleteThreadTables {
				if err := remove(table, `DELETE FROM `+table+` WHERE thread_id = ?`, thread.ThreadID); err != nil {
					return err
				}
			}
			if err := remove("threads", `DELETE FROM threads WHERE id = ?`, thread.ThreadID); err != nil {
				return err
			}
		}
		for _, identity := range threadDeletionIdentities(threads) {
			if err := remove("thread_names", `DELETE FROM thread_names WHERE provider = ? AND native_thread_id = ?`,
				identity.Provider, identity.NativeThreadID); err != nil {
				return err
			}
		}
		var err error
		version, err = bumpCatalogVersion(ctx, tx)
		return err
	})
	if err != nil {
		return 0, err
	}
	for table, rows := range removed {
		add(table, rows)
	}
	return version, nil
}

// resetWAL checkpoints and truncates the write-ahead log. A reader that is
// mid-query can hold it open, so it tries for a short while and reports false
// when the log could not be emptied.
func (s *Store) resetWAL(ctx context.Context) (bool, error) {
	for attempt := 0; attempt < 5; attempt++ {
		var busy, logFrames, checkpointed int
		if err := s.db.QueryRowContext(ctx, `PRAGMA wal_checkpoint(TRUNCATE)`).Scan(&busy, &logFrames, &checkpointed); err != nil {
			return false, fmt.Errorf("reset catalog write-ahead log: %w", err)
		}
		if busy == 0 {
			return true, nil
		}
		select {
		case <-ctx.Done():
			return false, ctx.Err()
		case <-time.After(200 * time.Millisecond):
		}
	}
	return false, nil
}

// ThreadDeletionFiles lists the provider files Nano reads for one deleted
// thread. Deleting them is what keeps the thread from being indexed again.
// Grok keeps a summary beside its update stream and Nano reads whichever is
// there, so both go. Every path is checked to lie inside the source root it
// was indexed under.
func ThreadDeletionFiles(thread ThreadDeletionThread) ([]string, error) {
	var files []string
	for _, source := range thread.Sources {
		paths := []string{source.Path}
		if source.RootKind == RootGrokSessions {
			folder := filepath.Dir(source.Path)
			paths = []string{filepath.Join(folder, "updates.jsonl"), filepath.Join(folder, "summary.json")}
		}
		for _, path := range paths {
			relative, err := filepath.Rel(source.RootPath, path)
			if err != nil || relative == "." || relative == ".." || strings.HasPrefix(relative, ".."+string(filepath.Separator)) || filepath.IsAbs(relative) {
				return nil, errors.New("a deleted thread's file lies outside its provider root")
			}
		}
		files = append(files, paths...)
	}
	return files, nil
}
