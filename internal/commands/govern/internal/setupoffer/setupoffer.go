// Package setupoffer records the answers to glab's offer to run glab minder
// setup after other commands, and whether AI Governance is on for the
// project of each repository the offer is checked in.
package setupoffer

import (
	"time"

	"gitlab.com/gitlab-org/cli/internal/config"
	"gitlab.com/gitlab-org/cli/internal/dbg"
)

const (
	// DisabledKey stops the offer when it is true.
	DisabledKey = "no_minder_prompt"
	// SnoozedAtKey is when the offer was last put off.
	SnoozedAtKey = "minder_prompt_snoozed_at"
	// SnoozeFor is how long the offer is put off.
	SnoozeFor = 7 * 24 * time.Hour
)

// Snooze puts the offer off from now, and saves the configuration.
func Snooze(cfg config.Config, now time.Time) error {
	if err := cfg.Set("", SnoozedAtKey, now.Format(time.RFC3339)); err != nil {
		return err
	}
	return cfg.Write()
}

// Snoozed reports whether the offer is put off at now. It reports true when
// it cannot read the configuration, and false for a value that is not a
// time or is in the future, which the next offer replaces.
func Snoozed(cfg config.Config, now time.Time) bool {
	value, err := cfg.Get("", SnoozedAtKey)
	if err != nil || value == "" {
		return err != nil
	}
	at, err := time.Parse(time.RFC3339, value)
	if err != nil {
		dbg.Debugf("minder setup prompt: ignoring %s: %v", SnoozedAtKey, err)
		return false
	}
	age := now.Sub(at)
	return age >= 0 && age < SnoozeFor
}
