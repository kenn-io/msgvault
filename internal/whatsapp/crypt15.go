package whatsapp

import (
	"bytes"
	"compress/zlib"
	"crypto/aes"
	"crypto/cipher"
	"crypto/hkdf"
	"crypto/md5" // WhatsApp's optional file checksum.
	"crypto/sha256"
	"encoding/binary"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"os"
	"strings"

	"google.golang.org/protobuf/encoding/protowire"
)

// DecryptCrypt15 authenticates a WhatsApp backup before inflating it into a new file.
func DecryptCrypt15(backupPath, keyText, dbPath string) error {
	key, err := hex.DecodeString(strings.Join(strings.Fields(keyText), ""))
	if err != nil || len(key) != 32 {
		return errors.New("WhatsApp backup key must contain 64 hexadecimal digits")
	}
	data, err := os.ReadFile(backupPath)
	if err != nil {
		return err
	}
	var checked bool
	if len(data) >= md5.Size {
		sum := md5.Sum(data[:len(data)-md5.Size])
		data, checked = bytes.CutSuffix(data, sum[:])
	}
	size, n := binary.Uvarint(data)
	if n <= 0 || size > uint64(len(data)-n) {
		return errCrypt15Header
	}
	end := n + int(size)
	// BackupPrefix.c15_iv (3) contains IV (1).
	iv := crypt15Bytes(crypt15Bytes(data[n:end], 3), 1)
	if len(iv) != 16 {
		return errCrypt15Header
	}
	derived, err := hkdf.Key(sha256.New, key, nil, "backup encryption", 32)
	if err != nil {
		return err
	}
	block, err := aes.NewCipher(derived)
	if err != nil {
		return err
	}
	gcm, err := cipher.NewGCMWithNonceSize(block, len(iv))
	if err != nil {
		return err
	}
	payload := data[end:]
	compressed, err := gcm.Open(payload[:0], iv, payload, nil)
	if err != nil {
		if checked {
			return errors.New("cannot decrypt WhatsApp backup: wrong key")
		}
		return errors.New("cannot decrypt WhatsApp backup: wrong key or damaged file")
	}
	reader, err := zlib.NewReader(bytes.NewReader(compressed))
	if err != nil {
		return fmt.Errorf("open compressed WhatsApp database: %w", err)
	}
	defer reader.Close()
	out, err := os.OpenFile(dbPath, os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0600)
	if err != nil {
		return err
	}
	_, err = io.Copy(out, reader)
	return errors.Join(err, out.Close())
}

var errCrypt15Header = errors.New("not a crypt15 backup or damaged header")

func crypt15Bytes(data []byte, field protowire.Number) []byte {
	for len(data) > 0 {
		num, typ, n := protowire.ConsumeField(data)
		if n < 0 {
			return nil
		}
		if num == field && typ == protowire.BytesType {
			_, _, offset := protowire.ConsumeTag(data)
			value, _ := protowire.ConsumeBytes(data[offset:n])
			return value
		}
		data = data[n:]
	}
	return nil
}
