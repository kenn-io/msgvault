package clitest

import "go.kenn.io/msgvault/internal/chatwoot"

// NewChatwootClient disables request pacing for local fixture servers.
func NewChatwootClient(url string, accountID int64, token string) (*chatwoot.Client, error) {
	client, err := chatwoot.NewClient(url, accountID, token)
	if err != nil {
		return nil, err
	}
	return client.WithoutRateLimit(), nil
}
