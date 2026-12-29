package api

import (
	"context"
	"net/http"
	"net/url"

	"github.com/danielgtaylor/huma/v2"

	"go.kenn.io/msgvault/internal/api/apiwire"
)

const localEmbeddingsEndpointPath = "/api/v1/embeddings/local"

// LocalEmbeddingsController uses the daemon's existing vector runtime and CLI builder.
type LocalEmbeddingsController interface {
	Disable(ctx context.Context) error
	Inspect(ctx context.Context) (LocalEmbeddingsStatus, error)
	Enable(ctx context.Context, report func(LocalEmbeddingsStatus)) error
}

type LocalEmbeddingsStatus struct {
	Host          string `json:"host"`
	Enabled       bool   `json:"enabled"`
	Provider      string `json:"provider"`
	Server        string `json:"server,omitempty"`
	DownloadBytes int64  `json:"download_bytes"`
	Phase         string `json:"phase" enum:"idle,downloading,indexing"`
	DoneBytes     int64  `json:"done_bytes"`
	TotalBytes    int64  `json:"total_bytes"`
	Error         string `json:"error,omitempty"`
	Running       bool   `json:"running,omitempty"`
}

func (s *Server) SetLocalEmbeddings(controller LocalEmbeddingsController) {
	s.importMu.Lock()
	s.localEmbeddings = controller
	s.importMu.Unlock()
}

func registerLocalEmbeddingsRoutes(api huma.API) {
	get := rawAPIV1Operation("getLocalEmbeddings", http.MethodGet, "/embeddings/local", "Get local search setup")
	get.Responses = apiwire.JSONResponsesFor[LocalEmbeddingsStatus](api)
	apiwire.AddErrorResponses(api, get.Responses, http.StatusUnauthorized, http.StatusServiceUnavailable)
	apiwire.RegisterRawRoute(api, get, withServer((*Server).handleGetLocalEmbeddings))
	post := rawAPIV1Operation("enableLocalEmbeddings", http.MethodPost, "/embeddings/local", "Turn on local search")
	post.Responses = apiwire.JSONResponsesFor[LocalEmbeddingsStatus](api, http.StatusAccepted)
	apiwire.AddErrorResponses(api, post.Responses, http.StatusUnauthorized, http.StatusServiceUnavailable)
	apiwire.RegisterRawRoute(api, post, withServer((*Server).handleEnableLocalEmbeddings))
	off := rawAPIV1Operation("disableLocalEmbeddings", http.MethodDelete, "/embeddings/local", "Turn off search by meaning")
	off.Responses = map[string]*huma.Response{"204": {Description: http.StatusText(http.StatusNoContent)}, "default": apiwire.ErrorResponseFor(api)}
	apiwire.AddErrorResponses(api, off.Responses, http.StatusUnauthorized, http.StatusServiceUnavailable)
	apiwire.RegisterRawRoute(api, off, withServer((*Server).handleDisableLocalEmbeddings))
}

func (s *Server) handleDisableLocalEmbeddings(w http.ResponseWriter, r *http.Request) {
	s.importMu.Lock()
	controller := s.localEmbeddings
	if controller == nil || s.importsClosed || s.localDisabling {
		s.importMu.Unlock()
		apiwire.WriteError(w, http.StatusServiceUnavailable, "unavailable", "Search by meaning can't be turned off right now. Try again in a moment.")
		return
	}
	s.localDisabling = true
	done := s.localSetupDone
	if done != nil {
		s.localSetupCancel()
	}
	s.importMu.Unlock()
	defer func() {
		s.importMu.Lock()
		s.localDisabling = false
		s.importMu.Unlock()
	}()
	if done != nil {
		<-done // Let an interrupted model change roll back before saving.
	}
	err := controller.Disable(r.Context())
	if err != nil {
		apiwire.WriteError(w, http.StatusServiceUnavailable, "unavailable", err.Error())
		return
	}
	s.importMu.Lock()
	s.localSetup.Error = ""
	s.importMu.Unlock()
	w.WriteHeader(http.StatusNoContent)
}

func (s *Server) handleGetLocalEmbeddings(w http.ResponseWriter, r *http.Request) {
	s.importMu.Lock()
	controller, progress := s.localEmbeddings, s.localSetup
	running := progress.Running
	s.importMu.Unlock()
	if controller == nil {
		apiwire.WriteError(w, http.StatusServiceUnavailable, "unavailable", "Local search setup is unavailable")
		return
	}
	status, err := controller.Inspect(r.Context())
	if err != nil {
		apiwire.WriteError(w, http.StatusServiceUnavailable, "unavailable", err.Error())
		return
	}

	if running || progress.Error != "" {
		status.Error = progress.Error
	}
	status.Running = running || status.Running
	if running {
		status.Phase, status.DoneBytes, status.TotalBytes = progress.Phase, progress.DoneBytes, progress.TotalBytes
	}
	if isLoopbackAuthority(r.Host, 0) {
		status.Host = ""
	} else {
		status.Host = (&url.URL{Host: r.Host}).Hostname()
	}
	apiwire.WriteJSON(w, http.StatusOK, status)
}

func (s *Server) handleEnableLocalEmbeddings(w http.ResponseWriter, r *http.Request) {
	status, ok := s.startLocalEmbeddings(nil)
	if !ok {
		apiwire.WriteError(w, http.StatusServiceUnavailable, "unavailable", "Local search setup is unavailable")
		return
	}
	apiwire.WriteJSON(w, http.StatusAccepted, status)
}

// StartLocalEmbeddings submits startup work through the same job as Settings.
func (s *Server) StartLocalEmbeddings(work func(context.Context, func(LocalEmbeddingsStatus)) error) {
	s.startLocalEmbeddings(work)
}

func (s *Server) startLocalEmbeddings(work func(context.Context, func(LocalEmbeddingsStatus)) error) (LocalEmbeddingsStatus, bool) {
	s.importMu.Lock()
	defer s.importMu.Unlock()
	if s.localEmbeddings == nil || s.importsClosed || s.localDisabling {
		return LocalEmbeddingsStatus{}, false
	}
	if s.localSetup.Running {
		return s.localSetup, true
	}
	if work == nil {
		work = s.localEmbeddings.Enable
	}
	ctx, cancel := context.WithCancel(s.importContext)
	ok := s.startModelWorkLocked(func(context.Context) {
		report := func(status LocalEmbeddingsStatus) {
			s.importMu.Lock()
			status.Running = true
			s.localSetup = status
			s.importMu.Unlock()
		}
		// Published search components may keep using ctx after setup returns.
		err := work(ctx, report)
		s.importMu.Lock()
		close(s.localSetupDone)
		s.localSetupDone, s.localSetupCancel = nil, nil
		s.localSetup.Running = false
		s.localSetup.Phase = "idle"
		if err != nil {
			s.localSetup.Error = err.Error()
		}
		s.importMu.Unlock()
	})
	if !ok {
		cancel()
		return LocalEmbeddingsStatus{}, false
	}
	s.localSetupDone, s.localSetupCancel = make(chan struct{}), cancel
	s.localSetup = LocalEmbeddingsStatus{Phase: "idle", Running: true}
	return s.localSetup, true
}

// StartPhotoDownload keeps the daemon awake for setup even after the search returns.
func (s *Server) StartPhotoDownload(work func(context.Context)) bool {
	s.importMu.Lock()
	defer s.importMu.Unlock()
	return !s.importsClosed && s.startModelWorkLocked(work)
}

func (s *Server) startModelWorkLocked(work func(context.Context)) bool {
	finishIdle, ok := s.idleTracker.BeginWork()
	if !ok {
		return false
	}
	s.importWG.Go(func() {
		defer finishIdle()
		work(s.importContext)
	})
	return true
}
