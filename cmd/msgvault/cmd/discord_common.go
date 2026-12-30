package cmd

import (
	"context"
	"database/sql"
	"errors"
	"io"
	"os"

	"github.com/mattn/go-isatty"
	"go.kenn.io/msgvault/internal/config"
	"go.kenn.io/msgvault/internal/discord"
	"go.kenn.io/msgvault/internal/store"
)

const sourceTypeDiscord = "discord"

type discordCommandDeps struct {
	bind                 func(context.Context) discordCommandDeps
	openStore            func() (*store.Store, func(), error)
	openReadOnlyStore    func() (*store.Store, func(), error)
	tokenManager         func() *discord.TokenManager
	apiBaseURL           func() string
	postSourceMigrations func(*store.Store) error
	registerGuild        func(context.Context, *store.Store, discord.Guild, string) error
}

func defaultDiscordCommandDeps() discordCommandDeps {
	return defaultDiscordCommandDepsForContext(context.Background())
}

func defaultDiscordCommandDepsForContext(ctx context.Context) discordCommandDeps {
	state := invocationFromContext(ctx)
	var currentCfg *config.Config
	if state != nil {
		currentCfg = state.cfg
	}
	return discordCommandDeps{
		bind: defaultDiscordCommandDepsForContext,
		openReadOnlyStore: func() (*store.Store, func(), error) {
			return openReadOnlyStoreForInvocation(ctx, state)
		},
		openStore: func() (*store.Store, func(), error) {
			if state == nil || currentCfg == nil {
				return nil, nil, errors.New("configuration is unavailable")
			}
			return openWritableStoreAndInitForIngestInvocation(ctx, state)
		},
		tokenManager: func() *discord.TokenManager {
			if currentCfg == nil {
				return discord.NewTokenManager("")
			}
			return discord.NewTokenManager(currentCfg.TokensDir())
		},
		apiBaseURL: func() string { return discord.DefaultBaseURL },
		postSourceMigrations: func(st *store.Store) error {
			return runPostSourceCreateMigrationsForInvocation(ctx, st, state)
		},
		registerGuild: registerDiscordGuild,
	}
}

func (d discordCommandDeps) client(token string) (*discord.Client, error) {
	return discord.NewClient(d.apiBaseURL(), token)
}

func readDiscordBotToken(in io.Reader) (string, error) {
	if in != os.Stdin {
		return readPasswordFromPipe(in)
	}
	method, output := choosePasswordStrategy(
		isatty.IsTerminal(os.Stdin.Fd()),
		isatty.IsCygwinTerminal(os.Stdin.Fd()),
		isatty.IsTerminal(os.Stderr.Fd()) || isatty.IsCygwinTerminal(os.Stderr.Fd()),
		isatty.IsTerminal(os.Stdout.Fd()) || isatty.IsCygwinTerminal(os.Stdout.Fd()),
	)
	switch method {
	case passwordInteractive:
		return readPasswordInteractive("Discord bot token:", output, false)
	case passwordPipe:
		return readPasswordFromPipe(os.Stdin)
	case passwordNoPrompt:
		return "", errors.New("cannot read Discord bot token: no terminal is available; pipe the token via stdin")
	default:
		return "", errors.New("cannot determine Discord bot token input method")
	}
}

func nullableDiscordBinding(binding string) sql.NullString {
	return sql.NullString{String: binding, Valid: binding != ""}
}
