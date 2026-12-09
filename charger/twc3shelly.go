package charger

import (
	"errors"
	"fmt"
	"time"

	"github.com/evcc-io/evcc/api"
	"github.com/evcc-io/evcc/meter/shelly"
	"github.com/evcc-io/evcc/util"
)

// Twc3Shelly extends Twc3 with 1p3p phase switching via a Shelly switch that
// controls the L2/L3 contactor. L1 must be permanently connected to the TWC3.
//
//	evcc.yaml:
//	  charger:
//	    type: twc3shelly
//	    host: 192.168.1.20
//	    shelly: 192.168.1.100
type Twc3Shelly struct {
	*Twc3
	shellyConn shellySwitcher
}

// shellySwitcher is the subset of shelly.Connection used for the L2/L3
// contactor. An interface so the switch flow can be unit tested.
type shellySwitcher interface {
	Enable(bool) error
	Enabled() (bool, error)
}

// compile-time interface assertions
var (
	_ api.Charger       = (*Twc3Shelly)(nil)
	_ api.PhaseSwitcher = (*Twc3Shelly)(nil)
	_ shellySwitcher    = (*shelly.Connection)(nil)
)

func init() {
	registry.Add("twc3shelly", NewTwc3ShellyFromConfig)
}

// NewTwc3ShellyFromConfig creates a new TWC3 charger with Shelly phase switching
func NewTwc3ShellyFromConfig(other map[string]any) (api.Charger, error) {
	cc := struct {
		URI          string
		Cache        time.Duration
		Shelly       string
		ShellyUser   string
		ShellyPass   string
		ShellySwitch int
	}{
		Cache: time.Second,
	}

	if err := util.DecodeOther(other, &cc); err != nil {
		return nil, err
	}
	if cc.Shelly == "" {
		return nil, fmt.Errorf("missing shelly uri")
	}

	inner, err := NewTwc3FromConfig(map[string]any{"uri": cc.URI, "cache": cc.Cache})
	if err != nil {
		return nil, err
	}

	conn, err := shelly.NewConnection(cc.Shelly, cc.ShellyUser, cc.ShellyPass, cc.ShellySwitch, cc.Cache)
	if err != nil {
		return nil, err
	}

	return &Twc3Shelly{
		Twc3:       inner.(*Twc3),
		shellyConn: conn,
	}, nil
}

// phaseSwitchCurrentLimit is the current at or above which a phase counts as
// carrying charge current and a phase switch is refused. Matches the core's
// minActiveCurrent (1.0 A).
const phaseSwitchCurrentLimit = 1.0

// phaseSwitchGate refuses the L2/L3 contactor switch unless the fresh TWC3
// vitals show an idle wall box: internal contactor open and no charge current
// on any phase (L1, L2, L3) or in the vehicle lead.
//
// The core can reach Phases1p3p without the 0A safety sequence when the
// loadpoint is internally disabled, so this gate is the driver-side last line
// of defense against switching under load.
//
// Known limitation (deliberately no fallback assumption): the TWC3 provides
// no signal that reliably distinguishes 1p from 3p at standstill. Its
// per-phase voltages and currents are output-side measurements that collapse
// to ~0 V and ~0 A once the internal contactor opens - regardless of the
// external L2/L3 contactor position (verified against the live device). The
// phase count is therefore only observable while charging, and Phases1p3p
// cannot obtain a TWC3 confirmation of the new phase count at 0A. The Shelly
// state read-back is the only switch-time verification; the core's
// measured-phases sync (syncChargerPhases) remains the consistency check
// while charging.
func phaseSwitchGate(res Vitals) error {
	if res.ContactorClosed {
		return errors.New("twc3 contactor closed, refusing phase switch")
	}

	if res.CurrentAA >= phaseSwitchCurrentLimit ||
		res.CurrentBA >= phaseSwitchCurrentLimit ||
		res.CurrentCA >= phaseSwitchCurrentLimit ||
		res.VehicleCurrentA >= phaseSwitchCurrentLimit {
		return fmt.Errorf(
			"current too high for phase switch (L1 %.1fA, L2 %.1fA, L3 %.1fA, vehicle %.1fA, limit %.1fA)",
			res.CurrentAA, res.CurrentBA, res.CurrentCA, res.VehicleCurrentA, phaseSwitchCurrentLimit,
		)
	}

	return nil
}

// Phases1p3p implements the api.PhaseSwitcher interface
func (c *Twc3Shelly) Phases1p3p(phases int) error {
	on := phases == 3
	if !on && phases != 1 {
		return fmt.Errorf("invalid phase count %d", phases)
	}

	// safety: gate the switch on fresh (uncached) vitals - a cached read may
	// be stale by the cache duration, which is too much for the last check
	// before toggling the contactor
	res, err := c.vitalsNow()
	if err != nil {
		return fmt.Errorf("reading twc3 vitals: %w", err)
	}
	if err := phaseSwitchGate(res); err != nil {
		return err
	}

	if err := c.shellyConn.Enable(on); err != nil {
		return fmt.Errorf("shelly switch %v: %w", on, err)
	}

	// verify that the shelly confirmed the new output state (the TWC3 cannot
	// confirm the phase count at standstill, see phaseSwitchGate)
	var got bool
	for i := 0; i < 3; i++ {
		if got, err = c.shellyConn.Enabled(); err == nil && got == on {
			return nil
		}
		time.Sleep(500 * time.Millisecond)
	}
	if err != nil {
		return fmt.Errorf("verifying shelly state: %w", err)
	}
	return fmt.Errorf("shelly switch state %v != expected %v", got, on)
}
