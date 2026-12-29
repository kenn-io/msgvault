package daemonjobs

import (
	"slices"
	"strings"

	"go.kenn.io/msgvault/internal/api"
	"go.kenn.io/msgvault/internal/scheduler"
)

// Adapter adapts scheduler.Scheduler to api.SyncScheduler.
// Since api.AccountStatus is a type alias for scheduler.AccountStatus,
// the adapter methods are simple pass-throughs. Jobs on the media scheduler
// join the same job status and trigger by name.
type Adapter struct {
	Primary *scheduler.Scheduler
	Media   *scheduler.Scheduler
}

func (a *Adapter) jobScheduler(name string) *scheduler.Scheduler {
	if a.Media != nil && a.Media.IsJobScheduled(name) {
		return a.Media
	}
	return a.Primary
}

func (a *Adapter) IsScheduled(email string) bool {
	return a.Primary.IsScheduled(email)
}

func (a *Adapter) TriggerSync(email string, manual bool) error {
	return a.Primary.TriggerSync(email, manual)
}

func (a *Adapter) AddAccount(email, schedule string) error {
	return a.Primary.AddAccount(email, schedule)
}

func (a *Adapter) IsRunning() bool {
	return a.Primary.IsRunning()
}

func (a *Adapter) Status() []api.AccountStatus {
	return a.Primary.Status()
}

func (a *Adapter) JobStatus() []api.JobStatus {
	jobs := a.Primary.JobStatus()
	if a.Media != nil {
		jobs = append(jobs, a.Media.JobStatus()...)
		slices.SortFunc(jobs, func(x, y api.JobStatus) int { return strings.Compare(x.Name, y.Name) })
	}
	return jobs
}

func (a *Adapter) IsJobScheduled(name string) bool {
	return a.jobScheduler(name).IsJobScheduled(name)
}

func (a *Adapter) TriggerJob(name string) error {
	return a.jobScheduler(name).TriggerJob(name)
}

func (a *Adapter) StartJob(name string, manual bool) (scheduler.JobDisposition, error) {
	return a.jobScheduler(name).StartJob(name, manual)
}
