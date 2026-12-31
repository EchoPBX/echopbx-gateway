package queue

import (
	"fmt"
	"regexp"
	"unicode/utf8"
)

// DefaultConfig is what a new queue starts with. Name and Number are left for
// the caller.
func DefaultConfig() Config {
	return Config{
		Strategy:       StrategyRingAll,
		RingSeconds:    20,
		RetrySeconds:   5,
		WrapupSeconds:  10,
		MaxCallers:     0,
		AutopauseAfter: 0,
		Music:          "default",
	}
}

var numberPattern = regexp.MustCompile(`^[0-9]{2,12}$`)

// Validate reports the first setting that is out of range. The ranges match the
// CHECK constraints in db/migrations/019_queues.sql.
func (c Config) Validate() error {
	if n := utf8.RuneCountInString(c.Name); n < 1 || n > 80 {
		return fmt.Errorf("name must be 1 to 80 characters, not %d", n)
	}
	if !numberPattern.MatchString(c.Number) {
		return fmt.Errorf("number must be 2 to 12 digits, got %q", c.Number)
	}
	switch c.Strategy {
	case StrategyRingAll, StrategyLongestIdle, StrategyRoundRobin, StrategyInOrder:
	default:
		return fmt.Errorf("strategy must be ringall, longestidle, roundrobin or inorder, got %q", c.Strategy)
	}
	checks := []struct {
		label    string
		value    int
		min, max int
	}{
		{"ring seconds", c.RingSeconds, 5, 120},
		{"retry seconds", c.RetrySeconds, 0, 60},
		{"wrapup seconds", c.WrapupSeconds, 0, 600},
		{"max callers", c.MaxCallers, 0, 1000},
		{"autopause after", c.AutopauseAfter, 0, 20},
	}
	for _, ch := range checks {
		if ch.value < ch.min || ch.value > ch.max {
			return fmt.Errorf("%s must be %d to %d, not %d", ch.label, ch.min, ch.max, ch.value)
		}
	}
	return nil
}
