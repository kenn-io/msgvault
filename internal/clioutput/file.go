package clioutput

import (
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"

	"go.kenn.io/kit/atomicfile"
)

// WriteFile replaces the destination only after copying and closing the file.
// A download can verify its contents in closeSource before installation.
func WriteFile(
	outputPath string,
	r io.Reader,
	closeSource func() error,
) (int64, error) {
	dir := filepath.Dir(outputPath)
	if dir == "" {
		dir = "."
	}
	tmp, err := os.CreateTemp(dir, "."+filepath.Base(outputPath)+".tmp-*")
	if err != nil {
		return 0, fmt.Errorf("create output file: %w", err)
	}
	tmpPath := tmp.Name()
	cleanup := true
	defer func() {
		if cleanup {
			_ = os.Remove(tmpPath)
		}
	}()
	if err := tmp.Chmod(0o600); err != nil {
		_ = tmp.Close()
		return 0, fmt.Errorf("set output file permissions: %w", err)
	}

	n, copyErr := io.Copy(tmp, r)
	closeErr := tmp.Close()
	var sourceCloseErr error
	if closeSource != nil {
		sourceCloseErr = closeSource()
	}
	if copyErr != nil || closeErr != nil || sourceCloseErr != nil {
		return 0, errors.Join(
			wrapAttachmentExportError("write file", copyErr),
			wrapAttachmentExportError("close file", closeErr),
			wrapAttachmentExportError("verify downloaded attachment", sourceCloseErr),
		)
	}
	if err := replaceOutputFile(tmpPath, outputPath); err != nil {
		return 0, fmt.Errorf("replace output file: %w", err)
	}
	cleanup = false
	return n, nil
}

func wrapAttachmentExportError(operation string, err error) error {
	if err == nil {
		return nil
	}
	return fmt.Errorf("%s: %w", operation, err)
}

func replaceOutputFile(tmpPath, outputPath string) error {
	info, err := os.Lstat(outputPath)
	if err != nil {
		if os.IsNotExist(err) {
			return atomicfile.Replace(tmpPath, outputPath)
		}
		return err
	}
	if info.IsDir() {
		return fmt.Errorf("output path is a directory: %s", outputPath)
	}

	dir := filepath.Dir(outputPath)
	backup, err := os.CreateTemp(dir, "."+filepath.Base(outputPath)+".old-*")
	if err != nil {
		return fmt.Errorf("create output backup: %w", err)
	}
	backupPath := backup.Name()
	if err := backup.Close(); err != nil {
		_ = os.Remove(backupPath)
		return fmt.Errorf("close output backup: %w", err)
	}
	if err := os.Remove(backupPath); err != nil {
		return fmt.Errorf("prepare output backup: %w", err)
	}

	if err := atomicfile.Replace(outputPath, backupPath); err != nil {
		return fmt.Errorf("backup existing output: %w", err)
	}
	if err := atomicfile.Replace(tmpPath, outputPath); err != nil {
		if restoreErr := atomicfile.Replace(backupPath, outputPath); restoreErr != nil {
			return fmt.Errorf("%w; restore existing output: %w", err, restoreErr)
		}
		return err
	}
	if err := os.Remove(backupPath); err != nil && !os.IsNotExist(err) {
		return fmt.Errorf("remove output backup: %w", err)
	}
	return nil
}
