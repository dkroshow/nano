package app

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"html/template"
	"log"
	"net/http"
	"sort"
	"strconv"
	"time"

	"github.com/dkroshow/nano/internal/history"
	"github.com/dkroshow/nano/internal/httpapi"
	"github.com/dkroshow/nano/internal/httpapi/remoteauth"
	"github.com/dkroshow/nano/internal/threaddelete"
	"github.com/dkroshow/nano/internal/threadindex"
)

// A permanent thread deletion is asked for and approved in two steps. Any
// agent may file a request; that only counts what would go. The deletion runs
// when the operator approves that one request with the Nano password, which
// no agent is given.

const threadDeletionRunning = "running"

// threadDeletionView is one request as the API serves it: ids, times and
// counts, never a name or message text.
type threadDeletionView struct {
	ID          string `json:"id"`
	Status      string `json:"status"`
	Thread      string `json:"thread"`
	RequestedAt string `json:"requestedAt"`
	ExpiresAt   string `json:"expiresAt,omitempty"`
	// ApprovalPage is where the operator approves the request.
	ApprovalPage string `json:"approvalPage"`
	// Preview is what the deletion would remove now; a pending request has one.
	Preview *threadDeletePreview `json:"preview,omitempty"`
	// ChangedSinceRequest means the thread no longer matches what was counted
	// when the request was filed; such a request cannot be approved.
	ChangedSinceRequest bool                        `json:"changedSinceRequest,omitempty"`
	RequestedRows       map[string]map[string]int64 `json:"requestedRows,omitempty"`
	RequestedFiles      map[string]int64            `json:"requestedFiles,omitempty"`
	RemovedRows         map[string]map[string]int64 `json:"removedRows,omitempty"`
	RemovedFiles        map[string]int64            `json:"removedFiles,omitempty"`
	CompletedAt         string                      `json:"completedAt,omitempty"`
	// LogsNotReset names stores whose write-ahead log still held old page
	// images when the deletion finished; it is overwritten as they write on.
	LogsNotReset []string `json:"logsNotReset,omitempty"`
	// Error is why the last run of this request stopped, while Nano remembers.
	Error string `json:"error,omitempty"`
}

func (s *server) threadDeletionRequests() ([]threaddelete.Request, error) {
	return threaddelete.Requests(s.threadDeletes.recordPath, time.Now())
}

func (s *server) threadDeletionRequest(id string) (threaddelete.Request, bool, error) {
	requests, err := s.threadDeletionRequests()
	if err != nil {
		return threaddelete.Request{}, false, err
	}
	for _, request := range requests {
		if request.ID == id {
			return request, true, nil
		}
	}
	return threaddelete.Request{}, false, nil
}

// threadDeletionView folds a request with what this process knows of it. A
// pending request also gets a fresh preview when live is set.
func (s *server) threadDeletionView(ctx context.Context, request threaddelete.Request, live bool) threadDeletionView {
	view := threadDeletionView{
		ID: request.ID, Status: request.Status, Thread: request.Requested.Thread,
		RequestedAt:   request.Requested.At,
		ApprovalPage:  "/thread-deletions/" + request.ID,
		RequestedRows: request.Requested.Rows, RequestedFiles: request.Requested.Files,
	}
	s.threadDeletes.stateMu.Lock()
	if s.threadDeletes.inFlight[request.ID] && request.Status != threaddelete.RequestCompleted {
		view.Status = threadDeletionRunning
	}
	view.Error = s.threadDeletes.failures[request.ID]
	s.threadDeletes.stateMu.Unlock()
	if request.Completed != nil {
		view.RemovedRows, view.RemovedFiles, view.CompletedAt = request.Completed.Rows, request.Completed.Files, request.Completed.At
		view.LogsNotReset = request.Completed.LogsNotReset
	}
	if view.Status != threaddelete.RequestPending {
		return view
	}
	view.ExpiresAt = request.RequestedAt.Add(threaddelete.RequestLifetime).UTC().Format(time.RFC3339)
	if !live {
		return view
	}
	plan, err := s.planThreadDeletion(ctx, request.Requested.Thread)
	if err != nil {
		view.ChangedSinceRequest = true
		return view
	}
	view.Preview = &plan.preview
	view.ChangedSinceRequest = plan.preview.Fingerprint != request.Requested.Fingerprint
	return view
}

func writeThreadDeletionError(w http.ResponseWriter, err error) {
	var running threadDeleteRunningError
	var limited remoteauth.TooManyAttemptsError
	switch {
	case errors.Is(err, errThreadDeleteNotFound):
		httpapi.WriteHTTPError(w, err.Error(), http.StatusNotFound)
	case errors.Is(err, errThreadDeleteUnavailable):
		httpapi.WriteHTTPError(w, err.Error(), http.StatusServiceUnavailable)
	case errors.Is(err, errThreadDeleteChanged), errors.As(err, &running), errors.Is(err, errThreadDeletionNotPending),
		errors.Is(err, history.ErrThreadDeletionSharedFile):
		httpapi.WriteHTTPError(w, err.Error(), http.StatusConflict)
	case errors.Is(err, remoteauth.ErrWrongPassword):
		httpapi.WriteHTTPError(w, err.Error(), http.StatusUnauthorized)
	case errors.Is(err, remoteauth.ErrNoPassword):
		httpapi.WriteHTTPError(w, "set a Nano password at http://127.0.0.1:7690/security before approving a deletion", http.StatusPreconditionFailed)
	case errors.As(err, &limited):
		httpapi.WriteHTTPError(w, err.Error(), http.StatusTooManyRequests)
	default:
		httpapi.WriteHTTPError(w, err.Error(), http.StatusInternalServerError)
	}
}

// handleThreadDeletionCreate files a request: it counts what deleting the
// thread would remove and holds that for the operator. It deletes nothing.
func (s *server) handleThreadDeletionCreate(w http.ResponseWriter, r *http.Request) {
	var body struct {
		Thread string `json:"thread"`
	}
	if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, 16<<10)).Decode(&body); err != nil {
		httpapi.WriteHTTPError(w, `body must be {"thread":"<exact thread id>"}`, http.StatusBadRequest)
		return
	}
	plan, err := s.planThreadDeletion(r.Context(), body.Thread)
	if err != nil {
		writeThreadDeletionError(w, err)
		return
	}
	token := make([]byte, 12)
	if _, err := rand.Read(token); err != nil {
		httpapi.WriteHTTPError(w, err.Error(), http.StatusInternalServerError)
		return
	}
	record := threaddelete.Record{
		Event: threaddelete.EventRequested, DeletionID: "del_" + hex.EncodeToString(token), Thread: plan.preview.Thread,
		Target: plan.preview.Target, Rows: plan.preview.Rows, Files: plan.preview.Files,
		Fingerprint: plan.preview.Fingerprint,
	}
	if err := threaddelete.AppendRecord(s.threadDeletes.recordPath, record); err != nil {
		httpapi.WriteHTTPError(w, err.Error(), http.StatusInternalServerError)
		return
	}
	request, _, err := s.threadDeletionRequest(record.DeletionID)
	if err != nil {
		httpapi.WriteHTTPError(w, err.Error(), http.StatusInternalServerError)
		return
	}
	view := s.threadDeletionView(r.Context(), request, false)
	view.Preview = &plan.preview
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(http.StatusCreated)
	_ = json.NewEncoder(w).Encode(view)
}

func (s *server) handleThreadDeletionRead(w http.ResponseWriter, r *http.Request) {
	request, ok, err := s.threadDeletionRequest(r.PathValue("deletionId"))
	if err != nil {
		httpapi.WriteHTTPError(w, err.Error(), http.StatusInternalServerError)
		return
	}
	if !ok {
		httpapi.WriteNotFound(w)
		return
	}
	httpapi.WriteJSON(w, s.threadDeletionView(r.Context(), request, true))
}

var errThreadDeletionNotPending = errors.New("this request is not waiting for approval")

// approveThreadDeletion confirms the operator and starts the one request it
// names. The deletion runs behind the reply, one at a time, and the request's
// status reports the result.
func (s *server) approveThreadDeletion(ctx context.Context, id, password string) error {
	request, ok, err := s.threadDeletionRequest(id)
	if err != nil {
		return err
	}
	if !ok {
		return errThreadDeleteNotFound
	}
	s.threadDeletes.stateMu.Lock()
	queued := s.threadDeletes.inFlight[id]
	s.threadDeletes.stateMu.Unlock()
	if request.Status != threaddelete.RequestPending || queued {
		return errThreadDeletionNotPending
	}
	if s.threadDeletes.confirmOperator == nil {
		return errThreadDeleteUnavailable
	}
	if err := s.threadDeletes.confirmOperator(password); err != nil {
		return err
	}
	// Refuse now what the run would refuse, so the operator hears it at once.
	plan, err := s.planThreadDeletion(ctx, request.Requested.Thread)
	if err != nil {
		return err
	}
	if plan.preview.Running != "" {
		return threadDeleteRunningError{plan.preview.Running}
	}
	if plan.preview.Fingerprint != request.Requested.Fingerprint {
		return errThreadDeleteChanged
	}
	s.threadDeletes.stateMu.Lock()
	if s.threadDeletes.inFlight == nil {
		s.threadDeletes.inFlight, s.threadDeletes.failures = map[string]bool{}, map[string]string{}
	}
	if s.threadDeletes.inFlight[id] {
		s.threadDeletes.stateMu.Unlock()
		return errThreadDeletionNotPending
	}
	s.threadDeletes.inFlight[id] = true
	delete(s.threadDeletes.failures, id)
	s.threadDeletes.stateMu.Unlock()
	go func() {
		s.threadDeletes.mu.Lock()
		defer s.threadDeletes.mu.Unlock()
		err := s.runThreadDeletion(context.Background(), id, request.Requested.Thread, request.Requested.Fingerprint)
		s.threadDeletes.stateMu.Lock()
		delete(s.threadDeletes.inFlight, id)
		if err != nil {
			s.threadDeletes.failures[id] = err.Error()
		}
		s.threadDeletes.stateMu.Unlock()
		if err != nil {
			log.Printf("thread deletion %s stopped: %v", id, err)
		}
	}()
	return nil
}

// threadDeletionPage is what the operator's approval page shows. The thread's
// name is read when the page is drawn and is stored nowhere by the deletion.
type threadDeletionPage struct {
	View threadDeletionView
	// Name and Facts identify the thread to the operator. An agent can rename
	// a thread, so the page also shows what a rename does not change.
	Name       string
	Facts      []threadDeletionPageFact
	Stores     []threadDeletionPageStore
	Files      []threadDeletionPageCount
	Kept       []keptThread
	KeptRows   []threadDeletionPageCount
	Subagents  int
	Running    string
	Error      string
	CanApprove bool
	Refresh    bool
}

type threadDeletionPageStore struct {
	Name string
	Rows int64
}

type threadDeletionPageCount struct {
	Label string
	Count int64
}

type threadDeletionPageFact struct{ Label, Value string }

var threadDeletionFileLabels = map[string]string{
	threadindex.DeletionProviderFiles: "Transcript files in the provider's folder",
	threadindex.DeletionNameRecords:   "Name records",
	threadDeleteSpoolFiles:            "Claude spool files",
}

var threadDeletionKeptLabels = map[string]string{
	threadDeleteKeptPrompts: "Prompts it sent to other threads",
	threadDeleteKeptMail:    "Mail it sent to other threads",
}

func pageCounts(counts map[string]int64, labels map[string]string) []threadDeletionPageCount {
	var rows []threadDeletionPageCount
	for key, count := range counts {
		label := labels[key]
		if label == "" {
			label = key
		}
		rows = append(rows, threadDeletionPageCount{Label: label, Count: count})
	}
	sort.Slice(rows, func(i, j int) bool { return rows[i].Label < rows[j].Label })
	return rows
}

func (s *server) renderThreadDeletionPage(w http.ResponseWriter, r *http.Request, status int, message string) {
	request, ok, err := s.threadDeletionRequest(r.PathValue("deletionId"))
	if err != nil {
		httpapi.WriteHTTPError(w, err.Error(), http.StatusInternalServerError)
		return
	}
	if !ok {
		httpapi.WriteNotFound(w)
		return
	}
	view := s.threadDeletionView(r.Context(), request, true)
	page := threadDeletionPage{View: view, Error: message, Refresh: view.Status == threadDeletionRunning}
	if page.Error == "" {
		page.Error = view.Error
	}
	rows, files := view.RequestedRows, view.RequestedFiles
	if view.Status == threaddelete.RequestCompleted {
		rows, files = view.RemovedRows, view.RemovedFiles
	}
	if view.Preview != nil {
		rows, files = view.Preview.Rows, view.Preview.Files
		page.Kept, page.KeptRows = view.Preview.KeptThreads, pageCounts(view.Preview.KeptRows, threadDeletionKeptLabels)
		page.Subagents, page.Running = view.Preview.SubagentThreads, view.Preview.Running
		page.CanApprove = !view.ChangedSinceRequest && page.Running == ""
		for _, id := range view.Preview.Target.CatalogIDs {
			thread, err := s.catalog.Service.LoadThread(r.Context(), id)
			if err != nil || thread.Kind != "main" {
				continue
			}
			if thread.Name != nil {
				page.Name = thread.Name.Value
			} else if thread.Title != nil {
				page.Name = *thread.Title
			}
			fact := func(label string, value *string) {
				if value != nil && *value != "" {
					page.Facts = append(page.Facts, threadDeletionPageFact{label, *value})
				}
			}
			fact("Provider", &thread.Provider)
			fact("Working folder", thread.Metadata.CWD.Value)
			fact("Started", thread.CreatedAt)
			fact("Last activity", thread.UpdatedAt)
			items := strconv.FormatInt(rows[threadDeleteStoreCatalog]["conversation_items"], 10)
			fact("Transcript items", &items)
			break
		}
	}
	for store, tables := range rows {
		var total int64
		for _, count := range tables {
			total += count
		}
		page.Stores = append(page.Stores, threadDeletionPageStore{Name: store, Rows: total})
	}
	sort.Slice(page.Stores, func(i, j int) bool { return page.Stores[i].Name < page.Stores[j].Name })
	page.Files = pageCounts(files, threadDeletionFileLabels)
	remoteauth.SetPageHeaders(w)
	w.WriteHeader(status)
	_ = threadDeletionTemplate.Execute(w, page)
}

func (s *server) handleThreadDeletionPage(w http.ResponseWriter, r *http.Request) {
	s.renderThreadDeletionPage(w, r, http.StatusOK, "")
}

func (s *server) handleThreadDeletionPageApprove(w http.ResponseWriter, r *http.Request) {
	r.Body = http.MaxBytesReader(w, r.Body, 16<<10)
	if err := r.ParseForm(); err != nil {
		httpapi.WriteHTTPError(w, "invalid approval form", http.StatusBadRequest)
		return
	}
	id := r.PathValue("deletionId")
	if err := s.approveThreadDeletion(r.Context(), id, r.FormValue("password")); err != nil {
		if errors.Is(err, errThreadDeleteNotFound) {
			httpapi.WriteNotFound(w)
			return
		}
		s.renderThreadDeletionPage(w, r, http.StatusBadRequest, err.Error())
		return
	}
	http.Redirect(w, r, "/thread-deletions/"+id, http.StatusSeeOther)
}

var threadDeletionTemplate = template.Must(template.New("thread-deletion").Parse(`<!doctype html><html lang="en"><head><meta charset="utf-8"><meta name="viewport" content="width=device-width,initial-scale=1">{{if .Refresh}}<meta http-equiv="refresh" content="3">{{end}}<title>Delete a thread for good</title><style>
:root{color-scheme:dark;font-family:Inter,ui-sans-serif,-apple-system,BlinkMacSystemFont,"Segoe UI",sans-serif;background:#090b0f;color:#eef0f4}*{box-sizing:border-box}body{margin:0;padding:28px;display:grid;place-items:start center}main{width:min(100%,680px);background:#13161d;border:1px solid #2a303c;border-radius:18px;padding:28px}h1{font-size:24px;margin:0 0 8px}h2{font-size:15px;margin:24px 0 8px}p{color:#aeb5c2;line-height:1.5;margin:0 0 8px}code{font-size:12px;color:#d7ff64;overflow-wrap:anywhere}table{width:100%;border-collapse:collapse}td{padding:6px 0;border-top:1px solid #2a303c;font-size:14px}td:last-child{text-align:right}label{display:block;font-size:13px;margin:16px 0 6px}input{width:100%;border:1px solid #343b48;border-radius:10px;background:#0c0f14;color:#fff;padding:12px 13px;font:inherit}button{border:0;border-radius:10px;background:#ff6b6b;color:#111;padding:12px 16px;font-weight:750;cursor:pointer;margin-top:12px}.notice{padding:11px 13px;border-radius:10px;margin:14px 0;font-size:14px}.bad{background:#3a171b;color:#ffb8bf;border:1px solid #69262d}.good{background:#183223;color:#baf2cc;border:1px solid #28583a}.name{font-size:18px;color:#fff;margin:0 0 4px}
</style></head><body><main>
<h1>Delete a thread for good</h1>
{{if .Name}}<p class="name">{{.Name}}</p>{{end}}
<p>Thread <code>{{.View.Thread}}</code></p>
{{if .Facts}}<table>{{range .Facts}}<tr><td>{{.Label}}</td><td>{{.Value}}</td></tr>{{end}}</table>{{end}}
<p>Request <code>{{.View.ID}}</code>, filed {{.View.RequestedAt}}. Status: <strong>{{.View.Status}}</strong>.</p>
{{if .Error}}<div class="notice bad">{{.Error}}</div>{{end}}
{{if eq .View.Status "completed"}}<div class="notice good">Deleted {{.View.CompletedAt}}. The counts below are what was removed. No search returns its messages; their words leave the database files when the stores are next compacted.</div>{{end}}
{{if eq .View.Status "running"}}<div class="notice good">The deletion is running. This page reloads until it is done.</div>{{end}}
{{if eq .View.Status "expired"}}<div class="notice bad">This request was not approved within 24 hours. File a new one.</div>{{end}}
{{if eq .View.Status "interrupted"}}<div class="notice bad">This deletion stopped part-way. File a new request for the same thread to finish it.</div>{{end}}
{{if .View.ChangedSinceRequest}}<div class="notice bad">The thread changed after this request was filed, so it cannot be approved. File a new one.</div>{{end}}
{{if .Running}}<div class="notice bad">This thread cannot be deleted now: {{.Running}}.</div>{{end}}
<h2>Rows removed, by store</h2>
<table>{{range .Stores}}<tr><td>{{.Name}}</td><td>{{.Rows}}</td></tr>{{else}}<tr><td>None</td><td></td></tr>{{end}}</table>
<h2>Files removed</h2>
<table>{{range .Files}}<tr><td>{{.Label}}</td><td>{{.Count}}</td></tr>{{else}}<tr><td>None</td><td></td></tr>{{end}}</table>
{{if .View.Preview}}
<h2>Deleted with it</h2>
<p>{{.Subagents}} subagent session(s) of this thread.</p>
<h2>Kept</h2>
<table>{{range .Kept}}<tr><td>{{if eq .Relation "fork"}}A fork of this thread{{else}}A thread it launched{{end}}</td><td><code>{{if .NativeThreadID}}{{.NativeThreadID}}{{else}}{{.HostedThreadID}}{{end}}</code></td></tr>{{end}}{{range .KeptRows}}<tr><td>{{.Label}}</td><td>{{.Count}}</td></tr>{{end}}</table>
<p>Other threads keep what this thread sent them, and a fork keeps its copy of the earlier messages.</p>
{{end}}
{{if .CanApprove}}
<form method="post" action="/thread-deletions/{{.View.ID}}/approve">
<label for="password">Nano password. Approving deletes this thread for good; it cannot be undone.</label>
<input id="password" name="password" type="password" autocomplete="off" required>
<button type="submit">Delete this thread for good</button>
</form>
{{end}}
</main></body></html>`))
