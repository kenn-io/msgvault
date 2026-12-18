package beeperidentity

import (
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
)

func TestDecodeBeeperIdentities(t *testing.T) {
	const user = "@twitter_42:beeper.local"
	account, id, ok := Decode(Fallback("é:a", user))
	assert.True(t, ok)
	assert.Equal(t, "é:a", account)
	assert.Equal(t, user, id)
	for _, invalid := range []string{user, Fallback("", user), Fallback("a", user) + ":", "beeper:01:a:1:b", "beeper:-1:x:1:y", "beeper:0::1:x", "beeper:1:a:2:b"} {
		_, _, ok = Decode(invalid)
		assert.False(t, ok, invalid)
	}
	service, kind, scope, native, ok := DecodeProvider("provider:1:x:7:account:3:é::6:a:2:42")
	assert.True(t, ok)
	assert.Equal(t, []string{"x", "account", "é:", "a:2:42"}, []string{service, kind, scope, native})
	for _, invalid := range []string{"provider:1:x:7:account:0::2:420", "provider:1:x:7:account:0::0:", "provider:1:x:7:account:2:42", Fallback("a", user)} {
		_, _, _, _, ok = DecodeProvider(invalid)
		assert.False(t, ok, invalid)
	}
}

func TestParseGhost(t *testing.T) {
	const signal = "00ABCDEF-0000-4000-8000-000000000001"
	for _, tc := range []struct{ old, current, network, id string }{
		{"twitter", "sh-twitter", "x", "0123"}, {"telegram", "sh-telegram", "telegram", "42"},
		{"discordgo", "sh-discord", "discord", "42"}, {"facebookgo", "sh-meta", "messenger", "42"},
		{"signal", "sh-signal", "signal", signal},
	} {
		tokens := []string{tc.old, tc.current}
		if tc.network == "signal" {
			tokens = append(tokens, "_test_user_signal")
		} else {
			_, _, ok := ParseGhost("@_test_user_" + tc.old + "_" + tc.id + ":beeper.com")
			assert.False(t, ok, tc.old)
		}
		for _, token := range tokens {
			network, id, ok := ParseGhost("@" + token + "_" + tc.id + ":beeper.com")
			assert.True(t, ok, token)
			assert.Equal(t, tc.network, network)
			assert.Equal(t, strings.ToLower(tc.id), id)
		}
	}
	for _, bad := range []string{"@twitter_0:a", "@sh-telegram_000:a", "@signal_00000000-0000-0000-0000-000000000000:a", "twitter_1:a", "@twitter_1", "@twitter_1:", "@twitter_:a", "@sh-twitter_x:a", "@twitter_1_2:a", "@_a_sh-twitter_1:a", "@__signal_" + signal + ":a", "@signal_123:a", "@sh-signal_+12025550100:a", "@signal_" + strings.ReplaceAll(signal, "-", "") + ":a", "@_a_imessagecloud_12025550100:a", "@instagram_12:a", "@twitter_1:bad server"} {
		_, id, ok := ParseGhost(bad)
		assert.False(t, ok, bad)
		assert.Empty(t, id)
	}
}
