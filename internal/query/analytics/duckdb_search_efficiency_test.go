package analytics

import (
	"fmt"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"go.kenn.io/msgvault/internal/query"
	"go.kenn.io/msgvault/internal/query/parquettest"
	"go.kenn.io/msgvault/internal/search"
)

func searchSenderGroupRows(profile domainPopulationProfile) []int64 {
	var senderGroups []int64
	var visit func(domainPopulationProfile)
	visit = func(p domainPopulationProfile) {
		if strings.Contains(p.Type, "GROUP_BY") && strings.Contains(fmt.Sprint(p.ExtraInfo["Aggregates"]), `"first"`) {
			senderGroups = append(senderGroups, p.IntermediateRows)
		}
		for _, child := range p.Children {
			visit(child)
		}
	}
	visit(profile)
	return senderGroups
}

func TestMetadataSearchCachedPageSenderProfile(t *testing.T) {
	t.Parallel()
	b := parquettest.NewBuilder(t)
	b.AddSource("owner@example.com")
	sender := b.AddParticipant("sender@example.com", "example.com", "Sender")
	for range 4 {
		id := b.AddMessage(parquettest.MessageOpt{Subject: "invoice", HasAttachments: true, SenderID: &sender})
		b.AddFrom(id, sender, "Sender")
	}
	engine := buildEngine(b)
	profile, err := profileQuery(t, engine, func() error {
		_, err := engine.SearchFastWithStats(t.Context(), search.Parse("has:attachment"), "has:attachment", query.MessageFilter{}, query.ViewNoStats, 2, 0)
		return err
	})
	require.NoError(t, err)
	assert.Equal(t, []int64{2}, searchSenderGroupRows(profile))
}
