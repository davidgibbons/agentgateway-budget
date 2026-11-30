package main

import (
	"encoding/json"
	"fmt"
	"io"
	"regexp"
	"strconv"
	"strings"
	"time"
)

const microsPerDollar int64 = 1_000_000
const maxMicros int64 = 1_000_000 * microsPerDollar

var identifier = regexp.MustCompile(`^[a-zA-Z0-9][a-zA-Z0-9_.-]{0,127}$`)
var dollarAmount = regexp.MustCompile(`^[0-9]{1,7}(\.[0-9]{1,6})?$`)

type config struct {
	Domain          string   `json:"domain"`
	CountMode       bool     `json:"countMode"`
	Budgets         []budget `json:"budgets"`
	ClaimMembership bool     `json:"claimMembership"`
	descriptorKey   string
	byIdentity      map[string]*budget
}

type budget struct {
	CountMode         *bool    `json:"countMode,omitempty"`
	ID                string   `json:"id"`
	Members           []string `json:"members"`
	Window            string   `json:"window"`
	AlertUSD          string   `json:"alertUSD"`
	SoftUSD           string   `json:"softUSD"`
	SoftRPM           int64    `json:"softRPM"`
	HardUSD           string   `json:"hardUSD"`
	alert, soft, hard int64
}

func parseUSD(s string) (int64, error) {
	if s == "" {
		return 0, nil
	}
	if !dollarAmount.MatchString(s) {
		return 0, fmt.Errorf("expected a quoted USD decimal with at most six fractional digits")
	}
	whole, fractional, _ := strings.Cut(s, ".")
	dollars, _ := strconv.ParseInt(whole, 10, 64)
	micros, _ := strconv.ParseInt(fractional+strings.Repeat("0", 6-len(fractional)), 10, 64)
	amount := dollars*microsPerDollar + micros
	if amount <= 0 || amount > maxMicros {
		return 0, fmt.Errorf("USD threshold must be greater than zero and at most $1,000,000")
	}
	return amount, nil
}

func loadConfig(r io.Reader) (config, error) {
	var cfg config
	decoder := json.NewDecoder(r)
	decoder.DisallowUnknownFields()
	if err := decoder.Decode(&cfg); err != nil {
		return config{}, err
	}
	if err := decoder.Decode(new(any)); err != io.EOF {
		return config{}, fmt.Errorf("expected one configuration object")
	}
	if !identifier.MatchString(cfg.Domain) {
		return config{}, fmt.Errorf("invalid domain")
	}
	ids := make(map[string]bool)
	cfg.descriptorKey = "subject"
	if cfg.ClaimMembership {
		cfg.descriptorKey = "budget"
	}
	cfg.byIdentity = make(map[string]*budget)
	for i := range cfg.Budgets {
		b := &cfg.Budgets[i]
		if !identifier.MatchString(b.ID) || ids[b.ID] {
			return config{}, fmt.Errorf("invalid or duplicate budget ID %q", b.ID)
		}
		ids[b.ID] = true
		if err := b.validate(); err != nil {
			return config{}, fmt.Errorf("budget %q: %w", b.ID, err)
		}
		if cfg.ClaimMembership {
			if len(b.Members) != 0 {
				return config{}, fmt.Errorf("budget %q: members must be empty with claim-based membership", b.ID)
			}
			cfg.byIdentity[b.ID] = b
			continue
		}
		if len(b.Members) == 0 {
			return config{}, fmt.Errorf("budget %q: members are required with explicit membership", b.ID)
		}
		for _, member := range b.Members {
			if !identifier.MatchString(member) || cfg.byIdentity[member] != nil {
				return config{}, fmt.Errorf("invalid or duplicate member %q", member)
			}
			cfg.byIdentity[member] = b
		}
	}
	return cfg, nil
}

func (b *budget) validate() error {
	if b.Window != "day" && b.Window != "month" {
		return fmt.Errorf("expected a day or month window")
	}
	var previous int64
	for _, threshold := range []struct {
		name, dollars string
		value         *int64
	}{
		{"alertUSD", b.AlertUSD, &b.alert},
		{"softUSD", b.SoftUSD, &b.soft},
		{"hardUSD", b.HardUSD, &b.hard},
	} {
		amount, err := parseUSD(threshold.dollars)
		if err != nil {
			return fmt.Errorf("%s: %w", threshold.name, err)
		}
		if amount == 0 {
			continue
		}
		if amount <= previous {
			return fmt.Errorf("thresholds must be in increasing alert, soft, hard order")
		}
		*threshold.value = amount
		previous = amount
	}
	if previous == 0 {
		return fmt.Errorf("at least one threshold is required")
	}
	if (b.soft != 0) != (b.SoftRPM > 0) || b.SoftRPM < 0 || b.SoftRPM > 1_000_000 {
		return fmt.Errorf("softUSD requires softRPM between 1 and 1,000,000")
	}
	return nil
}

func (b budget) inCountMode(defaultCountMode bool) bool {
	if b.CountMode != nil {
		return *b.CountMode
	}
	return defaultCountMode
}

func (b budget) period(at time.Time) (string, time.Time) {
	at = at.UTC()
	year, month, day := at.Date()
	if b.Window == "month" {
		return at.Format("2006-01"), time.Date(year, month+1, 1, 0, 0, 0, 0, time.UTC)
	}
	return at.Format("2006-01-02"), time.Date(year, month, day+1, 0, 0, 0, 0, time.UTC)
}
