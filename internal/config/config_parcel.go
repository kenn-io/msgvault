package config

import (
	"cmp"
	"errors"
	"fmt"

	"go.kenn.io/msgvault/internal/apiimport"
	"go.kenn.io/msgvault/internal/cronexpr"
	"go.kenn.io/msgvault/internal/envutil"
	"go.kenn.io/msgvault/internal/providercredentials"
)

// DefaultParcelAPIKeyEnv is read when neither api_key_env nor api_key_file is set.
const DefaultParcelAPIKeyEnv = "MSGVAULT_PARCEL_API_KEY" // #nosec G101 -- environment variable name

// ParcelConfig controls polling and mail-based enrollment for one Parcel account.
type ParcelConfig struct {
	Enabled      bool   `toml:"enabled"`
	Schedule     string `toml:"schedule"`
	AccountEmail string `toml:"account_email"`
	APIKeyEnv    string `toml:"api_key_env"`
	APIKeyFile   string `toml:"api_key_file"`
	// EnrollFromMailSourceID authorizes enrollment from one archived mail account.
	// Zero disables enrollment.
	EnrollFromMailSourceID int64 `toml:"enroll_from_mail_source_id,omitzero"`
}

func (p *ParcelConfig) normalize() error {
	if p.APIKeyEnv != "" && p.APIKeyFile != "" {
		return errors.New("parcel: set api_key_env or api_key_file, not both")
	}
	if p.APIKeyEnv != "" && !envutil.ValidName(p.APIKeyEnv) {
		return errors.New("parcel.api_key_env must name an environment variable")
	}
	if p.EnrollFromMailSourceID < 0 {
		return errors.New("parcel.enroll_from_mail_source_id must be a positive source ID or zero")
	}
	if p.AccountEmail != "" || p.Enabled || p.EnrollFromMailSourceID != 0 {
		email, err := apiimport.NormalizeEmail("parcel.account_email", p.AccountEmail)
		if err != nil {
			return err
		}
		p.AccountEmail = email
	}
	if p.Schedule != "" {
		if _, err := cronexpr.Parser.Parse(p.Schedule); err != nil {
			return fmt.Errorf("parcel.schedule: invalid cron: %w", err)
		}
	}
	return nil
}

// ParcelAPIKey reads the key from the configured owner-only file or the daemon environment.
func (c *Config) ParcelAPIKey() (string, error) {
	key, err := providercredentials.ResolveSecret("", c.credentialPath(c.Parcel.APIKeyFile), cmp.Or(c.Parcel.APIKeyEnv, DefaultParcelAPIKeyEnv))
	if err != nil {
		return "", fmt.Errorf("read Parcel API key: %w", err)
	}
	return key, nil
}
