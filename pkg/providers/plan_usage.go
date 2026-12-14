package providers

import (
	"context"
	"time"

	"github.com/Cidan/ask/pkg/config"
)

// PlanUsageBucket is one quota window within a subscription plan. Utilization
// is the percentage used in [0, 100]; ResetsAt is zero when omitted.
type PlanUsageBucket struct {
	ID          string
	Window      string // canonical key: "5h", "weekly", "opus", "sonnet", ...
	Utilization float64
	ResetsAt    time.Time
}

// PlanUsageGroup is a set of quota buckets shared by a pool of models.
// Single-pool plans emit one group with Kind == ""; multi-pool plans
// (Antigravity's Gemini and 3P pools) emit one group per pool.
type PlanUsageGroup struct {
	Kind    string
	Name    string
	Buckets []PlanUsageBucket
}

// PlanUsageBudget is an optional dollar budget accompanying percentage windows.
type PlanUsageBudget struct {
	Used  float64
	Limit float64
}

// PlanUsage is a provider's cached subscription quota snapshot.
type PlanUsage struct {
	Groups    []PlanUsageGroup
	Budget    *PlanUsageBudget
	FetchedAt time.Time
}

// Empty reports whether u carries no buckets and no dollar budget.
func (u PlanUsage) Empty() bool {
	if u.Budget != nil {
		return false
	}
	for _, g := range u.Groups {
		if len(g.Buckets) > 0 {
			return false
		}
	}
	return true
}

// PlanUsageProvider is the optional capability of a subscription provider whose
// account-wide quota limits can be polled and rendered in the sidebar.
type PlanUsageProvider interface {
	RefreshPlanUsage(ctx context.Context, pc config.ProviderConfig) error
	CachedPlanUsage() (PlanUsage, bool)
}

// SupportsPlanUsage reports whether provider id implements PlanUsageProvider.
func SupportsPlanUsage(id string) bool {
	p, ok := Get(id)
	if !ok {
		return false
	}
	_, ok = p.(PlanUsageProvider)
	return ok
}

// RefreshPlanUsage refreshes provider id's plan usage cache when id implements
// PlanUsageProvider. Returns nil for providers without plan usage.
func RefreshPlanUsage(ctx context.Context, id string, pc config.ProviderConfig) error {
	p, ok := Get(id)
	if !ok {
		return nil
	}
	u, ok := p.(PlanUsageProvider)
	if !ok {
		return nil
	}
	return u.RefreshPlanUsage(ctx, pc)
}

// CachedPlanUsage returns provider id's last cached plan usage snapshot without
// blocking on network or subprocess calls.
func CachedPlanUsage(id string) (PlanUsage, bool) {
	p, ok := Get(id)
	if !ok {
		return PlanUsage{}, false
	}
	u, ok := p.(PlanUsageProvider)
	if !ok {
		return PlanUsage{}, false
	}
	return u.CachedPlanUsage()
}
