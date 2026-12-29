package peoplesweep

import (
	"crypto/sha256"
	"encoding/binary"
	"encoding/hex"
	"errors"
	"fmt"
	"hash"
	"math"
	"strings"
	"time"
)

func (input BudgetReservationRequest) Validate() error {
	if strings.TrimSpace(input.RunID) == "" || strings.TrimSpace(input.AttemptID) == "" ||
		input.BatchOrdinal < 0 || !ValidCallCoordinate(input.CallOrdinal, input.Purpose) ||
		input.PersonID <= 0 || strings.TrimSpace(input.ProviderFingerprint) == "" ||
		input.ItemCount < 0 || input.ItemCount > math.MaxInt32 || input.EstimatedRequests <= 0 ||
		input.EstimatedRequests > math.MaxInt32 || input.EstimatedInputTokens <= 0 ||
		input.EstimatedOutputTokens <= 0 || input.EstimatedCostMicroUSD < 0 {
		return errors.New("reserve person sweep budget: complete positive estimates are required")
	}
	if parsed, err := time.Parse("2006-01-02", input.UTCDate); err != nil || parsed.Format("2006-01-02") != input.UTCDate {
		return errors.New("reserve person sweep budget: canonical UTC date is required")
	}
	if len(input.InputHash) != sha256.Size*2 {
		return errors.New("reserve person sweep budget: SHA-256 input hash is required")
	}
	if decoded, err := hex.DecodeString(input.InputHash); err != nil || len(decoded) != sha256.Size ||
		input.InputHash != strings.ToLower(input.InputHash) {
		return errors.New("reserve person sweep budget: canonical SHA-256 input hash is required")
	}
	if err := ValidateBudgetConfig(input.Budget); err != nil {
		return fmt.Errorf("reserve person sweep budget: %w", err)
	}
	cost, err := EstimateCostMicroUSD(TokenUsage{
		InputTokens: input.EstimatedInputTokens, OutputTokens: input.EstimatedOutputTokens,
	}, input.Budget)
	if err != nil {
		return fmt.Errorf("reserve person sweep budget: %w", err)
	}
	if cost != input.EstimatedCostMicroUSD {
		return errors.New("reserve person sweep budget: estimated cost does not match token prices")
	}
	return nil
}

// ReservationID binds a replay to its original call, estimates and budget.
func (input BudgetReservationRequest) ReservationID() string {
	hash := sha256.New()
	writeString := func(value string) {
		writeIdentityInt(hash, int64(len(value)))
		_, _ = hash.Write([]byte(value))
	}
	writeString(input.RunID)
	writeString(input.AttemptID)
	writeIdentityInt(hash, int64(input.BatchOrdinal))
	writeIdentityInt(hash, int64(input.CallOrdinal))
	writeString(input.Purpose)
	writeIdentityInt(hash, input.PersonID)
	writeString(input.ProviderFingerprint)
	writeString(input.UTCDate)
	writeString(input.InputHash)
	writeIdentityInt(hash, int64(input.ItemCount))
	writeIdentityInt(hash, int64(input.EstimatedRequests))
	writeIdentityInt(hash, input.EstimatedInputTokens)
	writeIdentityInt(hash, input.EstimatedOutputTokens)
	writeIdentityInt(hash, input.EstimatedCostMicroUSD)
	writeBudgetIdentity(hash, input.Budget)
	return hex.EncodeToString(hash.Sum(nil))
}

func (budget BudgetConfig) Fingerprint() string {
	digest := sha256.New()
	writeBudgetIdentity(digest, budget)
	return hex.EncodeToString(digest.Sum(nil))
}

func writeBudgetIdentity(digest hash.Hash, budget BudgetConfig) {
	writeIdentityInt(digest, int64(budget.MaxRequestsPerPerson))
	writeIdentityInt(digest, budget.MaxInputTokensPerPerson)
	writeIdentityInt(digest, budget.MaxOutputTokensPerPerson)
	writeIdentityInt(digest, int64(budget.MaxRequestsPerRun))
	writeIdentityInt(digest, budget.MaxInputTokensPerRun)
	writeIdentityInt(digest, budget.MaxOutputTokensPerRun)
	writeIdentityInt(digest, budget.MaxEstimatedCostMicroUSDPerRun)
	writeIdentityInt(digest, int64(budget.MaxRequestsPerDay))
	writeIdentityInt(digest, budget.MaxInputTokensPerDay)
	writeIdentityInt(digest, budget.MaxOutputTokensPerDay)
	writeIdentityInt(digest, budget.MaxEstimatedCostMicroUSDPerDay)
	writeIdentityInt(digest, budget.InputCostMicroUSDPerMillionTokens)
	writeIdentityInt(digest, budget.OutputCostMicroUSDPerMillionTokens)
}

func writeIdentityInt(digest hash.Hash, value int64) {
	var encoded [8]byte
	// #nosec G115 -- the two's-complement bit pattern is the intended
	// deterministic encoding for every signed reservation field.
	binary.BigEndian.PutUint64(encoded[:], uint64(value))
	_, _ = digest.Write(encoded[:])
}

type DailyUsage struct{ Reserved, Actual Usage }

func (budget BudgetConfig) CheckReservation(person, run Usage, day DailyUsage, estimate Usage) error {
	personTotal, err := person.Add(estimate)
	if err != nil {
		return err
	}
	runTotal, err := run.Add(estimate)
	if err != nil {
		return err
	}
	dayCurrent, err := day.Reserved.Add(day.Actual)
	if err != nil {
		return err
	}
	dayTotal, err := dayCurrent.Add(estimate)
	if err != nil {
		return err
	}
	if personTotal.exceeds(budget.MaxRequestsPerPerson,
		budget.MaxInputTokensPerPerson, budget.MaxOutputTokensPerPerson, 0) ||
		runTotal.exceeds(budget.MaxRequestsPerRun,
			budget.MaxInputTokensPerRun, budget.MaxOutputTokensPerRun,
			budget.MaxEstimatedCostMicroUSDPerRun) ||
		dayTotal.exceeds(budget.MaxRequestsPerDay,
			budget.MaxInputTokensPerDay, budget.MaxOutputTokensPerDay,
			budget.MaxEstimatedCostMicroUSDPerDay) {
		return ErrBudgetExceeded
	}
	return nil
}

func (usage Usage) exceeds(requests int, input, output, cost int64) bool {
	return usage.Requests > requests || usage.InputTokens > input || usage.OutputTokens > output ||
		(cost > 0 && usage.EstimatedCostMicroUSD > cost)
}

// Add includes a nonnegative increment and rejects overflowing totals.
func (usage Usage) Add(right Usage) (Usage, error) {
	if right.Requests < 0 || right.InputTokens < 0 || right.OutputTokens < 0 ||
		right.EstimatedCostMicroUSD < 0 || usage.Requests > math.MaxInt-right.Requests ||
		usage.InputTokens > math.MaxInt64-right.InputTokens ||
		usage.OutputTokens > math.MaxInt64-right.OutputTokens ||
		usage.EstimatedCostMicroUSD > math.MaxInt64-right.EstimatedCostMicroUSD {
		return Usage{}, ErrBudgetOverflow
	}
	return Usage{Requests: usage.Requests + right.Requests,
		InputTokens:           usage.InputTokens + right.InputTokens,
		OutputTokens:          usage.OutputTokens + right.OutputTokens,
		EstimatedCostMicroUSD: usage.EstimatedCostMicroUSD + right.EstimatedCostMicroUSD}, nil
}

func ValidCallCoordinate(callOrdinal int, purpose string) bool {
	switch purpose {
	case ProviderCallPurposePrimary, ProviderCallPurposeBrief:
		return callOrdinal == 0
	case ProviderCallPurposeRepair, ProviderCallPurposeBriefRepair:
		return callOrdinal == 1
	default:
		return false
	}
}

func (usage Usage) Negate() Usage {
	return Usage{Requests: -usage.Requests, InputTokens: -usage.InputTokens,
		OutputTokens: -usage.OutputTokens, EstimatedCostMicroUSD: -usage.EstimatedCostMicroUSD}
}

// AccountedUsage charges at least the reservation even if the provider reports less.
func (completed CompletedUsage) AccountedUsage(reserved Usage, budget BudgetConfig) (Usage, error) {
	if !completed.UsageKnown {
		return reserved, nil
	}
	actualTokens := TokenUsage{InputTokens: max(reserved.InputTokens,
		completed.Usage.InputTokens), OutputTokens: max(reserved.OutputTokens,
		completed.Usage.OutputTokens)}
	cost, err := EstimateCostMicroUSD(actualTokens, budget)
	if err != nil {
		return Usage{}, err
	}
	return Usage{Requests: max(reserved.Requests, 1),
		InputTokens: actualTokens.InputTokens, OutputTokens: actualTokens.OutputTokens,
		EstimatedCostMicroUSD: max(reserved.EstimatedCostMicroUSD, cost)}, nil
}
