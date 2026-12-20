package controller

import (
	"testing"
	"time"

	"quadra.iq/k8s/frontdoor/api/v1alpha1"
)

func schedFD(state string, sch *v1alpha1.Schedule) *v1alpha1.Frontdoor {
	fd := &v1alpha1.Frontdoor{}
	if state != "" || sch != nil {
		fd.Spec.Lifecycle = &v1alpha1.Lifecycle{State: state, Schedule: sch}
	}
	return fd
}

func TestEffectiveStateBaseline(t *testing.T) {
	// No lifecycle at all → Running.
	got, err := EffectiveState(schedFD("", nil), time.Now())
	if err != nil || got != v1alpha1.LifecycleStateRunning {
		t.Errorf("got (%q, %v), want (Running, nil)", got, err)
	}
	// Static state without schedule.
	got, err = EffectiveState(schedFD(v1alpha1.LifecycleStateStopped, nil), time.Now())
	if err != nil || got != v1alpha1.LifecycleStateStopped {
		t.Errorf("got (%q, %v), want (Stopped, nil)", got, err)
	}
}

func TestEffectiveStateScheduleWindows(t *testing.T) {
	sch := &v1alpha1.Schedule{Start: "0 8 * * *", Stop: "0 19 * * *"}
	fd := schedFD("", sch)

	tests := []struct {
		name string
		now  time.Time
		want string
	}{
		{"mid-morning → running", time.Date(2026, 12, 21, 10, 0, 0, 0, time.UTC), v1alpha1.LifecycleStateRunning},
		{"evening → stopped", time.Date(2026, 12, 21, 20, 0, 0, 0, time.UTC), v1alpha1.LifecycleStateStopped},
		{"before this morning's start → yesterday's stop wins", time.Date(2026, 12, 21, 7, 59, 0, 0, time.UTC), v1alpha1.LifecycleStateStopped},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got, err := EffectiveState(fd, tt.now)
			if err != nil {
				t.Fatalf("EffectiveState: %v", err)
			}
			if got != tt.want {
				t.Errorf("got %q, want %q", got, tt.want)
			}
		})
	}
}

func TestEffectiveStateTieGoesToStart(t *testing.T) {
	sch := &v1alpha1.Schedule{Start: "0 12 * * *", Stop: "0 12 * * *"}
	fd := schedFD("", sch)
	now := time.Date(2026, 12, 21, 12, 30, 0, 0, time.UTC)
	got, err := EffectiveState(fd, now)
	if err != nil {
		t.Fatalf("EffectiveState: %v", err)
	}
	if got != v1alpha1.LifecycleStateRunning {
		t.Errorf("tie broke to %q, want Running", got)
	}
}

func TestEffectiveStateHonorsTimezone(t *testing.T) {
	// 12:00 UTC on Dec 21 is 07:00 in New York (EST): before today's 08:00
	// start, so yesterday's 19:00 stop is fresher → Stopped. Under a naive
	// UTC reading it would be Running, which discriminates correctly.
	sch := &v1alpha1.Schedule{Start: "0 8 * * *", Stop: "0 19 * * *", Timezone: "America/New_York"}
	fd := schedFD("", sch)
	now := time.Date(2026, 12, 21, 12, 0, 0, 0, time.UTC)
	got, err := EffectiveState(fd, now)
	if err != nil {
		t.Fatalf("EffectiveState: %v", err)
	}
	if got != v1alpha1.LifecycleStateStopped {
		t.Errorf("got %q, want Stopped (timezone not applied?)", got)
	}
}

func TestEffectiveStateInvalidCron(t *testing.T) {
	sch := &v1alpha1.Schedule{Start: "every tuesday-ish", Stop: "0 19 * * *"}
	_, err := EffectiveState(schedFD("", sch), time.Now())
	if err == nil {
		t.Fatal("expected error for invalid cron")
	}
}

func TestNextTransition(t *testing.T) {
	sch := &v1alpha1.Schedule{Start: "0 8 * * *", Stop: "0 19 * * *"}
	now := time.Date(2026, 12, 21, 10, 0, 0, 0, time.UTC)
	next, err := NextTransition(sch, now)
	if err != nil {
		t.Fatalf("NextTransition: %v", err)
	}
	want := time.Date(2026, 12, 21, 19, 0, 0, 0, time.UTC)
	if !next.Equal(want) {
		t.Errorf("next = %v, want %v", next, want)
	}
}
