package config

import (
	"net/url"
	"strings"
)

// credentialBinding ties an endpoint setting to the credential that gets sent
// to it. When the endpoint's origin changes, the stored credential must not
// silently follow: it is cleared unless the same PATCH explicitly provides a
// replacement, so a retained secret can never be replayed to a new
// destination after restart.
type credentialBinding struct {
	endpointKey     string
	credentialKey   string
	currentEndpoint func(*Config) string
	credentialSet   func(*Config) bool
}

var credentialBindings = []credentialBinding{
	{
		endpointKey:     "integrations.tasks.endpoint",
		credentialKey:   "integrations.tasks.api_key",
		currentEndpoint: func(c *Config) string { return c.Integrations.Tasks.Endpoint },
		credentialSet:   func(c *Config) bool { return c.Integrations.Tasks.APIKey != "" },
	},
	{
		endpointKey:     "integrations.kata.endpoint",
		credentialKey:   "integrations.kata.api_key",
		currentEndpoint: func(c *Config) string { return c.Integrations.Kata.Endpoint },
		credentialSet:   func(c *Config) bool { return c.Integrations.Kata.APIKey != "" },
	},
}

// EndpointOrigin reduces an endpoint to the destination that would receive
// credentials: scheme plus host for URLs with a host, the socket or opaque
// path otherwise, and the trimmed raw value when it is not a URL. Values that
// cannot be proven to name the same destination compare as different, which
// errs toward clearing the credential.
func EndpointOrigin(endpoint string) string {
	trimmed := strings.TrimSpace(endpoint)
	parsed, err := url.Parse(trimmed)
	if err != nil || parsed.Scheme == "" {
		return trimmed
	}
	scheme := strings.ToLower(parsed.Scheme)
	if parsed.Host != "" {
		address := parsed.Host
		// The default port names the same destination as no port.
		if port := parsed.Port(); scheme == "https" && port == "443" || scheme == "http" && port == "80" {
			address = strings.TrimSuffix(address, ":"+port)
		}
		// IPv6 interface zones are case-sensitive destination identities.
		host, zone, zoned := strings.Cut(address, "%")
		origin := scheme + "://" + strings.ToLower(host)
		if zoned {
			origin += "%" + zone
		}
		return origin
	}
	return scheme + "://" + parsed.Opaque + parsed.Path
}

// environmentKeyBinding ties an endpoint setting to the environment variable
// whose key gets sent to it. The variable was chosen on the host for the old
// destination, and only the host can choose one for the new destination.
type environmentKeyBinding struct {
	endpointKey     string
	variableKey     string
	currentEndpoint func(*Config) string
	currentVariable func(*Config) string
}

var environmentKeyBindings = []environmentKeyBinding{
	{
		endpointKey:     "vector.embeddings.endpoint",
		variableKey:     "vector.embeddings.api_key_env",
		currentEndpoint: func(c *Config) string { return c.Vector.Embeddings.Endpoint },
		currentVariable: func(c *Config) string { return c.Vector.Embeddings.APIKeyEnv },
	},
	{
		endpointKey:     "vector.multimodal.endpoint",
		variableKey:     "vector.multimodal.api_key_env",
		currentEndpoint: func(c *Config) string { return c.Vector.Multimodal.Endpoint },
		currentVariable: func(c *Config) string { return c.Vector.Multimodal.APIKeyEnv },
	},
	{
		endpointKey:     "vector.rerank.endpoint",
		variableKey:     "vector.rerank.api_key_env",
		currentEndpoint: func(c *Config) string { return c.Vector.Rerank.Endpoint },
		currentVariable: func(c *Config) string { return c.Vector.Rerank.APIKeyEnv },
	},
}

// CredentialSeveranceEdits returns the extra edits that clear credentials
// whose endpoint origin is being changed by this PATCH without an explicit
// credential update alongside it.
func CredentialSeveranceEdits(current *Config, edits []Edit) []Edit {
	byKey := make(map[string]any, len(edits))
	for _, edit := range edits {
		byKey[edit.Key] = edit.Value
	}
	var severance []Edit
	for _, binding := range credentialBindings {
		endpointValue, endpointEdited := byKey[binding.endpointKey]
		if !endpointEdited {
			continue
		}
		endpoint, ok := endpointValue.(string)
		if !ok || EndpointOrigin(endpoint) == EndpointOrigin(binding.currentEndpoint(current)) {
			continue
		}
		if _, credentialEdited := byKey[binding.credentialKey]; credentialEdited {
			continue
		}
		if !binding.credentialSet(current) {
			continue
		}
		severance = append(severance, Edit{Key: binding.credentialKey, Value: ""})
	}
	for _, binding := range environmentKeyBindings {
		endpoint, edited := byKey[binding.endpointKey].(string)
		if edited && binding.currentVariable(current) != "" &&
			EndpointOrigin(endpoint) != EndpointOrigin(binding.currentEndpoint(current)) {
			severance = append(severance, Edit{Key: binding.variableKey, Value: ""})
		}
	}
	return severance
}
