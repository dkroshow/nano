package threaddelete

import (
	"path/filepath"
	"testing"
	"time"
)

// The record is the only memory of a request. This fails if an old request
// could still be approved, if a deletion that stopped part-way read as done or
// as still waiting, or if finishing one left its first attempt open.
func TestRequestsFoldTheRecordIntoStates(t *testing.T) {
	path := filepath.Join(t.TempDir(), RecordFileName)
	target := Target{HostedIDs: []string{"hosted-1"}, NativeIDs: []string{"native-1"}}
	for _, record := range []Record{
		{Event: EventRequested, DeletionID: "del_waiting", Thread: "native-1", Target: target},
		{Event: EventRequested, DeletionID: "del_stopped", Thread: "native-1", Target: target},
		{Event: EventStarted, DeletionID: "del_stopped", Thread: "native-1", Target: target},
		{Event: EventRequested, DeletionID: "del_done", Thread: "native-1", Target: target},
		{Event: EventStarted, DeletionID: "del_done", Thread: "native-1", Target: target},
	} {
		if err := AppendRecord(path, record); err != nil {
			t.Fatal(err)
		}
	}
	states := func(now time.Time) map[string]string {
		requests, err := Requests(path, now)
		if err != nil {
			t.Fatal(err)
		}
		got := map[string]string{}
		for _, request := range requests {
			got[request.ID] = request.Status
		}
		return got
	}
	now := time.Now()
	if got := states(now); got["del_waiting"] != RequestPending || got["del_stopped"] != RequestInterrupted || got["del_done"] != RequestInterrupted {
		t.Fatalf("states before completion = %v", got)
	}
	if unfinished, ids, err := UnfinishedTarget(path, "hosted-1"); err != nil || len(ids) != 2 || len(unfinished.NativeIDs) == 0 {
		t.Fatalf("unfinished deletions for the thread = %v %v, err %v", unfinished, ids, err)
	}
	if err := AppendRecord(path, Record{Event: EventCompleted, DeletionID: "del_done", Thread: "native-1", Target: target, Finishes: []string{"del_stopped"}}); err != nil {
		t.Fatal(err)
	}
	if got := states(now); got["del_done"] != RequestCompleted || got["del_stopped"] != RequestCompleted {
		t.Fatalf("states after completion = %v", got)
	}
	if _, ids, err := UnfinishedTarget(path, "hosted-1"); err != nil || len(ids) != 0 {
		t.Fatalf("a completed deletion left unfinished ones: %v, err %v", ids, err)
	}
	if got := states(now.Add(RequestLifetime + time.Minute)); got["del_waiting"] != RequestExpired {
		t.Fatalf("a request older than its lifetime = %q, want expired", got["del_waiting"])
	}
}
