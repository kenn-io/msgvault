package subsetcopy

import (
	"context"
	"database/sql"
	"fmt"
	"strings"

	"go.kenn.io/msgvault/internal/store/dbschema"
)

// ByName copies the rows of src.<table> satisfying the where clause into
// the destination table, naming the columns the source and destination have in
// common, read from the two schemas at copy time (see commonColumns).
//
// Naming the columns keeps the copy independent of declaration order: on a
// database upgraded by the legacy ALTER TABLE ADD COLUMN migrations a
// late-added column (labels.system_role, participants.phone_number,
// conversations.title, ...) sits at the end of the table, while a fresh
// schema.sql database declares it mid-table, so a positional SELECT * copy
// from one into the other lands values in the wrong columns. A column the
// source lacks is left out of the INSERT, so the destination's own DEFAULT,
// where it has one, supplies it. Columns the source has and the destination
// does not are dropped.
//
// table and where must be internal SQL templates, never user or archive strings.
// Schema-derived columns are escaped by commonColumns; values stay bound in args.
func ByName(ctx context.Context, tx *sql.Tx, table, where string, args ...any) (sql.Result, error) {
	cols, err := commonColumns(ctx, tx, table)
	if err != nil {
		return nil, err
	}
	if len(cols) == 0 {
		return nil, fmt.Errorf(
			"source and destination share no %s columns", table)
	}
	list := strings.Join(cols, ", ")
	// #nosec G701 -- table/where are internal SQL templates; commonColumns uses dbschema.QuoteIdentifier to escape schema columns; values remain bound in args.
	res, err := tx.ExecContext(ctx, fmt.Sprintf(`
		INSERT INTO %s (%s) SELECT %s FROM src.%s
		WHERE %s`, table, list, list, table, where), args...)
	if err != nil {
		return nil, err
	}
	return res, nil
}

func copyByNameWithCommunicationServiceMap(
	ctx context.Context,
	tx *sql.Tx, table, where string,
) error {
	cols, err := commonColumns(ctx, tx, table)
	if err != nil {
		return err
	}
	if len(cols) == 0 {
		return fmt.Errorf(
			"source and destination share no %s columns", table)
	}
	selectExpressions := make([]string, len(cols))
	serviceColumn := dbschema.QuoteIdentifier("service_id")
	hasServiceColumn := false
	for index, column := range cols {
		selectExpressions[index] = "source_row." + column
		if column == serviceColumn {
			hasServiceColumn = true
			selectExpressions[index] = `CASE
				WHEN source_row.` + serviceColumn + ` IS NULL THEN NULL
				ELSE service_map.destination_id
			END`
		}
	}
	if !hasServiceColumn {
		_, err := ByName(ctx, tx, table, where)
		return err
	}
	_, err = tx.ExecContext(ctx, fmt.Sprintf(`
		INSERT INTO %s (%s)
		SELECT %s FROM src.%s source_row
		LEFT JOIN selected_profile_service_map service_map
		  ON service_map.source_id = source_row.%s
		WHERE %s`,
		table, strings.Join(cols, ", "), strings.Join(selectExpressions, ", "),
		table, serviceColumn, where,
	))
	return err
}

func SourceTableExists(ctx context.Context, tx *sql.Tx, table string) (bool, error) {
	var count int
	if err := tx.QueryRowContext(ctx, `SELECT COUNT(*) FROM src.sqlite_master
		WHERE type = 'table' AND name = ?`, table).Scan(&count); err != nil {
		return false, err
	}
	return count > 0, nil
}

// sourceColumnExpression returns the qualified column reference when the
// source table has the column and NULL when it does not, so an explicit
// column list can read archives that predate the column.
func sourceColumnExpression(ctx context.Context, tx *sql.Tx, table, column, alias string) (string, error) {
	present, err := SourceColumnExists(ctx, tx, table, column)
	if err != nil {
		return "", fmt.Errorf("check %s.%s: %w", table, column, err)
	}
	if !present {
		return "NULL", nil
	}
	return alias + "." + column, nil
}

func SourceColumnExists(ctx context.Context, tx *sql.Tx, table, column string) (bool, error) {
	columns, err := dbschema.SQLiteColumns(ctx, tx, "src", table)
	if err != nil {
		return false, err
	}
	foldedColumn := foldIdentifier(column)
	for _, candidate := range columns {
		if foldIdentifier(candidate) == foldedColumn {
			return true, nil
		}
	}
	return false, nil
}

// commonColumns returns the quoted names of the columns `table` has in both the
// destination (main) and the attached source, in destination declaration order.
// Names are matched the way SQLite matches identifiers — case-insensitively
// over ASCII only, see foldIdentifier — and the destination's spelling is
// emitted for both sides of the copy.
//
// A returned name is interpolated into the copy's SQL, so it goes through
// dbschema.QuoteIdentifier — which quotes it and doubles any quote inside it. Names
// outside the intersection are not interpolated and so are not rendered.
func commonColumns(ctx context.Context, tx *sql.Tx, table string) ([]string, error) {
	dst, err := dbschema.SQLiteColumns(ctx, tx, "main", table)
	if err != nil {
		return nil, err
	}
	src, err := dbschema.SQLiteColumns(ctx, tx, "src", table)
	if err != nil {
		return nil, err
	}
	inSrc := make(map[string]struct{}, len(src))
	for _, name := range src {
		inSrc[foldIdentifier(name)] = struct{}{}
	}
	common := make([]string, 0, len(dst))
	for _, name := range dst {
		if _, ok := inSrc[foldIdentifier(name)]; !ok {
			continue
		}
		common = append(common, dbschema.QuoteIdentifier(name))
	}
	return common, nil
}

// foldIdentifier folds an unquoted-identifier name to the form SQLite compares
// on: A-Z map to a-z and every other byte is left alone.
//
// Do not "simplify" this to strings.ToLower. That applies Unicode case
// conversion, which is strictly broader than SQLite's, whose built-in collating
// sequences fold only ASCII (see sqlite3_stricmp). Go lowers, for example,
// "İdentity_is_from_me" (U+0130, capital I with dot above) to
// "identity_is_from_me", which SQLite treats as a different identifier. A
// source-only column so named would then be misclassified as common to both
// schemas, and the copy would name a column src.messages does not have. With
// SQLite's default double-quoted-string misfeature the quoted name degrades to
// a string literal and the copy silently stores that text in the destination
// column instead of its DEFAULT; with SQLITE_DQS=0 the copy fails outright.
func foldIdentifier(name string) string {
	folded := []byte(name)
	for i, c := range folded {
		if c >= 'A' && c <= 'Z' {
			folded[i] = c + ('a' - 'A')
		}
	}
	return string(folded)
}
