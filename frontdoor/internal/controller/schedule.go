package controller

import (
	"fmt"
	"time"
	// Embed the tz database so schedule timezones work in minimal container
	// images without system tzdata.
	_ "time/tzdata"

	"github.com/gorhill/cronexpr"

	"quadra.iq/k8s/frontdoor/api/v1alpha1"
)

// EffectiveState combines a Frontdoor's lifecycle policy with the clock. An
// explicit Schedule decides via the last-fired Start/Stop boundary (a Start
// firing at the same instant as a Stop wins ties); otherwise
// spec.lifecycle.state applies, defaulting to Running.
func EffectiveState(fd *v1alpha1.Frontdoor, now time.Time) (string, error) {
	base := v1alpha1.LifecycleStateRunning
	var sch *v1alpha1.Schedule
	if fd.Spec.Lifecycle != nil {
		if fd.Spec.Lifecycle.State != "" {
			base = fd.Spec.Lifecycle.State
		}
		sch = fd.Spec.Lifecycle.Schedule
	}
	if sch == nil || sch.Start == "" || sch.Stop == "" {
		return base, nil
	}

	loc, err := scheduleLocation(sch.Timezone)
	if err != nil {
		return "", err
	}
	startExpr, err := cronexpr.Parse(sch.Start)
	if err != nil {
		return "", fmt.Errorf("parsing schedule.start %q: %w", sch.Start, err)
	}
	stopExpr, err := cronexpr.Parse(sch.Stop)
	if err != nil {
		return "", fmt.Errorf("parsing schedule.stop %q: %w", sch.Stop, err)
	}

	local := now.In(loc)
	lastStart := previousFire(startExpr, local)
	lastStop := previousFire(stopExpr, local)

	switch {
	case lastStart.IsZero() && lastStop.IsZero():
		return base, nil // neither expression has fired yet: static baseline
	case lastStart.IsZero():
		return v1alpha1.LifecycleStateStopped, nil
	case lastStop.IsZero():
		return v1alpha1.LifecycleStateRunning, nil
	case !lastStop.After(lastStart):
		return v1alpha1.LifecycleStateRunning, nil // start fresher, or simultaneous
	default:
		return v1alpha1.LifecycleStateStopped, nil
	}
}

// NextTransition returns the earliest scheduled power-state boundary after
// now (next Start or Stop fire), used for requeue timing.
func NextTransition(sch *v1alpha1.Schedule, now time.Time) (time.Time, error) {
	loc, err := scheduleLocation(sch.Timezone)
	if err != nil {
		return time.Time{}, err
	}
	startExpr, err := cronexpr.Parse(sch.Start)
	if err != nil {
		return time.Time{}, fmt.Errorf("parsing schedule.start %q: %w", sch.Start, err)
	}
	stopExpr, err := cronexpr.Parse(sch.Stop)
	if err != nil {
		return time.Time{}, fmt.Errorf("parsing schedule.stop %q: %w", sch.Stop, err)
	}
	local := now.In(loc)
	nextStart := startExpr.Next(local)
	nextStop := stopExpr.Next(local)
	if nextStart.Before(nextStop) {
		return nextStart, nil
	}
	return nextStop, nil
}

func scheduleLocation(name string) (*time.Location, error) {
	if name == "" {
		return time.UTC, nil
	}
	loc, err := time.LoadLocation(name)
	if err != nil {
		return nil, fmt.Errorf("loading schedule timezone %q: %w", name, err)
	}
	return loc, nil
}

// previousFire returns the latest fire time of expr at or before t, or the
// zero time when nothing fired within the scan span. cronexpr only iterates
// forward, so the past is tiled in day-sized chunks: a five-field cron fires
// at most 1440 times per day, keeping each chunk cheap and the tiling
// exhaustive (the first chunk containing a fire holds the latest one).
func previousFire(expr *cronexpr.Expression, t time.Time) time.Time {
	t = t.Truncate(time.Minute)
	const (
		maxDays   = 400  // covers yearly patterns, incl. Feb-29 gaps
		scanLimit = 1500 // > 1440 max fires/day; defensive only
		step      = 24 * time.Hour
	)
	for d := 0; d < maxDays; d++ {
		chunkEnd := t.Add(time.Duration(-d) * step)
		chunkStart := chunkEnd.Add(-step)

		var last time.Time
		cursor := chunkStart
		for i := 0; i < scanLimit; i++ {
			cursor = expr.Next(cursor)
			if cursor.IsZero() || cursor.After(chunkEnd) {
				break
			}
			last = cursor
		}
		if !last.IsZero() {
			return last
		}
	}
	return time.Time{}
}
