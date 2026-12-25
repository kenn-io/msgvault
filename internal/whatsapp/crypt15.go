package whatsapp

import (
	"bytes"
	"compress/zlib"
	"context"
	"crypto/aes"
	"crypto/cipher"
	"crypto/hkdf"
	"crypto/md5" // #nosec G501 -- WhatsApp specifies MD5 for the optional file checksum.
	"crypto/sha256"
	"encoding/binary"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"os"
	"strings"

	"google.golang.org/protobuf/encoding/protowire"

	"go.kenn.io/msgvault/internal/export"
)

// DecryptCrypt15 authenticates a WhatsApp backup before inflating it into a new file.
func DecryptCrypt15(ctx context.Context, backupPath, keyText, dbPath string) error {
	keyText = strings.TrimPrefix(keyText, "\uFEFF")
	key, err := hex.DecodeString(strings.Join(strings.Fields(keyText), ""))
	if err != nil || len(key) != 32 {
		return errors.New("the key file must contain only the 64-digit key (numbers 0-9 and letters a-f; spaces and line breaks are fine); correct the file, then try again")
	}
	data, err := os.ReadFile(backupPath)
	if err != nil {
		return fmt.Errorf("cannot read the WhatsApp backup: %w; check the path and that you have permission to read the file", err)
	}
	var checked bool
	if len(data) >= md5.Size {
		sum := md5.Sum(data[:len(data)-md5.Size]) // #nosec G401 -- Only diagnoses corruption. GCM authenticates the payload.
		data, checked = bytes.CutSuffix(data, sum[:])
	}
	size, n := binary.Uvarint(data)
	if n <= 0 || size > uint64(len(data)-n) { // #nosec G115 -- A positive Uvarint count cannot exceed len(data).
		return errCrypt15Header
	}
	end := n + int(size) // #nosec G115 -- size is bounded by len(data)-n above.
	// BackupPrefix.c15_iv (3) contains IV (1).
	iv := crypt15Bytes(crypt15Bytes(data[n:end], 3), 1)
	if len(iv) != 16 {
		return errCrypt15Header
	}
	derived, err := hkdf.Key(sha256.New, key, nil, "backup encryption", 32)
	if err != nil {
		return err //nolint:wrapcheck // Preserve the original HKDF diagnostic.
	}
	block, err := aes.NewCipher(derived)
	if err != nil {
		return err //nolint:wrapcheck // Preserve the original AES diagnostic.
	}
	gcm, err := cipher.NewGCMWithNonceSize(block, len(iv))
	if err != nil {
		return err //nolint:wrapcheck // Preserve the original GCM diagnostic.
	}
	payload := data[end:]
	compressed, err := gcm.Open(payload[:0], iv, payload, nil)
	if err != nil {
		if checked {
			return errors.New("wrong key for this WhatsApp backup; use the 64-digit key that was set when the backup was made (password and passkey backups are not supported)")
		}
		return errors.New("wrong key or damaged WhatsApp backup; check that the 64-digit key is the one set when the backup was made, then copy the backup from the phone again")
	}
	reader, err := zlib.NewReader(bytes.NewReader(compressed))
	if err != nil {
		return fmt.Errorf("the key is right, but the database inside the WhatsApp backup cannot be read: %w; make a new backup in WhatsApp, then import that", err)
	}
	defer func() { _ = reader.Close() }()
	out, err := os.OpenFile(dbPath, os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0600)
	if err != nil {
		return fmt.Errorf("cannot create the decrypted database: %w; check the free space and permissions of the temporary directory, then try again", err)
	}
	_, err = io.Copy(out, &export.ContextReader{Context: ctx, Reader: reader}) // #nosec G110 -- Stream the authenticated local backup to disk without limiting database size.
	if err := errors.Join(err, out.Close()); err != nil {
		return fmt.Errorf("cannot finish decrypting the WhatsApp backup: %w; free enough disk space for the full database and try again, or make a new backup if space is not the problem", err)
	}
	return nil
}

var errCrypt15Header = errors.New("the file is not a crypt15 backup, or it is damaged; copy msgstore.db.crypt15 from the phone again, or leave out --key-file if the database is already decrypted")

func crypt15Bytes(data []byte, field protowire.Number) []byte {
	var value []byte
	for len(data) > 0 {
		num, typ, n := protowire.ConsumeField(data)
		if n < 0 {
			return nil
		}
		if num == field && typ == protowire.BytesType {
			_, _, offset := protowire.ConsumeTag(data)
			value, _ = protowire.ConsumeBytes(data[offset:n])
		}
		data = data[n:]
	}
	return value
}
