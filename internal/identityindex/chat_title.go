package identityindex

// HandleTitleExpr reports whether conversation conv is titled with participant
// p's phone number or email address.
func HandleTitleExpr(conv, p string) string {
	title := conv + `.title`
	return `(` + title + ` = NULLIF(` + p + `.phone_number, '') OR LOWER(` + title + `) = LOWER(NULLIF(` + p + `.email_address, '')))`
}
