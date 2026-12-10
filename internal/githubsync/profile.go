package githubsync

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"regexp"
	"strings"

	"github.com/google/go-github/v88/github"
)

// loginPattern is GitHub's login syntax. go-github does not escape the login
// in users/{login}, so only this alphabet may reach the request path.
var loginPattern = regexp.MustCompile(`^[A-Za-z0-9](-?[A-Za-z0-9]){0,38}$`)

// ValidLogin reports whether login is a syntactically valid GitHub login.
func ValidLogin(login string) bool { return loginPattern.MatchString(login) }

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
	profile := Profile{
		Login:   user.GetLogin(),
		Name:    strings.TrimSpace(user.GetName()),
		Company: strings.TrimSpace(strings.TrimPrefix(strings.TrimSpace(user.GetCompany()), "@")),
		Blog:    strings.TrimSpace(user.GetBlog()),
		Email:   strings.TrimSpace(user.GetEmail()),
	}
	if profile.Login == "" {
		profile.Login = login
	}
	if profile.Blog != "" && !strings.Contains(profile.Blog, "://") {
		profile.Blog = "https://" + profile.Blog
	}
	return profile, nil
}
