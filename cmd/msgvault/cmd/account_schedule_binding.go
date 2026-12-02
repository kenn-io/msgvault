package cmd

import (
	"context"
	"fmt"
	"os"
	"slices"

	"github.com/BurntSushi/toml"
	"go.kenn.io/msgvault/internal/config"
	"go.kenn.io/msgvault/internal/store"
)

// Remove this conversion and findScheduledSyncSources after the second tagged
// release containing source-bound schedules has shipped.
func bindAccountSchedules(ctx context.Context, s *store.Store, cfg *config.Config) error {
	original := cfg.Accounts
	bindings := make([][]config.AccountSchedule, len(cfg.Accounts))
	var accounts []config.AccountSchedule
	changed := false
	for i, account := range cfg.Accounts {
		if account.SourceType != "" && account.Source != "" {
			accounts = append(accounts, account)
			continue
		}
		if account.SourceType != "" || account.Source != "" {
			accounts = append(accounts, account)
			continue
		}
		sources, retired, err := findScheduledSyncSources(ctx, s, account.Email)
		if err != nil {
			return fmt.Errorf("resolve schedule %q: %w", account.Email, err)
		}
		if len(sources) == 0 && retired {
			rows, err := s.GetSourcesByIdentifierOrDisplayNameContext(ctx, account.Email)
			if err != nil {
				return fmt.Errorf("resolve retired schedule %q: %w", account.Email, err)
			}
			for _, row := range rows {
				if row.MergedIntoSourceID == 0 {
					continue
				}
				switch row.SourceType {
				case "", sourceTypeGmail, sourceTypeIMAP, sourceTypeMSMail, sourceTypeTeams, sourceTypeDiscord:
					if row.SourceType == sourceTypeDiscord && row.Identifier != account.Email {
						continue
					}
					sources = append(sources, row)
				}
			}
		}
		if len(sources) == 0 {
			bound := account
			bound.SourceType, bound.Source = "gmail", account.Email
			bindings[i] = append(bindings[i], bound)
		} else {
			for _, source := range sources {
				bound := account
				bound.SourceType, bound.Source = source.SourceType, source.Identifier
				if bound.SourceType == "" {
					bound.SourceType = "gmail"
				}
				bindings[i] = append(bindings[i], bound)
			}
		}
		accounts = append(accounts, bindings[i]...)
		changed = true
	}
	if !changed {
		return nil
	}
	cfg.Accounts = accounts
	snapshot, err := config.ReadConfigFile(cfg.ConfigFilePath())
	if err != nil {
		return err
	}
	var disk struct {
		Accounts []config.AccountSchedule `toml:"accounts"`
	}
	if _, err := toml.Decode(string(snapshot.Content), &disk); err != nil {
		return err
	}
	if !slices.Equal(original, disk.Accounts) {
		return fmt.Errorf("account schedules changed during startup")
	}
	backup, err := os.OpenFile(snapshot.Path+".pre-source-bound", os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0600)
	if err != nil && !os.IsExist(err) {
		return fmt.Errorf("create schedule backup: %w", err)
	}
	if err == nil {
		_, writeErr := backup.Write(snapshot.Content)
		closeErr := backup.Close()
		if writeErr != nil {
			return fmt.Errorf("write schedule backup: %w", writeErr)
		}
		if closeErr != nil {
			return fmt.Errorf("close schedule backup: %w", closeErr)
		}
	}
	_, err = config.BindAccountSchedules(cfg.ConfigFilePath(), snapshot.ETag, bindings)
	return err
}
