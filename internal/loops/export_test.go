package loops

import "testing"

// EvidenceRuleVersionForTest lets external tests seed evidence that differs from
// the current version in another field only.
const EvidenceRuleVersionForTest = loopEvidenceRuleVersion

// SetListEvidenceBudgetForTest changes the evidence budget until test cleanup.
func SetListEvidenceBudgetForTest(tb testing.TB, budget int) {
	tb.Helper()
	previousBudget := listEvidenceBudget
	listEvidenceBudget = budget
	tb.Cleanup(func() { listEvidenceBudget = previousBudget })
}
