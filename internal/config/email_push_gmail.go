package config

import (
	"errors"
	"strings"

	"go.kenn.io/msgvault/internal/gmail"
)

// GmailPushConfig assigns an exclusive Pull subscription to one stored Gmail
// source. The source must retain an enabled canonical polling schedule.
// CredentialsFile is an explicit subscriber JSON path, separate from Gmail OAuth.
type GmailPushConfig struct {
	SourceID        int64  `toml:"source_id"`
	Topic           string `toml:"topic"`
	Subscription    string `toml:"subscription"`
	CredentialsFile string `toml:"credentials_file"`
}

// Validate checks static configuration without reading credentials or providers.
func (c GmailPushConfig) Validate() error {
	if c.SourceID <= 0 {
		return errors.New("email_push.gmail requires a positive source_id")
	}
	if !gmail.IsValidPubSubTopic(c.Topic) {
		return errors.New("email_push.gmail requires a full topic resource")
	}
	if !gmail.IsValidPubSubSubscription(c.Subscription) {
		return errors.New("email_push.gmail requires a full subscription resource")
	}
	if strings.TrimSpace(c.CredentialsFile) == "" {
		return errors.New("email_push.gmail requires an explicit credentials_file")
	}
	return nil
}

// ValidateGmailPushConfigs rejects duplicate sources and subscriptions.
func ValidateGmailPushConfigs(entries []GmailPushConfig) error {
	sources := make(map[int64]bool, len(entries))
	subscriptions := make(map[string]bool, len(entries))
	for _, entry := range entries {
		if err := entry.Validate(); err != nil {
			return err
		}
		if sources[entry.SourceID] {
			return errors.New("email_push.gmail requires unique source IDs")
		}
		if subscriptions[entry.Subscription] {
			return errors.New("email_push.gmail requires one exclusive subscription per source")
		}
		sources[entry.SourceID] = true
		subscriptions[entry.Subscription] = true
	}
	return nil
}
