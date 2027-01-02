// Package queryapi serves aggregate, statistics and text conversation requests.
package queryapi

import (
	"context"
	"log/slog"
	"net/http"
	"time"

	"go.kenn.io/msgvault/internal/query"
)

type Handler struct {
	Engine              func(context.Context) query.Engine
	WriteIfInitializing func(context.Context, http.ResponseWriter) bool
	IndexState          func(*http.Request) string
	Logger              *slog.Logger
	SearchLocation      *time.Location
}
