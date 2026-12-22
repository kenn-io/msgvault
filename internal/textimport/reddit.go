package textimport

import "strings"

// RedditHandle returns a valid Reddit login with its original case, or an empty string.
func RedditHandle(s string) string {
	s = strings.TrimSpace(s)
	switch {
	case len(s) >= 3 && strings.EqualFold(s[:3], "/u/"):
		s = s[3:]
	case len(s) >= 2 && strings.EqualFold(s[:2], "u/"):
		s = s[2:]
	}
	// Check original characters before case folding so Unicode cannot become ASCII.
	// Empty/bracketed markers and subreddit endpoints never identify a person.
	for _, c := range s {
		if (c < 'a' || c > 'z') && (c < 'A' || c > 'Z') && (c < '0' || c > '9') && c != '_' && c != '-' {
			return ""
		}
	}
	return s
}
