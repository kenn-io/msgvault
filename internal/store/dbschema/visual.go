package dbschema

import "fmt"

// VisualRoleWhere is the SQL counterpart of store.EligibleVisualRole.
func VisualRoleWhere(alias string) string {
	return fmt.Sprintf(`((%[1]s.attachment_role = 'standalone' AND %[1]s.role_source IN ('mime_disposition', 'provider_explicit', 'importer_semantics', 'raw_mime_repair'))
		OR (%[1]s.attachment_role = 'inline' AND %[1]s.role_source IN ('mime_disposition', 'raw_mime_repair')))`, alias)
}
