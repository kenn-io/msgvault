package githubsync

import (
	"net/http"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestProfileMapsPublicFields(t *testing.T) {
	for name, tc := range map[string]struct {
		login, body string
		want        Profile
	}{
		"public fields only": {
			login: "Octo-Cat",
			body: `{"type":"User","login":"Octo-Cat","name":"Octo Cat","company":"@Example-Org","blog":"cat.example.test",
				"email":"octo@example.test","bio":"ignored","location":"ignored","followers":3}`,
			want: Profile{
				Login: "Octo-Cat", Name: "Octo Cat", Company: "Example-Org",
				Blog: "https://cat.example.test", Email: "octo@example.test",
			},
		},
		"explicit scheme and blank fields": {
			login: "octo-cat",
			body:  `{"type":"User","login":"octo-cat","name":null,"company":" ","blog":"http://cat.example.test/x"}`,
			want:  Profile{Login: "octo-cat", Blog: "http://cat.example.test/x"},
		},
		"user account": {
			login: "octo_corp",
			body:  `{"login":"octo_corp","type":"User"}`,
			want:  Profile{Login: "octo_corp"},
		},
	} {
		t.Run(name, func(t *testing.T) {
			client := testClient(t, func(w http.ResponseWriter, r *http.Request) {
				assert.Equal(t, "/users/"+tc.login, r.URL.Path)
				_, _ = w.Write([]byte(tc.body))
			})
			profile, err := client.Profile(t.Context(), tc.login)
			require.NoError(t, err)
			assert.Equal(t, tc.want, profile)
		})
	}
}

func TestProfileRejectsInvalidAccounts(t *testing.T) {
	for _, tc := range []struct {
		name, login, body, want string
		status                  int
	}{
		{"not found", "octo-cat", `{"message":"Not Found"}`, "GitHub user octo-cat not found", http.StatusNotFound},
		{"organization", "octo-org", `{"login":"octo-org","type":"Organization","name":"Octo Org"}`, "octo-org has type organization, not a person", http.StatusOK},
	} {
		t.Run(tc.name, func(t *testing.T) {
			client := testClient(t, func(w http.ResponseWriter, _ *http.Request) {
				w.WriteHeader(tc.status)
				_, _ = w.Write([]byte(tc.body))
			})
			_, err := client.Profile(t.Context(), tc.login)
			require.Error(t, err)
			assert.Contains(t, err.Error(), tc.want)
		})
	}
}

func TestValidLogin(t *testing.T) {
	for _, login := range []string{"", "-octo", "octo-", "octo--cat", "octo/cat", "octo cat", "a%2Fb", strings.Repeat("a", 40), "octo\u00e9"} {
		assert.False(t, ValidLogin(login), login)
	}
	assert.True(t, ValidLogin("a"))
	assert.True(t, ValidLogin("Octo-Cat-1"))
	assert.True(t, ValidLogin("octo_corp"), "Enterprise Managed User login")
	assert.True(t, ValidLogin(strings.Repeat("a", 39)))
}

func TestPublicBlogURL(t *testing.T) {
	for blog, want := range map[string]string{
		"cat.example.test":          "https://cat.example.test",
		" cat.example.test ":        "https://cat.example.test",
		"http://cat.example.test/x": "http://cat.example.test/x",
		"":                          "",
		"javascript:alert(1)":       "",
		"mailto:alice@example.test": "",
		"https://user@x.test":       "",
		"ftp://x.test":              "",
		"http://:8080":              "",
		"cat example.test":          "",
	} {
		assert.Equal(t, want, publicBlogURL(blog), blog)
	}
}
