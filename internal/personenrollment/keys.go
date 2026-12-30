package personenrollment

import (
	"context"
	"errors"
	"fmt"
	"slices"

	"go.kenn.io/msgvault/internal/config"
	"go.kenn.io/msgvault/internal/peoplesweep"
)

var (
	ErrInvalidName          = errors.New("invalid provider name")
	ErrSettingsRead         = errors.New("could not read provider settings")
	ErrBindingChanged       = errors.New("provider destination changed")
	ErrRunningProfile       = errors.New("invalid running provider policy")
	ErrAuthorityUnavailable = errors.New("people provider authority unavailable")
	ErrRevocation           = errors.New("could not revoke provider authority")
	ErrCredentialRead       = errors.New("could not read credential revision")
	ErrEmptyKey             = errors.New("empty provider key")
)

// ReplaceKey reads the secret only after validating the destination and
// revision. A concurrent change after that check wins over this write.
func (s *Service) ReplaceKey(ctx context.Context, name, revision string, readValue func() (string, error)) error {
	target, err := s.keyTarget(name, revision, false)
	if err != nil {
		return err
	}
	value, err := readValue()
	if err != nil {
		return err
	}
	if value == "" {
		return ErrEmptyKey
	}
	if err := s.revoke(ctx, target.fingerprints); err != nil {
		return err
	}
	_, err = target.credentials.SaveIfRevision(name, target.endpoint, value, revision)
	return err
}

// DeleteKey clears only the key observed by the caller.
func (s *Service) DeleteKey(ctx context.Context, name, revision string) error {
	target, err := s.keyTarget(name, revision, true)
	if err != nil {
		return err
	}
	if err := s.revoke(ctx, target.fingerprints); err != nil {
		return err
	}
	_, err = target.credentials.DeleteIfRevision(name, revision)
	return err
}

type keyTarget struct {
	endpoint     string
	fingerprints []string
	credentials  peoplesweep.StoredCredentials
}

func (s *Service) savedConfig() (*config.Config, error) {
	snapshot, err := config.ReadConfigFile(s.running.ConfigFilePath())
	if err != nil {
		return nil, fmt.Errorf("%w: %w", ErrSettingsRead, err)
	}
	cfg, err := s.running.ReloadConfigFile(snapshot)
	if err != nil {
		return nil, fmt.Errorf("%w: %w", ErrSettingsRead, err)
	}
	return cfg, nil
}

func (s *Service) keyTarget(name, revision string, requireExisting bool) (keyTarget, error) {
	if err := peoplesweep.ValidateProviderProfileName(name); err != nil {
		return keyTarget{}, ErrInvalidName
	}
	cfg, err := s.savedConfig()
	if err != nil {
		return keyTarget{}, err
	}
	saved := cfg.People.Sweep
	provider, exists := saved.Providers[name]
	if !exists || provider.Credential != peoplesweep.CredentialStored || provider.PresetID == "" {
		return keyTarget{}, ErrProfileMissing
	}
	bound, err := peoplesweep.PresetProviderConfig(provider.PresetID, provider.Model)
	if err != nil || provider.Endpoint != bound.Endpoint || provider.Protocol != bound.Protocol || provider.Auth != bound.Auth {
		return keyTarget{}, ErrBindingChanged
	}
	saved.Enabled = true
	saved.Provider = peoplesweep.ProviderSelection{Name: name}
	profile, err := saved.Profile()
	if err != nil {
		return keyTarget{}, ErrInvalidProfile
	}
	if s.store == nil {
		return keyTarget{}, ErrAuthorityUnavailable
	}
	credentials := peoplesweep.NewStoredCredentials(cfg.TokensDir())
	current, present, err := credentials.Revision(name, provider.Endpoint)
	if err != nil {
		return keyTarget{}, fmt.Errorf("%w: %w", ErrCredentialRead, err)
	}
	if current != revision {
		return keyTarget{}, peoplesweep.ErrCredentialRevisionConflict
	}
	if requireExisting && !present {
		return keyTarget{}, peoplesweep.ErrCredentialNotFound
	}
	// A pending restart can leave two policies using the same key.
	fingerprints := []string{profile.Fingerprint}
	running, err := s.runningFingerprint(name)
	if err != nil {
		return keyTarget{}, err
	}
	if running != "" && running != profile.Fingerprint {
		fingerprints = append(fingerprints, running)
	}
	return keyTarget{endpoint: provider.Endpoint, fingerprints: fingerprints, credentials: credentials}, nil
}

func (s *Service) revoke(ctx context.Context, fingerprints []string) error {
	if err := peoplesweep.RevokeProviderAuthority(ctx, s.store, s.actor, fingerprints...); err != nil {
		return fmt.Errorf("%w: %w", ErrRevocation, err)
	}
	return nil
}

// PrepareCodexLogin checks the new profile name and retires authority before device login can replace the
// account behind an unchanged provider fingerprint.
func (s *Service) PrepareCodexLogin(ctx context.Context, name string) error {
	cfg, err := s.savedConfig()
	if err != nil {
		return err
	}
	if _, exists := cfg.People.Sweep.Providers[name]; exists {
		return ErrProfileExists
	}
	var fingerprints []string
	for name, provider := range cfg.People.Sweep.Providers {
		if provider.Protocol != peoplesweep.ProtocolCodexAppServer {
			continue
		}
		candidate := cfg.People.Sweep
		candidate.Enabled = true
		candidate.Provider = peoplesweep.ProviderSelection{Name: name}
		profile, err := candidate.Profile()
		if err != nil {
			return err
		}
		if !slices.Contains(fingerprints, profile.Fingerprint) {
			fingerprints = append(fingerprints, profile.Fingerprint)
		}
	}
	live := s.running.People.Sweep
	if live.Enabled && live.Providers[live.Provider.Name].Protocol == peoplesweep.ProtocolCodexAppServer {
		profile, err := live.Profile()
		if err != nil {
			return err
		}
		if !slices.Contains(fingerprints, profile.Fingerprint) {
			fingerprints = append(fingerprints, profile.Fingerprint)
		}
	}
	if len(fingerprints) == 0 {
		return nil
	}
	if s.store == nil {
		return ErrAuthorityUnavailable
	}
	return s.revoke(ctx, fingerprints)
}
