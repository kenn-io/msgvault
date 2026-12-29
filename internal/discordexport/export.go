// Package discordexport writes bounded guild history in the msgvault-discord-export/1 format.
package discordexport

import (
	"context"
	"encoding/json/jsontext"
	"encoding/json/v2"
	"errors"
	"fmt"
	"io"
	"strings"
	"time"

	"go.kenn.io/msgvault/internal/store"
)

const schema = "msgvault-discord-export/1"

type envelope struct {
	Schema                string      `json:"schema"`
	MsgvaultVersion       string      `json:"msgvault_version"`
	SourceSyncCompletedAt time.Time   `json:"source_sync_completed_at"`
	Guild                 guild       `json:"guild"`
	Start                 time.Time   `json:"start"`
	End                   time.Time   `json:"end"`
	Containers            []Container `json:"containers"`
}

type guild struct {
	ID   string `json:"id"`
	Name string `json:"name"`
}

// Request identifies a resolved guild and the UTC interval selected for export.
type Request struct {
	Source     *store.Source
	Selector   string
	Start, End time.Time
}

// Write exports the selected guild from the caller's archive snapshot.
func (r Request) Write(ctx context.Context, out io.Writer, st *store.Store, version string) error {
	source := r.Source
	lastSync, err := st.GetLastSuccessfulSyncContext(ctx, source.ID)
	if err != nil {
		if errors.Is(err, store.ErrSyncRunNotFound) {
			return fmt.Errorf(
				"discord guild %q has no successful Discord sync; run 'msgvault sync-discord %s' first",
				r.Selector, source.Identifier,
			)
		}
		return fmt.Errorf("get last successful Discord sync: %w", err)
	}
	if !lastSync.CompletedAt.Valid {
		return fmt.Errorf("successful Discord sync for %q has no completion time", r.Selector)
	}

	containers, err := readContainers(ctx, st.LoggedReader(), source.ID, r.Start, r.End, pageSize)
	if err != nil {
		return err
	}
	if err := validate(containers, r.Start, r.End); err != nil {
		return err
	}
	name := source.Identifier
	if source.DisplayName.Valid && strings.TrimSpace(source.DisplayName.String) != "" {
		name = source.DisplayName.String
	}
	result := envelope{
		Schema:                schema,
		MsgvaultVersion:       version,
		SourceSyncCompletedAt: lastSync.CompletedAt.Time.UTC(),
		Guild:                 guild{ID: source.Identifier, Name: name},
		Start:                 r.Start,
		End:                   r.End,
		Containers:            containers,
	}
	encoder := jsontext.NewEncoder(out, jsontext.EscapeForHTML(false))

	if err := json.MarshalEncode(encoder, result, json.Deterministic(true)); err != nil {
		return fmt.Errorf("encode Discord export: %w", err)
	}
	return nil
}

func validate(
	containers []Container,
	start, end time.Time,
) error {
	containerIDs := make(map[string]struct{}, len(containers))
	messageIDs := make(map[string]struct{})
	for _, container := range containers {
		if container.ID == "" || container.Name == "" {
			return errors.New("discord export contains a container with incomplete required fields")
		}
		if container.Kind != "channel" && container.Kind != "thread" {
			return fmt.Errorf("discord container %s has invalid kind %q", container.ID, container.Kind)
		}
		if _, duplicate := containerIDs[container.ID]; duplicate {
			return fmt.Errorf("discord export contains duplicate container %s", container.ID)
		}
		containerIDs[container.ID] = struct{}{}
		for _, message := range container.Messages {
			if message.ID == "" || message.AuthorHandle == "" {
				return fmt.Errorf(
					"discord container %s contains a message with incomplete required fields",
					container.ID,
				)
			}
			if message.SentAt.Before(start) || !message.SentAt.Before(end) {
				return fmt.Errorf(
					"discord message %s falls outside the requested interval", message.ID,
				)
			}
			if _, duplicate := messageIDs[message.ID]; duplicate {
				return fmt.Errorf("discord export contains duplicate message %s", message.ID)
			}
			messageIDs[message.ID] = struct{}{}
		}
	}
	return nil
}
