//go:build sqlite_vec || pgvector

package cmd

import (
	"context"
	"fmt"

	"go.kenn.io/msgvault/internal/store"
	"go.kenn.io/msgvault/internal/vector"
	"go.kenn.io/msgvault/internal/vector/embed"
	"go.kenn.io/msgvault/internal/vector/hybrid"
	"go.kenn.io/msgvault/internal/vector/rerank"
)

// newRerankStage builds the [vector.rerank] stage for hybrid/vector searches.
// The default OpenRouter endpoint requires a credential so misconfiguration
// fails upfront rather than producing 401s on every search.
func newRerankStage(cfg vector.Config, mainStore *store.Store, apiKey string) (*hybrid.RerankStage, error) {
	if cfg.Rerank.Endpoint == vector.DefaultRerankEndpoint && apiKey == "" {
		return nil, fmt.Errorf("no API key: set %s or store a %q provider credential",
			cfg.Rerank.EffectiveAPIKeyEnv(), "vector.rerank")
	}
	client, err := rerank.NewCohereClient(rerank.CohereOptions{
		Endpoint: cfg.Rerank.Endpoint,
		APIKey:   apiKey,
		Model:    cfg.Rerank.Model,
		Timeout:  cfg.Rerank.Timeout,
	})
	if err != nil {
		return nil, err
	}
	return &hybrid.RerankStage{
		Reranker:      client,
		Texts:         rerankCandidateTexts(mainStore, embed.PreprocessConfigFor(cfg), cfg.Rerank.MaxCandidateChars),
		Model:         cfg.Rerank.Model,
		Candidates:    cfg.Rerank.Candidates,
		PreparePolicy: mainStore.CaptureConversationPolicyWork,
		AdmitPolicy: func(ctx context.Context, ids []int64) (context.Context, func(context.Context) error) {
			return store.WithConversationPolicyMessageIDs(ctx, ids), store.CheckConversationPolicyAdmission
		},
	}, nil
}

// rerankCandidateTexts loads candidate subjects and bodies in one batch query
// and applies the embedder's preprocessing capped at maxChars characters.
func rerankCandidateTexts(mainStore *store.Store, preprocess embed.PreprocessConfig, maxChars int) hybrid.CandidateTexts {
	return func(ctx context.Context, ids []int64) ([]string, error) {
		byID, err := mainStore.GetMessageRerankTextsContext(ctx, ids)
		if err != nil {
			return nil, fmt.Errorf("load candidate texts: %w", err)
		}
		texts := make([]string, len(ids))
		for i, id := range ids {
			msg, ok := byID[id]
			if !ok {
				continue
			}
			body := embed.HydrationBodyText(msg.MessageType, msg.BodyText, msg.BodyHTML)
			texts[i], _ = embed.Preprocess(msg.Subject, body, maxChars, preprocess)
		}
		return texts, nil
	}
}
