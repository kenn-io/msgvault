package api

import (
	"errors"
	"fmt"
	"net/http"
	"os"
	"path/filepath"
	"slices"
	"strings"

	"github.com/adrg/xdg"
	"github.com/danielgtaylor/huma/v2"
)

type mailFile struct {
	Name      string `json:"name"`
	Path      string `json:"path"`
	SizeBytes int64  `json:"size_bytes"`
}

type mailFilesResponse struct {
	Files []mailFile `json:"files"`
}

func registerMailFileRoutes(api huma.API) {
	op := rawAPIV1Operation("listMailFiles", http.MethodGet, "/mail-files", "List mail files in Downloads")
	op.Responses = jsonResponsesFor[mailFilesResponse](api)
	addErrorResponses(api, op.Responses, http.StatusUnauthorized, http.StatusInternalServerError)
	registerRawHumaRoute(api, op, withServer((*Server).handleListMailFiles))
}

func (s *Server) handleListMailFiles(w http.ResponseWriter, r *http.Request) {
	writeMailFiles(w, xdg.UserDirs.Download)
}

func writeMailFiles(w http.ResponseWriter, downloads string) {
	files, err := listMailFiles(downloads)
	if err != nil {
		writeError(w, http.StatusInternalServerError, "mail_files_failed", "Msgvault can't read Downloads. Allow access in system settings, or enter the file location.")
		return
	}
	writeJSON(w, http.StatusOK, mailFilesResponse{Files: files})
}

func listMailFiles(downloads string) ([]mailFile, error) {
	files := []mailFile{}
	info, err := os.Stat(downloads)
	if errors.Is(err, os.ErrNotExist) {
		return files, nil
	}
	if err != nil {
		return nil, err
	}
	if !info.IsDir() {
		return nil, fmt.Errorf("downloads path is not a directory: %s", downloads)
	}
	var readDir func(string, bool) error
	readDir = func(rel string, takeouts bool) error {
		entries, err := os.ReadDir(filepath.Join(downloads, rel))
		if errors.Is(err, os.ErrNotExist) {
			return nil
		}
		if err != nil {
			return err
		}
		for _, entry := range entries {
			name := filepath.Join(rel, entry.Name())
			path := filepath.Join(downloads, name)
			if takeouts && entry.IsDir() && strings.HasPrefix(entry.Name(), "Takeout") {
				_ = readDir(filepath.Join(name, "Mail"), false)
				continue
			}
			ext := filepath.Ext(entry.Name())
			if !strings.EqualFold(ext, ".mbox") && !strings.EqualFold(ext, ".pst") && !strings.EqualFold(ext, ".zip") {
				continue
			}
			info, err := os.Stat(path)
			if err != nil {
				continue
			}
			if !info.Mode().IsRegular() {
				continue
			}
			files = append(files, mailFile{Name: name, Path: path, SizeBytes: info.Size()})
		}
		return nil
	}
	if err := readDir("", true); err != nil {
		return nil, err
	}
	slices.SortFunc(files, func(a, b mailFile) int { return strings.Compare(a.Path, b.Path) })
	return files, nil
}
