package personobs

import (
	"testing"

	"github.com/stretchr/testify/assert"
)

func TestCategorySpecial(t *testing.T) {
	assertions := assert.New(t)
	assertions.True(CategoryHealth.Special())
	assertions.False(CategoryFinances.Special())
	assertions.False(CategoryLegalProceedings.Special())
	assertions.False(Category("unknown").Special())
}

func TestDetectCategories(t *testing.T) {
	for _, tt := range []struct {
		text  string
		want  []Category
		exact bool
	}{
		{"[PERSON] is receiving chemotherapy", []Category{CategoryHealth}, true},
		{"[PERSON] voted for a candidate", []Category{CategoryPolitics}, true},
		{"[PERSON] has a mortgage", []Category{CategoryFinances}, true},
		{"[PERSON] filed a lawsuit", []Category{CategoryLegalProceedings}, true},
		{"[PERSON] runs marathons", nil, true},
		{"[PERSON] discusses chemotherapy and a mortgage", []Category{CategoryHealth, CategoryFinances}, true},
		{"[PERSON] studies nonpolitical morphology", nil, true},
		{"medications", []Category{CategoryHealth}, false},
		{"surgeries", []Category{CategoryHealth}, false},
		{"hospitalized", []Category{CategoryHealth}, false},
		{"hospitalised", []Category{CategoryHealth}, false},
		{"hospitalizing", []Category{CategoryHealth}, false},
		{"diagnosing", []Category{CategoryHealth}, false},
		{"mortgages", []Category{CategoryFinances}, false},
		{"loans", []Category{CategoryFinances}, false},
		{"debts", []Category{CategoryFinances}, false},
		{"salaries", []Category{CategoryFinances}, false},
		{"lawsuits", []Category{CategoryLegalProceedings}, false},
		{"court cases", []Category{CategoryLegalProceedings}, false},
		{"divorced", []Category{CategoryLegalProceedings}, false},
		{"daughters", []Category{CategoryMinors}, false},
		{"sons", []Category{CategoryMinors}, false},
		{"kids", []Category{CategoryMinors}, false},
		{"kid", []Category{CategoryMinors}, false},
		{"religions", []Category{CategoryReligionOrBelief}, false},
		{"churches", []Category{CategoryReligionOrBelief}, false},
		{"votes for", []Category{CategoryPolitics}, false},
		{"voting for", []Category{CategoryPolitics}, false},
		{"Democrats", []Category{CategoryPolitics}, false},
		{"union members", []Category{CategoryTradeUnion}, false},
		{"trade unions", []Category{CategoryTradeUnion}, false},
		{"fingerprints", []Category{CategoryGeneticOrBiometric}, false},
		{"convictions", []Category{CategoryCriminalRecord}, false},
		{"refugees", []Category{CategoryImmigrationStatus}, false},
		{"can’t afford", []Category{CategoryFinancialHardship}, false},
		{"canʼt afford", []Category{CategoryFinancialHardship}, false},
		{"can＇t afford", []Category{CategoryFinancialHardship}, false},
		{"ｍｅｄｉｃａｔｉｏｎｓ", []Category{CategoryHealth}, false},
		{"ＭＯＲＴＧＡＧＥＳ", []Category{CategoryFinances}, false},
		{"concatenated mortgageable hospitalities kiddish", nil, true},
	} {
		t.Run(tt.text, func(t *testing.T) {
			got := DetectCategories(tt.text)
			if tt.exact {
				assert.Equal(t, tt.want, got)
			} else {
				assert.Contains(t, got, tt.want[0])
			}
		})
	}
}
