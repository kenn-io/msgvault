package apitest

import (
	"bytes"
	"context"
	"io"
	"os"

	"go.kenn.io/msgvault/internal/store"
)

type FixedFileBlobStore struct{ Content []byte }

func (s FixedFileBlobStore) OpenStream(context.Context, string) (io.ReadCloser, int64, error) {
	return io.NopCloser(bytes.NewReader(s.Content)), int64(len(s.Content)), nil
}

type CountingFileBlobStore struct{ Calls int }

func (s *CountingFileBlobStore) OpenStream(context.Context, string) (io.ReadCloser, int64, error) {
	s.Calls++
	return nil, 0, os.ErrPermission
}

type FileCatalog struct {
	Files      map[int64]store.FileMetadata
	BatchCalls int
	BatchIDs   []int64
}

func (s *FileCatalog) GetFileMetadata(_ context.Context, id int64) (*store.FileMetadata, error) {
	file, ok := s.Files[id]
	if !ok {
		return nil, nil //nolint:nilnil // not-found is the expected catalog contract
	}
	return &file, nil
}

func (s *FileCatalog) GetFileMetadataBatch(_ context.Context, ids []int64) (map[int64]store.FileMetadata, error) {
	s.BatchCalls++
	s.BatchIDs = append([]int64(nil), ids...)
	result := make(map[int64]store.FileMetadata, len(ids))
	for _, id := range ids {
		if file, ok := s.Files[id]; ok {
			result[id] = file
		}
	}
	return result, nil
}
