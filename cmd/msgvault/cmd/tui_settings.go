package cmd

import (
	"context"
	"encoding/json/jsontext"
	"encoding/json/v2"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strings"
	"time"

	"go.kenn.io/msgvault/internal/daemonclient"
	"go.kenn.io/msgvault/internal/providercredentials"
	tuisettings "go.kenn.io/msgvault/internal/tui/settings"
	apiclient "go.kenn.io/msgvault/pkg/client"
	"go.kenn.io/msgvault/pkg/client/generated"
)

const (
	tuiSettingsPath             = "/api/v1/settings"
	tuiSettingsCredentialPrefix = "/api/v1/settings/provider-credentials/" // #nosec G101 -- HTTP route, not a credential.
	credentialETagHeader        = "Credential-Etag"                        // #nosec G101 -- concurrency header, not a credential.
)

type tuiDaemonSettingsBackend struct {
	client *daemonclient.Client
}

var _ tuisettings.Backend = (*tuiDaemonSettingsBackend)(nil)

// Restart waits match the Web UI: each settings read gets 10 seconds, and the
// whole wait ends after 2 minutes so a daemon that never returns stops polling.
var (
	tuiRestartTimeout      = 2 * time.Minute
	tuiRestartReadTimeout  = 10 * time.Second
	tuiRestartPollInterval = time.Second
)

func newTUISettingsBackend(client *daemonclient.Client) *tuiDaemonSettingsBackend {
	return &tuiDaemonSettingsBackend{client: client}
}

type tuiSettingsHTTPResponse struct {
	Groups                    []tuiSettingsHTTPGroup        `json:"groups"`
	Settings                  []tuiSettingsHTTPField        `json:"settings"`
	PersonEnrichmentProviders []tuiPersonEnrichmentProvider `json:"person_enrichment_providers"`
	CredentialETag            string                        `json:"credential_etag"`
	PendingRestart            bool                          `json:"pending_restart"`
	InstanceID                string                        `json:"instance_id"`
}

type tuiSettingsHTTPGroup struct {
	ID    string `json:"id"`
	Label string `json:"label"`
}

type tuiSettingsHTTPField struct {
	Key             string                    `json:"key"`
	CredentialID    string                    `json:"credential_id"`
	Group           string                    `json:"group"`
	Label           string                    `json:"label"`
	Description     string                    `json:"description"`
	Kind            string                    `json:"kind"`
	Value           *tuiSettingsHTTPValue     `json:"value"`
	Secret          *tuiSettingsHTTPSecret    `json:"secret"`
	Options         []string                  `json:"options"`
	ReadOnly        bool                      `json:"read_only"`
	Inherited       bool                      `json:"inherited"`
	RestartRequired bool                      `json:"restart_required"`
	Validation      tuiSettingsHTTPValidation `json:"validation"`
}

type tuiSettingsHTTPValue struct {
	String  *string   `json:"string,omitzero"`
	Integer *int      `json:"integer,omitzero"`
	Number  *float64  `json:"number,omitzero"`
	Boolean *bool     `json:"boolean,omitzero"`
	Strings *[]string `json:"strings,omitzero"`
}

type tuiSettingsHTTPSecret struct {
	Configured bool   `json:"configured"`
	Source     string `json:"source"`
	Hint       string `json:"hint"`
}

type tuiSettingsHTTPValidation struct {
	Hint     string   `json:"hint"`
	Required bool     `json:"required"`
	Minimum  *float64 `json:"minimum"`
	Maximum  *float64 `json:"maximum"`
}

type tuiPersonEnrichmentProvider struct {
	Name         string                 `json:"name"`
	Kind         string                 `json:"kind"`
	Enabled      bool                   `json:"enabled"`
	CredentialID string                 `json:"credential_id"`
	Credential   *tuiSettingsHTTPSecret `json:"credential"`
}

func (b *tuiDaemonSettingsBackend) LoadSettings(ctx context.Context) (tuisettings.Snapshot, error) {
	document, header, err := b.readSettings(ctx)
	if err != nil {
		return tuisettings.Snapshot{}, err
	}
	credentialETag := header.Get(credentialETagHeader)
	if credentialETag == "" {
		credentialETag = document.CredentialETag
	}
	return tuiSettingsSnapshot(document, header.Get("ETag"), credentialETag), nil
}

func (b *tuiDaemonSettingsBackend) readSettings(ctx context.Context) (tuiSettingsHTTPResponse, http.Header, error) {
	var document tuiSettingsHTTPResponse
	if b == nil || b.client == nil {
		return document, nil, errors.New("daemon settings client unavailable")
	}
	resp, err := b.client.DoGeneratedRequestWithContext(ctx, http.MethodGet, tuiSettingsPath, nil)
	if err != nil {
		return document, nil, fmt.Errorf("load settings: %w", err)
	}
	defer func() { _ = resp.Body.Close() }()
	if resp.StatusCode != http.StatusOK {
		return document, nil, daemonclient.HandleErrorResponse(resp)
	}
	decoder := jsontext.NewDecoder(resp.Body)
	if err := json.UnmarshalDecode(decoder, &document); err != nil {
		return document, nil, fmt.Errorf("decode settings: %w", err)
	}
	if err := json.UnmarshalDecode(decoder, &struct{}{}); !errors.Is(err, io.EOF) {
		return document, nil, errors.New("decode settings: trailing data")
	}
	return document, resp.Header, nil
}

// RestartDaemon asks the daemon to restart and returns once a new daemon
// process answers.
func (b *tuiDaemonSettingsBackend) RestartDaemon(ctx context.Context) error {
	ctx, cancel := context.WithTimeout(ctx, tuiRestartTimeout)
	defer cancel()
	current, err := b.instanceID(ctx)
	if err != nil {
		return err
	}
	_, err = daemonclient.APIResponseWithStatuses(b.client, []int{http.StatusAccepted}, func(api *apiclient.Client) (*generated.RestartDaemonResp, error) {
		return api.RestartDaemonWithResponse(ctx)
	})
	// Only a refusal the daemon sent ends the wait early: a dropped response
	// may mean it already began shutting down.
	if apiErr, ok := errors.AsType[*daemonclient.APIError](err); ok {
		return fmt.Errorf("msgvault couldn't restart: %s", apiErr.Message)
	}
	ticker := time.NewTicker(tuiRestartPollInterval)
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			return fmt.Errorf("%w after 2 minutes. On the daemon host, run:\nmsgvault daemon status", tuisettings.ErrRestartUnconfirmed)
		case <-ticker.C:
		}
		if id, err := b.instanceID(ctx); err == nil && id != current {
			return nil
		}
	}
}

// instanceID reads the opaque ID that changes with each daemon process.
func (b *tuiDaemonSettingsBackend) instanceID(ctx context.Context) (string, error) {
	ctx, cancel := context.WithTimeout(ctx, tuiRestartReadTimeout)
	defer cancel()
	document, _, err := b.readSettings(ctx)
	return document.InstanceID, err
}

func tuiSettingsSnapshot(
	document tuiSettingsHTTPResponse,
	etag string,
	credentialETag string,
) tuisettings.Snapshot {
	snapshot := tuisettings.Snapshot{
		ETag:           etag,
		CredentialETag: credentialETag,
		PendingRestart: document.PendingRestart,
		Groups:         make([]tuisettings.Group, 0, len(document.Groups)),
		Fields: make(
			[]tuisettings.Field,
			0,
			len(document.Settings)+len(document.PersonEnrichmentProviders),
		),
	}
	for _, group := range document.Groups {
		snapshot.Groups = append(snapshot.Groups, tuisettings.Group{ID: group.ID, Label: group.Label})
	}
	for _, field := range document.Settings {
		shared := field.Inherited && (field.Key == "vector.enabled" || strings.HasPrefix(field.Key, "vector.embeddings."))
		converted := tuisettings.Field{
			Key:             field.Key,
			CredentialID:    field.CredentialID,
			Group:           field.Group,
			Label:           field.Label,
			Description:     field.Description,
			Kind:            tuisettings.Kind(field.Kind),
			Options:         append([]string(nil), field.Options...),
			ReadOnly:        field.ReadOnly || shared,
			RestartRequired: field.RestartRequired,
			Validation: tuisettings.Validation{
				Hint: field.Validation.Hint, Required: field.Validation.Required,
				Minimum: field.Validation.Minimum, Maximum: field.Validation.Maximum,
			},
		}
		if shared {
			converted.Description = "Managed by the shared search server. " + converted.Description
		}
		if field.Value != nil {
			converted.Value = &tuisettings.Value{
				String: field.Value.String, Integer: field.Value.Integer,
				Number: field.Value.Number, Boolean: field.Value.Boolean,
				Strings: field.Value.Strings,
			}
		}
		if field.Secret != nil {
			converted.Secret = &tuisettings.SecretSettingState{
				Configured: field.Secret.Configured,
				Source:     field.Secret.Source,
				Hint:       field.Secret.Hint,
			}
		}
		snapshot.Fields = append(snapshot.Fields, converted)
	}
	for _, provider := range document.PersonEnrichmentProviders {
		if provider.Credential == nil || strings.TrimSpace(provider.CredentialID) == "" {
			continue
		}
		status := "disabled"
		if provider.Enabled {
			status = "enabled"
		}
		snapshot.Fields = append(snapshot.Fields, tuisettings.Field{
			Key:          "people.enrichment.providers." + provider.Name + ".api_key",
			CredentialID: provider.CredentialID,
			Group:        "enrichment",
			Label:        provider.Name + " API key",
			Description: fmt.Sprintf(
				"Named person-enrichment provider. Kind: %s. Status: %s. Provider policy is read-only here; edit it in Web Settings.",
				provider.Kind,
				status,
			),
			Kind: tuisettings.KindSecret,
			Secret: &tuisettings.SecretSettingState{
				Configured: provider.Credential.Configured,
				Source:     provider.Credential.Source,
				Hint:       provider.Credential.Hint,
			},
		})
	}
	return snapshot
}

type tuiSettingsRequestOptions struct {
	body    any
	headers map[string]string
}

func (o *tuiSettingsRequestOptions) GetPathParams() (map[string]any, error) {
	return map[string]any{}, nil
}
func (o *tuiSettingsRequestOptions) GetQuery() (map[string]any, error) {
	return map[string]any{}, nil
}
func (o *tuiSettingsRequestOptions) GetBody() any                          { return o.body }
func (o *tuiSettingsRequestOptions) GetHeader() (map[string]string, error) { return o.headers, nil }

type tuiSettingsPatchBody struct {
	Updates []tuiSettingsPatchUpdate `json:"updates"`
}

type tuiSettingsPatchUpdate struct {
	Key    string                      `json:"key"`
	Value  *tuiSettingsHTTPValue       `json:"value,omitzero"`
	Secret *tuiSettingsPatchSecretBody `json:"secret,omitzero"`
}

type tuiSettingsPatchSecretBody struct {
	Action string `json:"action"`
	Value  string `json:"value,omitempty"`
}

type tuiCredentialSetBody struct {
	Value string `json:"value"`
}

func (b *tuiDaemonSettingsBackend) SaveSettings(
	ctx context.Context,
	request tuisettings.SaveRequest,
) (tuisettings.Snapshot, error) {
	if b == nil || b.client == nil {
		return tuisettings.Snapshot{}, errors.New("daemon settings client unavailable")
	}
	savedKeys := make([]string, 0, len(request.Updates)+len(request.ConfigSecrets)+len(request.Credentials))
	configETag := request.ConfigETag
	credentialETag := request.CredentialETag

	if len(request.Updates)+len(request.ConfigSecrets) > 0 {
		newETag, newCredentialETag, err := b.saveConfigSettings(
			ctx, configETag, request.Updates, request.ConfigSecrets,
		)
		if err != nil {
			return tuisettings.Snapshot{}, err
		}
		if newETag != "" {
			configETag = newETag
		}
		if newCredentialETag != "" {
			credentialETag = newCredentialETag
		}
		for _, update := range request.Updates {
			savedKeys = append(savedKeys, update.Key)
		}
		for _, update := range request.ConfigSecrets {
			savedKeys = append(savedKeys, update.Key)
		}
	}

	for _, credential := range request.Credentials {
		newETag, err := b.saveProviderCredential(ctx, credentialETag, credential)
		if err != nil {
			if len(savedKeys) > 0 {
				return tuisettings.Snapshot{}, &tuisettings.PartialSaveError{
					SavedKeys: append([]string(nil), savedKeys...), Err: err,
				}
			}
			return tuisettings.Snapshot{}, err
		}
		if newETag == "" {
			err := errors.New("credential write returned no concurrency token")
			if len(savedKeys) > 0 {
				return tuisettings.Snapshot{}, &tuisettings.PartialSaveError{
					SavedKeys: append([]string(nil), savedKeys...), Err: err,
				}
			}
			return tuisettings.Snapshot{}, err
		}
		credentialETag = newETag
		savedKeys = append(savedKeys, credential.Key)
	}

	snapshot, err := b.LoadSettings(ctx)
	if err != nil {
		return tuisettings.Snapshot{}, &tuisettings.PartialSaveError{
			SavedKeys: append([]string(nil), savedKeys...),
			Err:       fmt.Errorf("settings saved but could not be reloaded: %w", err),
		}
	}
	// Preserve a newly returned token when an older daemon omits one from the
	// follow-up GET. Current daemons return both.
	if snapshot.ETag == "" {
		snapshot.ETag = configETag
	}
	if snapshot.CredentialETag == "" {
		snapshot.CredentialETag = credentialETag
	}
	return snapshot, nil
}

func (b *tuiDaemonSettingsBackend) saveConfigSettings(
	ctx context.Context,
	etag string,
	updates []tuisettings.Update,
	secrets []tuisettings.ConfigSecretUpdate,
) (string, string, error) {
	payload := tuiSettingsPatchBody{Updates: make([]tuiSettingsPatchUpdate, 0, len(updates)+len(secrets))}
	for _, update := range updates {
		payload.Updates = append(payload.Updates, tuiSettingsPatchUpdate{
			Key: update.Key, Value: tuiSettingsHTTPValueFromTUI(update.Value),
		})
	}
	for _, update := range secrets {
		payload.Updates = append(payload.Updates, tuiSettingsPatchUpdate{
			Key: update.Key,
			Secret: &tuiSettingsPatchSecretBody{
				Action: update.Action, Value: update.Value,
			},
		})
	}
	resp, err := b.client.DoGeneratedRequestWithContext(
		ctx,
		http.MethodPatch,
		tuiSettingsPath,
		&tuiSettingsRequestOptions{
			body: payload, headers: map[string]string{"If-Match": etag},
		},
	)
	if err != nil {
		return "", "", fmt.Errorf("save settings: %w", err)
	}
	defer func() { _ = resp.Body.Close() }()
	if resp.StatusCode == http.StatusPreconditionFailed {
		return "", "", &tuisettings.ConflictError{
			Scope: tuisettings.ConflictConfig,
			Err:   daemonclient.HandleErrorResponse(resp),
		}
	}
	if resp.StatusCode != http.StatusOK {
		return "", "", daemonclient.HandleErrorResponse(resp)
	}
	return resp.Header.Get("ETag"), resp.Header.Get(credentialETagHeader), nil
}

func tuiSettingsHTTPValueFromTUI(value *tuisettings.Value) *tuiSettingsHTTPValue {
	if value == nil {
		return nil
	}
	return &tuiSettingsHTTPValue{
		String: value.String, Integer: value.Integer, Number: value.Number,
		Boolean: value.Boolean, Strings: value.Strings,
	}
}

func (b *tuiDaemonSettingsBackend) saveProviderCredential(
	ctx context.Context,
	etag string,
	update tuisettings.CredentialUpdate,
) (string, error) {
	provider, err := validateTUICredentialID(update.CredentialID)
	if err != nil {
		return "", err
	}
	method := http.MethodPut
	var body any = tuiCredentialSetBody{Value: update.Value}
	switch update.Action {
	case "set":
		if update.Value == "" {
			return "", errors.New("credential value is required")
		}
	case "clear":
		method = http.MethodDelete
		body = nil
	default:
		return "", fmt.Errorf("unsupported credential action %q", update.Action)
	}
	resp, err := b.client.DoGeneratedRequestWithContext(
		ctx,
		method,
		tuiSettingsCredentialPrefix+url.PathEscape(provider),
		&tuiSettingsRequestOptions{
			body: body, headers: map[string]string{"If-Match": etag},
		},
	)
	if err != nil {
		return "", fmt.Errorf("save provider credential: %w", err)
	}
	defer func() { _ = resp.Body.Close() }()
	if resp.StatusCode == http.StatusPreconditionFailed {
		return "", &tuisettings.ConflictError{
			Scope: tuisettings.ConflictCredentials,
			Err:   daemonclient.HandleErrorResponse(resp),
		}
	}
	if resp.StatusCode != http.StatusNoContent && resp.StatusCode != http.StatusOK {
		return "", daemonclient.HandleErrorResponse(resp)
	}
	return resp.Header.Get("ETag"), nil
}

func validateTUICredentialID(id string) (string, error) {
	if id == "" {
		return "", errors.New("provider credential ID is required")
	}
	if err := providercredentials.ValidateID(id); err != nil {
		return "", fmt.Errorf("unsupported provider credential ID %q: %w", id, err)
	}
	return id, nil
}
