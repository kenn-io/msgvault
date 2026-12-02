package cmd

import (
	"os"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.kenn.io/msgvault/internal/config"
	"go.kenn.io/msgvault/internal/scheduler"
	"go.kenn.io/msgvault/internal/store"
	"go.kenn.io/msgvault/internal/testutil"
)

func TestBindAccountSchedules(t *testing.T) {
	for _, input := range []string{
		"[[accounts]]\nemail = \"shared@example.test\"\nschedule = \"0 2 * * *\"\nenabled = true\n\n[sync]\n# keep\n",
		"accounts = [{ email = \"shared@example.test\", schedule = \"0 2 * * *\", enabled = true }] # keep\n",
	} {
		t.Run(input[:8], func(t *testing.T) {
			st := testutil.NewSQLiteTestStoreAt(t, filepath.Join(t.TempDir(), "archive.db"))
			_, err := st.GetOrCreateSourceContext(t.Context(), "gmail", "shared@example.test")
			require.NoError(t, err)
			_, err = st.GetOrCreateSourceContext(t.Context(), "teams", "shared@example.test")
			require.NoError(t, err)
			path := filepath.Join(t.TempDir(), "config.toml")
			require.NoError(t, os.WriteFile(path, []byte(input), 0600))
			cfg, err := config.Load(path, "")
			require.NoError(t, err)
			require.NoError(t, bindAccountSchedules(t.Context(), st, cfg))
			require.Len(t, cfg.Accounts, 2)
			assert.Equal(t, []string{"gmail", "teams"}, []string{cfg.Accounts[0].SourceType, cfg.Accounts[1].SourceType})
			for _, account := range cfg.Accounts {
				source, err := scheduledSource(t.Context(), st, account.SourceType, account.Source)
				require.NoError(t, err)
				require.NotNil(t, source)
				assert.Equal(t, account.SourceType, source.SourceType)
			}
			backup, err := os.ReadFile(path + ".pre-source-bound")
			require.NoError(t, err)
			assert.Equal(t, input, string(backup))
			data, err := os.ReadFile(path)
			require.NoError(t, err)
			assert.Contains(t, string(data), "# keep")
			saved, err := config.Load(path, "")
			require.NoError(t, err)
			assert.Equal(t, cfg.Accounts, saved.Accounts)
			require.NoError(t, bindAccountSchedules(t.Context(), st, saved))
			again, err := os.ReadFile(path)
			require.NoError(t, err)
			assert.Equal(t, data, again)
			sched := scheduler.New(nil)
			count, errs := sched.AddAccountsFromConfig(saved)
			assert.Empty(t, errs)
			assert.Equal(t, 2, count)
			assert.True(t, sched.IsScheduled(config.ScheduleKey("gmail", "shared@example.test")))
			assert.True(t, sched.IsScheduled(config.ScheduleKey("teams", "shared@example.test")))
		})
	}
	t.Run("alias", func(t *testing.T) {
		st := testutil.NewSQLiteTestStoreAt(t, filepath.Join(t.TempDir(), "archive.db"))
		source, err := st.GetOrCreateSourceContext(t.Context(), "gmail", "reader@example.test")
		require.NoError(t, err)
		alias := "primary-mailbox"
		_, err = st.UpdateSourceSettingsContext(t.Context(), source.ID, store.SourceSettingsUpdate{Alias: &alias})
		require.NoError(t, err)
		path := filepath.Join(t.TempDir(), "config.toml")
		require.NoError(t, os.WriteFile(path, []byte("[[accounts]]\nemail = \"primary-mailbox\"\nschedule = \"0 2 * * *\"\nenabled = true\n"), 0600))
		cfg, err := config.Load(path, "")
		require.NoError(t, err)
		require.NoError(t, bindAccountSchedules(t.Context(), st, cfg))
		require.Len(t, cfg.Accounts, 1)
		assert.Equal(t, source.Identifier, cfg.Accounts[0].Source)
		assert.Equal(t, "gmail", cfg.Accounts[0].SourceType)
	})
}

func TestBindAccountSchedulesRepairsIncompleteBackup(t *testing.T) {
	st := testutil.NewSQLiteTestStoreAt(t, filepath.Join(t.TempDir(), "archive.db"))
	_, err := st.GetOrCreateSourceContext(t.Context(), "gmail", "reader@example.test")
	require.NoError(t, err)
	path := filepath.Join(t.TempDir(), "config.toml")
	input := "[[accounts]]\nemail = \"reader@example.test\"\n"
	require.NoError(t, os.WriteFile(path, []byte(input), 0600))
	require.NoError(t, os.WriteFile(path+".pre-source-bound", []byte("[[accounts]]\n"), 0600))
	cfg, err := config.Load(path, "")
	require.NoError(t, err)
	require.NoError(t, bindAccountSchedules(t.Context(), st, cfg))
	backup, err := os.ReadFile(path + ".pre-source-bound")
	require.NoError(t, err)
	assert.Equal(t, input, string(backup))
	saved, err := config.Load(path, "")
	require.NoError(t, err)
	require.Len(t, saved.Accounts, 1)
	assert.Equal(t, "gmail", saved.Accounts[0].SourceType)
	assert.Equal(t, "reader@example.test", saved.Accounts[0].Source)
	temps, err := filepath.Glob(filepath.Join(filepath.Dir(path), ".config.toml.pre-source-bound.tmp-*"))
	require.NoError(t, err)
	assert.Empty(t, temps)
}

func TestBindAccountSchedulesDoesNotScheduleSourcesAddedLater(t *testing.T) {
	st := testutil.NewSQLiteTestStoreAt(t, filepath.Join(t.TempDir(), "archive.db"))
	_, err := st.GetOrCreateSourceContext(t.Context(), "gmail", "shared@example.test")
	require.NoError(t, err)
	path := filepath.Join(t.TempDir(), "config.toml")
	require.NoError(t, os.WriteFile(path, []byte("[[accounts]]\nemail = \"shared@example.test\"\nschedule = \"0 2 * * *\"\nenabled = true\n"), 0600))
	cfg, err := config.Load(path, "")
	require.NoError(t, err)
	require.NoError(t, bindAccountSchedules(t.Context(), st, cfg))
	_, err = st.GetOrCreateSourceContext(t.Context(), "teams", "shared@example.test")
	require.NoError(t, err)
	saved, err := config.Load(path, "")
	require.NoError(t, err)
	require.NoError(t, bindAccountSchedules(t.Context(), st, saved))
	sched := scheduler.New(nil)
	count, errs := sched.AddAccountsFromConfig(saved)
	assert.Empty(t, errs)
	assert.Equal(t, 1, count)
	assert.True(t, sched.IsScheduled(config.ScheduleKey("gmail", "shared@example.test")))
	assert.False(t, sched.IsScheduled(config.ScheduleKey("teams", "shared@example.test")))
}

func TestBindAccountSchedulesPreservesGmailRuleAcrossDuplicates(t *testing.T) {
	st := testutil.NewSQLiteTestStoreAt(t, filepath.Join(t.TempDir(), "archive.db"))
	src, err := st.GetOrCreateSourceContext(t.Context(), "gmail", "reader@example.test")
	require.NoError(t, err)
	require.NoError(t, st.UpdateSourceDisplayNameContext(t.Context(), src.ID, "Mail"))
	path := filepath.Join(t.TempDir(), "config.toml")
	input := "[[accounts]]\nemail = \"Mail\"\ngmail_skip_spam_trash = true\n\n[[accounts]]\nemail = \"reader@example.test\"\nschedule = \"0 2 * * *\"\nenabled = true\n"
	require.NoError(t, os.WriteFile(path, []byte(input), 0600))
	cfg, err := config.Load(path, "")
	require.NoError(t, err)
	require.NoError(t, bindAccountSchedules(t.Context(), st, cfg))
	saved, err := config.Load(path, "")
	require.NoError(t, err)
	for _, current := range []*config.Config{cfg, saved} {
		skip, err := gmailSkipsSpamTrash(t.Context(), current, st, src)
		require.NoError(t, err)
		assert.True(t, skip)
	}
	snapshot, err := config.ReadConfigFile(path)
	require.NoError(t, err)
	disable := false
	_, err = config.EditMailAccountSync(path, snapshot.ETag, "gmail", src.Identifier, config.MailAccountSync{KeepSchedule: true, SkipSpamTrash: &disable})
	require.NoError(t, err)
	saved, err = config.Load(path, "")
	require.NoError(t, err)
	skip, err := gmailSkipsSpamTrash(t.Context(), saved, st, src)
	require.NoError(t, err)
	assert.False(t, skip)
}

func TestBindAccountSchedulesPreservesInlineGmailRule(t *testing.T) {
	st := testutil.NewSQLiteTestStoreAt(t, filepath.Join(t.TempDir(), "archive.db"))
	src, err := st.GetOrCreateSourceContext(t.Context(), "gmail", "reader@example.test")
	require.NoError(t, err)
	require.NoError(t, st.UpdateSourceDisplayNameContext(t.Context(), src.ID, "Mail"))
	path := filepath.Join(t.TempDir(), "config.toml")
	input := "accounts = [{email = \"Mail\", gmail_skip_spam_trash = true}, {email = \"reader@example.test\", schedule = \"0 2 * * *\", enabled = true}]\n"
	require.NoError(t, os.WriteFile(path, []byte(input), 0600))
	cfg, err := config.Load(path, "")
	require.NoError(t, err)
	require.NoError(t, bindAccountSchedules(t.Context(), st, cfg))
	saved, err := config.Load(path, "")
	require.NoError(t, err)
	for _, current := range []*config.Config{cfg, saved} {
		require.Len(t, current.Accounts, 2)
		for _, account := range current.Accounts {
			assert.Equal(t, "gmail", account.SourceType)
			assert.Equal(t, src.Identifier, account.Source)
			assert.True(t, account.GmailSkipSpamTrash)
		}
	}
}

func TestBindAccountSchedulesPrefersSpecificGmailRule(t *testing.T) {
	for _, tc := range []struct {
		name, input string
		want        bool
	}{
		{"table false", "[[accounts]]\nemail = \"reader@example.test\"\nsource_type = \"gmail\"\nsource = \"reader@example.test\"\ngmail_skip_spam_trash = false\n\n[[accounts]]\nemail = \"reader@example.test\"\ngmail_skip_spam_trash = true\n", false},
		{"inline false", "accounts = [{email = \"reader@example.test\", source_type = \"gmail\", source = \"reader@example.test\", gmail_skip_spam_trash = false}, {email = \"reader@example.test\", gmail_skip_spam_trash = true}]\n", false},
		{"inline true", "accounts = [{email = \"reader@example.test\", source_type = \"gmail\", source = \"reader@example.test\", gmail_skip_spam_trash = true}, {email = \"reader@example.test\", gmail_skip_spam_trash = false}]\n", true},
		{"last specific true", "[[accounts]]\nemail = \"reader@example.test\"\nsource_type = \"gmail\"\nsource = \"reader@example.test\"\ngmail_skip_spam_trash = false\n\n[[accounts]]\nemail = \"reader@example.test\"\ngmail_skip_spam_trash = false\n\n[[accounts]]\nemail = \"reader@example.test\"\nsource_type = \"gmail\"\nsource = \"reader@example.test\"\ngmail_skip_spam_trash = true\n", true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			st := testutil.NewSQLiteTestStoreAt(t, filepath.Join(t.TempDir(), "archive.db"))
			src, err := st.GetOrCreateSourceContext(t.Context(), "gmail", "reader@example.test")
			require.NoError(t, err)
			path := filepath.Join(t.TempDir(), "config.toml")
			require.NoError(t, os.WriteFile(path, []byte(tc.input), 0600))
			cfg, err := config.Load(path, "")
			require.NoError(t, err)
			require.NoError(t, bindAccountSchedules(t.Context(), st, cfg))
			saved, err := config.Load(path, "")
			require.NoError(t, err)
			for _, current := range []*config.Config{cfg, saved} {
				for _, account := range current.Accounts {
					assert.Equal(t, "gmail", account.SourceType)
					assert.Equal(t, src.Identifier, account.Source)
				}
				assert.Equal(t, tc.want, current.Accounts[1].GmailSkipSpamTrash)
			}
		})
	}
}

func TestBindRetiredScheduleByDisplayName(t *testing.T) {
	st := testutil.NewSQLiteTestStoreAt(t, filepath.Join(t.TempDir(), "archive.db"))
	retired, err := st.GetOrCreateSourceContext(t.Context(), "gmail", "old@example.test")
	require.NoError(t, err)
	current, err := st.GetOrCreateSourceContext(t.Context(), "gmail", "new@example.test")
	require.NoError(t, err)
	require.NoError(t, st.UpdateSourceDisplayNameContext(t.Context(), retired.ID, "Old mail"))
	_, err = st.MergeSourcesContext(t.Context(), store.MergeSourcesRequest{FromSourceID: retired.ID, IntoSourceID: current.ID})
	require.NoError(t, err)
	path := filepath.Join(t.TempDir(), "config.toml")
	require.NoError(t, os.WriteFile(path, []byte("[[accounts]]\nemail = \"Old mail\"\nschedule = \"0 2 * * *\"\nenabled = true\n"), 0600))
	cfg, err := config.Load(path, "")
	require.NoError(t, err)
	require.NoError(t, bindAccountSchedules(t.Context(), st, cfg))
	require.Len(t, cfg.Accounts, 1)
	assert.Equal(t, "gmail", cfg.Accounts[0].SourceType)
	assert.Equal(t, retired.Identifier, cfg.Accounts[0].Source)
	source, err := scheduledSource(t.Context(), st, "gmail", retired.Identifier)
	require.NoError(t, err)
	require.NotNil(t, source)
	assert.Equal(t, current.ID, source.MergedIntoSourceID)
}

func TestScheduledSourceUsesActiveLegacyGmail(t *testing.T) {
	st := testutil.NewSQLiteTestStoreAt(t, filepath.Join(t.TempDir(), "archive.db"))
	typed, err := st.GetOrCreateSourceContext(t.Context(), "gmail", "reader@example.test")
	require.NoError(t, err)
	destination, err := st.GetOrCreateSourceContext(t.Context(), "gmail", "new@example.test")
	require.NoError(t, err)
	_, err = st.MergeSourcesContext(t.Context(), store.MergeSourcesRequest{FromSourceID: typed.ID, IntoSourceID: destination.ID})
	require.NoError(t, err)
	legacy, err := st.GetOrCreateSourceContext(t.Context(), "", typed.Identifier)
	require.NoError(t, err)
	source, err := scheduledSource(t.Context(), st, "gmail", typed.Identifier)
	require.NoError(t, err)
	require.NotNil(t, source)
	assert.Equal(t, legacy.ID, source.ID)
}

func TestBindAccountSchedulesKeepsRunningWhenConfigIsUnwritable(t *testing.T) {
	st := testutil.NewSQLiteTestStoreAt(t, filepath.Join(t.TempDir(), "archive.db"))
	_, err := st.GetOrCreateSourceContext(t.Context(), "gmail", "reader@example.test")
	require.NoError(t, err)
	dir := t.TempDir()
	path := filepath.Join(dir, "config.toml")
	require.NoError(t, os.WriteFile(path, []byte("[[accounts]]\nemail = \"reader@example.test\"\nschedule = \"0 2 * * *\"\nenabled = true\n"), 0600))
	cfg, err := config.Load(path, "")
	require.NoError(t, err)
	require.NoError(t, os.Mkdir(path+".pre-source-bound", 0700))
	require.ErrorContains(t, bindAccountSchedules(t.Context(), st, cfg), "schedule backup")
	require.Len(t, cfg.Accounts, 1)
	assert.Equal(t, "gmail", cfg.Accounts[0].SourceType)
	assert.Equal(t, "reader@example.test", cfg.Accounts[0].Source)
	sched := scheduler.New(nil)
	count, errs := sched.AddAccountsFromConfig(cfg)
	assert.Empty(t, errs)
	assert.Equal(t, 1, count)
}
