package personmerge

import (
	"database/sql"
	"encoding/json/v2"
	"errors"
	"fmt"
	"strings"
)

var ErrSplitParticipants = errors.New("invalid person split participants")

func CurrentRowWhere(
	spec TableSpec, currentRowID sql.NullInt64, currentKey sql.NullString,
) (string, []any, error) {
	if currentRowID.Valid && len(spec.KeyNames()) == 1 {
		return QuoteIdentifier(spec.KeyNames()[0]) + " = ?",
			[]any{currentRowID.Int64}, nil
	}
	if !currentKey.Valid {
		return "", nil, fmt.Errorf("%w: current split row key is missing", ErrSplitParticipants)
	}
	return RowKeyWhere(spec, currentKey.String)
}

func RowKeyWhere(
	spec TableSpec, encoded string,
) (string, []any, error) {
	var key []Column
	if err := json.Unmarshal([]byte(encoded), &key); err != nil {
		return "", nil, fmt.Errorf("%w: decode split row key: %w", ErrSnapshotCorrupt, err)
	}
	wanted := spec.KeyNames()
	if len(key) != len(wanted) {
		return "", nil, fmt.Errorf("%w: split row key shape", ErrSnapshotCorrupt)
	}
	predicates := make([]string, len(key))
	args := make([]any, len(key))
	for index, column := range key {
		if column.Name != wanted[index] {
			return "", nil, fmt.Errorf("%w: split row key column", ErrSnapshotCorrupt)
		}
		predicates[index] = QuoteIdentifier(column.Name) + " = ?"
		args[index] = SQLValue(column.Value)
	}
	return strings.Join(predicates, " AND "), args, nil
}

func QuoteIdentifier(value string) string {
	// All callers use the closed merge-table registry or schema-derived column
	// names. Quote them defensively anyway so malformed snapshot data can never
	// turn validation into a process-wide panic.
	return `"` + strings.ReplaceAll(value, `"`, `""`) + `"`
}

func RowText(row Row, name string) string {
	for _, column := range row.Columns {
		if column.Name == name && column.Value.Text != nil {
			return *column.Value.Text
		}
	}
	return ""
}

func SQLValue(value Value) any {
	switch value.Kind {
	case Null:
		return nil
	case Integer:
		if value.Integer != nil {
			return *value.Integer
		}
	case Real:
		if value.Real != nil {
			return *value.Real
		}
	case Boolean:
		if value.Boolean != nil {
			return *value.Boolean
		}
	case Text:
		if value.Text != nil {
			return *value.Text
		}
	case Bytes:
		return value.Bytes
	}
	return nil
}
