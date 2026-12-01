package store_test

import (
	"encoding/csv"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.kenn.io/msgvault/internal/imazingcsv"
	"go.kenn.io/msgvault/internal/peoplesweep"
	"go.kenn.io/msgvault/internal/personfacts"
	"go.kenn.io/msgvault/internal/testutil"
	"os"
	"path/filepath"
	"testing"
)

func TestPersonSweepAppreciationCandidatesIncludeNativeOwner(t *testing.T) {
	checks := assert.New(t)
	requirements := require.New(t)
	st := testutil.NewTestStore(t)
	exportRoot := t.TempDir()
	csvDir := filepath.Join(exportRoot, "csv")
	requirements.NoError(os.Mkdir(csvDir, 0o700))
	csvFile, err := os.Create(filepath.Join(csvDir, "messages.csv"))
	requirements.NoError(err)
	writer := csv.NewWriter(csvFile)
	requirements.NoError(writer.Write([]string{"Chat Session", "Message Date", "Delivered Date", "Read Date", "Service", "Type", "Sender ID", "Sender Name", "Status", "Replying to", "Subject", "Text", "Attachment", "Attachment type"}))
	requirements.NoError(writer.Write([]string{"Alice", "2024-06-01 12:00:00", "", "", "iMessage", "Outgoing", "", "", "", "", "", "I prefer chat", "", ""}))
	writer.Flush()
	requirements.NoError(writer.Error())
	requirements.NoError(csvFile.Close())
	_, err = imazingcsv.NewImporter(st, imazingcsv.Options{Owner: "+15550000001", Timezone: "UTC"}).ImportPath(t.Context(), exportRoot)
	requirements.NoError(err)
	source, err := st.GetSourceByTypeAndIdentifier(t.Context(), imazingcsv.SourceType, "+15550000001")
	requirements.NoError(err)
	var ownerParticipantID, messageID int64
	requirements.NoError(st.DB().QueryRowContext(t.Context(), `SELECT id FROM participants WHERE phone_number = '+15550000001'`).Scan(&ownerParticipantID))
	requirements.NoError(st.DB().QueryRowContext(t.Context(), st.Rebind(`SELECT id FROM messages WHERE source_id = ?`), source.ID).Scan(&messageID))
	person, _, err := st.CreatePersonFromParticipant(ownerParticipantID)
	requirements.NoError(err)
	_, err = st.SetPersonTrackingContext(t.Context(), person.ID, true)
	requirements.NoError(err)

	candidates, err := st.ListPersonSweepHistoricalCandidates(t.Context(), peoplesweep.HistoricalCandidateRequest{PersonID: person.ID, AuthoredByPerson: true, Limit: 10})
	requirements.NoError(err)
	requirements.Empty(candidates, "ordinary extraction must retain native-owner exclusion")
	candidates, err = st.ListPersonSweepHistoricalCandidates(t.Context(), peoplesweep.HistoricalCandidateRequest{PersonID: person.ID, AuthoredByPerson: true, IncludeNativeOwner: true, Limit: 10})
	requirements.NoError(err)
	requirements.Equal([]int64{messageID}, candidates)
	items, err := st.SearchPersonSweepMessages(t.Context(), peoplesweep.ContextRequest{PersonID: person.ID, CandidateMessageIDs: candidates, SourceClasses: []peoplesweep.SourceClass{peoplesweep.SourceConversationText}, IncludeNativeOwner: true})
	requirements.NoError(err)
	requirements.Len(items, 1)
	checks.Equal(person.ID, *items[0].SubjectPersonID)
	checks.Equal(personfacts.DirectSelf, items[0].Directness)
}
