package directory

import (
	"context"
	"strings"

	"go.kenn.io/msgvault/internal/config"
	"go.kenn.io/msgvault/internal/personagenda"
	"go.kenn.io/msgvault/internal/taskclient"
)

type PersonAgendaOperations interface {
	List(ctx context.Context, personID int64) (personagenda.Result, error)
	Create(ctx context.Context, personID int64, idempotencyKey string, input personagenda.CreateInput) (personagenda.Item, error)
	Link(ctx context.Context, personID int64, taskID, list string) (personagenda.Item, error)
	Update(ctx context.Context, personID int64, taskID string, input personagenda.UpdateInput) (personagenda.Item, error)
	Unlink(ctx context.Context, personID int64, taskID string) (personagenda.Item, error)
}

type personAgendaBackend struct {
	config config.TaskIntegrationConfig
	people personagenda.IdentityStore
}

func NewPersonAgendaBackend(cfg *config.Config, messageStore any) PersonAgendaOperations {
	people, ok := messageStore.(personagenda.IdentityStore)
	if !ok || cfg == nil {
		return nil
	}
	return &personAgendaBackend{config: cfg.Integrations.Kata, people: people}
}

// ConnectKata opens the configured Kata integration for agenda and issue writes.
func ConnectKata(ctx context.Context, cfg config.TaskIntegrationConfig) (*taskclient.KataClient, error) {
	if !cfg.Enabled {
		return nil, taskclient.ErrUnreachable
	}
	return taskclient.ConnectKata(ctx, taskclient.IntegrationConfig{Enabled: true, Endpoint: cfg.Endpoint, APIKey: cfg.APIKey, DefaultProject: cfg.DefaultProject, TrustPrivateNetwork: cfg.TrustPrivateNetwork})
}

func (b *personAgendaBackend) service(ctx context.Context) (personagenda.Service, error) {
	client, err := ConnectKata(ctx, b.config)
	if err != nil {
		return personagenda.Service{}, err
	}
	return personagenda.Service{Tasks: client, People: b.people, Project: strings.TrimSpace(b.config.DefaultProject)}, nil
}

func (b *personAgendaBackend) List(ctx context.Context, personID int64) (personagenda.Result, error) {
	service, err := b.service(ctx)
	if err != nil {
		return personagenda.Result{}, err
	}
	return service.List(ctx, personID)
}

func (b *personAgendaBackend) Create(ctx context.Context, personID int64, key string, input personagenda.CreateInput) (personagenda.Item, error) {
	service, err := b.service(ctx)
	if err != nil {
		return personagenda.Item{}, err
	}
	return service.Create(ctx, personID, key, input)
}

func (b *personAgendaBackend) Link(ctx context.Context, personID int64, taskID, list string) (personagenda.Item, error) {
	service, err := b.service(ctx)
	if err != nil {
		return personagenda.Item{}, err
	}
	return service.Link(ctx, personID, taskID, list)
}

func (b *personAgendaBackend) Update(ctx context.Context, personID int64, taskID string, input personagenda.UpdateInput) (personagenda.Item, error) {
	service, err := b.service(ctx)
	if err != nil {
		return personagenda.Item{}, err
	}
	return service.Update(ctx, personID, taskID, input)
}

func (b *personAgendaBackend) Unlink(ctx context.Context, personID int64, taskID string) (personagenda.Item, error) {
	service, err := b.service(ctx)
	if err != nil {
		return personagenda.Item{}, err
	}
	return service.Unlink(ctx, personID, taskID)
}
