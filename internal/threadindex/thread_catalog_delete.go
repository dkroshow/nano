package threadindex

import (
	"context"
	"errors"
	"fmt"
	"io/fs"
	"os"

	"github.com/dkroshow/nano/internal/history"
)

// Counts under these keys sit beside the catalog's per-table row counts.
const (
	DeletionProviderFiles = "provider_files"
	DeletionNameRecords   = "thread_name_records"
)

// ThreadDeletion is the catalog's share of one permanent thread deletion: the
// threads it names, and what removing them takes away.
type ThreadDeletion struct {
	Plan  history.ThreadDeletionPlan
	Rows  map[string]int64
	Files map[string]int64
	// LogReset is set by DeleteThreads: the catalog's write-ahead log, which
	// keeps old page images, was emptied.
	LogReset bool
}

// PlanThreadDeletion resolves exact catalog or native thread ids and counts
// what DeleteThreads would remove. It changes nothing.
func (s *Service) PlanThreadDeletion(ctx context.Context, refs []string) (ThreadDeletion, error) {
	plan, err := s.store.PlanThreadDeletion(ctx, refs)
	if err != nil {
		return ThreadDeletion{}, err
	}
	deletion := ThreadDeletion{Plan: plan, Files: map[string]int64{}}
	if deletion.Rows, err = s.store.CountThreadDeletionRows(ctx, plan.Threads); err != nil {
		return ThreadDeletion{}, err
	}
	files, err := threadDeletionFiles(plan.Threads)
	if err != nil {
		return ThreadDeletion{}, err
	}
	setCount(deletion.Files, DeletionProviderFiles, int64(len(files)))
	names, err := s.threadNameRecords(plan.Threads)
	if err != nil {
		return ThreadDeletion{}, err
	}
	setCount(deletion.Files, DeletionNameRecords, names)
	return deletion, nil
}

func setCount(counts map[string]int64, key string, value int64) {
	if value > 0 {
		counts[key] = value
	}
}

// DeleteThreads permanently removes the planned threads: their name records,
// the provider files Nano reads for them, and every catalog row, in that order, so a
// deletion that stops early still finds the thread when it is run again. It
// holds the ingest lock throughout, so no pass reads a file that is going or
// writes a row behind the deletion.
func (s *Service) DeleteThreads(ctx context.Context, plan history.ThreadDeletionPlan) (ThreadDeletion, error) {
	s.projectionMu.Lock()
	defer s.projectionMu.Unlock()
	// A names refresh would remove these threads' derived name rows itself,
	// without overwriting them; hold it off until the catalog rows are gone.
	s.namesRefreshMu.Lock()
	defer s.namesRefreshMu.Unlock()

	deletion := ThreadDeletion{Plan: plan, Files: map[string]int64{}}
	names, err := s.clearThreadNameRecords(plan.Threads)
	setCount(deletion.Files, DeletionNameRecords, names)
	if err != nil {
		return deletion, err
	}
	files, err := threadDeletionFiles(plan.Threads)
	if err != nil {
		return deletion, err
	}
	for _, path := range files {
		if err := os.Remove(path); err != nil && !errors.Is(err, fs.ErrNotExist) {
			return deletion, fmt.Errorf("delete a provider file of the thread: %w", withoutPath(err))
		}
	}
	setCount(deletion.Files, DeletionProviderFiles, int64(len(files)))
	result, err := s.store.DeleteThreads(ctx, plan.Threads)
	deletion.Rows, deletion.LogReset = result.Rows, result.LogReset
	if err != nil {
		return deletion, err
	}
	// The change names no thread, so every surface reads its window again.
	s.publishCatalogVersion(result.CatalogVersion)
	s.requestNames()
	return deletion, nil
}

// threadDeletionFiles lists the provider files of these threads that exist.
func threadDeletionFiles(threads []history.ThreadDeletionThread) ([]string, error) {
	seen := map[string]bool{}
	var files []string
	for _, thread := range threads {
		paths, err := history.ThreadDeletionFiles(thread)
		if err != nil {
			return nil, err
		}
		for _, path := range paths {
			if info, err := os.Lstat(path); err == nil && !info.IsDir() && !seen[path] {
				seen[path] = true
				files = append(files, path)
			}
		}
	}
	return files, nil
}

func (s *Service) threadNameRecords(threads []history.ThreadDeletionThread) (int64, error) {
	if s.namesPath == "" {
		return 0, nil
	}
	records, err := history.LoadThreadNames(s.namesPath)
	if err != nil {
		return 0, err
	}
	var count int64
	for _, record := range records {
		for _, thread := range threads {
			if record.Provider == thread.Provider && record.NativeThreadID == thread.NativeThreadID {
				count++
				break
			}
		}
	}
	return count, nil
}

func (s *Service) clearThreadNameRecords(threads []history.ThreadDeletionThread) (int64, error) {
	if s.namesPath == "" {
		return 0, nil
	}
	var cleared int64
	for _, thread := range threads {
		changed, err := s.mutateThreadNames(history.ThreadNameMutation{
			Provider: thread.Provider, NativeThreadID: thread.NativeThreadID, Clear: true,
		})
		if err != nil {
			return cleared, err
		}
		if changed {
			cleared++
		}
	}
	return cleared, nil
}

// withoutPath keeps the cause of a file error and drops its path, which
// names the thread's working folder.
func withoutPath(err error) error {
	var pathErr *fs.PathError
	if errors.As(err, &pathErr) {
		return pathErr.Err
	}
	return err
}
