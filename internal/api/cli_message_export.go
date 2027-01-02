package api

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"strconv"
	"time"

	"go.kenn.io/msgvault/internal/api/apiwire"
	"go.kenn.io/msgvault/internal/export"
	"go.kenn.io/msgvault/internal/store"
)

// remoteExportConcurrency limits the exports of remote clients. An export holds
// one of the four SQLite connections until its client has read all of it.
const remoteExportConcurrency = 1

// exportStallLimit ends an export when its client stops reading for this long.
const exportStallLimit = time.Minute

// progressWriter gives each write its own deadline, so that a stream can take as
// long as it needs while the client keeps reading.
type progressWriter struct {
	w          io.Writer
	controller *http.ResponseController
}

func (p *progressWriter) Write(data []byte) (int, error) {
	_ = p.controller.SetWriteDeadline(time.Now().Add(exportStallLimit))
	n, err := p.w.Write(data)
	if err != nil {
		return n, fmt.Errorf("write message export: %w", err)
	}
	return n, nil
}

// finish sends the rest and removes the deadline, which would otherwise apply to
// the next response on the same connection.
func (p *progressWriter) finish() {
	if p.controller.Flush() == nil {
		_ = p.controller.SetWriteDeadline(time.Time{})
	}
}

// MessageExporter streams the msgvault-message-export/1 JSONL contract.
type MessageExporter interface {
	OpenMessageExport(ctx context.Context, request export.MessagesRequest) (*export.MessagesExport, error)
}

// handleCLIMessageExport streams export-messages output. Validation and
// source resolution finish before the first byte, so they return HTTP errors;
// a failure while streaming leaves the stream without its completion record.
func (s *Server) handleCLIMessageExport(w http.ResponseWriter, r *http.Request) {
	var open func(context.Context, export.MessagesRequest) (*export.MessagesExport, error)
	switch st := s.store.(type) {
	case *store.Store:
		// An embedded archive passes its native store.
		open = func(ctx context.Context, request export.MessagesRequest) (*export.MessagesExport, error) {
			return export.OpenMessages(ctx, st, request)
		}
	case MessageExporter:
		open = st.OpenMessageExport
	default:
		apiwire.WriteError(w, http.StatusServiceUnavailable, "message_export_unavailable", "Message export is not available for this archive")
		return
	}
	values := r.URL.Query()
	var personID *int64
	if raw := values.Get("person_id"); raw != "" {
		id, err := strconv.ParseInt(raw, 10, 64)
		if err != nil || id <= 0 {
			apiwire.WriteError(w, http.StatusBadRequest, "invalid_request", "query parameter \"person_id\" must be a positive integer")
			return
		}
		personID = &id
	}
	request, err := export.ParseMessagesRequest(values.Get("start"), values.Get("end"), values["message_type"], values["source"], personID)
	if err != nil {
		apiwire.WriteError(w, http.StatusBadRequest, "invalid_request", err.Error())
		return
	}
	if agentReadScoped(r) {
		request.Scope = agentReadSourceIDs(r)
	}
	if s.remoteClientRequest(r) {
		release, ok := s.acquireRouteSlot(w, r, s.messageExportSlots, "message_export_busy", "Another message export is running; retry later")
		if !ok {
			return
		}
		defer release()
	}
	messages, err := open(r.Context(), request)
	if err != nil {
		if errors.Is(err, export.ErrMessageSourceNotFound) {
			apiwire.WriteError(w, http.StatusNotFound, "source_not_found", err.Error())
			return
		}
		if errors.Is(err, store.ErrPersonNotFound) {
			apiwire.WriteError(w, http.StatusNotFound, "person_not_found", "Person profile not found")
			return
		}
		s.logger.Error("open message export", "error", err)
		apiwire.WriteError(w, http.StatusInternalServerError, "internal_error", err.Error())
		return
	}
	defer messages.Close()
	// The stream reads from the scoped snapshot after its header is written.
	holdReadSnapshot(r)
	var out io.Writer = w
	if s.remoteClientRequest(r) || agentReadScoped(r) {
		stream := &progressWriter{w: w, controller: http.NewResponseController(w)}
		defer stream.finish()
		out = stream
	}
	w.Header().Set("Content-Type", "application/x-ndjson")
	w.WriteHeader(http.StatusOK)
	if err := messages.Write(out, s.daemonVersion); err != nil {
		s.logger.Warn("message export stream ended early", "error", err)
	}
}
