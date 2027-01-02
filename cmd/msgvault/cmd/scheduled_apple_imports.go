package cmd

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"time"

	"go.kenn.io/msgvault/internal/api"
	"go.kenn.io/msgvault/internal/config"
	"go.kenn.io/msgvault/internal/imessage"
	"go.kenn.io/msgvault/internal/importcmd"
	"go.kenn.io/msgvault/internal/scheduler/applejob"
	"go.kenn.io/msgvault/internal/store"
)

const defaultWhatsAppAppleStorePath = "Library/Group Containers/group.net.whatsapp.WhatsApp.shared/ChatStorage.sqlite"

func runScheduledWhatsAppApple(ctx context.Context, s *store.Store, src config.WhatsAppAppleSource) (retErr error) {
	state := invocationFromContext(ctx)
	defer func() {
		retErr = errors.Join(retErr, rebuildCacheAfterScheduledSync(context.WithoutCancel(ctx), api.WhatsAppAppleJobName(src.Phone)))
	}()
	path := src.Path
	if path == "" {
		home, err := os.UserHomeDir()
		if err != nil {
			return fmt.Errorf("get home directory: %w", err)
		}
		path = filepath.Join(home, defaultWhatsAppAppleStorePath)
	}
	return appleRuntime(state).RunWhatsApp(ctx, s, src, path)
}

func runScheduledIMessage(ctx context.Context, s *store.Store, cfg config.IMessageConfig) (retErr error) {
	state := invocationFromContext(ctx)
	today := time.Now().Format(time.DateOnly)
	defer func() {
		retErr = errors.Join(retErr, rebuildCacheAfterScheduledSync(context.WithoutCancel(ctx), api.IMessageJobName))
	}()
	opts, err := importcmd.IMessageOptions{}.ClientOptions(state.cfg, state.logger)
	if err != nil {
		return err
	}
	if cfg.Me != "" {
		opts = append(opts, imessage.WithOwnerHandle(cfg.Me))
	}
	path := cfg.DBPath
	if path == "" {
		path, err = importcmd.DefaultChatDBPath()
		if err != nil {
			return err
		}
	}
	return appleRuntime(state).RunIMessage(ctx, s, path, today, opts...)
}

func appleRuntime(state *invocation) applejob.Runtime {
	return applejob.Runtime{
		Logger: state.logger,
		Migrate: func(ctx context.Context, s *store.Store) error {
			return runPostSourceCreateMigrationsForInvocation(ctx, s, state)
		},
	}
}
