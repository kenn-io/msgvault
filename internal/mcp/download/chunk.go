package download

import (
	"encoding/base64"
	"errors"
	"fmt"
	"math"
	"strings"

	"go.kenn.io/msgvault/internal/export"
	"go.kenn.io/msgvault/internal/mcp/contract"
)

// Chunk bounds. Each result carries its JSON as both text and structured
// content, so a 1 MiB chunk is about 2.8 MB on the wire; gateway sandboxes
// abort on much larger strings.
const (
	DefaultChunkBytes = 1 << 20
	MaxChunkBytes     = 4 << 20
)

// Chunk is one verified slice of a larger object. The field names
// match the chunk contract other archive bridges use, so one client can
// download from any of them: fetch from offset 0 until complete, then
// check the concatenation against size and sha256.
type Chunk struct {
	Offset     int64  `json:"offset"`
	Length     int64  `json:"length"`
	Size       int64  `json:"size"`
	SHA256     string `json:"sha256"`
	Complete   bool   `json:"complete"`
	DataBase64 string `json:"data_base64"`
}

// ParseArgs reads the optional offset, length, and sha256 arguments.
// present reports whether the caller supplied any of them.
func ParseArgs(args map[string]any) (req Request, present bool, err error) {
	req.Length = DefaultChunkBytes
	if raw, ok := args[contract.ArgOffset]; ok {
		present = true
		v, isNumber := raw.(float64)
		if !isNumber || v != math.Trunc(v) || v < 0 || v > contract.MaxJSONSafeInteger {
			return req, present, errors.New("offset must be a non-negative integer")
		}
		req.Offset = int64(v)
	}
	if raw, ok := args[contract.ArgLength]; ok {
		present = true
		v, isNumber := raw.(float64)
		if !isNumber || v != math.Trunc(v) || v < 1 || v > MaxChunkBytes {
			return req, present, fmt.Errorf("length must be between 1 and %d", MaxChunkBytes)
		}
		req.Length = int64(v)
	}
	if raw, ok := args["sha256"]; ok {
		present = true
		value, ok := raw.(string)
		if !ok || export.ValidateContentHash(value) != nil {
			return req, present, errors.New("sha256 must be a 64-character hexadecimal digest")
		}
		req.Digest = strings.ToLower(value)
	}
	if req.Offset > 0 && req.Digest == "" {
		return req, present, errors.New("sha256 from the first chunk is required when offset is greater than zero")
	}
	return req, present, nil
}

func Slice(data []byte, digest string, req Request) (Chunk, error) {
	size := int64(len(data))
	if req.Offset > size {
		return Chunk{}, fmt.Errorf("offset %d is past the end (size %d)", req.Offset, size)
	}
	end := min(req.Offset+req.Length, size)
	return Chunk{
		Offset:     req.Offset,
		Length:     end - req.Offset,
		Size:       size,
		SHA256:     digest,
		Complete:   end == size,
		DataBase64: base64.StdEncoding.EncodeToString(data[req.Offset:end]),
	}, nil
}
