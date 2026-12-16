package api

import (
	"net/http"
	"net/url"

	"go.kenn.io/msgvault/internal/store"
)

type PersonChangesResponse struct {
	Changes    []store.PersonChange `json:"changes"`
	Count      int                  `json:"count"`
	HasMore    bool                 `json:"has_more"`
	NextCursor string               `json:"next_cursor" doc:"Always present. Save this opaque cursor and send it back unchanged to resume."`
}

func (s *Server) handlePersonChanges(w http.ResponseWriter, r *http.Request) {
	// URL.Query silently drops malformed parameters, which could move the feed position.
	query, err := url.ParseQuery(r.URL.RawQuery)
	if err != nil {
		s.rejectBadParam(w, newParamError("query", "Invalid query parameters"))
		return
	}
	startNow := query.Has("start")
	if startNow && (len(query["start"]) != 1 || query.Get("start") != "now" || query.Has("cursor")) {
		s.rejectBadParam(w, newParamError("start", "Use start=now without a cursor"))
		return
	}
	if len(query["cursor"]) > 1 {
		s.rejectBadParam(w, changesCursorError("must be given once"))
		return
	}
	limit, err := changesPageSize(r)
	if err != nil {
		s.rejectBadParam(w, err)
		return
	}
	raw := query.Get("cursor")
	var after int64
	var archive string
	if raw != "" {
		position, err := decodePersonChangesCursor(raw)
		if err != nil {
			s.rejectBadParam(w, err)
			return
		}
		after, archive = *position.Sequence, position.Archive
	}

	lister, canList := s.store.(PersonChangeLister)
	identifier, canIdentify := s.store.(ArchiveIdentifier)
	if !canList || !canIdentify {
		writeError(w, http.StatusServiceUnavailable, "feature_unavailable",
			"The configured store cannot serve the person change feed")
		return
	}
	uid, err := identifier.ArchiveUIDContext(r.Context())
	if err != nil {
		s.writePersonError(w, err)
		return
	}
	if uid == "" {
		s.writePersonError(w, store.ErrArchiveIdentityCorrupt)
		return
	}
	if err := checkChangesArchive(raw != "", archive, uid); err != nil {
		s.rejectBadParam(w, err)
		return
	}
	readLimit := limit + 1
	if startNow {
		readLimit = 0
	}
	page, err := lister.ListPersonChangesContext(r.Context(), after, readLimit)
	if err != nil {
		s.writePersonError(w, err)
		return
	}
	if after > page.Clock {
		s.rejectBadParam(w, changesCursorError("is ahead of the person change clock. Restart from the beginning"))
		return
	}

	hasMore := len(page.Changes) > limit
	if hasMore {
		page.Changes = page.Changes[:limit]
	}
	next := raw
	if startNow {
		next = encodePersonChangesCursor(uid, page.Clock)
	} else if n := len(page.Changes); n > 0 {
		next = encodePersonChangesCursor(uid, page.Changes[n-1].Sequence)
	} else if next == "" {
		next = encodePersonChangesCursor(uid, 0)
	}
	writeJSON(w, http.StatusOK, PersonChangesResponse{
		Changes: page.Changes, Count: len(page.Changes), HasMore: hasMore, NextCursor: next,
	})
}
