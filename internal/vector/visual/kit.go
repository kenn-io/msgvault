package visual

import (
	"context"
	"errors"
	"fmt"
	"math"
	"net/http"
	"time"

	"go.kenn.io/docbank/document/voyage"
	"go.kenn.io/kit/embedclient"
	"go.kenn.io/kit/embedconfig"
	"go.kenn.io/kit/embedmodel"
	"go.kenn.io/msgvault/internal/vector"
)

// KitProvider sends visual inputs through Kit's embedding client.
type KitProvider struct {
	client      *embedclient.Client
	fingerprint string
	api         string
}

func NewKitProvider(api, endpoint, model string, dimension int, key string, client *http.Client, fingerprint string) (*KitProvider, error) {
	roles := embedconfig.Roles{}
	// Direct Vertex calls need the Gemini query task prefix. A Kit server
	// applies its configured prefixes to role-tagged inputs itself, so adding
	// one here would format the query twice.
	if api == string(embedconfig.APIVertex) && vector.GeminiEmbeddingModel(model) {
		roles.QueryPrefix = vector.GeminiQueryPrefix
	}
	c, err := embedclient.New(embedclient.Options{
		Model: embedconfig.Model{Name: model, Dimensions: dimension, Metric: embedconfig.MetricCosine, Normalization: embedconfig.NormalizationNone, RequestDimensions: true}, Roles: roles,
		Deployment: embedconfig.Deployment{API: embedconfig.API(api), BaseURL: endpoint, TrustPrivateNetwork: true},
		Batch:      embedconfig.Batch{Items: 1}, Transport: embedconfig.Transport{Timeout: 45 * time.Second}, APIKey: key, HTTP: client,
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
	var vectors [][]float32
	var err error
	if p.api == string(embedconfig.APIKit) {
		// The Kit server applies its configured task prefix to the query role.
		vectors, err = p.client.Encode(ctx, 0, []embedclient.Input{input})
	} else {
		vectors, err = p.client.EmbedInputs(ctx, []embedclient.Input{input})
	}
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
		default:
			return providerRetryError(api.StatusCode, api.RetryAfter, api.RetryAfter > 0, err)
		}
	}
	return providerRetryError(0, 0, false, fmt.Errorf("kit embed: %w", err))
}
