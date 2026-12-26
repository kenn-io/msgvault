package visual

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"image"
	"image/draw"
	"image/jpeg"
	_ "image/png" // Register PNG decoding.
	"net/http"
	"sync"
	"time"

	"github.com/disintegration/imaging"
	"go.kenn.io/docbank/document/voyage"
	"go.kenn.io/msgvault/internal/vector"
	xdraw "golang.org/x/image/draw"
	_ "golang.org/x/image/webp" // Register WebP decoding.
)

var ErrModelsMissing = errors.New("local photo models are not installed")

// BuiltinProvider prepares still images for the local embedding server.
type BuiltinProvider struct {
	connect     func(context.Context) (string, error)
	download    func(context.Context) (string, error)
	client      *http.Client
	fingerprint string

	mu             sync.Mutex
	provider       *KitProvider
	connecting     chan struct{}
	downloading    bool
	downloadFailed bool
}

func NewBuiltinProvider(connect func(context.Context) (string, error), client *http.Client, fingerprint string) *BuiltinProvider {
	return &BuiltinProvider{connect: connect, client: client, fingerprint: fingerprint}
}

// SetDownload registers the online connector before the provider is shared.
func (p *BuiltinProvider) SetDownload(download func(context.Context) (string, error)) {
	p.download = download
}

func (p *BuiltinProvider) DownloadFailed() bool {
	p.mu.Lock()
	defer p.mu.Unlock()
	return p.downloadFailed
}

func (p *BuiltinProvider) Download(ctx context.Context) error {
	_, err := p.getProvider(ctx, true)
	return err
}

func (p *BuiltinProvider) Connect(ctx context.Context) error {
	_, err := p.getProvider(ctx, false)
	return err
}

func (p *BuiltinProvider) getProvider(ctx context.Context, download bool) (*KitProvider, error) {
	for {
		p.mu.Lock()
		if p.provider != nil {
			provider := p.provider
			p.mu.Unlock()
			return provider, nil
		}
		// Scheduled passes may hold the archive gate. Never hold it for a download.
		if p.downloading && !download {
			p.mu.Unlock()
			return nil, ErrModelsMissing
		}
		if p.connecting != nil {
			connecting := p.connecting
			p.mu.Unlock()
			select {
			case <-ctx.Done():
				return nil, ctx.Err()
			case <-connecting:
				continue
			}
		}
		p.connecting = make(chan struct{})
		p.downloading = download
		connect := p.connect
		if download && p.download != nil {
			connect = p.download
		}
		p.mu.Unlock()
		endpoint, err := connect(ctx)
		var provider *KitProvider
		if err == nil {
			provider, err = newKitProvider("kit", endpoint, vector.BuiltinVisualModel, 768, "", p.client, p.fingerprint, 5*time.Minute)
		}
		p.mu.Lock()
		p.provider = provider
		p.downloading = false
		if download {
			p.downloadFailed = err != nil
		}
		close(p.connecting)
		p.connecting = nil
		p.mu.Unlock()
		return provider, err
	}
}
func (p *BuiltinProvider) invalidateOnConnectionError(ctx context.Context, provider *KitProvider, err error) {
	var providerErr *ProviderError
	if ctx.Err() != nil || !errors.As(err, &providerErr) || !errors.Is(providerErr.Kind, ErrProviderRetryable) || providerErr.StatusCode != 0 {
		return
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.provider == provider {
		p.provider = nil
	}
}
func (p *BuiltinProvider) PolicyFingerprint() string { return p.fingerprint }
func (p *BuiltinProvider) AuthorizedCapabilities() []string {
	return []string{voyage.CapabilityImageJPEG, voyage.CapabilityImagePNG, voyage.CapabilityImageWebP}
}

// maxBuiltinImageAxis is the longest side a JPEG can have. Scaling uses memory for every
// source row and column, so an image one pixel wide needs gigabytes within MaxPixels alone.
const maxBuiltinImageAxis = 65_535

func (p *BuiltinProvider) VisualPolicy() MediaPolicy {
	return MediaPolicy{MaxBytes: 20 << 20, MaxPixels: 64_000_000, MaxImageAxis: maxBuiltinImageAxis, IncludeImages: true, AuthorizedCapabilities: p.AuthorizedCapabilities()}
}
func builtinJPEG(input *MediaInput) (*MediaInput, error) {
	img, err := imaging.Decode(bytes.NewReader(input.Bytes), imaging.AutoOrientation(true))
	if err != nil {
		return nil, fmt.Errorf("decode image: %w", err)
	}
	bounds := img.Bounds()
	w, h := bounds.Dx(), bounds.Dy()
	if max(w, h) > 1024 {
		scale := max(w, h)
		w = max(1, w*1024/scale)
		h = max(1, h*1024/scale)
	}
	dst := image.NewRGBA(image.Rect(0, 0, w, h))
	draw.Draw(dst, dst.Bounds(), image.White, image.Point{}, draw.Src)
	xdraw.CatmullRom.Scale(dst, dst.Bounds(), img, bounds, draw.Over, nil)
	var data bytes.Buffer
	if err := jpeg.Encode(&data, dst, nil); err != nil {
		return nil, fmt.Errorf("encode JPEG preview: %w", err)
	}
	out := *input
	out.Bytes, out.MIMEType = data.Bytes(), "image/jpeg"
	return &out, nil
}
func (p *BuiltinProvider) EmbedDocuments(ctx context.Context, docs []DocumentInput) ([]EmbeddingResult, error) {
	provider, err := p.getProvider(ctx, false)
	if err != nil {
		return nil, providerError(ErrProviderConfiguration, 0, err)
	}
	copies := make([]DocumentInput, len(docs))
	for i, doc := range docs {
		copies[i] = doc
		copies[i].Parts = append([]InputPart(nil), doc.Parts...)
		media, err := builtinJPEG(doc.Parts[0].Media)
		if err != nil {
			return nil, providerError(ErrProviderRejected, 0, err)
		}
		copies[i].Parts[0].Media = media
	}
	result, err := provider.EmbedDocuments(ctx, copies)
	if err != nil {
		p.invalidateOnConnectionError(ctx, provider, err)
		return nil, err
	}
	for i := range result {
		result[i].Vector = append(result[i].Vector, make([]float32, 256)...)
	}
	return result, nil
}
func (p *BuiltinProvider) EmbedQuery(ctx context.Context, query QueryInput) ([]float32, Usage, error) {
	provider, err := p.getProvider(ctx, false)
	if err != nil {
		return nil, Usage{}, err
	}
	query.Text = "search_query: " + query.Text
	result, usage, err := provider.EmbedQuery(ctx, query)
	if err != nil {
		p.invalidateOnConnectionError(ctx, provider, err)
		return nil, usage, err
	}
	return append(result, make([]float32, 256)...), usage, nil
}
