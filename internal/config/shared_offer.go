package config

import (
	"errors"
	"fmt"

	"github.com/BurntSushi/toml"
	"go.kenn.io/msgvault/internal/peoplesweep"
)

// SharedOfferReader reads the current supplier offer on every call.
func SharedOfferReader(path string) func() (*peoplesweep.SharedProvider, error) {
	return func() (*peoplesweep.SharedProvider, error) {
		snapshot, err := ReadConfigFile(path)
		if err != nil {
			return nil, err
		}
		if !snapshot.Exists {
			return nil, errors.New("config file unavailable")
		}
		var config struct {
			People struct {
				Sweep struct {
					Shared *peoplesweep.SharedProvider `toml:"shared"`
				} `toml:"sweep"`
			} `toml:"people"`
		}
		if _, err := toml.Decode(string(snapshot.Content), &config); err != nil {
			return nil, fmt.Errorf("decode shared provider offer: %w", err)
		}
		return config.People.Sweep.Shared, nil
	}
}
