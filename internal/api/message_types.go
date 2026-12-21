package api

import (
	"context"
	"fmt"
	"net/http"
	"slices"
	"strings"
)

func (s *Server) absentMessageTypesError(ctx context.Context, types []string) *apiHTTPError {
	requested := []string{}
	for _, typ := range types {
		typ = strings.ToLower(strings.TrimSpace(typ))
		if typ != "" && !slices.Contains(requested, typ) {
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
	absent := []string{}
	for _, typ := range requested {
		found, err := lister.HasMessageTypeContext(ctx, typ)
		if err != nil {
			s.logger.Error("failed to check message type", "error", err)
			return newAPIHTTPError(http.StatusInternalServerError, "internal_error", "Failed to check message type")
		}
		if !found {
			absent = append(absent, fmt.Sprintf("%q", typ))
		}
	}
	if len(absent) == 0 {
		return nil
	}
	present, err := lister.MessageTypesContext(ctx)
	if err != nil {
		s.logger.Error("failed to list message types", "error", err)
		return newAPIHTTPError(http.StatusInternalServerError, "internal_error", "Failed to list message types")
	}
	if len(present) == 0 {
		return nil
	}
	return newAPIHTTPError(http.StatusBadRequest, "unknown_message_type", fmt.Sprintf("message_type %s matches no messages you can search (types present: %s)", strings.Join(absent, ", "), strings.Join(present, ", ")))
}

func nonEmailFilterTypes(types []string) []string {
	var filtered []string
	for _, typ := range types {
		if !strings.EqualFold(strings.TrimSpace(typ), "email") {
			filtered = append(filtered, typ)
		}
	}
	return filtered
}
