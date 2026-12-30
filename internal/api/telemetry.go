package api

import (
	"net/http"

	"github.com/danielgtaylor/huma/v2"

	"go.kenn.io/msgvault/internal/api/apiwire"
)

const telemetryEventsPath = "/api/v1/telemetry/events"

// TelemetryEventRequest documents the body kit's capture handler accepts.
type TelemetryEventRequest struct {
	Event      string         `json:"event" doc:"Allowlisted interface event name"`
	Properties map[string]any `json:"properties,omitempty" doc:"Allowlisted event properties; unknown properties are stripped"`
}

// TelemetryEventResponse documents kit's accepted response.
type TelemetryEventResponse struct {
	Status string `json:"status" enum:"queued,disabled" doc:"queued when accepted; disabled otherwise"`
}

func registerTelemetryRoutes(apiV1 huma.API) {
	op := rawAPIV1Operation("captureTelemetryEvent", http.MethodPost, "/telemetry/events", "Record an interface event")
	op.RequestBody = apiwire.JSONRequestBodyFor[TelemetryEventRequest](apiV1)
	op.Responses = apiwire.JSONResponsesFor[TelemetryEventResponse](apiV1, http.StatusAccepted)
	// kit writes plain-text errors and the auth layer writes ErrorResponse, so the error body stays undeclared.
	op.Responses["default"] = &huma.Response{Description: "Error"}
	apiwire.RegisterRawRoute(apiV1, op, withServer(func(s *Server, w http.ResponseWriter, r *http.Request) { s.telemetryCapture.ServeHTTP(w, r) }))
}
