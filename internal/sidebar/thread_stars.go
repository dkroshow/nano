package sidebar

import (
	"encoding/json"
	"errors"
	"net/http"
	"net/url"
	"strings"

	hostedstore "github.com/dkroshow/nano/internal/hosted/store"
	"github.com/dkroshow/nano/internal/httpapi"
	"github.com/dkroshow/nano/internal/sessions"
	"github.com/dkroshow/nano/internal/threadindex"
)

// StarThread applies the current operator-owned star to a response row.
func (s *Controller) StarThread(thread *Thread) {
	if s == nil || s.threadStars == nil || thread == nil {
		return
	}
	thread.Starred = s.threadStars.threadStarred(thread.Provider, thread.NativeID, thread.HostedThreadID)
}

// starIdentity is the id a new star is stored under: the provider-native id,
// or, while a hosted thread has none yet, its hosted id. A fresh Claude thread
// learns its real id only with its first turn, and its provisional handle is
// retired then; the hosted id never changes, so the star holds across it.
func starIdentity(thread Thread) string {
	native := strings.TrimSpace(thread.NativeID)
	if native != "" && !hostedstore.NativeThreadIDProvisional(thread.Provider, native) {
		return native
	}
	return strings.TrimSpace(thread.HostedThreadID)
}

func (s *Controller) attachStarredOverlay(threads []Thread) {
	for i := range threads {
		s.StarThread(&threads[i])
	}
}

func (s *Controller) attachStarredOnSessions(summaries []sessions.Summary) {
	if s == nil || s.threadStars == nil {
		return
	}
	for i := range summaries {
		summaries[i].Starred = s.threadStars.threadStarred(summaries[i].Provider, summaries[i].ThreadID, summaries[i].HostedThreadID)
	}
}

// HandleThreadStarred persists a star change and updates connected browsers.
func (s *Controller) HandleThreadStarred(w http.ResponseWriter, r *http.Request, rawID string) {
	w.Header().Set("Cache-Control", "private, no-store")
	if s.threadStars == nil {
		httpapi.WriteError(w, http.StatusServiceUnavailable, "stars_unavailable", "Thread stars store unavailable")
		return
	}
	thread, ok := s.liveMemoryThread(rawID)
	if !ok {
		if thread, ok = s.resolveCatalogThread(w, r, rawID); !ok {
			return
		}
	}
	var payload struct {
		Starred *bool `json:"starred"`
	}
	body := http.MaxBytesReader(w, r.Body, threadindex.MaxThreadNameRequestBytes)
	if err := json.NewDecoder(body).Decode(&payload); err != nil || payload.Starred == nil {
		httpapi.WriteError(w, http.StatusBadRequest, "invalid_starred", `Request body must be {"starred": true} or {"starred": false}`)
		return
	}
	// The overlay names a saved row's hosted id, which a star taken before the
	// first turn is stored under; unstarring must see it to clear that star.
	s.AttachRuntimeOverlay(&thread)
	if err := s.threadStars.setThreadStarred(thread, *payload.Starred); err != nil {
		if errors.Is(err, errStarIdentityMissing) {
			httpapi.WriteError(w, http.StatusConflict, "star_identity_missing", "Thread has no provider-native id to star yet")
			return
		}
		httpapi.WriteError(w, http.StatusInternalServerError, "star_error", "Thread star update failed")
		return
	}
	s.StarThread(&thread)
	sidebarCurrent := s != nil && s.applyStar(thread, *payload.Starred)
	// Open browsers on every device share this SQLite file through this
	// Controller. Nudge them to refetch so a pin on the laptop is not stuck in
	// the iPad's in-memory snapshot until a hard refresh.
	s.PublishRuntimeDelta(true, sidebarCurrent)
	threadindex.WriteCatalogJSON(w, http.StatusOK, thread)
}

// liveMemoryThread finds the live session a sidebar memory row names
// (MemoryThreadRow): a thread with no saved row yet, which the catalog cannot
// resolve.
func (s *Controller) liveMemoryThread(rawID string) (Thread, bool) {
	sessionID, ok := strings.CutPrefix(rawID, memoryThreadIDPrefix)
	if !ok || sessionID == "" {
		return Thread{}, false
	}
	for _, sess := range s.volatileSessionSummaries() {
		if sess.ID == sessionID {
			return MemoryThreadRow(sess), true
		}
	}
	return Thread{}, false
}

// resolveCatalogThread loads the catalog row a thread route names, or writes
// the error response and reports false.
func (s *Controller) resolveCatalogThread(w http.ResponseWriter, r *http.Request, rawID string) (Thread, bool) {
	if s.catalog == nil {
		httpapi.WriteError(w, http.StatusServiceUnavailable, "catalog_unavailable", "Thread catalog unavailable")
		return Thread{}, false
	}
	if rawID == "" || strings.Contains(rawID, "/") {
		httpapi.WriteError(w, http.StatusNotFound, "thread_not_found", "Thread not found")
		return Thread{}, false
	}
	reference, err := url.PathUnescape(rawID)
	if err != nil || strings.TrimSpace(reference) == "" {
		httpapi.WriteError(w, http.StatusBadRequest, "invalid_thread_id", "Invalid thread id")
		return Thread{}, false
	}
	id, err := threadindex.ResolveReference(r.Context(), s.catalog, reference)
	if err != nil {
		threadindex.WriteThreadReferenceError(w, err)
		return Thread{}, false
	}
	saved, err := s.catalog.LoadThread(r.Context(), id)
	if err != nil {
		threadindex.WriteCatalogBackendError(w, err)
		return Thread{}, false
	}
	return Thread{Thread: saved}, true
}
