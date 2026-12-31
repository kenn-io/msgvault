package visual

import (
	"context"
	"errors"
	"fmt"
	"math"
	"net/http"
	"strings"
	"time"

	"go.kenn.io/docbank/document/voyage"
	"go.kenn.io/kit/embedclient"
	"go.kenn.io/kit/embedconfig"
	"go.kenn.io/kit/embedmodel"
	"go.kenn.io/msgvault/internal/vector"
	"go.kenn.io/msgvault/internal/vector/internal/searchhttp"
)

// KitProvider sends visual inputs through Kit's embedding client.
type KitProvider struct {
	client      *embedclient.Client
	fingerprint string
	api         string
}

func NewKitProvider(api, endpoint, model string, dimension int, key string, client *http.Client, fingerprint string) (*KitProvider, error) {
	return newKitProvider(api, endpoint, model, dimension, key, client, fingerprint, 45*time.Second)
}

func newKitProvider(api, endpoint, model string, dimension int, key string, client *http.Client, fingerprint string, timeout time.Duration) (*KitProvider, error) {
	roles := embedconfig.Roles{}
	if strings.HasPrefix(model, "gemini-embedding-2") {
		roles.QueryPrefix = vector.GeminiQueryPrefix
	}
	httpClient := &http.Client{}
	if client != nil {
		copied := *client
		httpClient = &copied
	}
	base := httpClient.Transport
	if base == nil {
		base = searchhttp.NewTransport()
	}
	// Kit retries inside EmbedInputs, so the room policy is checked before
	// every upload, as the Voyage provider does.
	httpClient.Transport = visualPolicyTransport{base: base}
	c, err := embedclient.New(embedclient.Options{
		Model: embedconfig.Model{Name: model, Dimensions: dimension, Metric: embedconfig.MetricCosine, Normalization: embedconfig.NormalizationNone, RequestDimensions: true}, Roles: roles,
		Deployment: embedconfig.Deployment{API: embedconfig.API(api), BaseURL: endpoint, TrustPrivateNetwork: true},
		Batch:      embedconfig.Batch{Items: 1}, Transport: embedconfig.Transport{Timeout: timeout}, APIKey: key, HTTP: httpClient,
	})
	if err != nil {
		return nil, fmt.Errorf("create visual embedding client: %w", err)
	}
	return &KitProvider{client: c, fingerprint: fingerprint, api: api}, nil
}

func (p *KitProvider) PolicyFingerprint() string { return p.fingerprint }

// VisualPolicy leaves Kit-service dimensions to the service and bounds Vertex's axes.
func (p *KitProvider) VisualPolicy() MediaPolicy {
	policy := MediaPolicy{MaxBytes: defaultMaxMediaBytes, MaxPixels: math.MaxInt64, MaxDurationMS: 120_000, IncludeImages: true, IncludeVideo: true, AuthorizedCapabilities: p.AuthorizedCapabilities()}
	if p.api == "vertex" {
		policy.MaxImageAxis = 16_384 // Vertex's maximum image width or height
	}
	return policy
}

func (p *KitProvider) AuthorizedCapabilities() []string {
	return []string{voyage.CapabilityImageJPEG, voyage.CapabilityImagePNG, voyage.CapabilityImageWebP, voyage.CapabilityVideoMP4}
}
func (p *KitProvider) EmbedDocuments(ctx context.Context, documents []DocumentInput) ([]EmbeddingResult, error) {
	inputs := make([]embedclient.Input, len(documents))
	for i, doc := range documents {
		media := doc.Parts[0].Media
		inputs[i] = embedclient.Input{Role: embedconfig.RoleDocument, MediaType: media.MIMEType, Data: media.Bytes}
	}
	vectors, err := p.client.EmbedInputs(ctx, inputs)
	if err != nil {
		return nil, kitError(err)
	}
	results := make([]EmbeddingResult, len(documents))
	for i, doc := range documents {
		results[i] = EmbeddingResult{Owner: doc.Owner, Vector: vectors[i]}
	}
	return results, nil
}
func (p *KitProvider) EmbedQuery(ctx context.Context, query QueryInput) ([]float32, Usage, error) {
	input := embedclient.Input{Role: embedconfig.RoleQuery, Text: query.Text}
	if query.Image != nil {
		input.Text = ""
		input.MediaType = query.Image.MIMEType
		input.Data = query.Image.Bytes
	}
	vectors, err := p.client.EmbedInputs(ctx, []embedclient.Input{input})
	if err != nil {
		return nil, Usage{}, kitError(err)
	}
	return vectors[0], Usage{}, nil
}
func kitError(err error) error {
	if errors.Is(err, embedclient.ErrInvalidVector) {
		return providerMalformedError(err)
	}
	if errors.Is(err, embedmodel.ErrUnsupportedContent) {
		return providerError(ErrProviderConfiguration, 0, err)
	}
	if api, ok := errors.AsType[*embedclient.APIError](err); ok {
		switch {
		case api.Reason == embedclient.ReasonInvalidRequest:
			return providerError(ErrProviderConfiguration, api.StatusCode, err)
		case api.CredentialsRejected():
			return providerError(ErrProviderUnauthorized, api.StatusCode, err)
		case api.InputRejected():
			return providerError(ErrProviderRejected, api.StatusCode, err)
		case api.StatusCode == http.StatusBadRequest || api.StatusCode == http.StatusUnsupportedMediaType ||
			api.StatusCode == http.StatusUnprocessableEntity:
			return providerRetryError(api.StatusCode, api.RetryAfter, api.RetryAfter > 0, errors.Join(ErrProviderRefused, err))
		default:
			return providerRetryError(api.StatusCode, api.RetryAfter, api.RetryAfter > 0, err)
		}
	}
	return providerRetryError(0, 0, false, fmt.Errorf("kit embed: %w", err))
}
