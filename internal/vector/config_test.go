package vector

import (
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/BurntSushi/toml"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.kenn.io/kit/embedlocal"
)

func TestMultimodalPolicyFingerprint(t *testing.T) {
	var cfg Config
	cfg.Multimodal.Enabled = true
	assert.Empty(t, cfg.MultimodalPolicyFingerprint(""))
	assert.NotEqual(t, "provider", cfg.MultimodalPolicyFingerprint("provider"))
	cfg.Multimodal.IncludeImages = new(false)
	assert.Equal(t, "provider", cfg.MultimodalPolicyFingerprint("provider"))
}

func TestBuiltinTextModelCompatibility(t *testing.T) {
	for _, tc := range []struct {
		name      string
		model     string
		dimension int
		format    EmbeddingAPIFormat
		want      bool
	}{
		{"Nomic alias", "nomic-embed-text:latest", 768, APIFormatOpenAI, true},
		{"Granite", embedlocal.Granite30MModel, 384, APIFormatOpenAI, true},
		{"wrong width", embedlocal.Granite30MModel, 768, APIFormatOpenAI, false},
		{"unknown", "unknown", 384, APIFormatOpenAI, false},
		{"wrong format", embedlocal.Granite30MModel, 384, APIFormatKit, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			cfg := EmbeddingsConfig{Model: tc.model, Dimension: tc.dimension, APIFormat: tc.format, LocalOnly: true}
			assert.Equal(t, tc.want, cfg.LocalCompatible())
		})
	}
}

func TestConfig_Validate(t *testing.T) {
	tests := []struct {
		name    string
		mutate  func(*Config)
		wantErr string
	}{
		{"OK", func(c *Config) {}, ""},
		{"MissingEndpoint", func(c *Config) { c.Embeddings.Endpoint = "" }, "endpoint"},
		{"InvalidEndpoint", func(c *Config) { c.Embeddings.Endpoint = "::not a url" }, "endpoint"},
		{"MissingScheme", func(c *Config) { c.Embeddings.Endpoint = "mac-studio:8080/v1" }, "endpoint"},
		{"UnsupportedScheme_FTP", func(c *Config) { c.Embeddings.Endpoint = "ftp://host/v1" }, "endpoint"},
		{"UnsupportedScheme_File", func(c *Config) { c.Embeddings.Endpoint = "file:///tmp/endpoint" }, "endpoint"},
		{"Hostless", func(c *Config) { c.Embeddings.Endpoint = "http:///v1" }, "endpoint"},
		{"HTTPS_OK", func(c *Config) { c.Embeddings.Endpoint = "https://host:8080/v1" }, ""},
		{"PgvectorBackend_OK", func(c *Config) { c.Backend = "pgvector" }, ""},
		{"OpenAIAPIFormat_OK", func(c *Config) { c.Embeddings.APIFormat = APIFormatOpenAI }, ""},
		{"KitAPIFormat_OK", func(c *Config) { c.Embeddings.APIFormat = APIFormatKit }, ""},
		{"VoyageContextualAPIFormat_OK", func(c *Config) {
			c.Embeddings.APIFormat = APIFormatVoyageContextual
			c.Embeddings.Model = "voyage-context-4"
		}, ""},
		{"VoyageContextualModelMismatch", func(c *Config) {
			c.Embeddings.APIFormat = APIFormatVoyageContextual
			c.Embeddings.Model = "another-model"
		}, "voyage-context-4"},
		{"UnknownAPIFormat", func(c *Config) { c.Embeddings.APIFormat = "mystery" }, "api_format"},
		{"ZeroDim", func(c *Config) { c.Embeddings.Dimension = 0 }, "dimension"},
		{"NegativeDim", func(c *Config) { c.Embeddings.Dimension = -1 }, "dimension"},
		{"UnknownBackend", func(c *Config) { c.Backend = "mystery" }, "backend"},
		{"ZeroBatch", func(c *Config) { c.Embeddings.BatchSize = 0 }, "batch_size"},
		{"MissingModel", func(c *Config) { c.Embeddings.Model = "" }, "model"},
		{"DocumentPrefixTooLarge", func(c *Config) {
			c.Embeddings.DocumentPrefix = strings.Repeat("x", maxEmbeddingTaskPrefixUTF8Bytes+1)
		}, "document_prefix"},
		{"QueryPrefixTooLarge", func(c *Config) {
			c.Embeddings.QueryPrefix = strings.Repeat("x", maxEmbeddingTaskPrefixUTF8Bytes+1)
		}, "query_prefix"},
		{"PrefixLimitOK", func(c *Config) {
			c.Embeddings.DocumentPrefix = strings.Repeat("x", maxEmbeddingTaskPrefixUTF8Bytes)
			c.Embeddings.QueryPrefix = strings.Repeat("x", maxEmbeddingTaskPrefixUTF8Bytes)
		}, ""},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			c := validConfig()
			tt.mutate(&c)
			err := c.Validate()
			if tt.wantErr == "" {
				require.NoError(t, err)
				return
			}
			require.Error(t, err, "expected error containing %q", tt.wantErr)
			assert.Contains(t, err.Error(), tt.wantErr)
		})
	}
}

func TestEmbeddingsConfigValidateRejectsCredentialBearingEndpointComponents(t *testing.T) {
	tests := []struct {
		name     string
		endpoint string
	}{
		{name: "userinfo", endpoint: "https://user:password@host.example/v1"},
		{name: "query", endpoint: "https://host.example/v1?api_key=secret"},
		{name: "fragment", endpoint: "https://host.example/v1#secret"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			cfg := validConfig().Embeddings
			cfg.Endpoint = tt.endpoint
			err := cfg.Validate()
			require.Error(t, err)
			assert.NotContains(t, err.Error(), "password")
			assert.NotContains(t, err.Error(), "secret")
		})
	}
}

func validConfig() Config {
	return Config{
		Enabled: true,
		Backend: "sqlite-vec",
		DBPath:  "/tmp/v.db",
		Embeddings: EmbeddingsConfig{
			Endpoint:      "http://localhost:8080/v1",
			Model:         "nomic-embed-text",
			Dimension:     768,
			BatchSize:     32,
			Timeout:       10 * time.Second,
			MaxRetries:    2,
			MaxInputChars: 16000,
		},
		Search: SearchConfig{
			RRFK:              60,
			KPerSignal:        100,
			SubjectBoost:      2.0,
			MaxPageSizeHybrid: new(50),
		},
	}
}

// TestPreprocessConfig_Defaults covers the pointer-bool semantics: nil
// means "default true"; an explicit false in TOML must be preserved even
// when the sibling field is left unset.
func TestPreprocessConfig_Defaults(t *testing.T) {
	tests := []struct {
		name            string
		toml            string
		wantStripQuotes bool
		wantStripSig    bool
	}{
		{
			name:            "both_omitted",
			toml:            ``,
			wantStripQuotes: true,
			wantStripSig:    true,
		},
		{
			name: "both_explicit_true",
			toml: `
strip_quotes = true
strip_signatures = true
`,
			wantStripQuotes: true,
			wantStripSig:    true,
		},
		{
			name: "both_explicit_false",
			toml: `
strip_quotes = false
strip_signatures = false
`,
			wantStripQuotes: false,
			wantStripSig:    false,
		},
		{
			name: "quotes_false_signatures_omitted",
			toml: `
strip_quotes = false
`,
			wantStripQuotes: false,
			wantStripSig:    true,
		},
		{
			name: "signatures_false_quotes_omitted",
			toml: `
strip_signatures = false
`,
			wantStripQuotes: true,
			wantStripSig:    false,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			var p PreprocessConfig
			_, err := toml.Decode(tt.toml, &p)
			require.NoError(t, err, "decode")
			assert.Equal(t, tt.wantStripQuotes, p.StripQuotesEnabled())
			assert.Equal(t, tt.wantStripSig, p.StripSignaturesEnabled())
		})
	}
}

// TestPreprocessConfig_NewToggleDefaults exercises the pointer-bool
// behavior of the four sanitization toggles added alongside the original
// strip_quotes / strip_signatures pair: each defaults to true when
// omitted, and an explicit false in TOML is preserved verbatim.
func TestPreprocessConfig_NewToggleDefaults(t *testing.T) {
	t.Run("all_omitted_default_true", func(t *testing.T) {
		assert := assert.New(t)
		var p PreprocessConfig
		_, err := toml.Decode(``, &p)
		require.NoError(t, err, "decode")
		assert.True(p.StripHTMLEnabled())
		assert.True(p.StripBase64Enabled())
		assert.True(p.StripURLTrackingEnabled())
		assert.True(p.CollapseWhitespaceEnabled())
	})

	t.Run("all_explicit_false", func(t *testing.T) {
		assert := assert.New(t)
		var p PreprocessConfig
		raw := `
strip_html = false
strip_base64 = false
strip_url_tracking = false
collapse_whitespace = false
`
		_, err := toml.Decode(raw, &p)
		require.NoError(t, err, "decode")
		assert.False(p.StripHTMLEnabled())
		assert.False(p.StripBase64Enabled())
		assert.False(p.StripURLTrackingEnabled())
		assert.False(p.CollapseWhitespaceEnabled())
	})

	t.Run("one_false_others_default_true", func(t *testing.T) {
		assert := assert.New(t)
		var p PreprocessConfig
		_, err := toml.Decode(`strip_base64 = false`, &p)
		require.NoError(t, err, "decode")
		assert.False(p.StripBase64Enabled(), "StripBase64Enabled should be false (explicit)")
		assert.True(p.StripHTMLEnabled(), "omitted toggles should still default to true")
		assert.True(p.StripURLTrackingEnabled(), "omitted toggles should still default to true")
		assert.True(p.CollapseWhitespaceEnabled(), "omitted toggles should still default to true")
	})
}

// TestApplyDefaults_OverridesZeroValues verifies that zero-valued numeric
// fields get normalized to the documented defaults, so an omitted (or
// explicit 0) max_retries / timeout in TOML doesn't silently disable the
// underlying behavior.
func TestApplyDefaults_OverridesZeroValues(t *testing.T) {
	assert := assert.New(t)
	c := Config{
		Backend:    "", // defaults to sqlite-vec
		Embeddings: EmbeddingsConfig{},
		// Preprocess intentionally left with nil pointers to confirm
		// ApplyDefaults doesn't clobber them.
		Preprocess: PreprocessConfig{
			StripQuotes: new(false), // explicit user intent
		},
	}
	c.ApplyDefaults()

	assert.Equal("sqlite-vec", c.Backend)
	assert.Equal(32, c.Embeddings.BatchSize)
	assert.Equal(30*time.Second, c.Embeddings.Timeout)
	assert.Equal(3, c.Embeddings.MaxRetries)
	assert.Equal(32768, c.Embeddings.MaxInputChars)
	assert.Equal(60, c.Search.RRFK)
	assert.Equal(100, c.Search.KPerSignal)
	assert.InDelta(2.0, c.Search.SubjectBoost, 1e-9)
	assert.Equal("auto", c.Search.SQLiteAccelerator)
	assert.Equal(8, c.Search.ANNNProbe)
	assert.Equal(8, c.Search.ANNOversample)
	assert.GreaterOrEqual(c.Search.ANNThreads, 1)
	assert.LessOrEqual(c.Search.ANNThreads, 128)
	if assert.NotNil(c.Search.MaxPageSizeHybrid, "Search.MaxPageSizeHybrid should be set") {
		assert.Equal(50, *c.Search.MaxPageSizeHybrid)
	}
	// Preprocess pointer must not be clobbered.
	assert.False(c.Preprocess.StripQuotesEnabled(), "user explicitly set false")
	assert.True(c.Preprocess.StripSignaturesEnabled(), "unset → default")
}

func TestConfigValidateSQLiteAcceleratorSearchSettings(t *testing.T) {
	tests := []struct {
		name   string
		mutate func(*Config)
		want   string
	}{
		{name: "mode", mutate: func(c *Config) { c.Search.SQLiteAccelerator = "surprise" }, want: "sqlite_accelerator"},
		{name: "nprobe", mutate: func(c *Config) { c.Search.ANNNProbe = -1 }, want: "ann_nprobe"},
		{name: "oversample", mutate: func(c *Config) { c.Search.ANNOversample = -1 }, want: "ann_oversample"},
		{name: "threads", mutate: func(c *Config) { c.Search.ANNThreads = 129 }, want: "ann_threads"},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			c := validConfig()
			c.ApplyDefaults()
			tc.mutate(&c)
			err := c.Validate()
			require.Error(t, err)
			assert.ErrorContains(t, err, tc.want)
		})
	}
}

func TestConfigValidateSQLiteAcceleratorZeroValuesUseDefaults(t *testing.T) {
	c := validConfig()
	c.Search = SearchConfig{}
	require.NoError(t, c.Validate())
}

func TestConfigGenerationFingerprintIgnoresSQLiteAcceleratorTuning(t *testing.T) {
	c := validConfig()
	c.ApplyDefaults()
	want := c.GenerationFingerprint()
	c.Search.SQLiteAccelerator = "exact"
	c.Search.ANNNProbe = 17
	c.Search.ANNOversample = 19
	c.Search.ANNThreads = 3
	assert.Equal(t, want, c.GenerationFingerprint())
}

// TestApplyDefaults_PreservesExplicitMaxPageSizeHybridZero guards the
// "no clamp" sentinel: a user who explicitly sets
// `max_page_size_hybrid = 0` (an int* in TOML) wants to disable the
// per-request clamp, and ApplyDefaults must not silently rewrite that
// to 50. Repeated ApplyDefaults calls (Load() runs it twice) must not
// clobber the explicit zero either.
func TestApplyDefaults_PreservesExplicitMaxPageSizeHybridZero(t *testing.T) {
	c := Config{
		Search: SearchConfig{MaxPageSizeHybrid: new(0)},
	}
	c.ApplyDefaults()
	c.ApplyDefaults() // idempotent: second call must not clobber
	assert.Equal(t, 0, c.Search.MaxPageSizeHybridClamp(), "explicit user disable")
}

func TestEmbeddingsConfig_ETAWindowDefault(t *testing.T) {
	var c Config
	c.Embeddings.Endpoint = "http://localhost:1234/v1"
	c.ApplyDefaults()
	require.Equal(t, 10, c.Embeddings.ETAWindow, "ETAWindow default")
}

func TestEmbeddingsConfig_ETAWindowExplicit(t *testing.T) {
	var c Config
	c.Embeddings.Endpoint = "http://localhost:1234/v1"
	c.Embeddings.ETAWindow = 25
	c.ApplyDefaults()
	require.Equal(t, 25, c.Embeddings.ETAWindow, "ETAWindow explicit")
}

// TestEmbeddingsConfig_APIFormatDefaultsToOpenAI catches a zero-value
// configuration selecting no usable embedding request contract.
func TestEmbeddingsConfig_APIFormatDefaultsToOpenAI(t *testing.T) {
	cfg := Config{}
	cfg.ApplyDefaults()
	assert.Equal(t, APIFormatOpenAI, cfg.Embeddings.EffectiveAPIFormat())
}

// TestGenerationFingerprint_ChangesForVoyageContextual catches contextual
// vectors being mixed into an existing OpenAI-compatible generation.
func TestGenerationFingerprint_ChangesForVoyageContextual(t *testing.T) {
	openAI := validConfig()
	contextual := openAI
	contextual.Embeddings.APIFormat = APIFormatVoyageContextual
	assert.NotEqual(t, openAI.GenerationFingerprint(), contextual.GenerationFingerprint())
	assert.Contains(t, contextual.GenerationFingerprint(), fmt.Sprintf(":v%d", contextPolicyVersion))
}

// TestGenerationFingerprint_ExplicitOpenAIPreservesLegacyBytes catches an
// explicit OpenAI mode unnecessarily staling an existing default generation.
func TestGenerationFingerprint_ExplicitOpenAIPreservesLegacyBytes(t *testing.T) {
	implicit := validConfig()
	explicit := implicit
	explicit.Embeddings.APIFormat = APIFormatOpenAI
	assert.Equal(t, implicit.GenerationFingerprint(), explicit.GenerationFingerprint())
}

// TestSearchConfig_PointerSemantics_FromTOML rounds out the
// pointer-semantic guarantee at the TOML decode layer: omitted →
// nil → ApplyDefaults fills 50; explicit 0 → preserved; explicit
// positive → preserved.
func TestSearchConfig_PointerSemantics_FromTOML(t *testing.T) {
	cases := []struct {
		name      string
		tomlInput string
		want      int
	}{
		{"omitted_defaults_to_50", `[search]`, 50},
		{"explicit_zero_disables_clamp", "[search]\nmax_page_size_hybrid = 0", 0},
		{"explicit_positive_preserved", "[search]\nmax_page_size_hybrid = 200", 200},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			var c Config
			_, err := toml.Decode(tc.tomlInput, &c)
			require.NoError(t, err, "decode")
			c.ApplyDefaults()
			assert.Equal(t, tc.want, c.Search.MaxPageSizeHybridClamp())
		})
	}
}

// TestPreprocessConfig_FingerprintFormat pins the human-readable format
// (p<ver>-<flags>) so the generation-fingerprint string in stats output
// and DB rows is stable for operators.
func TestPreprocessConfig_FingerprintFormat(t *testing.T) {
	allOn := PreprocessConfig{}
	assert.Equal(t, "p1-111111", allOn.Fingerprint(), "default Fingerprint()")

	f := false
	allOff := PreprocessConfig{
		StripQuotes:        &f,
		StripSignatures:    &f,
		StripHTML:          &f,
		StripBase64:        &f,
		StripURLTracking:   &f,
		CollapseWhitespace: &f,
	}
	assert.Equal(t, "p1-000000", allOff.Fingerprint(), "all-off Fingerprint()")
}

// TestPreprocessConfig_FingerprintChangesPerToggle ensures every toggle
// participates in the fingerprint so flipping any one of them stales
// the index. Without per-toggle coverage a future refactor could
// accidentally drop one from the hash and re-introduce the silent
// mid-generation policy drift this fingerprint was built to prevent.
func TestPreprocessConfig_FingerprintChangesPerToggle(t *testing.T) {
	baseline := PreprocessConfig{}.Fingerprint()
	f := false
	cases := []struct {
		name string
		cfg  PreprocessConfig
	}{
		{"strip_quotes", PreprocessConfig{StripQuotes: &f}},
		{"strip_signatures", PreprocessConfig{StripSignatures: &f}},
		{"strip_html", PreprocessConfig{StripHTML: &f}},
		{"strip_base64", PreprocessConfig{StripBase64: &f}},
		{"strip_url_tracking", PreprocessConfig{StripURLTracking: &f}},
		{"collapse_whitespace", PreprocessConfig{CollapseWhitespace: &f}},
	}
	seen := map[string]string{baseline: "all-on baseline"}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got := tc.cfg.Fingerprint()
			assert.NotEqual(t, baseline, got, "Fingerprint() with %s=false should differ from baseline", tc.name)
			if other, dup := seen[got]; dup {
				assert.Failf(t, "Fingerprint collision",
					"Fingerprint() with %s=false = %q, collides with %s",
					tc.name, got, other)
			}
			seen[got] = tc.name
		})
	}
}

// TestConfig_GenerationFingerprintFolds checks the full identifier
// composition. The shape is
// "<model>:<dim>:<preprocess>:c<maxchars>:e<embed_policy>" — every
// segment must contribute so an operator switching the model, any
// preprocess toggle, the truncation cap, or the embed-worker output
// layout stales the existing index instead of silently mixing
// inconsistently-prepared vectors.
func TestConfig_GenerationFingerprintFolds(t *testing.T) {
	base := Config{
		Embeddings: EmbeddingsConfig{Model: "nomic-embed", Dimension: 768, MaxInputChars: 6000},
	}
	got := base.GenerationFingerprint()
	want := fmt.Sprintf("nomic-embed:768:p1-111111:c6000:e%d", embedPolicyVersion)
	assert.Equal(t, want, got)

	// Flipping the model invalidates.
	modelChanged := base
	modelChanged.Embeddings.Model = "snowflake-arctic"
	assert.NotEqual(t, got, modelChanged.GenerationFingerprint(), "GenerationFingerprint should change when Model changes")

	// Flipping a preprocess toggle invalidates too — this is the gap
	// the reviewer flagged in round one. Without folding Preprocess
	// into the fingerprint, the active generation would keep absorbing
	// new vectors built under a different sanitization policy.
	f := false
	preprocessChanged := base
	preprocessChanged.Preprocess.StripHTML = &f
	assert.NotEqual(t, got, preprocessChanged.GenerationFingerprint(), "GenerationFingerprint should change when strip_html flips to false")
}

// TestConfig_GenerationFingerprint_IncludesMaxInputChars pins the gap
// flagged in roborev round two: MaxInputChars is the rune-bounded
// truncation cap fed straight into Preprocess() by the embed worker,
// so changing it produces a different embedded string for any message
// whose preprocessed form exceeds either the old or new cap. Two
// different cap values therefore produce two different embedding
// spaces and must not share one active generation.
func TestConfig_GenerationFingerprint_IncludesMaxInputChars(t *testing.T) {
	base := Config{
		Embeddings: EmbeddingsConfig{Model: "m", Dimension: 8, MaxInputChars: 6000},
	}
	baseline := base.GenerationFingerprint()

	bumped := base
	bumped.Embeddings.MaxInputChars = 12000
	assert.NotEqual(t, baseline, bumped.GenerationFingerprint(),
		"GenerationFingerprint should change when MaxInputChars goes 6000→12000")

	// The zero-cap case (Preprocess treats <=0 as "no truncation")
	// must also be distinguishable from any positive cap, otherwise
	// disabling truncation later wouldn't stale a generation that had
	// always been truncating.
	zeroed := base
	zeroed.Embeddings.MaxInputChars = 0
	assert.NotEqual(t, baseline, zeroed.GenerationFingerprint(),
		"GenerationFingerprint should change when MaxInputChars goes 6000→0")
}

func TestConfig_GenerationFingerprint_IncludesEmbeddingPrefixes(t *testing.T) {
	check := assert.New(t)
	const base = `
[embeddings]
model = "nomic-embed-text"
dimension = 768
max_input_chars = 2000
`
	decode := func(t *testing.T, suffix string) Config {
		t.Helper()
		var cfg Config
		_, err := toml.Decode(base+suffix, &cfg)
		require.NoError(t, err)
		return cfg
	}

	unprefixed := decode(t, "")
	documentPrefixed := decode(t, `document_prefix = "search_document: "`)
	queryPrefixed := decode(t, `query_prefix = "search_query: "`)
	bothPrefixed := decode(t, `
document_prefix = "search_document: "
query_prefix = "search_query: "
`)

	check.NotEqual(unprefixed.GenerationFingerprint(), documentPrefixed.GenerationFingerprint())
	check.NotEqual(unprefixed.GenerationFingerprint(), queryPrefixed.GenerationFingerprint())
	check.NotEqual(documentPrefixed.GenerationFingerprint(), bothPrefixed.GenerationFingerprint())
	check.NotEqual(queryPrefixed.GenerationFingerprint(), bothPrefixed.GenerationFingerprint())
}

func TestConfig_GenerationFingerprint_EmbeddingPrefixEncodingIsUnambiguous(t *testing.T) {
	left := Config{Embeddings: EmbeddingsConfig{
		Model: "m", Dimension: 8, MaxInputChars: 2000,
		DocumentPrefix: "a\x1fb", QueryPrefix: "c",
	}}
	right := left
	right.Embeddings.DocumentPrefix = "a"
	right.Embeddings.QueryPrefix = "b\x1fc"

	assert.NotEqual(t, left.GenerationFingerprint(), right.GenerationFingerprint())
}

func TestConfig_GenerationFingerprint_IncludesEmbedScope(t *testing.T) {
	base := Config{
		Embeddings: EmbeddingsConfig{Model: "m", Dimension: 8, MaxInputChars: 6000},
	}
	baseline := base.GenerationFingerprint()

	scoped := base
	scoped.Embed.Scope.MessageTypes = []string{"MMS", "sms", "sms"}

	assert.NotEqual(t, baseline, scoped.GenerationFingerprint(),
		"GenerationFingerprint should change when embedding is scoped")
	assert.Contains(t, scoped.GenerationFingerprint(), ":smt-mms,sms",
		"scope fingerprint should normalize and sort message types")
}

// TestConfig_GenerationFingerprint_IncludesEmbedScopeSources pins the account
// dimension: resolved source IDs fold into the generation fingerprint, so an
// account-scoped build never shares a generation with a full-corpus one.
func TestConfig_GenerationFingerprint_IncludesEmbedScopeSources(t *testing.T) {
	base := Config{
		Embeddings: EmbeddingsConfig{Model: "m", Dimension: 8, MaxInputChars: 6000},
	}
	baseline := base.GenerationFingerprint()

	scoped := base
	scoped.Embed.Scope.SourceIDs = []int64{7, 3, 7}

	assert.NotEqual(t, baseline, scoped.GenerationFingerprint(),
		"GenerationFingerprint should change when embedding is scoped to accounts")
	assert.Contains(t, scoped.GenerationFingerprint(), ":ssrc-3,7",
		"scope fingerprint should normalize and sort source IDs")

	combined := base
	combined.Embed.Scope.MessageTypes = []string{"email"}
	combined.Embed.Scope.SourceIDs = []int64{3}
	assert.Contains(t, combined.GenerationFingerprint(), ":smt-email:src-3",
		"message types and source IDs compose in one scope fingerprint")
}

func TestConfig_MultimodalEnabledWithoutTextVectors(t *testing.T) {
	require := require.New(t)
	assert := assert.New(t)
	var cfg Config
	_, err := toml.Decode(`[multimodal]
enabled = true
provider = "voyage"
model = "voyage-multimodal-3.5"
dimension = 1024
`, &cfg)
	require.NoError(err)
	cfg.ApplyDefaults()

	assert.False(cfg.Enabled)
	assert.True(cfg.AnyLaneEnabled())
	require.NoError(cfg.Validate())
	assert.True(cfg.Multimodal.ImagesEnabled())
	assert.True(cfg.Multimodal.VideoEnabled())
	assert.True(cfg.Multimodal.ImageQueriesEnabled())
	assert.False(cfg.Multimodal.AnimatedGIFsEnabled(),
		"animated GIF stays opt-in; probed authority is still required at runtime")
}

func TestMultimodalDefaultsPreserveExplicitOptOuts(t *testing.T) {
	require := require.New(t)
	assert := assert.New(t)
	var cfg Config
	_, err := toml.Decode(`[multimodal]
enabled = true
include_images = false
include_video = true
allow_image_queries = false
`, &cfg)
	require.NoError(err)
	cfg.ApplyDefaults()

	assert.False(cfg.Multimodal.ImagesEnabled())
	assert.True(cfg.Multimodal.VideoEnabled())
	assert.False(cfg.Multimodal.ImageQueriesEnabled())
	assert.Equal("voyage", cfg.Multimodal.Provider)
	assert.Equal("https://api.voyageai.com/v1", cfg.Multimodal.Endpoint)
	assert.Equal("VOYAGE_API_KEY", cfg.Multimodal.APIKeyEnv)
	assert.Equal("voyage-multimodal-3.5", cfg.Multimodal.Model)
	assert.Equal(1024, cfg.Multimodal.Dimension)
	assert.Equal(4000, cfg.Multimodal.MaxContextChars)
}

func TestBuiltinImageQueriesDisabled(t *testing.T) {
	for _, allow := range []*bool{nil, new(true), new(false)} {
		cfg := MultimodalConfig{Enabled: true, Provider: "builtin", AllowImageQueries: allow}
		assert.False(t, cfg.ImageQueriesEnabled())
	}
}

func TestMultimodalValidation(t *testing.T) {
	tests := []struct {
		name    string
		mutate  func(*Config)
		wantErr string
	}{
		{name: "valid"},
		{name: "provider", mutate: func(c *Config) { c.Multimodal.Provider = "other" }, wantErr: "provider"},
		{name: "endpoint", mutate: func(c *Config) { c.Multimodal.Endpoint = "file:///tmp/provider" }, wantErr: "endpoint"},
		{name: "proxy endpoint", mutate: func(c *Config) { c.Multimodal.Endpoint = "https://proxy.example.test/v1" }, wantErr: "pinned provider endpoint"},
		{name: "model", mutate: func(c *Config) { c.Multimodal.Model = "voyage-4-large" }, wantErr: "model"},
		{name: "dimension", mutate: func(c *Config) { c.Multimodal.Dimension = 768 }, wantErr: "dimension"},
		{name: "context cap", mutate: func(c *Config) { c.Multimodal.MaxContextChars = -1 }, wantErr: "max_context_chars"},
		{name: "key env", mutate: func(c *Config) { c.Multimodal.APIKeyEnv = "BAD-NAME" }, wantErr: "api_key_env"},
		{name: "builtin video", mutate: func(c *Config) {
			c.Multimodal = MultimodalConfig{Enabled: true, Provider: "builtin", IncludeVideo: new(true)}
			c.ApplyDefaults()
		}, wantErr: "include_video"},
		{name: "builtin model", mutate: func(c *Config) {
			c.Multimodal = MultimodalConfig{Enabled: true, Provider: "builtin", Model: "other-model"}
			c.ApplyDefaults()
		}, wantErr: "model"},
		{name: "no document media", mutate: func(c *Config) {
			c.Multimodal.IncludeImages = new(false)
			c.Multimodal.IncludeAnimatedGIFs = new(false)
			c.Multimodal.IncludeVideo = new(false)
		}, wantErr: "media type"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			cfg := Config{Multimodal: MultimodalConfig{Enabled: true}}
			cfg.ApplyDefaults()
			if tt.mutate != nil {
				tt.mutate(&cfg)
			}
			err := cfg.Validate()
			if tt.wantErr == "" {
				require.NoError(t, err)
				return
			}
			require.Error(t, err)
			assert.ErrorContains(t, err, tt.wantErr)
		})
	}
}

func TestMultimodalFingerprintChangesForPolicyAndScope(t *testing.T) {
	base := Config{Multimodal: MultimodalConfig{Enabled: true}}
	base.ApplyDefaults()
	baseline := base.MultimodalGenerationFingerprint()
	assert.Equal(t, "visual-v1-2fbd4d25c1f7aea0203e4ae4b535355b5149e0a8b54be698b6215695abfa2643", baseline)

	tests := []struct {
		name   string
		mutate func(*Config)
	}{
		{name: "endpoint", mutate: func(c *Config) { c.Multimodal.Endpoint = "https://voyage.example.test/v1" }},
		{name: "model", mutate: func(c *Config) { c.Multimodal.Model = "replacement-model" }},
		{name: "dimension", mutate: func(c *Config) { c.Multimodal.Dimension = 2048 }},
		{name: "context", mutate: func(c *Config) { c.Multimodal.MaxContextChars++ }},
		{name: "images", mutate: func(c *Config) { c.Multimodal.IncludeImages = new(false) }},
		{name: "video", mutate: func(c *Config) { c.Multimodal.IncludeVideo = new(false) }},
		{name: "image queries", mutate: func(c *Config) { c.Multimodal.AllowImageQueries = new(false) }},
		{name: "scope", mutate: func(c *Config) { c.Multimodal.Scope.MessageTypes = []string{"MMS", "beeper"} }},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			changed := base
			tt.mutate(&changed)
			assert.NotEqual(t, baseline, changed.MultimodalGenerationFingerprint())
		})
	}

	equivalentEndpoint := base
	equivalentEndpoint.Multimodal.Endpoint = "HTTPS://API.VOYAGEAI.COM/v1/"
	assert.Equal(t, baseline, equivalentEndpoint.MultimodalGenerationFingerprint(),
		"endpoint identity should normalize scheme, host, and trailing slash")

	operationalOnly := base
	operationalOnly.Multimodal.APIKeyEnv = "ROTATED_VOYAGE_KEY"
	operationalOnly.Multimodal.Schedule.Cron = "*/5 * * * *"
	operationalOnly.Multimodal.Schedule.RunAfterSync = true
	assert.Equal(t, baseline, operationalOnly.MultimodalGenerationFingerprint(),
		"credentials and scheduling do not change model input policy")
}

func TestVoyageKeyDoesNotEnableMultimodal(t *testing.T) {
	assert := assert.New(t)
	var cfg Config
	cfg.ApplyDefaults()

	assert.Equal("VOYAGE_API_KEY", cfg.Multimodal.APIKeyEnv)
	assert.False(cfg.Multimodal.Enabled)
	assert.False(cfg.AnyLaneEnabled())
	assert.False(cfg.Multimodal.ImagesEnabled())
}

func TestMultimodalValidateCoversDisabledLaneForProbe(t *testing.T) {
	require := require.New(t)
	var cfg Config
	// The probe runs before the lane is enabled, so Config.Validate skips
	// these settings. The exported MultimodalConfig.Validate must still
	// refuse a foreign destination, keeping its credential off Voyage.
	_, err := toml.Decode(`[multimodal]
enabled = false
endpoint = "https://gateway.internal.example/v1"
api_key_env = "INTERNAL_GATEWAY_KEY"
`, &cfg)
	require.NoError(err)
	cfg.ApplyDefaults()
	require.NoError(cfg.Validate(), "disabled lanes stay out of Config.Validate")
	err = cfg.Multimodal.Validate()
	require.Error(err)
	require.Contains(err.Error(), "pinned provider endpoint")
}

func TestMultimodalRejectsAnimatedGIFsWithoutImages(t *testing.T) {
	require := require.New(t)
	var cfg Config
	// The runtime media policy only admits animated media when still images
	// are enabled; an animated-only lane would reject every attachment yet
	// still validate and activate.
	_, err := toml.Decode(`[multimodal]
enabled = true
include_images = false
include_video = false
include_animated_gifs = true
`, &cfg)
	require.NoError(err)
	cfg.ApplyDefaults()
	err = cfg.Validate()
	require.Error(err)
	require.Contains(err.Error(), "include_animated_gifs")
}

func TestKitMultimodalConfig(t *testing.T) {
	for _, tt := range []struct {
		name, api, endpoint string
		valid               bool
	}{
		{"kit", "kit", "https://embed.example.com/v1", true},
		{"vertex", "vertex", "https://us-central1-aiplatform.googleapis.com/v1/projects/project-a/locations/us-central1/publishers/google/models", true},
		{"missing endpoint", "kit", "", false},
	} {
		t.Run(tt.name, func(t *testing.T) {
			cfg := Config{Multimodal: MultimodalConfig{Enabled: true, Provider: tt.api, Endpoint: tt.endpoint, Model: "model", Dimension: 1024}}
			if tt.api == "vertex" {
				cfg.Multimodal.Model = "gemini-embedding-2"
			}
			cfg.ApplyDefaults()
			if tt.valid {
				require.NoError(t, cfg.Validate())
			} else {
				require.ErrorContains(t, cfg.Validate(), "endpoint")
			}
		})
	}
	invalidModel := Config{Multimodal: MultimodalConfig{Enabled: true, Provider: "vertex", Endpoint: "https://aiplatform.googleapis.com/v1/projects/project-a/locations/global/publishers/google/models", Model: "text-embedding-005", Dimension: 1024}}
	invalidModel.ApplyDefaults()
	require.ErrorContains(t, invalidModel.Validate(), "gemini-embedding-2")
	cfg := Config{Multimodal: MultimodalConfig{Provider: "kit"}}
	cfg.ApplyDefaults()
	assert.Empty(t, cfg.Multimodal.Endpoint)
	assert.Empty(t, cfg.Multimodal.Model)
	assert.Equal(t, 1024, cfg.Multimodal.Dimension)
	assert.Empty(t, cfg.Multimodal.APIKeyEnv)
	cfg.Multimodal.Endpoint = "https://embed.example.com/v1"
	cfg.Multimodal.Model = "model"
	cfg.Multimodal.IncludeAnimatedGIFs = new(true)
	require.ErrorContains(t, cfg.Multimodal.Validate(), "animated_gifs")
}

func TestKitVisualFingerprintIgnoresContext(t *testing.T) {
	cfg := Config{Multimodal: MultimodalConfig{Provider: "vertex", Endpoint: "https://example.com/v1", Model: "gemini-embedding-2", Dimension: 1024}}
	cfg.ApplyDefaults()
	before := cfg.MultimodalGenerationFingerprint()
	cfg.Multimodal.MaxContextChars++
	assert.Equal(t, before, cfg.MultimodalGenerationFingerprint())
}

func TestKitTextFormatFingerprint(t *testing.T) {
	cfg := validConfig()
	openAI := cfg.GenerationFingerprint()
	cfg.Embeddings.APIFormat = APIFormatOpenAI
	cfg.Embeddings.Endpoint = "http://other.example:8080/v1"
	assert.Equal(t, openAI, cfg.GenerationFingerprint(), "openai fingerprints stay endpoint-independent")

	cfg.Embeddings.APIFormat = APIFormatKit
	cfg.Embeddings.Endpoint = "http://server-a.example:8080/v1"
	serverA := cfg.GenerationFingerprint()
	assert.True(t, strings.HasPrefix(serverA, openAI+":akit:d"), serverA)
	assert.NotContains(t, serverA, "server-a.example")

	cfg.Embeddings.Endpoint = "HTTP://Server-A.example:8080/v1/"
	assert.Equal(t, serverA, cfg.GenerationFingerprint(), "normalized destination")

	cfg.Embeddings.Endpoint = "http://server-b.example:8080/v1"
	assert.NotEqual(t, serverA, cfg.GenerationFingerprint(), "switching servers stales the generation")

	cfg.Embeddings.Endpoint = "https://server.example/tenant/a%2Fb/v1"
	escaped := cfg.GenerationFingerprint()
	cfg.Embeddings.Endpoint = "https://server.example/tenant/a/b/v1"
	assert.NotEqual(t, escaped, cfg.GenerationFingerprint(), "escaped path separators distinguish destinations")
}

func TestKitTextRejectsEmbeddingRequestURLs(t *testing.T) {
	for _, endpoint := range []string{"https://server.example/v1/embed", "https://server.example/v1/embeddings/"} {
		t.Run(endpoint, func(t *testing.T) {
			cfg := validConfig().Embeddings
			cfg.APIFormat, cfg.Endpoint = APIFormatKit, endpoint
			assert.Error(t, cfg.Validate())
		})
	}
}

func TestGenerationPolicyRecognizesStoredFormats(t *testing.T) {
	cfg := validConfig()
	known := cfg.GenerationFingerprint()
	cfg.Embeddings.APIFormat = APIFormatKit
	kit := cfg.GenerationFingerprint()
	cfg.Embeddings.APIFormat = APIFormatVoyageContextual
	contextual := cfg.GenerationFingerprint()
	for _, tc := range []struct {
		name        string
		fingerprint string
		want        bool
	}{
		{"current", known, false},
		{"kit", kit, false},
		{"contextual", contextual, false},
		{"scope", known + ":smt-email,sms:src-3,7", false},
		{"future preprocessing flag", strings.Replace(known, "p1-111111", "p1-1111111", 1), true},
		{"future worker", strings.Replace(known, ":e1", ":e2", 1), true},
		{"unknown suffix", known + ":zfuture:dabc", true},
		{"unknown API", known + ":akit2:dabc", true},
		{"legacy", "old:4", false},
		{"unknown", "old:4:future", true},
		{"unknown numeric extension", known + ":2", true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			assert.Equal(t, tc.want, NewerGenerationPolicy(Generation{Model: "old", Dimension: 4, Fingerprint: tc.fingerprint}))
		})
	}
}

func TestEmbeddingsRequiredFields(t *testing.T) {
	for _, format := range []EmbeddingAPIFormat{APIFormatOpenAI, APIFormatKit, APIFormatVoyageContextual} {
		t.Run(string(format), func(t *testing.T) {
			cfg := validConfig().Embeddings
			cfg.APIFormat = format
			cfg.Endpoint = ""
			err := cfg.Validate()
			var field *FieldError
			require.ErrorAs(t, err, &field)
			require.ErrorIs(t, err, ErrRequired)
			assert.Equal(t, "vector.embeddings.endpoint", field.Key)
			cfg.Endpoint = "https://example.com"
			cfg.Model = ""
			err = cfg.Validate()
			require.ErrorAs(t, err, &field)
			require.ErrorIs(t, err, ErrRequired)
			assert.Equal(t, "vector.embeddings.model", field.Key)
		})
	}
}

func TestRerankDefaultsAndValidation(t *testing.T) {
	assert, require := assert.New(t), require.New(t)
	cfg := validConfig()
	_, err := toml.Decode("[rerank]\nenabled = true\n", &cfg)
	require.NoError(err)
	cfg.ApplyDefaults()
	require.NoError(cfg.Validate())
	assert.Equal(RerankConfig{
		Enabled:           true,
		Endpoint:          "https://openrouter.ai/api/v1",
		Model:             "cohere/rerank-4-pro",
		Candidates:        50,
		MaxCandidateChars: 4000,
		Timeout:           10 * time.Second,
	}, cfg.Rerank)
	assert.Empty(cfg.Rerank.APIKeyEnv, "default OpenRouter env name must stay synthesized, not persisted")
	assert.Equal("OPENROUTER_API_KEY", cfg.Rerank.EffectiveAPIKeyEnv())

	// Custom endpoint does not inherit OPENROUTER_API_KEY.
	custom := validConfig()
	_, err = toml.Decode("[rerank]\nenabled = true\nendpoint = \"http://127.0.0.1:8000/v1/\"\nmodel = \"BAAI/bge-reranker-v2-m3\"\ndefault = true\n", &custom)
	require.NoError(err)
	custom.ApplyDefaults()
	require.NoError(custom.Validate())
	assert.Equal("http://127.0.0.1:8000/v1", custom.Rerank.Endpoint)
	assert.Empty(custom.Rerank.APIKeyEnv)
	assert.Empty(custom.Rerank.EffectiveAPIKeyEnv())
	assert.True(custom.Rerank.Default)

	// Explicitly configured api_key_env is preserved for custom endpoints.
	explicit := custom
	explicit.Rerank.APIKeyEnv = "CUSTOM_RERANK_KEY"
	assert.Equal("CUSTOM_RERANK_KEY", explicit.Rerank.EffectiveAPIKeyEnv())

	// Rerank settings do not change embedding generation fingerprint.
	base := validConfig()
	base.ApplyDefaults()
	assert.Equal(base.GenerationFingerprint(), custom.GenerationFingerprint())

	// Shared/automatic built-in search leaves vector.enabled false with no text
	// provider configured; rerank must validate its own fields without rejecting
	// that startup state, while a configured-but-disabled text provider is still
	// rejected below.
	shared := Config{Rerank: RerankConfig{Enabled: true}}
	shared.ApplyDefaults()
	require.NoError(shared.Validate())
	sharedBad := shared
	sharedBad.Rerank.Candidates = 101
	require.ErrorContains(sharedBad.Validate(), "vector.rerank.candidates")

	for _, tc := range []struct {
		name   string
		mutate func(*Config)
		want   string
	}{
		{"requires vector.enabled", func(c *Config) { c.Enabled = false }, "requires vector.enabled = true"},
		{"endpoint scheme", func(c *Config) { c.Rerank.Endpoint = "ftp://example.com" }, "vector.rerank.endpoint"},
		{"endpoint credentials", func(c *Config) { c.Rerank.Endpoint = "https://u:p@example.com/v1" }, "must not contain"},
		{"api_key_env", func(c *Config) { c.Rerank.APIKeyEnv = "BAD-NAME" }, "vector.rerank.api_key_env"},
		{"blank model", func(c *Config) { c.Rerank.Model = " " }, "vector.rerank.model"},
		{"candidates over max", func(c *Config) { c.Rerank.Candidates = 101 }, "vector.rerank.candidates"},
		{"max_candidate_chars", func(c *Config) { c.Rerank.MaxCandidateChars = 32001 }, "vector.rerank.max_candidate_chars"},
		{"negative timeout", func(c *Config) { c.Rerank.Timeout = -time.Second }, "vector.rerank.timeout"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			c := validConfig()
			c.Rerank.Enabled = true
			c.ApplyDefaults()
			tc.mutate(&c)
			err := c.Validate()
			require.Error(err)
			assert.Contains(err.Error(), tc.want)
		})
	}
}

func TestLegacyDimensionSuffix(t *testing.T) {
	assert.False(t, NewerGenerationPolicy(Generation{Model: "amazon.titan-embed-text-v2:0", Dimension: 1024, Fingerprint: "amazon.titan-embed-text-v2:0:1024"}))
	assert.True(t, NewerGenerationPolicy(Generation{Model: "model:123", Dimension: 4, Fingerprint: "model:future:4"}))
	assert.True(t, NewerGenerationPolicy(Generation{Model: "wrong", Dimension: 4, Fingerprint: "wrong:4:future:2"}))
	assert.False(t, NewerGenerationPolicy(Generation{Model: "name:v1", Dimension: 768, Fingerprint: "name:v1:768"}))
}
