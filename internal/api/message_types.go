package api

import (
	"context"
	"fmt"
	"net/http"
	"slices"
	"strings"
)

func (s *Server) absentMessageTypesError(ctx context.Context, types []string, includeCold bool) *apiHTTPError {
	requested := []string{}
	for _, typ := range types {
		typ = strings.ToLower(strings.TrimSpace(typ))
		if typ != "" && typ != "email" && !slices.Contains(requested, typ) {
			requested = append(requested, typ)
		}
	}
	if len(requested) == 0 {
		return nil
	}
	lister, ok := s.store.(MessageTypeLister)
	if !ok {
		return nil
	}
	present, err := lister.MessageTypesContext(ctx, includeCold)
	if err != nil {
		s.logger.Error("failed to list message types", "error", err)
		return newAPIHTTPError(http.StatusInternalServerError, "internal_error", "Failed to list message types")
	}
	absent := []string{}
	for _, typ := range requested {
		if !slices.Contains(present, typ) {
			absent = append(absent, fmt.Sprintf("%q", typ))
		}
	}
	if len(absent) == 0 {
		return nil
	}
	return newAPIHTTPError(http.StatusBadRequest, "unknown_message_type", fmt.Sprintf("message_type %s matches no messages you can search (types present: %s)", strings.Join(absent, ", "), strings.Join(present, ", ")))
}
