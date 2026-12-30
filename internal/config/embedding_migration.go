package config

import (
	"crypto/sha256"
	"encoding/json/v2"
	"errors"
	"fmt"
	"net/url"
	"reflect"
	"strings"

	"github.com/BurntSushi/toml"
	"go.kenn.io/msgvault/internal/vector"
)

// GraniteMigrationDigest returns the indexing settings digest and the saved
// marker that distinguishes an interrupted migration from a manual model change.
func GraniteMigrationDigest(file ConfigFile) (string, map[string]any, error) {
	var data map[string]any
	if _, err := toml.Decode(string(file.Content), &data); err != nil {
		return "", nil, fmt.Errorf("decode settings: %w", err)
	}
	vec, _ := data["vector"].(map[string]any)
	marker, ok := vec["granite_migration"].(map[string]any)
	if vec["granite_migration"] != nil && !ok {
		return "", nil, errors.New("invalid embedding migration marker")
	}
	if marker != nil {
		if err := validateMigrationMarker(marker); err != nil {
			return "", nil, err
		}
	}
	embed, _ := vec["embed"].(map[string]any)
	encoded, err := json.Marshal([]any{vec["embeddings"], vec["preprocess"], embed["scope"]}, json.Deterministic(true))
	if err != nil {
		return "", nil, err
	}
	return fmt.Sprintf("%x", sha256.Sum256(encoded)), marker, nil
}

func validateMigrationMarker(marker map[string]any) error {
	settings, _ := marker["settings"].(string)
	switch {
	case marker["version"] == int64(1):
		if len(marker) != 2 || settings == "" {
			return errors.New("invalid Granite migration marker")
		}
	case marker["version"] == int64(2) && marker["target"] == "nemotron":
		server, _ := marker["server"].(string)
		source, _ := marker["archive_scope_digest"].(string)
		fields := ServerRecipeEdit(vector.EmbeddingsConfig{}).Values
		if len(marker) != 6+len(fields) || settings == "" || len(source) != sha256.Size*2 ||
			vector.ValidateKitBaseURL(server) != nil || server != KitServerBase(server) ||
			(marker["state"] != "requested" && marker["state"] != "building") {
			return errors.New("invalid Nemotron migration marker")
		}
		for key, value := range fields {
			if _, ok := value.(int); ok {
				value = int64(0) // TOML decodes integers into int64.
			}
			if reflect.TypeOf(marker["previous_"+key]) != reflect.TypeOf(value) {
				return fmt.Errorf("invalid Nemotron migration snapshot field %s", key)
			}
		}
	default:
		return fmt.Errorf("unsupported Granite migration marker version %v or target", marker["version"])
	}
	return nil
}

func ClearGraniteMigration(path string, expected ConfigFile) error {
	current, err := ReadConfigFile(path)
	if err != nil {
		return err
	}
	_, expectedMarker, err := GraniteMigrationDigest(expected)
	if err != nil {
		return err
	}
	_, currentMarker, err := GraniteMigrationDigest(current)
	if err != nil {
		return err
	}
	if expectedMarker == nil || !reflect.DeepEqual(currentMarker, expectedMarker) {
		return ErrConfigConflict
	}
	_, err = EditConfigTables(path, current.ETag, []TableEdit{{Path: []string{"vector", "granite_migration"}, Remove: true}})
	return err
}

func PreviousServerRecipe(marker map[string]any) TableEdit {
	recipe := ServerRecipeEdit(vector.EmbeddingsConfig{})
	for key := range recipe.Values {
		recipe.Values[key] = marker["previous_"+key]
	}
	return recipe
}

// BuiltinRecipeEdit sets the recipe fields that select the built-in model.
func BuiltinRecipeEdit(model string, dimension int, docPrefix, queryPrefix string, maxInput int) TableEdit {
	return TableEdit{Path: []string{"vector", "embeddings"}, Values: map[string]any{
		"model": model, "dimension": dimension, "document_prefix": docPrefix, "query_prefix": queryPrefix, "max_input_chars": maxInput,
	}}
}

func EditGraniteConfig(path string, expected ConfigFile, edits []TableEdit, checkIndexing bool) (ConfigFile, error) {
	current, err := ReadConfigFile(path)
	if err != nil {
		return current, err
	}
	type settings struct {
		Data struct {
			DataDir     string `toml:"data_dir"`
			DatabaseURL string `toml:"database_url"`
		} `toml:"data"`
		Vector struct {
			Enabled    bool           `toml:"enabled"`
			Backend    string         `toml:"backend"`
			DBPath     string         `toml:"db_path"`
			Migration  map[string]any `toml:"granite_migration"`
			Embeddings map[string]any `toml:"embeddings"`
			Preprocess map[string]any `toml:"preprocess"`
			Embed      map[string]any `toml:"embed"`
			People     map[string]any `toml:"people"`
		} `toml:"vector"`
	}
	var before, now settings
	if _, err := toml.Decode(string(expected.Content), &before); err != nil {
		return current, fmt.Errorf("decode expected settings: %w", err)
	}
	if _, err := toml.Decode(string(current.Content), &now); err != nil {
		return current, fmt.Errorf("decode current settings: %w", err)
	}
	if before.Vector.Migration["target"] == "nemotron" &&
		(before.Data != now.Data || before.Vector.Backend != now.Vector.Backend || before.Vector.DBPath != now.Vector.DBPath ||
			!reflect.DeepEqual(before.Vector.People, now.Vector.People)) {
		return current, ErrConfigConflict
	}
	if before.Vector.Enabled != now.Vector.Enabled || !reflect.DeepEqual(before.Vector.Migration, now.Vector.Migration) ||
		!reflect.DeepEqual(before.Vector.Embeddings, now.Vector.Embeddings) ||
		(checkIndexing && (!reflect.DeepEqual(before.Vector.Preprocess, now.Vector.Preprocess) || !reflect.DeepEqual(before.Vector.Embed["scope"], now.Vector.Embed["scope"]))) {
		return current, ErrConfigConflict
	}
	if checkIndexing || before.Vector.Migration["target"] == "nemotron" {
		candidate, err := PreviewConfigTableEdits(current, edits)
		if err != nil {
			return current, err
		}
		digest, _, err := GraniteMigrationDigest(candidate)
		if err != nil {
			return current, err
		}
		values := map[string]any{"version": 1, "settings": digest}
		if before.Vector.Migration["target"] == "nemotron" {
			values["version"], values["state"] = 2, "building"
			if !checkIndexing {
				values["state"] = "requested" // Keep the staged target resumable.
			}
		}
		edits = append(edits, TableEdit{Path: []string{"vector", "granite_migration"}, Values: values})
	} else {
		edits = append(edits, TableEdit{Path: []string{"vector", "granite_migration"}, Remove: true})
	}
	return EditConfigTables(path, current.ETag, edits)
}

// ServerRecipeEdit selects the same settings for publication and rollback.
func ServerRecipeEdit(e vector.EmbeddingsConfig) TableEdit {
	edit := BuiltinRecipeEdit(e.Model, e.Dimension, e.DocumentPrefix, e.QueryPrefix, e.MaxInputChars)
	edit.Values["endpoint"], edit.Values["api_format"] = e.Endpoint, string(e.APIFormat)
	edit.Values["local_only"] = e.LocalOnly
	edit.Values["batch_size"] = e.BatchSize
	return edit
}

// KitServerBase returns the base Kit's /embed route sits under. A server
// recorded by its root URL serves /v1/embed; any other path is the base.
func KitServerBase(server string) string {
	server = strings.TrimRight(server, "/")
	if u, err := url.Parse(server); err == nil && u.Path == "" {
		return server + "/v1"
	}
	return server
}
