package charger

import (
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

// fakeShellySwitcher stubs the shellySwitcher interface for the switch flow
type fakeShellySwitcher struct {
	enableErr   error
	enabledErr  error
	stuck       bool // contactor does not follow Enable, verification must fail
	enabled     bool // state reported by Enabled
	enableCalls []bool
}

func (f *fakeShellySwitcher) Enable(on bool) error {
	f.enableCalls = append(f.enableCalls, on)
	if f.enableErr != nil {
		return f.enableErr
	}
	if !f.stuck {
		f.enabled = on
	}
	return nil
}

func (f *fakeShellySwitcher) Enabled() (bool, error) {
	return f.enabled, f.enabledErr
}

func newTestTwc3Shelly(now, cached func() (Vitals, error), sw shellySwitcher) *Twc3Shelly {
	return &Twc3Shelly{
		Twc3:       &Twc3{vitalsNow: now, vitalsG: cached},
		shellyConn: sw,
	}
}

func TestTwc3ShellyPhaseSwitchGate(t *testing.T) {
	tests := []struct {
		name    string
		vitals  Vitals
		wantErr string // substring of the expected error; empty = switch allowed
	}{
		{"idle", Vitals{}, ""},
		{"contactor closed", Vitals{ContactorClosed: true}, "contactor closed"},
		{"L1 at limit", Vitals{CurrentAA: 1.0}, "current too high"},
		{"L2 carrying current", Vitals{CurrentBA: 6.0}, "current too high"},
		{"L3 carrying current", Vitals{CurrentCA: 2.5}, "current too high"},
		{"vehicle lead carrying current", Vitals{VehicleCurrentA: 3.2}, "current too high"},
		{"below limit", Vitals{CurrentAA: 0.9, CurrentBA: 0.9, CurrentCA: 0.9, VehicleCurrentA: 0.9}, ""},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			err := phaseSwitchGate(tt.vitals)
			if tt.wantErr == "" {
				if err != nil {
					t.Fatalf("gate refused the switch: %v", err)
				}
				return
			}
			if err == nil {
				t.Fatal("gate allowed a switch that must be refused")
			}
			if !strings.Contains(err.Error(), tt.wantErr) {
				t.Fatalf("error %q misses %q", err, tt.wantErr)
			}
		})
	}
}

func TestTwc3ShellyPhases1p3p(t *testing.T) {
	idle := func() (Vitals, error) { return Vitals{}, nil }
	dirty := func() (Vitals, error) {
		return Vitals{ContactorClosed: true, CurrentAA: 16}, nil
	}
	unreachable := func() (Vitals, error) { return Vitals{}, errors.New("boom") }

	t.Run("invalid phase count never switches", func(t *testing.T) {
		sw := &fakeShellySwitcher{}
		c := newTestTwc3Shelly(idle, nil, sw)
		for _, phases := range []int{-1, 0, 2, 4} {
			if err := c.Phases1p3p(phases); err == nil {
				t.Fatalf("phases %d: expected an error", phases)
			}
		}
		if len(sw.enableCalls) != 0 {
			t.Fatalf("switched despite invalid phase count: %v", sw.enableCalls)
		}
	})

	t.Run("vitals read error never switches", func(t *testing.T) {
		sw := &fakeShellySwitcher{}
		c := newTestTwc3Shelly(unreachable, nil, sw)
		err := c.Phases1p3p(3)
		if err == nil || !strings.Contains(err.Error(), "reading twc3 vitals") {
			t.Fatalf("expected a vitals read error, got %v", err)
		}
		if len(sw.enableCalls) != 0 {
			t.Fatalf("switched despite the vitals read error: %v", sw.enableCalls)
		}
	})

	t.Run("closed contactor never switches", func(t *testing.T) {
		sw := &fakeShellySwitcher{}
		c := newTestTwc3Shelly(dirty, nil, sw)
		err := c.Phases1p3p(3)
		if err == nil || !strings.Contains(err.Error(), "contactor closed") {
			t.Fatalf("expected the contactor gate error, got %v", err)
		}
		if len(sw.enableCalls) != 0 {
			t.Fatalf("switched under load: %v", sw.enableCalls)
		}
	})

	t.Run("phase current never switches", func(t *testing.T) {
		sw := &fakeShellySwitcher{}
		c := newTestTwc3Shelly(func() (Vitals, error) { return Vitals{CurrentBA: 2.0}, nil }, nil, sw)
		err := c.Phases1p3p(1)
		if err == nil || !strings.Contains(err.Error(), "current too high") {
			t.Fatalf("expected the current gate error, got %v", err)
		}
		if len(sw.enableCalls) != 0 {
			t.Fatalf("switched under load: %v", sw.enableCalls)
		}
	})

	t.Run("switch to 3p uses the fresh vitals, not the cache", func(t *testing.T) {
		sw := &fakeShellySwitcher{}
		// the cached getter is stale and dirty; the gate must consult the
		// fresh read only
		c := newTestTwc3Shelly(idle, dirty, sw)
		if err := c.Phases1p3p(3); err != nil {
			t.Fatalf("Phases1p3p(3): %v", err)
		}
		if len(sw.enableCalls) != 1 || !sw.enableCalls[0] {
			t.Fatalf("expected exactly one Enable(true), got %v", sw.enableCalls)
		}
	})

	t.Run("switch to 1p", func(t *testing.T) {
		sw := &fakeShellySwitcher{}
		c := newTestTwc3Shelly(idle, nil, sw)
		if err := c.Phases1p3p(1); err != nil {
			t.Fatalf("Phases1p3p(1): %v", err)
		}
		if len(sw.enableCalls) != 1 || sw.enableCalls[0] {
			t.Fatalf("expected exactly one Enable(false), got %v", sw.enableCalls)
		}
	})

	t.Run("shelly enable error", func(t *testing.T) {
		sw := &fakeShellySwitcher{enableErr: errors.New("nope")}
		c := newTestTwc3Shelly(idle, nil, sw)
		err := c.Phases1p3p(3)
		if err == nil || !strings.Contains(err.Error(), "shelly switch") {
			t.Fatalf("expected the shelly enable error, got %v", err)
		}
	})

	t.Run("stuck contactor fails verification", func(t *testing.T) {
		sw := &fakeShellySwitcher{stuck: true}
		c := newTestTwc3Shelly(idle, nil, sw)
		err := c.Phases1p3p(3)
		if err == nil || !strings.Contains(err.Error(), "shelly switch state") {
			t.Fatalf("expected a verification error, got %v", err)
		}
	})

	t.Run("shelly read error fails verification", func(t *testing.T) {
		sw := &fakeShellySwitcher{enabledErr: errors.New("timeout")}
		c := newTestTwc3Shelly(idle, nil, sw)
		err := c.Phases1p3p(3)
		if err == nil || !strings.Contains(err.Error(), "verifying shelly state") {
			t.Fatalf("expected a verification error, got %v", err)
		}
	})
}

// TestTwc3VitalsNowUncached pins that vitalsNow bypasses the cache: the
// phase-switch safety gate must never consult a stale reading
func TestTwc3VitalsNowUncached(t *testing.T) {
	var hits int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/api/1/vitals" {
			w.WriteHeader(http.StatusNotFound)
			return
		}
		atomic.AddInt32(&hits, 1)
		w.Header().Set("Content-Type", "application/json")
		fmt.Fprint(w, `{"grid_v": 230, "contactor_closed": false}`)
	}))
	defer srv.Close()

	ch, err := NewTwc3FromConfig(map[string]any{"uri": srv.URL, "cache": time.Hour})
	if err != nil {
		t.Fatal(err)
	}
	c := ch.(*Twc3)

	for i := 0; i < 3; i++ {
		if _, err := c.vitalsG(); err != nil {
			t.Fatal(err)
		}
	}
	if got := atomic.LoadInt32(&hits); got != 1 {
		t.Fatalf("cached getter: expected 1 device hit, got %d", got)
	}

	for i := 0; i < 3; i++ {
		if _, err := c.vitalsNow(); err != nil {
			t.Fatal(err)
		}
	}
	if got := atomic.LoadInt32(&hits); got != 4 {
		t.Fatalf("fresh getter: expected 4 device hits in total, got %d", got)
	}
}
