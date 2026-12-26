package cmd

import (
	"context"
	"errors"
	"net/http"

	tuisettings "go.kenn.io/msgvault/internal/tui/settings"
	"go.kenn.io/msgvault/pkg/client/generated"
)

func (b *tuiDaemonSettingsBackend) StartCodexLogin(ctx context.Context, name string) (tuisettings.CodexDeviceLogin, error) {
	if name == "" {
		return tuisettings.CodexDeviceLogin{}, errors.New("codex profile name is required")
	}
	client, err := b.peopleInferenceClient()
	if err != nil {
		return tuisettings.CodexDeviceLogin{}, err
	}
	response, err := client.StartSettingsPeopleCodexLoginWithResponse(ctx,
		&generated.StartSettingsPeopleCodexLoginRequestOptions{
			Body: &generated.PeopleCodexLoginRequest{Name: name},
		})
	if err != nil || response == nil || response.StatusCode != http.StatusOK {
		return tuisettings.CodexDeviceLogin{}, peopleInferenceHTTPError("start Codex device login", response, err)
	}
	if response.JSON200 == nil || response.JSON200.SessionID == "" ||
		response.JSON200.VerificationURL == "" || response.JSON200.UserCode == "" ||
		response.JSON200.LocalDeadline.IsZero() {
		return tuisettings.CodexDeviceLogin{}, errors.New("start Codex device login: incomplete response")
	}
	return tuisettings.CodexDeviceLogin{
		SessionID: response.JSON200.SessionID,
		URL:       response.JSON200.VerificationURL, Code: response.JSON200.UserCode,
		Deadline: response.JSON200.LocalDeadline,
	}, nil
}

func (b *tuiDaemonSettingsBackend) PollCodexLogin(ctx context.Context, session string) (tuisettings.CodexLoginPoll, error) {
	client, err := b.peopleInferenceClient()
	if err != nil {
		return tuisettings.CodexLoginPoll{}, err
	}
	response, err := client.GetSettingsPeopleCodexLoginWithResponse(ctx,
		&generated.GetSettingsPeopleCodexLoginRequestOptions{
			PathParams: &generated.GetSettingsPeopleCodexLoginPath{ID: session},
		})
	if err != nil || response == nil || response.StatusCode != http.StatusOK {
		return tuisettings.CodexLoginPoll{Failed: response != nil && response.StatusCode == http.StatusNotFound},
			peopleInferenceHTTPError("poll Codex device login", response, err)
	}
	if response.JSON200 == nil {
		return tuisettings.CodexLoginPoll{}, errors.New("poll Codex device login: empty response")
	}
	switch response.JSON200.State {
	case "complete":
		return tuisettings.CodexLoginPoll{Complete: true}, nil
	case "pending":
		return tuisettings.CodexLoginPoll{}, nil
	case "failed":
		return tuisettings.CodexLoginPoll{Failed: true}, errors.New("codex device login failed")
	case "cancelled":
		return tuisettings.CodexLoginPoll{Failed: true}, errors.New("codex device login was cancelled")
	default:
		return tuisettings.CodexLoginPoll{Failed: true}, errors.New("codex device login returned an unknown state")
	}
}

func (b *tuiDaemonSettingsBackend) CancelCodexLogin(ctx context.Context, session string) error {
	client, err := b.peopleInferenceClient()
	if err != nil {
		return err
	}
	response, err := client.CancelSettingsPeopleCodexLoginWithResponse(ctx,
		&generated.CancelSettingsPeopleCodexLoginRequestOptions{
			PathParams: &generated.CancelSettingsPeopleCodexLoginPath{ID: session},
		})
	if err != nil || response == nil || response.StatusCode != http.StatusOK {
		return peopleInferenceHTTPError("cancel Codex device login", response, err)
	}
	if response.JSON200 == nil || response.JSON200.State != "cancelled" {
		return errors.New("cancel Codex device login: cancellation was not confirmed")
	}
	return nil
}

func (b *tuiDaemonSettingsBackend) ListCodexModels(ctx context.Context, session string) ([]tuisettings.CodexModelChoice, error) {
	client, err := b.peopleInferenceClient()
	if err != nil {
		return nil, err
	}
	response, err := client.GetSettingsPeopleCodexModelsWithResponse(ctx,
		&generated.GetSettingsPeopleCodexModelsRequestOptions{
			PathParams: &generated.GetSettingsPeopleCodexModelsPath{ID: session},
		})
	if err != nil || response == nil || response.StatusCode != http.StatusOK {
		return nil, peopleInferenceHTTPError("list Codex models", response, err)
	}
	if response.JSON200 == nil {
		return nil, errors.New("list Codex models: empty response")
	}
	models := make([]tuisettings.CodexModelChoice, 0, len(response.JSON200.Models))
	for _, model := range response.JSON200.Models {
		if model.ID != "" {
			models = append(models, tuisettings.CodexModelChoice{
				ID: model.ID, DefaultReasoningEffort: model.DefaultReasoningEffort,
				ReasoningEfforts: append([]string(nil), model.SupportedEfforts...),
			})
		}
	}
	return models, nil
}

func (b *tuiDaemonSettingsBackend) SaveCodexProfile(
	ctx context.Context, session string, request tuisettings.CodexProfileRequest,
) (string, error) {
	client, err := b.peopleInferenceClient()
	if err != nil {
		return "", err
	}
	etag, err := b.peopleInferenceETag(ctx, client)
	if err != nil {
		return "", err
	}
	body := generated.PeopleCodexProfileRequest{
		Model: request.Model, ReasoningEffort: request.ReasoningEffort,
		RetentionPosture: request.RetentionPosture, TrainingPosture: request.TrainingPosture,
		AllowedSources: request.AllowedSources, SourceSince: request.SourceSince,
		AllowSensitive: request.AllowSensitive,
	}
	if request.SourceUntil != "" {
		body.SourceUntil = &request.SourceUntil
	}
	response, err := client.PutSettingsPeopleCodexProfileWithResponse(ctx,
		&generated.PutSettingsPeopleCodexProfileRequestOptions{
			PathParams: &generated.PutSettingsPeopleCodexProfilePath{ID: session},
			Header:     &generated.PutSettingsPeopleCodexProfileHeaders{IfMatch: etag},
			Body:       &body,
		})
	if response != nil && response.StatusCode == http.StatusPreconditionFailed {
		return "", &tuisettings.ConflictError{Scope: tuisettings.ConflictConfig,
			Err: peopleInferenceHTTPError("save Codex profile", response, err)}
	}
	if err != nil || response == nil || response.StatusCode != http.StatusOK {
		return "", peopleInferenceHTTPError("save Codex profile", response, err)
	}
	if response.JSON200 == nil {
		return "", errors.New("save Codex profile: empty response")
	}
	for _, profile := range response.JSON200.Profiles {
		if profile.Name == request.Name && profile.Protocol == "codex_app_server" && profile.Model == request.Model {
			return profile.Name, nil
		}
	}
	return "", errors.New("save Codex profile: profile was not returned")
}
