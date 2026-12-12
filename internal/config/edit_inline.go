package config

import (
	"fmt"

	"github.com/BurntSushi/toml"
)

// EditInlineAccount conditionally updates one authenticated principal, merges
// explicit chat filters, and enables future sync. An empty filter restores all chats. Unrelated config and comments remain
// intact, and the existing config transaction rejects concurrent edits.
func EditInlineAccount(path, ifMatch string, account InlineAccount) (ConfigFile, error) {
	if err := account.Validate(); err != nil {
		return ConfigFile{}, err
	}
	return editConfigWithMatch(path, ifMatch, nil, true, func(content []byte) ([]byte, error) {
		var current struct {
			Inline InlineConfig `toml:"inline"`
		}
		if _, err := toml.Decode(string(content), &current); err != nil {
			return nil, fmt.Errorf("decode config for Inline account update: %w", err)
		}
		cfg := Config{Inline: current.Inline}
		if err := cfg.validateInlineAccounts(); err != nil {
			return nil, err
		}
		if err := cfg.UpsertInlineAccount(account); err != nil {
			return nil, err
		}
		merged := cfg.GetInlineAccount(account.Identifier)
		content, err := applyTargetedEdits(content, []Edit{{Key: "inline.enabled", Value: true}})
		if err != nil {
			return nil, err
		}
		return replaceInlineAccountLines(content, *merged)
	}, defaultConfigFileOps(), true)
}

func replaceInlineAccountLines(content []byte, account InlineAccount) ([]byte, error) {
	chatIDs := account.ChatIDs
	if chatIDs == nil {
		chatIDs = []string{}
	}
	return replaceArrayTableEntry(content, []string{"inline", "accounts"}, "identifier", account.Identifier, []providerAssignment{
		{key: "identifier", value: account.Identifier},
		{key: "transport", value: account.EffectiveTransport()},
		{key: "chat_ids", value: chatIDs},
		{key: "endpoint", value: account.Endpoint},
		{key: "cli_path", value: account.CLIPath},
	})
}
