package app

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"slices"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/dkroshow/nano/internal/agentapi"
	"github.com/dkroshow/nano/internal/catalog"
	"github.com/dkroshow/nano/internal/history"
	"github.com/dkroshow/nano/internal/sidebar"
	"github.com/dkroshow/nano/internal/threaddelete"
)

// Reasons a permanent thread deletion does not run.
var (
	errThreadDeleteUnavailable = errors.New("permanent thread deletion is unavailable: the thread catalog or hosted-thread store is not open")
	errThreadDeleteNotFound    = errors.New("no thread, and no rows of one, were found under that exact id")
	errThreadDeleteChanged     = errors.New("the thread changed since the request was filed; file a new request")
)

// threadDeleteRunningError says why a thread cannot be deleted right now.
type threadDeleteRunningError struct{ reason string }

func (e threadDeleteRunningError) Error() string { return "the thread is in use: " + e.reason }

// threadDeleter runs permanent thread deletions one at a time and keeps
// their record.
type threadDeleter struct {
	mu         sync.Mutex
	recordPath string
	// confirmOperator checks the Nano password that approves a deletion.
	confirmOperator func(password string) error

	// stateMu guards which approved deletions are queued or running, and the
	// reason the last run of one failed. Both are gone after a restart; the
	// record then shows a deletion that did not finish as interrupted.
	stateMu  sync.Mutex
	inFlight map[string]bool
	failures map[string]string
}

const (
	threadDeleteStoreCatalog = "catalog"
	threadDeleteStoreHosted  = "hosted"
	threadDeleteSpoolFiles   = "claude_spool_files"
	threadDeleteKeptPrompts  = "prompts_sent_to_other_threads"
	threadDeleteKeptMail     = "mail_sent_to_other_threads"
)

// keptThread is a separate thread that mentions a deleted one. It is listed
// and left alone.
type keptThread struct {
	// Relation is "launched" for a thread the deleted one started through
	// Nano, and "fork" for a conversation that began as a copy of it.
	Relation       string `json:"relation"`
	HostedThreadID string `json:"hostedThreadId,omitempty"`
	NativeThreadID string `json:"nativeThreadId,omitempty"`
}

// threadDeletePreview states exactly what one permanent deletion removes. It
// holds ids and counts and never a name, title or message text.
type threadDeletePreview struct {
	Thread string              `json:"thread"`
	Target threaddelete.Target `json:"target"`
	// SubagentThreads counts the provider's own subagent sessions below the
	// thread; they are deleted with it.
	SubagentThreads int          `json:"subagentThreads"`
	KeptThreads     []keptThread `json:"keptThreads"`
	// KeptRows counts what the thread sent to other threads; those rows
	// belong to the receiving threads and stay.
	KeptRows map[string]int64 `json:"keptRows"`
	// Running is why the thread cannot be deleted now, or empty.
	Running string `json:"running,omitempty"`
	// Unfinished marks a deletion that stopped part-way and is finished by
	// running it again.
	Unfinished  bool                        `json:"unfinished,omitempty"`
	Rows        map[string]map[string]int64 `json:"rows"`
	Files       map[string]int64            `json:"files"`
	Fingerprint string                      `json:"fingerprint"`
}

type threadDeletePlan struct {
	preview threadDeletePreview
	catalog history.ThreadDeletionPlan
	hosted  threaddelete.HostedIdentity
	stores  []threaddelete.Store
	spools  []string
	// finishes are earlier deletions of this thread that stopped part-way.
	finishes []string
}

// threadDeleteStores lists the SQLite stores beside the catalog that hold a
// thread's rows. A store's rows are found by the column names that mark a
// thread's own rows; a child table that points at its parent without a
// foreign key is linked here, next to its store.
func (s *server) threadDeleteStores() []threaddelete.Store {
	// Heartbeat goes before the hosted store: closing a hosted thread pauses
	// its heartbeat, which would write a row for a thread that is leaving.
	var stores []threaddelete.Store
	if s.heartbeat != nil && s.heartbeat.Store != nil {
		stores = append(stores, threaddelete.Store{Name: "heartbeat", DB: s.heartbeat.Store.DB, Links: []threaddelete.Link{
			{Table: "heartbeat_attachment_events", Column: "attachment_id", Parent: "heartbeat_attachments", ParentColumn: "id"},
			{Table: "heartbeat_wake_log", Column: "attachment_id", Parent: "heartbeat_attachments", ParentColumn: "id"},
		}})
	}
	stores = append(stores, threaddelete.Store{Name: threadDeleteStoreHosted, DB: s.controlMetadata.CanonicalDatabase()})
	if s.mail != nil {
		stores = append(stores, threaddelete.Store{Name: "mail", DB: s.mail.DB})
	}
	if s.threadPins != nil {
		stores = append(stores, threaddelete.Store{Name: "pins", DB: s.threadPins.DB(), Links: []threaddelete.Link{
			{Table: "thread_pin_context_reads", Column: "pin_id", Parent: "thread_pins", ParentColumn: "pin_id"},
		}})
	}
	if s.feedback != nil {
		stores = append(stores, threaddelete.Store{Name: "feedback", DB: s.feedback.DB()})
	}
	if s.threadStars != nil {
		stores = append(stores, threaddelete.Store{Name: "stars", DB: s.threadStars.DB()})
	}
	return stores
}

// planThreadDeletion resolves one exact thread id to everything Nano holds
// for that conversation and counts it. It changes nothing.
func (s *server) planThreadDeletion(ctx context.Context, ref string) (threadDeletePlan, error) {
	ref = strings.TrimSpace(ref)
	if s.catalog == nil || s.controlMetadata == nil || s.agentExecutions == nil {
		return threadDeletePlan{}, errThreadDeleteUnavailable
	}
	if ref == "" || len(ref) > 200 || strings.ContainsAny(ref, "/\\ \t\n") {
		return threadDeletePlan{}, errThreadDeleteNotFound
	}
	plan := threadDeletePlan{stores: s.threadDeleteStores()}
	unfinished, unfinishedIDs, err := threaddelete.UnfinishedTarget(s.threadDeletes.recordPath, ref)
	if err != nil {
		return threadDeletePlan{}, err
	}
	resumed := len(unfinishedIDs) > 0
	plan.finishes = unfinishedIDs
	refs := append([]string{ref}, unfinished.NativeIDs...)
	refs = append(refs, unfinished.CatalogIDs...)
	named, err := s.catalog.PlanThreadDeletion(ctx, refs)
	if err != nil {
		return threadDeletePlan{}, err
	}
	hostedRefs := append([]string{ref}, unfinished.HostedIDs...)
	hostedRefs = append(hostedRefs, unfinished.NativeIDs...)
	for _, thread := range named.Plan.Threads {
		hostedRefs = append(hostedRefs, thread.NativeThreadID)
	}
	hostedDB := s.controlMetadata.CanonicalDatabase()
	if plan.hosted, err = threaddelete.ResolveHosted(ctx, hostedDB, hostedRefs); err != nil {
		return threadDeletePlan{}, err
	}
	deletion, err := s.catalog.PlanThreadDeletion(ctx, append(refs, plan.hosted.NativeIDs...))
	if err != nil {
		return threadDeletePlan{}, err
	}
	plan.catalog = deletion.Plan

	target := threaddelete.Target{
		HostedIDs:  append(append([]string(nil), plan.hosted.HostedIDs...), unfinished.HostedIDs...),
		NativeIDs:  append(append([]string(nil), plan.hosted.NativeIDs...), unfinished.NativeIDs...),
		CatalogIDs: append([]string(nil), unfinished.CatalogIDs...),
	}
	subagents := 0
	for _, thread := range deletion.Plan.Threads {
		target.NativeIDs = append(target.NativeIDs, thread.NativeThreadID)
		target.CatalogIDs = append(target.CatalogIDs, thread.ThreadID)
		if thread.Kind == history.ThreadSubagent || thread.Kind == history.ThreadGuardian {
			subagents++
		}
	}
	target.HostedIDs, target.NativeIDs, target.CatalogIDs = sortedUnique(target.HostedIDs), sortedUnique(target.NativeIDs), sortedUnique(target.CatalogIDs)
	if !slices.Contains(target.HostedIDs, ref) && !slices.Contains(target.CatalogIDs, ref) && !slices.Contains(target.NativeIDs, ref) {
		// A native id with no catalog thread and no hosted record can still
		// have rows keyed by it, such as a star.
		target.NativeIDs = sortedUnique(append(target.NativeIDs, ref))
	}

	preview := threadDeletePreview{
		Thread: ref, Target: target, SubagentThreads: subagents, Unfinished: resumed,
		KeptThreads: []keptThread{}, KeptRows: map[string]int64{},
		Rows: map[string]map[string]int64{}, Files: deletion.Files,
	}
	if len(deletion.Rows) > 0 {
		preview.Rows[threadDeleteStoreCatalog] = deletion.Rows
	}
	for _, store := range plan.stores {
		rows, err := store.Count(ctx, target)
		if err != nil {
			return threadDeletePlan{}, err
		}
		if len(rows) > 0 {
			preview.Rows[store.Name] = rows
		}
	}
	plan.spools = s.threadSpoolFiles(plan.hosted.SpoolKeys, target)
	if len(plan.spools) > 0 {
		preview.Files[threadDeleteSpoolFiles] = int64(len(plan.spools))
	}
	if len(preview.Rows) == 0 && len(preview.Files) == 0 && !resumed {
		return threadDeletePlan{}, errThreadDeleteNotFound
	}

	for _, fork := range deletion.Plan.Forks {
		preview.KeptThreads = append(preview.KeptThreads, keptThread{Relation: "fork", NativeThreadID: fork.NativeThreadID})
	}
	if err := s.threadDeleteKept(ctx, target.HostedIDs, &preview); err != nil {
		return threadDeletePlan{}, err
	}
	if preview.Running, err = s.threadDeleteRunning(ctx, plan); err != nil {
		return threadDeletePlan{}, err
	}
	fingerprint, err := json.Marshal(struct {
		Target threaddelete.Target
		Rows   map[string]map[string]int64
		Files  map[string]int64
	}{target, preview.Rows, preview.Files})
	if err != nil {
		return threadDeletePlan{}, err
	}
	sum := sha256.Sum256(fingerprint)
	preview.Fingerprint = hex.EncodeToString(sum[:])
	plan.preview = preview
	return plan, nil
}

func sortedUnique(values []string) []string {
	seen := map[string]bool{}
	unique := []string{}
	for _, value := range values {
		if value != "" && !seen[value] {
			seen[value] = true
			unique = append(unique, value)
		}
	}
	sort.Strings(unique)
	return unique
}

// threadSpoolFiles lists the Claude shim's spool files for the thread. The
// shim names one by the hosted thread id, or by its own session id for a
// session started before that existed.
func (s *server) threadSpoolFiles(keys []string, target threaddelete.Target) []string {
	dir := strings.TrimSpace(s.defaults.ClaudeShimSpools)
	if dir == "" {
		return nil
	}
	var files []string
	for _, key := range sortedUnique(append(append(append([]string(nil), keys...), target.HostedIDs...), target.NativeIDs...)) {
		if strings.ContainsAny(key, `/\`) || strings.HasPrefix(key, ".") {
			continue
		}
		path := filepath.Join(dir, key+".jsonl")
		if info, err := os.Lstat(path); err == nil && info.Mode().IsRegular() {
			files = append(files, path)
		}
	}
	return files
}

// threadDeleteKept lists the threads the deleted one launched through Nano
// and counts the prompts and mail it sent to other threads.
func (s *server) threadDeleteKept(ctx context.Context, hostedIDs []string, preview *threadDeletePreview) error {
	if len(hostedIDs) == 0 {
		return nil
	}
	marks := strings.TrimSuffix(strings.Repeat("?,", len(hostedIDs)), ",")
	args := make([]any, 0, 2*len(hostedIDs))
	for range 2 {
		for _, id := range hostedIDs {
			args = append(args, id)
		}
	}
	hostedDB := s.controlMetadata.CanonicalDatabase()
	rows, err := hostedDB.QueryContext(ctx, `
SELECT hosted_thread_id, COALESCE(current_native_id, '') FROM hosted_threads
WHERE invoker_hosted_id IN (`+marks+`) AND hosted_thread_id NOT IN (`+marks+`) ORDER BY hosted_thread_id`, args...)
	if err != nil {
		return fmt.Errorf("list threads the deleted thread launched: %w", err)
	}
	for rows.Next() {
		kept := keptThread{Relation: "launched"}
		if err := rows.Scan(&kept.HostedThreadID, &kept.NativeThreadID); err != nil {
			rows.Close()
			return err
		}
		preview.KeptThreads = append(preview.KeptThreads, kept)
	}
	if err := rows.Close(); err != nil {
		return err
	}
	var prompts, mail int64
	if err := hostedDB.QueryRowContext(ctx, `
SELECT COUNT(*) FROM hosted_turn_operations
WHERE sender_hosted_id IN (`+marks+`) AND hosted_thread_id NOT IN (`+marks+`)`, args...).Scan(&prompts); err != nil {
		return fmt.Errorf("count prompts the deleted thread sent: %w", err)
	}
	if s.mail != nil {
		if err := s.mail.DB.QueryRowContext(ctx, `
SELECT COUNT(*) FROM agent_messages
WHERE sender_hosted_id IN (`+marks+`) AND recipient_hosted_id NOT IN (`+marks+`)`, args...).Scan(&mail); err != nil {
			return fmt.Errorf("count mail the deleted thread sent: %w", err)
		}
	}
	if prompts > 0 {
		preview.KeptRows[threadDeleteKeptPrompts] = prompts
	}
	if mail > 0 {
		preview.KeptRows[threadDeleteKeptMail] = mail
	}
	return nil
}

// threadDeleteRunning reports why the thread cannot be deleted now, or "". A
// thread Nano holds must have no live session: its provider process could
// still write to the transcript file after that file is deleted, which would
// bring the thread back. One Nano does not hold is judged by its saved file.
func (s *server) threadDeleteRunning(ctx context.Context, plan threadDeletePlan) (string, error) {
	now := time.Now().UTC()
	for _, hostedID := range plan.hosted.HostedIDs {
		facts := s.hostedViews().AvailabilityFor(hostedID, now).Facts
		switch {
		case facts.Attachment == "live":
			return "it has a live session; close the thread first", nil
		case facts.Attachment == "starting":
			return "its session is starting", nil
		case s.agentExecutions.HasNonTerminalTurns(hostedID):
			return "a prompt sent to it has not finished", nil
		}
	}
	if len(plan.hosted.HostedIDs) > 0 {
		return "", nil
	}
	var ids []string
	for _, thread := range plan.catalog.Threads {
		ids = append(ids, thread.ThreadID)
	}
	courts, err := s.catalog.FleetCourt(ctx, ids)
	if err != nil {
		return "", err
	}
	for id, court := range courts {
		if state := court.State(id, now); state != nil && state.Label == catalog.FleetWorking {
			return "its last prompt has no reply yet and its file changed in the last 30 minutes", nil
		}
	}
	return "", nil
}

// runThreadDeletion permanently removes one thread under the id of the
// request the operator approved. expectedFingerprint is the fingerprint of
// that request's preview: the deletion runs only when a fresh preview still
// matches it. The caller has already confirmed the operator and holds
// threadDeletes.mu.
func (s *server) runThreadDeletion(ctx context.Context, deletionID, ref, expectedFingerprint string) error {
	// Once rows start to go, a caller that hangs up must not stop the rest.
	ctx = context.WithoutCancel(ctx)
	plan, err := s.planThreadDeletion(ctx, ref)
	if err != nil {
		return err
	}
	if plan.preview.Running != "" {
		return threadDeleteRunningError{plan.preview.Running}
	}
	if plan.preview.Fingerprint != expectedFingerprint {
		return errThreadDeleteChanged
	}
	target := plan.preview.Target
	started := threaddelete.Record{
		Event: threaddelete.EventStarted, DeletionID: deletionID, Thread: plan.preview.Thread, Target: target,
		Rows: plan.preview.Rows, Files: plan.preview.Files,
	}
	if err := threaddelete.AppendRecord(s.threadDeletes.recordPath, started); err != nil {
		return err
	}
	completed := threaddelete.Record{
		Event: threaddelete.EventCompleted, DeletionID: deletionID, Thread: plan.preview.Thread, Target: target,
		Rows: map[string]map[string]int64{}, Files: map[string]int64{}, Finishes: plan.finishes,
	}

	// Stores first: the hosted store's records are what would name these
	// threads again. The catalog and the provider's files go last, so a
	// deletion that stops early can still be found and finished by its ids.
	for _, store := range plan.stores {
		var cleanup func() error
		if store.Name == threadDeleteStoreHosted {
			cleanup = func() error { return s.destroyHostedRecords(plan.hosted) }
		}
		removed, logReset, err := store.Delete(ctx, target, cleanup)
		if err != nil {
			return err
		}
		if len(removed) > 0 {
			completed.Rows[store.Name] = removed
		}
		if !logReset {
			completed.LogsNotReset = append(completed.LogsNotReset, store.Name)
		}
	}
	if s.threadStars != nil {
		s.threadStars.Reload()
	}
	if err := agentapi.SyncMailNotices(s.mail, s.notices); err != nil {
		return err
	}
	for _, path := range plan.spools {
		if err := os.Remove(path); err != nil && !errors.Is(err, fs.ErrNotExist) {
			var pathErr *fs.PathError
			if errors.As(err, &pathErr) {
				err = pathErr.Err
			}
			return fmt.Errorf("delete a Claude spool file of the thread: %w", err)
		}
		completed.Files[threadDeleteSpoolFiles]++
	}
	deletion, err := s.catalog.DeleteThreads(ctx, plan.catalog)
	if err != nil {
		return err
	}
	if len(deletion.Rows) > 0 {
		completed.Rows[threadDeleteStoreCatalog] = deletion.Rows
	}
	for key, files := range deletion.Files {
		completed.Files[key] = files
	}
	if s.runtimeEvents != nil {
		s.runtimeEvents.Notify(sidebar.RuntimeDelta{Refresh: true})
	}
	if !deletion.LogReset {
		completed.LogsNotReset = append(completed.LogsNotReset, threadDeleteStoreCatalog)
	}
	return threaddelete.AppendRecord(s.threadDeletes.recordPath, completed)
}

// destroyHostedRecords drops the conversation's hosted records the way the
// hosted-thread delete does: finish the attachment, discard queued prompts,
// erase the record and its operations, and forget its attachment. It runs
// with secure_delete on, so what these calls delete is overwritten.
func (s *server) destroyHostedRecords(identity threaddelete.HostedIdentity) error {
	for _, hostedID := range identity.HostedIDs {
		record, ok := s.agentExecutions.Session(hostedID)
		if !ok {
			continue
		}
		if _, err := s.hostedController().DestroyRecord(record, "operator"); err != nil {
			return fmt.Errorf("close and erase hosted record: %w", err)
		}
		if s.attachments != nil {
			for _, nativeID := range identity.NativeIDs {
				s.attachments.Forget(record.Provider, nativeID)
			}
		}
	}
	return nil
}
