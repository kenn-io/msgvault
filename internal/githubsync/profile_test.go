package githubsync

import (
	"net/http"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestProfileMapsPublicFieldsOnly(t *testing.T) {
	client := testClient(t, func(w http.ResponseWriter, r *http.Request) {
		assert.Equal(t, "/users/Octo-Cat", r.URL.Path)
		_, _ = w.Write([]byte(`{"login":"Octo-Cat","name":"Octo Cat","company":"@Example-Org","blog":"cat.example.test",
			"email":"octo@example.test","bio":"ignored","location":"ignored","followers":3}`))
	})
	profile, err := client.Profile(t.Context(), "Octo-Cat")
	require.NoError(t, err)
	assert.Equal(t, Profile{
		Login: "Octo-Cat", Name: "Octo Cat", Company: "Example-Org",
		Blog: "https://cat.example.test", Email: "octo@example.test",
	}, profile)
}

func TestProfileKeepsExplicitSchemeAndBlankFields(t *testing.T) {
	client := testClient(t, func(w http.ResponseWriter, _ *http.Request) {
		_, _ = w.Write([]byte(`{"login":"octo-cat","name":null,"company":" ","blog":"http://cat.example.test/x"}`))
	})
	profile, err := client.Profile(t.Context(), "octo-cat")
	require.NoError(t, err)
	assert.Equal(t, Profile{Login: "octo-cat", Blog: "http://cat.example.test/x"}, profile)
}

func TestProfileNotFound(t *testing.T) {
	client := testClient(t, func(w http.ResponseWriter, _ *http.Request) {
		http.Error(w, `{"message":"Not Found"}`, http.StatusNotFound)
	})
	_, err := client.Profile(t.Context(), "octo-cat")
	require.Error(t, err)
	assert.Contains(t, err.Error(), "GitHub user octo-cat not found")
}

func TestProfileInvalidLoginIsNeverRequested(t *testing.T) {
	var requests atomic.Int32
	client := testClient(t, func(http.ResponseWriter, *http.Request) { requests.Add(1) })
	for _, login := range []string{"", "-octo", "octo-", "octo--cat", "octo/cat", "../octo", "octo cat", "a%2Fb", strings.Repeat("a", 40), strings.Repeat("a-", 20) + "a", "octo\u00e9"} {
		_, err := client.Profile(t.Context(), login)
		require.Error(t, err, login)
		assert.Contains(t, err.Error(), "invalid GitHub login")
	}
	assert.Zero(t, requests.Load())
	assert.True(t, ValidLogin("a"))
	assert.True(t, ValidLogin("Octo-Cat-1"))
	assert.True(t, ValidLogin("octo_corp"), "Enterprise Managed User login")
	assert.True(t, ValidLogin(strings.Repeat("a", 39)))
	assert.False(t, ValidLogin(strings.Repeat("a", 40)))
}

func TestProfileRejectsOrganizationAccounts(t *testing.T) {
	client := testClient(t, func(w http.ResponseWriter, _ *http.Request) {
		_, _ = w.Write([]byte(`{"login":"octo-org","type":"Organization","name":"Octo Org"}`))
	})
	_, err := client.Profile(t.Context(), "octo-org")
	require.Error(t, err)
	assert.Contains(t, err.Error(), "octo-org has type organization, not a person")
}

func TestProfileAcceptsUserAccounts(t *testing.T) {
	client := testClient(t, func(w http.ResponseWriter, _ *http.Request) {
		_, _ = w.Write([]byte(`{"login":"octo_corp","type":"User"}`))
	})
	profile, err := client.Profile(t.Context(), "octo_corp")
	require.NoError(t, err)
	assert.Equal(t, "octo_corp", profile.Login)
}

func TestPublicBlogURL(t *testing.T) {
	for blog, want := range map[string]string{
		"cat.example.test":              "https://cat.example.test",
		" cat.example.test ":            "https://cat.example.test",
		"http://cat.example.test/x":     "http://cat.example.test/x",
		"https://cat.example.test:8443": "https://cat.example.test:8443",
		"":                              "",
		"file:///x":                     "",
		"javascript:alert(1)":           "",
		"mailto:a@b.test":               "",
		"mailto:alice@example.test":     "",
		"https://" + "user" + ":" + "pw" + "@x.test": "",
		"https://user@x.test":                        "",
		"ftp://x.test":                               "",
		"https://":                                   "",
		"http://:8080":                               "",
		"cat example.test":                           "",
	} {
		assert.Equal(t, want, publicBlogURL(blog), blog)
	}
}
