package queue

import (
	"strings"
	"testing"
)

func validConfig() Config {
	c := DefaultConfig()
	c.Name, c.Number = "Sales", "600"
	return c
}

func TestDefaultConfigIsValid(t *testing.T) {
	if err := validConfig().Validate(); err != nil {
		t.Fatalf("default config refused: %v", err)
	}
	d := DefaultConfig()
	if d.Strategy != StrategyRingAll || d.RingSeconds != 20 || d.RetrySeconds != 5 || d.WrapupSeconds != 10 || d.MaxCallers != 0 || d.AutopauseAfter != 0 || d.Music != "default" {
		t.Fatalf("defaults = %+v", d)
	}
}

func TestValidateRefusesOutOfRangeValues(t *testing.T) {
	cases := []struct {
		name   string
		mutate func(*Config)
		want   string
	}{
		{"ring below 5", func(c *Config) { c.RingSeconds = 4 }, "ring"},
		{"ring above 120", func(c *Config) { c.RingSeconds = 121 }, "ring"},
		{"retry above 60", func(c *Config) { c.RetrySeconds = 61 }, "retry"},
		{"retry negative", func(c *Config) { c.RetrySeconds = -1 }, "retry"},
		{"wrapup above 600", func(c *Config) { c.WrapupSeconds = 601 }, "wrapup"},
		{"max callers above 1000", func(c *Config) { c.MaxCallers = 1001 }, "max"},
		{"max callers negative", func(c *Config) { c.MaxCallers = -1 }, "max"},
		{"autopause above 20", func(c *Config) { c.AutopauseAfter = 21 }, "autopause"},
		{"empty name", func(c *Config) { c.Name = "" }, "name"},
		{"name above 80", func(c *Config) { c.Name = strings.Repeat("n", 81) }, "name"},
		{"number of one digit", func(c *Config) { c.Number = "1" }, "number"},
		{"number of 13 digits", func(c *Config) { c.Number = "1234567890123" }, "number"},
		{"number with letters", func(c *Config) { c.Number = "12a" }, "number"},
		{"unknown strategy", func(c *Config) { c.Strategy = "random" }, "strategy"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			c := validConfig()
			tc.mutate(&c)
			err := c.Validate()
			if err == nil || !strings.Contains(err.Error(), tc.want) {
				t.Fatalf("Validate() = %v, want an error mentioning %q", err, tc.want)
			}
		})
	}
}

func TestValidateAcceptsTheEdgesOfEachRange(t *testing.T) {
	low := validConfig()
	low.RingSeconds, low.RetrySeconds, low.WrapupSeconds, low.MaxCallers, low.AutopauseAfter = 5, 0, 0, 0, 0
	low.Name, low.Number = strings.Repeat("n", 80), "12"
	if err := low.Validate(); err != nil {
		t.Fatalf("lower edges refused: %v", err)
	}
	high := validConfig()
	high.RingSeconds, high.RetrySeconds, high.WrapupSeconds, high.MaxCallers, high.AutopauseAfter = 120, 60, 600, 1000, 20
	high.Number = "123456789012"
	if err := high.Validate(); err != nil {
		t.Fatalf("upper edges refused: %v", err)
	}
}
