package parquetviews

import "strings"

func QuotePath(value string) string {
	return strings.ReplaceAll(value, "'", "''")
}
