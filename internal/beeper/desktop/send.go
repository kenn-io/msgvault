package desktop

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json/v2"
	"errors"
	"fmt"
	"io"
	"mime"
	"mime/multipart"
	"net/http"
	"net/textproto"
	"net/url"
	"path/filepath"
	"time"
)

// ArchivedSampleTolerance allows for timestamp precision differences between
// the API and the archive's stored sent_at (driver/backend rounding). A
// re-assigned message ID would land at an unrelated timestamp.
const ArchivedSampleTolerance = 2 * time.Second

// SendParams describes one message. Text, UploadID, or both must be set.
type SendParams struct {
	Text             string
	ReplyToMessageID string
	UploadID         string
}

// SendResult is the destination and pending message ID Beeper accepted.
type SendResult struct {
	ChatID           string `json:"chatID"`
	PendingMessageID string `json:"pendingMessageID"`
}

type sendAttachment struct {
	UploadID string `json:"uploadID"`
}

// SendMessage posts one message once. The endpoint takes no idempotency key,
// so a failure without a status may still have sent the message.
func (c *Client) SendMessage(ctx context.Context, chatID string, params SendParams) (SendResult, error) {
	body := struct {
		Text             string          `json:"text,omitempty"`
		ReplyToMessageID string          `json:"replyToMessageID,omitempty"`
		Attachment       *sendAttachment `json:"attachment,omitempty"`
	}{Text: params.Text, ReplyToMessageID: params.ReplyToMessageID}
	if params.UploadID != "" {
		body.Attachment = &sendAttachment{UploadID: params.UploadID}
	}
	encoded, err := json.Marshal(body)
	if err != nil {
		return SendResult{}, err
	}
	path := "/v1/chats/" + url.PathEscape(chatID) + "/messages"
	data, err := c.writeOnce(ctx, http.MethodPost, path, "application/json", bytes.NewReader(encoded), c.HTTPClient.Timeout)
	if err != nil {
		return SendResult{}, err
	}
	var response SendResult
	if err := json.Unmarshal(data, &response); err != nil {
		return SendResult{}, &WriteError{Err: err}
	}
	if response.ChatID == "" || response.PendingMessageID == "" {
		return SendResult{}, &WriteError{Err: errors.New("missing chat or pending message ID")}
	}
	return response, nil
}

// UploadAsset streams one file to Beeper once and returns its upload ID. The
// content type comes from the file name, or from the content when the
// extension is unknown.
func (c *Client) UploadAsset(ctx context.Context, file io.Reader, fileName string) (string, error) {
	mimeType := mime.TypeByExtension(filepath.Ext(fileName))
	if mimeType == "" {
		buffered := bufio.NewReader(file)
		prefix, err := buffered.Peek(512)
		if err != nil && !errors.Is(err, io.EOF) {
			return "", fmt.Errorf("sniff upload content type: %w", err)
		}
		mimeType = http.DetectContentType(prefix)
		file = buffered
	}
	reader, writer := io.Pipe()
	multipartWriter := multipart.NewWriter(writer)
	done := make(chan error, 1)
	go func() {
		header := make(textproto.MIMEHeader)
		header.Set("Content-Disposition", mime.FormatMediaType("form-data", map[string]string{"name": "file", "filename": fileName}))
		header.Set("Content-Type", mimeType)
		part, err := multipartWriter.CreatePart(header)
		if err == nil {
			_, err = io.Copy(part, file)
		}
		if err == nil {
			err = multipartWriter.Close()
		}
		_ = writer.CloseWithError(err)
		done <- err
	}()
	data, err := c.writeOnce(ctx, http.MethodPost, "/v1/assets/upload", multipartWriter.FormDataContentType(), reader, 0)
	// Closing the read side unblocks the writer if Beeper answered early.
	_ = reader.CloseWithError(err)
	uploadErr := <-done
	if err != nil {
		return "", err
	}
	uploadID, responseErr := decodeUploadResponse(data)
	// Beeper may answer before consuming the body. Its rejection or usable
	// receipt takes precedence over the interrupted multipart write.
	if failure, ok := errors.AsType[*WriteError](responseErr); responseErr == nil || ok && failure.Status == http.StatusBadRequest {
		return uploadID, responseErr
	}
	if uploadErr != nil {
		return "", uploadErr
	}
	return "", responseErr
}

// decodeUploadResponse extracts the upload ID. Beeper can answer 200 with an
// error payload instead of an ID; that answer is a permanent rejection.
func decodeUploadResponse(data []byte) (string, error) {
	var response struct {
		UploadID string `json:"uploadID"`
		Error    string `json:"error"`
	}
	if err := json.Unmarshal(data, &response); err != nil {
		return "", &WriteError{Err: err}
	}
	if response.Error != "" {
		return "", &WriteError{Status: http.StatusBadRequest, Err: ErrPermanentResponse}
	}
	if response.UploadID == "" {
		return "", &WriteError{Err: errors.New("upload did not return an asset")}
	}
	return response.UploadID, nil
}

// ErrArchivedMessageMismatch reports a live message whose identity or
// timestamp differs from the archived copy.
var ErrArchivedMessageMismatch = errors.New("archived message identity or timestamp mismatch")

// VerifyArchivedMessage checks that an archived reply target still names the
// same live message.
func (c *Client) VerifyArchivedMessage(ctx context.Context, chatID, messageID string, sentAt time.Time) error {
	message, err := c.GetMessage(ctx, chatID, messageID)
	if err != nil {
		return err
	}
	delta := message.Timestamp.Sub(sentAt)
	if message.ID != messageID || message.ChatID != chatID || delta < -ArchivedSampleTolerance || delta > ArchivedSampleTolerance {
		return fmt.Errorf("archived reply target no longer matches Beeper: %w", ErrArchivedMessageMismatch)
	}
	return nil
}
