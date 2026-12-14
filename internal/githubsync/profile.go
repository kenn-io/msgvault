package githubsync

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"regexp"
	"strings"
	"unicode"

	"github.com/google/go-github/v88/github"
)

// maxLoginLength is GitHub's login limit in bytes.
const maxLoginLength = 39

// loginPattern is GitHub's login syntax: ASCII letters and digits with single
// interior hyphens, plus the underscore that Enterprise Managed User logins
// carry (octo_corp). go-github does not escape the login in users/{login}, so
// only this alphabet may reach the request path.
var loginPattern = regexp.MustCompile(`^[A-Za-z0-9](?:[A-Za-z0-9_]|-[A-Za-z0-9_])*$`)

// ValidLogin reports whether login is a syntactically valid GitHub login.
func ValidLogin(login string) bool {
	return len(login) <= maxLoginLength && loginPattern.MatchString(login)
}

// Profile is the public part of a GitHub user that seeds a person card.
type Profile struct {
	Login, Name, Company, Blog, Email string
}

// Profile fetches the public profile of login. GitHub returns the public
// email only to an authenticated request.
func (c *Client) Profile(ctx context.Context, login string) (Profile, error) {
	if !ValidLogin(login) {
		return Profile{}, fmt.Errorf("invalid GitHub login %q", login)
	}
	user, _, err := c.api.Users.Get(ctx, login)
	if err != nil {
		var apiErr *github.ErrorResponse
		if errors.As(err, &apiErr) && apiErr.Response != nil && apiErr.Response.StatusCode == http.StatusNotFound {
			return Profile{}, fmt.Errorf("GitHub user %s not found", login)
		}
		return Profile{}, fmt.Errorf("fetch GitHub user %s: %w", login, err)
	}
	if accountType := user.GetType(); accountType != "" && accountType != "User" {
		return Profile{}, fmt.Errorf("GitHub account %s has type %s, not a person", login, strings.ToLower(accountType))
	}
	profile := Profile{
		Login:   user.GetLogin(),
		Name:    strings.TrimSpace(user.GetName()),
		Company: strings.TrimSpace(strings.TrimPrefix(strings.TrimSpace(user.GetCompany()), "@")),
		Blog:    publicBlogURL(user.GetBlog()),
		Email:   strings.TrimSpace(user.GetEmail()),
	}
	if !ValidLogin(profile.Login) {
		profile.Login = login
	}
	return profile, nil
}

// publicBlogURL returns blog as an http(s) address, or "" when it is not one.
// The blog is free text: a bare domain gets https://, and anything with a
// whitespace, another scheme, no hostname, or user information is dropped.
// Without the user-information check "mailto:a@b.test" would become
// "https://mailto:a@b.test", which parses as host b.test.
func publicBlogURL(blog string) string {
	blog = strings.TrimSpace(blog)
	if blog == "" || strings.ContainsFunc(blog, unicode.IsSpace) {
		return ""
	}
	if !strings.Contains(blog, "://") {
		blog = "https://" + blog
	}
	u, err := url.Parse(blog)
	if err != nil || (u.Scheme != "http" && u.Scheme != "https") || u.Hostname() == "" || u.User != nil {
		return ""
	}
	return blog
}
