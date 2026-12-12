//go:build windows

package oauth_test

import (
	"os"
	"path/filepath"
	"runtime"
	"testing"
	"unsafe"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.kenn.io/msgvault/internal/carddav"
	"go.kenn.io/msgvault/internal/config"
	"go.kenn.io/msgvault/internal/fileutil"
	"go.kenn.io/msgvault/internal/oauth"
	"go.kenn.io/msgvault/internal/providercredentials"
	"golang.org/x/sys/windows"
)

func TestWindowsOAuthTokenLocksSurviveSharedCredentialPublication(t *testing.T) {
	publishers := []struct {
		name                string
		filename            string
		createsProviderLock bool
		publish             func(*testing.T, string)
	}{
		{
			name:                "provider",
			filename:            providercredentials.Filename,
			createsProviderLock: true,
			publish: func(t *testing.T, root string) {
				t.Helper()
				requirements := require.New(t)
				current, err := providercredentials.Read(root)
				requirements.NoError(err)
				_, err = providercredentials.Put(root, current.ETag, providercredentials.VectorEmbeddingsID,
					"https://embeddings.example.test/v1", "synthetic-provider-token")
				requirements.NoError(err)
			},
		},
		{
			name:                "server_key",
			filename:            providercredentials.ServerKeyFilename,
			createsProviderLock: true,
			publish: func(t *testing.T, root string) {
				t.Helper()
				key, err := providercredentials.EnsureServerKey(root)
				require.NoError(t, err)
				require.NotEmpty(t, key)
				persisted, err := providercredentials.ReadSecretFile(filepath.Join(root, providercredentials.ServerKeyFilename))
				require.NoError(t, err)
				assert.Equal(t, key, persisted)
			},
		},
		{
			name:     "default_carddav",
			filename: "carddav.json",
			publish: func(t *testing.T, root string) {
				t.Helper()
				dir, err := carddav.ConnectionTokenDir(root, config.DefaultCardDAVConnection)
				require.NoError(t, err)
				require.Equal(t, root, dir)
				credential := carddav.Credential{
					Password:             "synthetic-carddav-token",
					BaseURL:              "https://contacts.example.test/",
					Username:             "owner@example.test",
					ConnectionGeneration: 1,
				}
				require.NoError(t, carddav.SaveCredential(dir, credential))
				loaded, err := carddav.LoadCredential(dir)
				require.NoError(t, err)
				assert.Equal(t, credential, loaded)
			},
		},
	}

	const email = "owner@example.test"
	initial := []byte("{\"access_token\":\"initial\"}\n")
	updated := []byte("{\"access_token\":\"updated\"}\n")

	for _, publisher := range publishers {
		for _, legacy := range []bool{false, true} {
			name := publisher.name + "/current"
			if legacy {
				name = publisher.name + "/legacy_stripped"
			}
			t.Run(name, func(t *testing.T) {
				requirements := require.New(t)
				assertions := assert.New(t)
				root := filepath.Join(t.TempDir(), "tokens")
				store := oauth.NewTokenStore(root, config.OAuthTokenCommands{})

				requirements.NoError(store.Write(t.Context(), email, initial))
				tokenPath := oauth.TokenFilePath(root, email)
				lockPath := tokenPath + ".lock"
				requirements.FileExists(lockPath)

				if legacy {
					// Simulate a token directory secured by an older release
					// that wrote NO_INHERITANCE, stripping inherited access
					// from existing Google token lock files.
					setNonInheritableOwnerDirectoryACL(t, root)
					err := store.Write(t.Context(), email, []byte("{\"access_token\":\"blocked\"}\n"))
					requirements.ErrorIs(err, os.ErrPermission)
				}

				publisher.publish(t, root)

				assertOwnerOnlyProtectedACL(t, root, true)
				assertOwnerOnlyProtectedACL(t, filepath.Join(root, publisher.filename), false)
				assertOwnerOnlyProtectedACL(t, tokenPath, false)
				if publisher.createsProviderLock {
					assertOwnerOnlyProtectedACL(t, filepath.Join(root, ".provider-credentials.lock"), false)
				}

				got, err := store.Read(t.Context(), email)
				requirements.NoError(err)
				assertions.Equal(initial, got)

				requirements.NoError(store.Write(t.Context(), email, updated))
				got, err = store.Read(t.Context(), email)
				requirements.NoError(err)
				assertions.Equal(updated, got)

				requirements.NoError(store.Delete(t.Context(), email))
				_, err = store.Read(t.Context(), email)
				requirements.ErrorIs(err, os.ErrNotExist)
			})
		}
	}
}

func setNonInheritableOwnerDirectoryACL(t *testing.T, dir string) {
	t.Helper()
	user, err := windows.GetCurrentProcessToken().GetTokenUser()
	require.NoError(t, err)
	var pinner runtime.Pinner
	pinner.Pin(user.User.Sid)
	defer pinner.Unpin()
	entries := []windows.EXPLICIT_ACCESS{{
		AccessPermissions: windows.GENERIC_ALL,
		AccessMode:        windows.SET_ACCESS,
		Inheritance:       windows.NO_INHERITANCE,
		Trustee: windows.TRUSTEE{
			TrusteeForm:  windows.TRUSTEE_IS_SID,
			TrusteeType:  windows.TRUSTEE_IS_USER,
			TrusteeValue: windows.TrusteeValueFromSID(user.User.Sid),
		},
	}}
	acl, err := windows.ACLFromEntries(entries, nil)
	require.NoError(t, err)
	secInfo := windows.DACL_SECURITY_INFORMATION | windows.PROTECTED_DACL_SECURITY_INFORMATION
	require.NoError(t, windows.SetNamedSecurityInfo(dir, windows.SE_FILE_OBJECT,
		windows.SECURITY_INFORMATION(secInfo), nil, nil, acl, nil))
}

func assertOwnerOnlyProtectedACL(t *testing.T, path string, directory bool) {
	t.Helper()
	requirements := require.New(t)
	assertions := assert.New(t)
	user, err := windows.GetCurrentProcessToken().GetTokenUser()
	requirements.NoError(err)
	descriptor, err := windows.GetNamedSecurityInfo(path, windows.SE_FILE_OBJECT,
		windows.OWNER_SECURITY_INFORMATION|windows.DACL_SECURITY_INFORMATION)
	requirements.NoError(err)
	control, _, err := descriptor.Control()
	requirements.NoError(err)
	assertions.NotZero(control & windows.SE_DACL_PROTECTED)
	dacl, _, err := descriptor.DACL()
	requirements.NoError(err)
	requirements.NotNil(dacl)
	requirements.Equal(uint16(1), dacl.AceCount)
	var ace *windows.ACCESS_ALLOWED_ACE
	requirements.NoError(windows.GetAce(dacl, 0, &ace))
	assertions.Equal(uint8(windows.ACCESS_ALLOWED_ACE_TYPE), ace.Header.AceType)
	assertions.Equal(uint32(fileutil.FileAllAccess), uint32(ace.Mask))
	if directory {
		assertions.Equal(uint8(windows.OBJECT_INHERIT_ACE|windows.CONTAINER_INHERIT_ACE), ace.Header.AceFlags)
	} else {
		assertions.Zero(ace.Header.AceFlags)
	}
	// #nosec G103 -- GetAce supplies an access-allowed ACE whose SidStart is the first word of its contiguous SID.
	aceSID := (*windows.SID)(unsafe.Pointer(&ace.SidStart))
	assertions.True(aceSID.Equals(user.User.Sid))
}
