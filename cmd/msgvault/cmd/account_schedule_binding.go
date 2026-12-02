package cmd

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"

	"github.com/BurntSushi/toml"
	"go.kenn.io/kit/atomicfile"
	"go.kenn.io/msgvault/internal/config"
	"go.kenn.io/msgvault/internal/store"
)

// Remove this conversion and findScheduledSyncSources after the second tagged
// release containing source-bound schedules has shipped.
func bindAccountSchedules(ctx context.Context, s *store.Store, cfg *config.Config) error {
	original := cfg.Accounts
	bindings := make([][]config.AccountSchedule, len(cfg.Accounts))
	changed := false
	for i, account := range cfg.Accounts {
		if account.SourceType != "" || account.Source != "" {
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
			bound.SourceType, bound.Source = sourceTypeGmail, account.Email
			bindings[i] = append(bindings[i], bound)
		} else {
			for _, source := range sources {
				bound := account
				bound.SourceType, bound.Source = source.SourceType, source.Identifier
				if bound.SourceType == "" {
					bound.SourceType = sourceTypeGmail
				}
				bindings[i] = append(bindings[i], bound)
			}
		}
		changed = true
	}
	if !changed {
		return nil
	}
	cfg.Accounts = boundAccounts(original, bindings)
	snapshot, err := config.ReadConfigFile(cfg.ConfigFilePath())
	if err != nil {
		return err
	}
	var disk struct {
		Accounts []config.AccountSchedule `toml:"accounts"`
	}
	if _, err := toml.Decode(string(snapshot.Content), &disk); err != nil {
		return fmt.Errorf("decode account schedules: %w", err)
	}
	if !slices.Equal(original, disk.Accounts) {
		return errors.New("account schedules changed during startup")
	}
	if err := writeScheduleBackup(snapshot.Path+".pre-source-bound", snapshot.Content); err != nil {
		return err
	}
	_, err = config.BindAccountSchedules(cfg.ConfigFilePath(), snapshot.ETag, bindings)
	return err
}

func writeScheduleBackup(path string, content []byte) error {
	backup, err := os.CreateTemp(filepath.Dir(path), ".schedule-backup-*")
	if err != nil {
		return fmt.Errorf("create schedule backup: %w", err)
	}
	defer func() { _ = os.Remove(backup.Name()) }()
	_, writeErr := backup.Write(content)
	if writeErr == nil {
		writeErr = backup.Sync()
	}
	closeErr := backup.Close()
	if writeErr != nil {
		return fmt.Errorf("write schedule backup: %w", writeErr)
	}
	if closeErr != nil {
		return fmt.Errorf("close schedule backup: %w", closeErr)
	}
	if err := os.Link(backup.Name(), path); err != nil {
		if !os.IsExist(err) {
			return fmt.Errorf("publish schedule backup: %w", err)
		}
		existing, readErr := os.ReadFile(path)
		if readErr != nil {
			return fmt.Errorf("read schedule backup: %w", readErr)
		}
		if !bytes.Equal(existing, content) {
			if err := atomicfile.Replace(backup.Name(), path); err != nil {
				return fmt.Errorf("replace schedule backup: %w", err)
			}
		}
	}
	return nil
}

func boundAccounts(original []config.AccountSchedule, bindings [][]config.AccountSchedule) []config.AccountSchedule {
	seen := make(map[string]bool)
	var accounts []config.AccountSchedule
	for i, account := range original {
		if bindings[i] == nil {
			accounts = append(accounts, account)
			continue
		}
		for j := range bindings[i] {
			bound := &bindings[i][j]
			if bound.SourceType == sourceTypeGmail {
				seen[bound.Source] = seen[bound.Source] || bound.GmailSkipSpamTrash
				bound.GmailSkipSpamTrash = seen[bound.Source]
				if skip, ok := specificGmailRule(original, bound.Source); ok {
					bound.GmailSkipSpamTrash = skip
				}
			}
			accounts = append(accounts, *bound)
		}
	}
	return accounts
}
