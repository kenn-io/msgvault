package tuitest

import (
	"bytes"
	"context"
	"io"
	"os"

	"go.kenn.io/msgvault/internal/deletion"
)

type CaptureManifestSaver struct {
	Manifest *deletion.Manifest
	Err      error
}

func (s *CaptureManifestSaver) SaveManifest(manifest *deletion.Manifest) error {
	if s.Err != nil {
		return s.Err
	}
	s.Manifest = manifest
	return nil
}

type MapAttachmentReader struct {
	Data map[string][]byte
}

func (r MapAttachmentReader) OpenAttachment(_ context.Context, contentHash string) (io.ReadCloser, error) {
	data, ok := r.Data[contentHash]
	if !ok {
		return nil, os.ErrNotExist
	}
	return io.NopCloser(bytes.NewReader(data)), nil
}
