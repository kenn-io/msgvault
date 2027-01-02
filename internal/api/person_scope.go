package api

import (
	"errors"
	"net/http"

	"go.kenn.io/msgvault/internal/api/apiwire"
	"go.kenn.io/msgvault/internal/personscope/resolver"
	"go.kenn.io/msgvault/internal/store"
)

func (s *Server) writePersonScopeError(
	w http.ResponseWriter,
	reference resolver.Reference,
	err error,
	operation string,
) {
	if apiwire.WriteIfContextError(w, err) {
		return
	}
	switch {
	case errors.Is(err, store.ErrPersonNotFound):
		apiwire.WriteError(w, http.StatusNotFound, "person_not_found", "Person not found")
	case errors.Is(err, store.ErrPersonBindingConflict):
		apiwire.WriteError(w, http.StatusConflict, "person_binding_conflict",
			"The identity clusters belong to different person profiles")
	case errors.Is(err, resolver.ErrEmptyPopulation):
		apiwire.WriteError(w, http.StatusUnprocessableEntity, "person_scope_empty",
			"Person has no resolved identities")
	case errors.Is(err, resolver.ErrUnavailable):
		apiwire.WriteError(w, http.StatusServiceUnavailable, "person_scope_unavailable",
			"Person scope resolution is unavailable")
	default:
		s.logger.Error("resolve "+operation+" person scope", "error", err,
			"reference_kind", reference.Kind, "reference_id", reference.ID)
		apiwire.WriteError(w, http.StatusInternalServerError, "person_scope_failed",
			"Person scope resolution failed")
	}
}
