package core

// Idle phase scale down: de-energize the L2/L3 phase contactor (Shelly) when
// the loadpoint sits idle. A session that ended in 3p used to leave the
// contactor closed indefinitely (holding power on the coil), the same while
// the vehicle was unplugged. The update dispatch now scales down to the
// minimum phases whenever the loadpoint is disabled and not charging:
// session finished (limits reached), paused, mode off, or vehicle
// disconnected. Fixed phase configurations are left to scalePhasesRequired.
// The switch runs at 0A through the normal path; the charger driver
// re-verifies zero current and refuses while the vehicle is still ramping
// down (the twc3shelly gate), so a refused switch retries on the next cycle
// instead of adopting a false phase state.

import (
	"errors"
	"testing"

	evbus "github.com/asaskevich/EventBus"
	"github.com/benbjohnson/clock"
	"github.com/evcc-io/evcc/api"
	"github.com/evcc-io/evcc/util"
	"github.com/stretchr/testify/require"
	"go.uber.org/mock/gomock"
)

// newIdleTestLoadpoint builds a loadpoint for the idle scale-down tests. The
// charger reports a fixed status; no status transitions are simulated, so the
// connect/disconnect event handlers stay out of the way.
func newIdleTestLoadpoint(t *testing.T, status api.ChargeStatus, enabled bool, phases, phasesConfigured int, mode api.ChargeMode) (*Loadpoint, *api.MockPhaseSwitcher) {
	t.Helper()

	ctrl := gomock.NewController(t)

	plainCharger := api.NewMockCharger(ctrl)
	phaseCharger := api.NewMockPhaseSwitcher(ctrl)

	plainCharger.EXPECT().Status().Return(status, nil).AnyTimes()
	plainCharger.EXPECT().Enabled().Return(enabled, nil).AnyTimes()
	plainCharger.EXPECT().Enable(gomock.Any()).Return(nil).AnyTimes()
	plainCharger.EXPECT().MaxCurrent(gomock.Any()).Return(nil).AnyTimes()

	c := clock.NewMock()

	lp := &Loadpoint{
		log:         util.NewLogger("foo"),
		bus:         evbus.New(),
		clock:       c,
		chargeMeter: newChargeMeter(&Null{}),
		chargeRater: &Null{},
		chargeTimer: &Null{},
		progress:    NewProgress(0, 10),
		wakeUpTimer: NewTimer(),
		mode:        mode,
		minCurrent:  2,
		maxCurrent:  18,
		status:      status,
		charger: struct {
			*api.MockCharger
			*api.MockPhaseSwitcher
		}{plainCharger, phaseCharger},
		phases:           phases,
		phasesConfigured: phasesConfigured,
		enabled:          enabled,
	}

	attachListeners(t, lp)

	return lp, phaseCharger
}

// TestIdlePhaseScaleDownDisabled: vehicle connected but idle (status B),
// loadpoint disabled, 3p physical, auto phases -> the idle rule scales down.
func TestIdlePhaseScaleDownDisabled(t *testing.T) {
	lp, phaseCharger := newIdleTestLoadpoint(t, api.StatusB, false, 3, 0, api.ModePV)
	phaseCharger.EXPECT().Phases1p3p(1).Return(nil).Times(1)

	lp.Update(0, 0, nil, nil, false, false, 0, nil, nil, nil)
	require.Equal(t, 1, lp.GetPhases(), "idle loadpoint must scale down to 1p")

	// further cycles stay quiet: already on 1p
	lp.Update(0, 0, nil, nil, false, false, 0, nil, nil, nil)
}

// TestIdlePhaseScaleDownSessionFinished: smart mode, soc limit reached - the
// dispatch disables the charger (disableUnlessClimater) and the idle rule
// then scales the contactor down. This is the "charging completed in 3p"
// case that used to leave the contactor closed.
func TestIdlePhaseScaleDownSessionFinished(t *testing.T) {
	ctrl := gomock.NewController(t)

	plainCharger := api.NewMockCharger(ctrl)
	phaseCharger := api.NewMockPhaseSwitcher(ctrl)

	enabledFlag := true
	plainCharger.EXPECT().Status().Return(api.StatusB, nil).AnyTimes()
	plainCharger.EXPECT().Enabled().DoAndReturn(func() (bool, error) {
		return enabledFlag, nil
	}).AnyTimes()
	plainCharger.EXPECT().Enable(gomock.Any()).DoAndReturn(func(on bool) error {
		enabledFlag = on
		return nil
	}).AnyTimes()
	plainCharger.EXPECT().MaxCurrent(gomock.Any()).Return(nil).AnyTimes()
	phaseCharger.EXPECT().Phases1p3p(1).Return(nil).Times(1)

	c := clock.NewMock()

	lp := &Loadpoint{
		log:         util.NewLogger("foo"),
		bus:         evbus.New(),
		clock:       c,
		chargeMeter: newChargeMeter(&Null{}),
		chargeRater: &Null{},
		chargeTimer: &Null{},
		progress:    NewProgress(0, 10),
		wakeUpTimer: NewTimer(),
		mode:        api.ModeSmart,
		minCurrent:  2,
		maxCurrent:  18,
		status:      api.StatusB, // vehicle connected, no longer drawing
		limitSoc:    80,
		charger: struct {
			*api.MockCharger
			*api.MockPhaseSwitcher
		}{plainCharger, phaseCharger},
		phases:           3,
		phasesConfigured: 0,
		enabled:          true, // was charging at 3p
		offeredCurrent:   16,
	}

	attachListeners(t, lp)
	// Prepare unpublishes the vehicle and resets the SoC - set the session
	// SoC after wiring so it survives into the dispatch
	lp.vehicleSoc = 85

	// dispatch: LimitSocReached -> disableUnlessClimater -> setLimit(0);
	// then the idle rule scales the contactor down
	lp.Update(0, 0, nil, nil, false, false, 0, nil, nil, nil)
	require.False(t, lp.enabled, "limit reached must disable the charger")
	require.Equal(t, 1, lp.GetPhases(), "finished session must de-energize the contactor")

	// next cycle: stays disabled on 1p, no further switch
	lp.Update(0, 0, nil, nil, false, false, 0, nil, nil, nil)
	require.Equal(t, 1, lp.GetPhases())
}

// TestIdlePhaseScaleDownDisconnect: vehicle unplugged (status A), disabled,
// 3p physical -> the idle rule scales down.
func TestIdlePhaseScaleDownDisconnect(t *testing.T) {
	lp, phaseCharger := newIdleTestLoadpoint(t, api.StatusA, false, 3, 0, api.ModePV)
	phaseCharger.EXPECT().Phases1p3p(1).Return(nil).Times(1)

	lp.Update(0, 0, nil, nil, false, false, 0, nil, nil, nil)
	require.Equal(t, 1, lp.GetPhases(), "unplugged loadpoint must de-energize the contactor")
}

// TestIdlePhaseScaleDownChargingGuard: charging (status C) must never trigger
// the idle scale down.
func TestIdlePhaseScaleDownChargingGuard(t *testing.T) {
	lp, phaseCharger := newIdleTestLoadpoint(t, api.StatusC, true, 3, 0, api.ModePV)
	phaseCharger.EXPECT().Phases1p3p(gomock.Any()).Return(nil).Times(0)

	lp.Update(0, 0, nil, nil, false, false, 0, nil, nil, nil)
	require.Equal(t, 3, lp.GetPhases())
}

// TestIdlePhaseScaleDownFixedConfigGuard: a fixed phase configuration is
// owned by scalePhasesRequired - the idle rule must not touch it.
func TestIdlePhaseScaleDownFixedConfigGuard(t *testing.T) {
	lp, phaseCharger := newIdleTestLoadpoint(t, api.StatusB, false, 3, 3, api.ModePV)
	phaseCharger.EXPECT().Phases1p3p(gomock.Any()).Return(nil).Times(0)

	lp.Update(0, 0, nil, nil, false, false, 0, nil, nil, nil)
	require.Equal(t, 3, lp.GetPhases())
}

// TestIdlePhaseScaleDownPendingGuard: a pending 0A sequence owns the update -
// the idle rule must not interfere with the running hold.
func TestIdlePhaseScaleDownPendingGuard(t *testing.T) {
	lp, phaseCharger := newIdleTestLoadpoint(t, api.StatusB, true, 3, 0, api.ModePV)
	phaseCharger.EXPECT().Phases1p3p(gomock.Any()).Return(nil).Times(0)

	// an enabled loadpoint requesting 1p starts the 0A sequence (pending)
	require.NoError(t, lp.scalePhases(1))
	require.True(t, lp.phaseSwitchPending())

	lp.Update(0, 0, nil, nil, false, false, 0, nil, nil, nil)
	require.True(t, lp.phaseSwitchPending(), "the hold must not be rushed")
	require.Equal(t, 3, lp.GetPhases())
}

// TestIdlePhaseScaleDownSettledGuard: within phaseSwitchDuration after the
// last switch the rule stays quiet (the state has not settled yet).
func TestIdlePhaseScaleDownSettledGuard(t *testing.T) {
	lp, phaseCharger := newIdleTestLoadpoint(t, api.StatusB, false, 3, 0, api.ModePV)
	phaseCharger.EXPECT().Phases1p3p(gomock.Any()).Return(nil).Times(0)

	lp.phasesSwitched = lp.clock.Now() // just switched, state not settled

	lp.Update(0, 0, nil, nil, false, false, 0, nil, nil, nil)
	require.Equal(t, 3, lp.GetPhases(), "must wait for the phase switch settle window")
}

// TestIdlePhaseScaleDownRetriesOnDriverRefusal: the charger driver refuses
// the switch while current still flows (vehicle ramping down). The rule must
// not adopt a false phase state - it retries on the next cycle and switches
// once the driver accepts.
func TestIdlePhaseScaleDownRetriesOnDriverRefusal(t *testing.T) {
	lp, phaseCharger := newIdleTestLoadpoint(t, api.StatusB, false, 3, 0, api.ModePV)

	refused := errors.New("current too high for phase switch")
	gomock.InOrder(
		phaseCharger.EXPECT().Phases1p3p(1).Return(refused).Times(1),
		phaseCharger.EXPECT().Phases1p3p(1).Return(nil).Times(1),
	)

	// first cycle: the driver refuses, the phase state must not change
	lp.Update(0, 0, nil, nil, false, false, 0, nil, nil, nil)
	require.Equal(t, 3, lp.GetPhases(), "a refused switch must not adopt the target")

	// next cycle: retry succeeds
	lp.Update(0, 0, nil, nil, false, false, 0, nil, nil, nil)
	require.Equal(t, 1, lp.GetPhases())
}
