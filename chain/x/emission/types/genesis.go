package types

import "fmt"

// DefaultGenesis returns the default genesis state
func DefaultGenesis() *GenesisState {
	return &GenesisState{
		Params: DefaultParams(),
	}
}

// Validate performs basic genesis state validation returning an error upon any
// failure.
func (gs GenesisState) Validate() error {
	if err := gs.Params.Validate(); err != nil {
		return err
	}
	if s := gs.Presence; s != nil {
		return s.Validate()
	}
	return nil
}

// Validate bounds a presence state on its own. It is not checked against periods_per_year: a vote that
// shortens the year leaves longer history in the state until the next period closes, and an export
// taken in between must load; the brake reads only the periods the current year holds.
func (s PresenceState) Validate() error {
	if s.FactorPpm > FactorOne {
		return fmt.Errorf("presence.factor_ppm = %d > %d (above the launch rates)", s.FactorPpm, FactorOne)
	}
	if n := uint64(len(s.PastPeriodOutflows)); n >= MaxPeriodsPerYear {
		return fmt.Errorf("presence.past_period_outflows holds %d periods, at least the %d a year may hold", n, MaxPeriodsPerYear)
	}
	return nil
}
