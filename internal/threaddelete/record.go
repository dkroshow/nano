package threaddelete

import (
	"bufio"
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"time"
)

// RecordFileName is the deletion record inside Nano's data directory.
const RecordFileName = "thread-deletes.jsonl"

// Record is one line of the deletion record. It holds ids, a time and row
// counts, and never a thread's name, title, path or text. A deletion writes a
// "started" line before it removes anything and a "completed" line once every
// store is done, so a started line with no completed line is a deletion that
// stopped part-way.
type Record struct {
	Event      string                      `json:"event"`
	At         string                      `json:"at"`
	DeletionID string                      `json:"deletionId"`
	Thread     string                      `json:"thread"`
	Target     Target                      `json:"target"`
	Rows       map[string]map[string]int64 `json:"rows,omitempty"`
	Files      map[string]int64            `json:"files,omitempty"`
	// Finishes names earlier deletions that stopped part-way and that this
	// completed one carried through.
	Finishes []string `json:"finishes,omitempty"`
	// LogsNotReset names stores whose write-ahead log, which keeps old page
	// images, was busy and could not be emptied when the deletion finished.
	LogsNotReset []string `json:"logsNotReset,omitempty"`
	// Fingerprint ties a request to the preview that was approved.
	Fingerprint string `json:"fingerprint,omitempty"`
}

const (
	EventRequested = "requested"
	EventStarted   = "started"
	EventCompleted = "completed"
)

// RequestLifetime is how long a request waits for the operator's approval.
const RequestLifetime = 24 * time.Hour

// Request states.
const (
	RequestPending     = "pending"
	RequestExpired     = "expired"
	RequestInterrupted = "interrupted"
	RequestCompleted   = "completed"
)

// Request is one deletion folded from its lines in the record.
type Request struct {
	ID          string
	Status      string
	RequestedAt time.Time
	Requested   Record
	// Completed is the completed line, when there is one.
	Completed *Record
}

// AppendRecord adds one line and syncs it, so the started line is on disk
// before the first row goes.
func AppendRecord(path string, record Record) error {
	record.At = time.Now().UTC().Format(time.RFC3339)
	line, err := json.Marshal(record)
	if err != nil {
		return err
	}
	file, err := os.OpenFile(path, os.O_WRONLY|os.O_APPEND|os.O_CREATE, 0o600)
	if err != nil {
		return fmt.Errorf("open thread deletion record: %w", err)
	}
	if _, err := file.Write(append(line, '\n')); err != nil {
		file.Close()
		return fmt.Errorf("write thread deletion record: %w", err)
	}
	if err := file.Sync(); err != nil {
		file.Close()
		return fmt.Errorf("sync thread deletion record: %w", err)
	}
	return file.Close()
}

// readRecords returns the record's lines in file order. A line that does not
// parse is skipped.
func readRecords(path string) ([]Record, error) {
	raw, err := os.ReadFile(path)
	if errors.Is(err, os.ErrNotExist) {
		return nil, nil
	}
	if err != nil {
		return nil, fmt.Errorf("read thread deletion record: %w", err)
	}
	var records []Record
	scanner := bufio.NewScanner(bytes.NewReader(raw))
	scanner.Buffer(make([]byte, 0, 64<<10), 16<<20)
	for scanner.Scan() {
		var record Record
		if json.Unmarshal(scanner.Bytes(), &record) == nil && record.DeletionID != "" {
			records = append(records, record)
		}
	}
	if err := scanner.Err(); err != nil {
		return nil, fmt.Errorf("read thread deletion record: %w", err)
	}
	return records, nil
}

// Requests reads every deletion in the record, oldest first. A deletion that
// started and has no completed line reads as interrupted; the caller knows
// whether one is running right now.
func Requests(path string, now time.Time) ([]Request, error) {
	records, err := readRecords(path)
	if err != nil {
		return nil, err
	}
	byID := map[string]*Request{}
	var order []string
	finished := map[string]bool{}
	for _, record := range records {
		request := byID[record.DeletionID]
		if request == nil {
			request = &Request{ID: record.DeletionID, Requested: record, Status: RequestPending}
			request.RequestedAt, _ = time.Parse(time.RFC3339, record.At)
			byID[record.DeletionID] = request
			order = append(order, record.DeletionID)
		}
		switch record.Event {
		case EventStarted:
			request.Status = RequestInterrupted
		case EventCompleted:
			completed := record
			request.Status, request.Completed = RequestCompleted, &completed
			for _, id := range record.Finishes {
				finished[id] = true
			}
		}
	}
	requests := make([]Request, 0, len(order))
	for _, id := range order {
		request := *byID[id]
		switch {
		case request.Status == RequestInterrupted && finished[id]:
			request.Status = RequestCompleted
		case request.Status == RequestPending && now.Sub(request.RequestedAt) > RequestLifetime:
			request.Status = RequestExpired
		}
		requests = append(requests, request)
	}
	return requests, nil
}

// UnfinishedTarget returns what the deletions that named ref set out to
// remove and did not complete, and their ids. Running the deletion again
// finishes them even after the rows that tied their ids together are gone.
func UnfinishedTarget(path, ref string) (Target, []string, error) {
	records, err := readRecords(path)
	if err != nil {
		return Target{}, nil, err
	}
	open := map[string]Target{}
	var order []string
	for _, record := range records {
		switch record.Event {
		case EventStarted:
			open[record.DeletionID] = record.Target
			order = append(order, record.DeletionID)
		case EventCompleted:
			delete(open, record.DeletionID)
			for _, finished := range record.Finishes {
				delete(open, finished)
			}
		}
	}
	var merged Target
	var found []string
	for _, id := range order {
		target, unfinished := open[id]
		if !unfinished {
			continue
		}
		for _, candidate := range target.ids() {
			if candidate == ref {
				merged.HostedIDs = append(merged.HostedIDs, target.HostedIDs...)
				merged.NativeIDs = append(merged.NativeIDs, target.NativeIDs...)
				merged.CatalogIDs = append(merged.CatalogIDs, target.CatalogIDs...)
				found = append(found, id)
				break
			}
		}
	}
	return merged, found, nil
}
