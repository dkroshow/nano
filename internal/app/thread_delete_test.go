package app

import (
	"bytes"
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/dkroshow/nano/internal/config"
	"github.com/dkroshow/nano/internal/features/feedback"
	featureheartbeat "github.com/dkroshow/nano/internal/features/heartbeat"
	featuremail "github.com/dkroshow/nano/internal/features/mail"
	"github.com/dkroshow/nano/internal/history"
	"github.com/dkroshow/nano/internal/threaddelete"
	"github.com/dkroshow/nano/internal/threadindex"
)

// A permanent thread deletion is a privacy promise, checked here on a whole
// constructed server with synthetic threads. It fails if any marker word of
// the deleted thread is still served by Nano or still present in the bytes of
// any file under the data directory or the provider's folder; if the thread
// returns on the next sweep; if another thread loses a row; or if the removed
// counts differ from the preview. It also fails if a running thread, or a
// preview that no longer matches, is deleted anyway.
func TestThreadDeletionRemovesEveryTraceAndNothingElse(t *testing.T) {
	const child = "NANO_TEST_THREAD_DELETION"
	if os.Getenv(child) != "1" {
		command := exec.Command(os.Args[0], "-test.run=^TestThreadDeletionRemovesEveryTraceAndNothingElse$", "-test.timeout=120s")
		command.Env = append(os.Environ(), child+"=1")
		output, err := command.CombinedOutput()
		if err != nil {
			t.Fatalf("thread deletion on a constructed server: %v\n%s", err, output)
		}
		return
	}
	// A child test process bounds the background workers to this one server.
	const (
		doomed    = "11111111-1111-4111-8111-111111111111"
		bystander = "22222222-2222-4222-8222-222222222222"
		running   = "33333333-3333-4333-8333-333333333333"
		sentinel  = "44444444-4444-4444-8444-444444444444"
		sharedA   = "88888888-8888-4888-8888-888888888888"
		sharedB   = "99999999-9999-4999-8999-999999999999"
		strayHome = "aaaaaaaa-aaaa-4aaa-8aaa-aaaaaaaaaaaa"
		strayKept = "bbbbbbbb-bbbb-4bbb-8bbb-bbbbbbbbbbbb"
	)
	// Each marker is one long word, so the terms index stores it whole and a
	// byte scan of the index file can find it.
	doomedMarkers := []string{
		"zqdoomedprompt", "zqdoomedanswer", "zqdoomedsubagent", "zqdoomedname", "zqdoomedoperation",
		"zqdoomedmail", "zqdoomedfeedback", "zqdoomedheartbeat", "zqdoomedpin", "zqdoomedspool", "zqdoomedorphan",
	}
	root := t.TempDir()
	claude := filepath.Join(root, "claude")
	project := filepath.Join(claude, "projects", "-synthetic-project")
	t.Setenv("HOME", filepath.Join(root, "home"))
	t.Setenv("CODEX_HOME", filepath.Join(root, "codex"))
	t.Setenv("CLAUDE_CONFIG_DIR", claude)
	t.Setenv("TMPDIR", root)
	old := "2026-07-21T10:00:00Z"
	writeDeletionTranscript(t, filepath.Join(project, doomed+".jsonl"), doomed, old, "zqdoomedprompt question", "zqdoomedanswer reply")
	// One subagent names its parent the way Claude writes it; the other is
	// tied to the session only by the folder it sits in.
	writeDeletionFile(t, filepath.Join(project, doomed, "subagents", "agent-worker-1.jsonl"),
		fmt.Sprintf("{\"type\":\"user\",\"isSidechain\":true,\"agentId\":\"worker-1\",\"sessionId\":%q,\"timestamp\":%q,\"cwd\":\"/workspace/synthetic\",\"message\":{\"role\":\"user\",\"content\":\"zqdoomedsubagent task\"}}\n", doomed, old))
	writeDeletionTranscript(t, filepath.Join(project, doomed, "subagents", "agent-worker-2.jsonl"), "55555555-5555-4555-8555-555555555555", old, "zqdoomedorphan task", "zqdoomedorphan result")
	writeDeletionTranscript(t, filepath.Join(project, bystander+".jsonl"), bystander, old, "zqbystanderprompt question", "zqbystanderanswer reply")
	// Two sessions whose subagents carry the same id: the catalog holds them
	// as one thread with a file in each session.
	for _, session := range []string{sharedA, sharedB} {
		writeDeletionTranscript(t, filepath.Join(project, session+".jsonl"), session, old, "zqsharedprompt question", "zqsharedanswer reply")
		writeDeletionFile(t, filepath.Join(project, session, "subagents", "agent-shared-1.jsonl"),
			fmt.Sprintf("{\"type\":\"user\",\"isSidechain\":true,\"agentId\":\"shared-1\",\"sessionId\":%q,\"timestamp\":%q,\"cwd\":\"/workspace/synthetic\",\"message\":{\"role\":\"user\",\"content\":\"zqsharedsubagent task\"}}\n", session, old))
	}
	// A stray file in one session's folder whose rows name another session:
	// the catalog reads it as one more file of that other session.
	for _, session := range []string{strayHome, strayKept} {
		writeDeletionTranscript(t, filepath.Join(project, session+".jsonl"), session, old, "zqstrayprompt question", "zqstrayanswer reply")
	}
	writeDeletionTranscript(t, filepath.Join(project, strayHome, "subagents", "journal.jsonl"), strayKept, old, "zqstrayjournal question", "zqstrayjournal reply")
	// A prompt with no reply and a fresh file is a turn in flight.
	now := time.Now().UTC().Format(time.RFC3339)
	writeDeletionFile(t, filepath.Join(project, running+".jsonl"), deletionUserRow(running, now, "zqrunningprompt question"))

	data := filepath.Join(root, "data")
	cfg, err := config.Parse([]string{"-data-dir", data, "-cwd", root, "-port", "0", "-no-watch", "-usage=false", "-heartbeat=false", "-claude-bin", "/usr/bin/false", "-grok-bin", "/usr/bin/false", "-claude-shim-ws=", "-codex-ws", "ws://127.0.0.1:1"})
	if err != nil {
		t.Fatal(err)
	}
	application := construct(cfg)
	s := application.server
	api, _ := application.mount()
	const password = "correct horse battery staple"
	if err := application.remoteAuthStore.SetPassword(password); err != nil {
		t.Fatal(err)
	}
	ctx := context.Background()
	s.catalog.RequestRefresh()
	threadIDs := waitForDeletionThreads(t, s, doomed, bystander, running, sharedA, sharedB, strayHome, strayKept)
	waitForDeletion(t, "search to index both threads", func() bool {
		return len(searchDeletionWord(t, s, "zqdoomedanswer")) == 1 && len(searchDeletionWord(t, s, "zqbystanderanswer")) == 1
	})

	// The deleted thread launched the bystander through Nano and wrote to it;
	// both facts belong to the bystander and must survive.
	hostedDoomed := createIdentityHosted(t, s.agentExecutions, "claude", doomed)
	hostedBystander, _, err := fixtureBeginSessionWithInvoker(s.agentExecutions, "", "identity-"+bystander, "claude", presentationShared, hostedDoomed)
	if err != nil {
		t.Fatal(err)
	}
	if err := s.agentExecutions.BindSession(hostedBystander.ID, "nano-"+hostedBystander.ID, bystander, "ready", presentationShared); err != nil {
		t.Fatal(err)
	}
	hostedDB := s.controlMetadata.CanonicalDatabase()
	for _, operation := range []struct{ hosted, sender, response string }{
		{hostedDoomed.ID, "", "zqdoomedoperation final answer"},
		{hostedBystander.ID, hostedDoomed.ID, "zqbystanderoperation final answer"},
	} {
		id := "op-" + operation.hosted
		if _, err := hostedDB.Exec(`INSERT INTO hosted_turn_operations(operation_id,hosted_thread_id,client_action_id,transport_action_id,prompt_hash,provider_turn_id,status,final_response,final_item_id,run_id,created_at,updated_at,revision,sender_hosted_id) VALUES(?,?,?,?,?,?,?,?,?,?,?,?,?,?)`,
			id, operation.hosted, id, id, id, id, agentTurnCompleted, operation.response, "saved-answer", "run", old, old, 1, operation.sender); err != nil {
			t.Fatal(err)
		}
	}
	for index, mail := range []featuremail.Create{
		{SenderHostedID: hostedBystander.ID, RecipientHostedID: hostedDoomed.ID, Subject: "zqdoomedmail subject", Body: "zqdoomedmail body"},
		{SenderHostedID: hostedDoomed.ID, RecipientHostedID: hostedBystander.ID, Subject: "zqkeptmail subject", Body: "zqkeptmail body"},
	} {
		mail.ClientMessageID, mail.RequestHash = fmt.Sprintf("mail-%d", index), fmt.Sprintf("hash-%d", index)
		mail.SenderKey, mail.SenderKind, mail.Origin = "thread:"+mail.SenderHostedID, "thread", "agent"
		mail.SenderProvider, mail.SenderName, mail.CreatedAt = "claude", "synthetic sender", time.Now().UTC()
		if _, _, err := s.mail.CreateMessage(mail); err != nil {
			t.Fatal(err)
		}
	}
	for index, note := range []feedback.Note{
		{Text: "zqdoomedfeedback note", Thread: feedback.Thread{HostedThreadID: hostedDoomed.ID, NativeThreadID: doomed, Provider: "claude"}},
		{Text: "zqbystanderfeedback note", Thread: feedback.Thread{HostedThreadID: hostedBystander.ID, NativeThreadID: bystander, Provider: "claude"}},
	} {
		note.ID, note.CreatedAt = fmt.Sprintf("feedback-note-%d", index), old
		if _, _, err := s.feedback.Create(note, fmt.Sprintf("feedback-%d", index), fmt.Sprintf("hash-%d", index)); err != nil {
			t.Fatal(err)
		}
	}
	for _, heartbeat := range []featureheartbeat.AttachmentInput{
		{TargetHostedThreadID: hostedDoomed.ID, Prompt: "zqdoomedheartbeat prompt"},
		{TargetHostedThreadID: hostedBystander.ID, Prompt: "zqbystanderheartbeat prompt"},
	} {
		heartbeat.CadenceMinutes, heartbeat.Authority, heartbeat.Actor = 60, "operator", featureheartbeat.Actor{Kind: "operator"}
		if _, err := s.heartbeat.Store.CreateAttachment(heartbeat, time.Now().UTC()); err != nil {
			t.Fatal(err)
		}
	}
	pinsDB := s.threadPins.DB()
	for _, pin := range []struct{ id, hosted, native, text string }{
		{"pin-doomed", hostedDoomed.ID, doomed, "zqdoomedpin text"},
		{"pin-bystander", hostedBystander.ID, bystander, "zqbystanderpin text"},
	} {
		if _, err := pinsDB.Exec(`INSERT INTO thread_pins(pin_id,hosted_thread_id,provider,native_thread_id,anchor_item_id,anchor_turn_id,anchor_type,anchor_at,anchor_preview,text,commentary,creator,creator_hosted_thread_id,creator_native_thread_id,creator_display_name,created_at,client_action_id,request_hash) VALUES(?,?,'claude',?,'item','turn','agent_message',?,?,?,?,'agent',?,?,'synthetic',?,?,?)`,
			pin.id, pin.hosted, pin.native, old, pin.text, pin.text, pin.text, pin.hosted, pin.native, old, pin.id, pin.id); err != nil {
			t.Fatal(err)
		}
		if _, err := pinsDB.Exec(`INSERT INTO thread_pin_context_reads(pin_id,reads,broken_reads,rank_total,max_rank,first_read_at,last_read_at) VALUES(?,1,0,1,1,?,?)`, pin.id, old, old); err != nil {
			t.Fatal(err)
		}
	}
	starsDB := s.threadStars.DB()
	for _, native := range []string{doomed, bystander} {
		if _, err := starsDB.Exec(`INSERT INTO thread_stars(provider,native_thread_id,starred_at) VALUES('claude',?,?)`, native, old); err != nil {
			t.Fatal(err)
		}
	}
	s.threadStars.Reload()
	for native, name := range map[string]string{doomed: "zqdoomedname thread", bystander: "zqbystandername thread"} {
		if err := s.catalog.AssignThreadName("claude", native, name); err != nil {
			t.Fatal(err)
		}
	}
	waitForDeletion(t, "names to reach the catalog", func() bool {
		_, doomedNamed := s.catalog.ThreadNameFor(ctx, "claude", doomed)
		_, bystanderNamed := s.catalog.ThreadNameFor(ctx, "claude", bystander)
		return doomedNamed && bystanderNamed
	})
	for hosted, text := range map[string]string{hostedDoomed.ID: "zqdoomedspool line", hostedBystander.ID: "zqbystanderspool line"} {
		writeDeletionFile(t, filepath.Join(s.defaults.ClaudeShimSpools, hosted+".jsonl"), text+"\n")
	}
	if found := filesHoldingAny(t, root, doomedMarkers); len(found) < len(doomedMarkers) {
		t.Fatalf("fixture is too weak: only %v are on disk before the deletion", found)
	}

	// Every step below goes through the HTTP interface: an agent files a
	// request, and only the operator's password runs it.

	// A running thread can be asked for but not approved.
	status, runningRequest := requestDeletion(t, api, running)
	if status != http.StatusCreated || runningRequest.Preview == nil || runningRequest.Preview.Running == "" {
		t.Fatalf("running thread request = %d %+v", status, runningRequest)
	}
	if status, body := approveDeletion(api, runningRequest.ID, password); status != http.StatusBadRequest || !strings.Contains(body, "cannot be deleted now") {
		t.Fatalf("approval of a running thread = %d, want a refusal", status)
	}

	_, bystanderBefore := requestDeletion(t, api, bystander)
	status, stale := requestDeletion(t, api, doomed)
	if status != http.StatusCreated || stale.Status != "pending" || stale.Preview == nil {
		t.Fatalf("deletion request = %d %+v", status, stale)
	}
	preview := *stale.Preview
	for _, store := range []string{"catalog", "hosted", "mail", "heartbeat", "pins", "feedback", "stars"} {
		if len(preview.Rows[store]) == 0 {
			t.Errorf("preview counts no rows in the %s store: %v", store, preview.Rows)
		}
	}
	wantFiles := map[string]int64{threadindex.DeletionProviderFiles: 3, threadindex.DeletionNameRecords: 1, threadDeleteSpoolFiles: 1}
	if !reflect.DeepEqual(preview.Files, wantFiles) || len(preview.Target.CatalogIDs) != 3 || preview.Running != "" {
		t.Errorf("preview files=%v catalog threads=%v running=%q, want %v, the thread and its two subagents, not running", preview.Files, preview.Target.CatalogIDs, preview.Running, wantFiles)
	}
	wantKept := []keptThread{{Relation: "launched", HostedThreadID: hostedBystander.ID, NativeThreadID: bystander}}
	if !reflect.DeepEqual(preview.KeptThreads, wantKept) || preview.KeptRows["mail_sent_to_other_threads"] != 1 || preview.KeptRows["prompts_sent_to_other_threads"] != 1 {
		t.Errorf("preview kept threads=%v rows=%v, want the launched bystander, one mail and one prompt", preview.KeptThreads, preview.KeptRows)
	}

	// Without the password nothing runs, whoever asks.
	for _, wrong := range []string{"", "not the password"} {
		if status, body := approveDeletion(api, stale.ID, wrong); status != http.StatusBadRequest || !strings.Contains(body, "did not match") {
			t.Fatalf("approval with password %q = %d, want a refusal", wrong, status)
		}
	}
	// A request approves only the thread as it was counted. One more row,
	// and the operator is asked again.
	if _, _, err := s.feedback.Create(feedback.Note{ID: "feedback-note-late", CreatedAt: old, Text: "zqdoomedfeedback late note",
		Thread: feedback.Thread{HostedThreadID: hostedDoomed.ID, NativeThreadID: doomed, Provider: "claude"}}, "feedback-late", "hash-late"); err != nil {
		t.Fatal(err)
	}
	if status, body := approveDeletion(api, stale.ID, password); status != http.StatusBadRequest || !strings.Contains(body, "changed") {
		t.Fatalf("approval of a changed thread = %d, want a refusal", status)
	}
	if view := readDeletion(t, api, stale.ID); view.Status != "pending" || !view.ChangedSinceRequest {
		t.Fatalf("refused approvals changed the request: %+v", view)
	}
	if hits := searchDeletionWord(t, s, "zqdoomedanswer"); len(hits) != 1 {
		t.Fatal("refused approvals removed the thread")
	}

	_, request := requestDeletion(t, api, doomed)
	if status, body := approveDeletion(api, request.ID, password); status != http.StatusSeeOther {
		t.Fatalf("approval = %d %s", status, body)
	}
	result := waitForDeletionDone(t, api, request.ID)
	if !reflect.DeepEqual(result.RemovedRows, request.Preview.Rows) || !reflect.DeepEqual(result.RemovedFiles, request.Preview.Files) {
		t.Errorf("removed rows=%v files=%v, preview rows=%v files=%v", result.RemovedRows, result.RemovedFiles, request.Preview.Rows, request.Preview.Files)
	}
	if len(result.LogsNotReset) != 0 {
		t.Errorf("write-ahead logs not reset: %v", result.LogsNotReset)
	}
	// A deletion never takes a file from a session that stays.
	for _, session := range []string{sharedA, strayHome} {
		if status, _ := requestDeletion(t, api, session); status != http.StatusConflict {
			t.Errorf("request for session %s, which holds a file of a thread that stays = %d, want a refusal", session, status)
		}
	}

	// Rows that hang off a deleted row without a foreign key went with it.
	for db, orphans := range map[*sql.DB]string{
		s.heartbeat.Store.DB: `SELECT (SELECT COUNT(*) FROM heartbeat_attachment_events WHERE attachment_id NOT IN (SELECT id FROM heartbeat_attachments))
			+ (SELECT COUNT(*) FROM heartbeat_wake_log WHERE attachment_id NOT IN (SELECT id FROM heartbeat_attachments))`,
		pinsDB: `SELECT COUNT(*) FROM thread_pin_context_reads WHERE pin_id NOT IN (SELECT pin_id FROM thread_pins)`,
	} {
		var count int
		if err := db.QueryRow(orphans).Scan(&count); err != nil || count != 0 {
			t.Errorf("rows left without their parent = %d, err %v", count, err)
		}
	}
	// One approval covers one request.
	if status, _ := approveDeletion(api, request.ID, password); status != http.StatusBadRequest {
		t.Errorf("second approval of a completed request = %d, want a refusal", status)
	}

	// Nothing of the thread is left in any file, including the write-ahead
	// logs. The catalog file is the one exception until it is compacted: a
	// search index only marks a message deleted and keeps its words, and an
	// ordinary earlier write can leave a stale copy of a row in unused space.
	catalogFile := filepath.Join(data, "history.sqlite")
	if found := filesHoldingAny(t, root, doomedMarkers, catalogFile); len(found) != 0 {
		t.Errorf("deleted thread's text is still on disk: %v", found)
	}
	// The documented compaction clears both. Nothing is left after it.
	compactor, err := sql.Open("sqlite", "file:"+catalogFile+"?_pragma=busy_timeout(5000)")
	if err != nil {
		t.Fatal(err)
	}
	for _, statement := range []string{
		`INSERT INTO conversation_search_literal_fts(conversation_search_literal_fts) VALUES('optimize')`,
		`INSERT INTO conversation_search_terms_fts(conversation_search_terms_fts) VALUES('optimize')`,
		`INSERT INTO conversation_search_literal_fts(conversation_search_literal_fts) VALUES('optimize')`,
		`INSERT INTO conversation_search_terms_fts(conversation_search_terms_fts) VALUES('optimize')`,
		`VACUUM`,
		`PRAGMA wal_checkpoint(TRUNCATE)`,
	} {
		if _, err := compactor.Exec(statement); err != nil {
			t.Fatal(err)
		}
	}
	compactor.Close()
	if found := filesHoldingAny(t, root, doomedMarkers); len(found) != 0 {
		t.Errorf("deleted thread's text is still on disk after compaction: %v", found)
	}
	// Nano no longer serves it.
	if hits := searchDeletionWord(t, s, "zqdoomedanswer"); len(hits) != 0 {
		t.Errorf("search still finds the deleted thread: %v", hits)
	}
	if _, err := s.catalog.Service.LoadThread(ctx, threadIDs[doomed]); !errors.Is(err, threadindex.ErrCatalogThreadNotFound) {
		t.Errorf("deleted thread still loads: %v", err)
	}
	if _, ok := s.agentExecutions.Session(hostedDoomed.ID); ok {
		t.Error("deleted thread's hosted record is still in memory")
	}
	if status, _ := requestDeletion(t, api, doomed); status != http.StatusNotFound {
		t.Errorf("a request for the deleted thread = %d, want not found", status)
	}

	// The next full sweep does not bring it back. A new thread proves the
	// sweep ran.
	writeDeletionTranscript(t, filepath.Join(project, sentinel+".jsonl"), sentinel, old, "zqsentinelprompt question", "zqsentinelanswer reply")
	s.catalog.RequestRefresh()
	listed := waitForDeletionThreads(t, s, bystander, running, sentinel, sharedA, sharedB, strayHome, strayKept)
	if len(listed) != 7 {
		t.Errorf("threads after the next sweep = %v, want only the seven that were never deleted", listed)
	}
	if found := filesHoldingAny(t, claude, []string{"zqsharedsubagent", "zqstrayjournal", "zqstrayanswer"}); len(found) != 3 {
		t.Errorf("a refused request removed files of a session that stays: only %v are left", found)
	}

	// The bystander is exactly as it was: same rows in every store, same files.
	_, bystanderAfter := requestDeletion(t, api, bystander)
	if !reflect.DeepEqual(bystanderAfter.Preview.Rows, bystanderBefore.Preview.Rows) || !reflect.DeepEqual(bystanderAfter.Preview.Files, bystanderBefore.Preview.Files) {
		t.Errorf("bystander changed: rows %v -> %v, files %v -> %v", bystanderBefore.Preview.Rows, bystanderAfter.Preview.Rows, bystanderBefore.Preview.Files, bystanderAfter.Preview.Files)
	}
	if hits := searchDeletionWord(t, s, "zqbystanderanswer"); len(hits) != 1 {
		t.Errorf("bystander search hits = %d, want 1", len(hits))
	}
	kept := []string{"zqbystanderprompt", "zqbystanderoperation", "zqbystanderfeedback", "zqbystanderheartbeat", "zqbystanderpin", "zqbystanderspool", "zqbystandername", "zqkeptmail"}
	if found := filesHoldingAny(t, root, kept); len(found) != len(kept) {
		t.Errorf("bystander text left on disk = %v, want all of %v", found, kept)
	}

	// A deletion that stopped after the hosted store was done can no longer
	// tie its hosted id to the thread. Its started line in the record does,
	// so running it again by the same id finishes it.
	hostedSentinel := createIdentityHosted(t, s.agentExecutions, "claude", sentinel)
	if err := threaddelete.AppendRecord(filepath.Join(data, threaddelete.RecordFileName), threaddelete.Record{
		Event: threaddelete.EventStarted, DeletionID: "del_interrupted", Thread: hostedSentinel.ID,
		Target: threaddelete.Target{HostedIDs: []string{hostedSentinel.ID}, NativeIDs: []string{sentinel}, CatalogIDs: []string{listed[sentinel]}},
	}); err != nil {
		t.Fatal(err)
	}
	if _, err := s.hostedController().DestroyRecord(hostedSentinel, "operator"); err != nil {
		t.Fatal(err)
	}
	status, resumed := requestDeletion(t, api, hostedSentinel.ID)
	if status != http.StatusCreated || !resumed.Preview.Unfinished || len(resumed.Preview.Rows["catalog"]) == 0 {
		t.Fatalf("interrupted deletion request = %d unfinished=%v rows=%v", status, resumed.Preview.Unfinished, resumed.Preview.Rows)
	}
	if status, body := approveDeletion(api, resumed.ID, password); status != http.StatusSeeOther {
		t.Fatalf("approval of the interrupted deletion = %d %s", status, body)
	}
	waitForDeletionDone(t, api, resumed.ID)
	if found := filesHoldingAny(t, claude, []string{"zqsentinelprompt"}); len(found) != 0 {
		t.Error("the finished deletion left the thread's transcript file")
	}
	if status, _ := requestDeletion(t, api, hostedSentinel.ID); status != http.StatusNotFound {
		t.Errorf("a request after the finished deletion = %d, want not found", status)
	}

	// The record names the deletion by id and count only; the byte scan above
	// already proved it holds none of the thread's text or its name.
	record, err := os.ReadFile(filepath.Join(data, "thread-deletes.jsonl"))
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Contains(record, []byte(`"event":"completed"`)) || !bytes.Contains(record, []byte(doomed)) {
		t.Errorf("deletion record = %s", record)
	}
}

// requestDeletion files a deletion request the way an agent does.
func requestDeletion(t *testing.T, api http.Handler, thread string) (int, threadDeletionView) {
	t.Helper()
	request := httptest.NewRequest(http.MethodPost, "http://127.0.0.1:7690/api/v1/thread-deletions", strings.NewReader(fmt.Sprintf(`{"thread":%q}`, thread)))
	response := httptest.NewRecorder()
	api.ServeHTTP(response, request)
	var view threadDeletionView
	if response.Code == http.StatusCreated {
		if err := json.Unmarshal(response.Body.Bytes(), &view); err != nil {
			t.Fatal(err)
		}
	}
	return response.Code, view
}

// approveDeletion submits the operator's approval form.
func approveDeletion(api http.Handler, id, password string) (int, string) {
	request := httptest.NewRequest(http.MethodPost, "http://127.0.0.1:7690/thread-deletions/"+id+"/approve", strings.NewReader(url.Values{"password": {password}}.Encode()))
	request.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	request.Header.Set("Origin", "http://127.0.0.1:7690")
	response := httptest.NewRecorder()
	api.ServeHTTP(response, request)
	return response.Code, response.Body.String()
}

func readDeletion(t *testing.T, api http.Handler, id string) threadDeletionView {
	t.Helper()
	response := httptest.NewRecorder()
	api.ServeHTTP(response, httptest.NewRequest(http.MethodGet, "http://127.0.0.1:7690/api/v1/thread-deletions/"+id, nil))
	var view threadDeletionView
	if err := json.Unmarshal(response.Body.Bytes(), &view); err != nil || response.Code != http.StatusOK {
		t.Fatalf("read deletion %s = %d %s", id, response.Code, response.Body.String())
	}
	return view
}

func waitForDeletionDone(t *testing.T, api http.Handler, id string) threadDeletionView {
	t.Helper()
	var view threadDeletionView
	waitForDeletion(t, "the approved deletion to finish", func() bool {
		view = readDeletion(t, api, id)
		if view.Error != "" {
			t.Fatalf("deletion stopped: %s", view.Error)
		}
		return view.Status == "completed"
	})
	return view
}

func deletionUserRow(native, timestamp, prompt string) string {
	return fmt.Sprintf("{\"type\":\"user\",\"sessionId\":%q,\"timestamp\":%q,\"cwd\":\"/workspace/synthetic\",\"message\":{\"role\":\"user\",\"content\":%q}}\n", native, timestamp, prompt)
}

func writeDeletionTranscript(t *testing.T, path, native, timestamp, prompt, answer string) {
	t.Helper()
	writeDeletionFile(t, path, deletionUserRow(native, timestamp, prompt)+
		fmt.Sprintf("{\"type\":\"assistant\",\"sessionId\":%q,\"timestamp\":%q,\"message\":{\"role\":\"assistant\",\"model\":\"claude-test\",\"content\":[{\"type\":\"text\",\"text\":%q}]}}\n", native, timestamp, answer))
}

func writeDeletionFile(t *testing.T, path, content string) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte(content), 0o600); err != nil {
		t.Fatal(err)
	}
}

func waitForDeletion(t *testing.T, what string, ready func() bool) {
	t.Helper()
	deadline := time.Now().Add(20 * time.Second)
	for time.Now().Before(deadline) {
		if ready() {
			return
		}
		time.Sleep(20 * time.Millisecond)
	}
	t.Fatalf("timed out waiting for %s", what)
}

// waitForDeletionThreads waits until every native id is a listed main thread
// and returns the main threads listed, by native id.
func waitForDeletionThreads(t *testing.T, s *server, natives ...string) map[string]string {
	t.Helper()
	ids := map[string]string{}
	waitForDeletion(t, fmt.Sprintf("threads %v", natives), func() bool {
		page, err := s.catalog.Service.ListThreads(context.Background(), threadindex.ListQuery{Archived: "include", Limit: 50})
		if err != nil {
			return false
		}
		ids = map[string]string{}
		for _, item := range page.Items {
			ids[item.NativeID] = item.ID
		}
		for _, native := range natives {
			if ids[native] == "" {
				return false
			}
		}
		return true
	})
	return ids
}

func searchDeletionWord(t *testing.T, s *server, word string) []history.ConversationSearchItem {
	t.Helper()
	page, err := s.catalog.SearchConversationItems(context.Background(), history.ConversationSearchQuery{Query: word, Mode: history.ConversationSearchTerms, Limit: 10})
	if err != nil {
		return nil
	}
	return page.Items
}

// filesHoldingAny reads every file under root, but for those in except, and
// returns the words found in at least one of them.
func filesHoldingAny(t *testing.T, root string, words []string, except ...string) []string {
	t.Helper()
	found := map[string]bool{}
	err := filepath.WalkDir(root, func(path string, entry fs.DirEntry, err error) error {
		if err != nil || !entry.Type().IsRegular() || slices.Contains(except, path) {
			return err
		}
		content, err := os.ReadFile(path)
		if err != nil {
			return err
		}
		for _, word := range words {
			if bytes.Contains(content, []byte(word)) {
				found[word] = true
			}
		}
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	var names []string
	for _, word := range words {
		if found[word] {
			names = append(names, word)
		}
	}
	return names
}
