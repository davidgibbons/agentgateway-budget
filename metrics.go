package main

import (
	"context"
	"errors"
	"strconv"
	"time"

	"github.com/prometheus/client_golang/prometheus"
	"github.com/redis/go-redis/v9"
)

type metrics struct {
	decisions, settlements *prometheus.CounterVec
}

func newMetrics(reg *prometheus.Registry, cfg config) *metrics {
	m := &metrics{
		decisions: prometheus.NewCounterVec(prometheus.CounterOpts{
			Name: "agentgateway_budget_admissions_total",
			Help: "Budget admission decisions by outcome.",
		}, []string{"budget", "outcome"}),
		settlements: prometheus.NewCounterVec(prometheus.CounterOpts{
			Name: "agentgateway_budget_settlements_total",
			Help: "Reported settlements by outcome.",
		}, []string{"budget", "outcome"}),
	}
	reg.MustRegister(m.decisions, m.settlements)
	for _, b := range cfg.Budgets {
		for _, outcome := range []string{allow, softLimit, hardLimit, "count_soft", "count_hard", "storage_error"} {
			m.decisions.WithLabelValues(b.ID, outcome)
		}
		for _, outcome := range []string{"missing_cost", "zero_cost", "invalid_cost", "storage_error", "priced"} {
			m.settlements.WithLabelValues(b.ID, outcome)
		}
	}
	return m
}

var (
	spendMetric = prometheus.NewDesc("agentgateway_budget_spend_usd",
		"Recorded spend in the current UTC budget window.", []string{"domain", "budget", "window"}, nil)
	thresholdMetric = prometheus.NewDesc("agentgateway_budget_threshold_usd",
		"Configured budget thresholds in USD.", []string{"domain", "budget", "window", "tier"}, nil)
	storageMetric = prometheus.NewDesc("agentgateway_budget_storage_up",
		"Whether budget storage is readable.", []string{"domain"}, nil)
	balanceErrorMetric = prometheus.NewDesc("agentgateway_budget_balance_read_error",
		"Whether the current budget balance could not be read.", []string{"domain", "budget", "window"}, nil)
	countModeMetric = prometheus.NewDesc("agentgateway_budget_count_mode",
		"Default count mode for budgets without an override.", []string{"domain"}, nil)
	effectiveCountModeMetric = prometheus.NewDesc("agentgateway_budget_count_mode_enabled",
		"Whether count mode is enabled for this budget.", []string{"domain", "budget"}, nil)
)

func (s *service) Describe(ch chan<- *prometheus.Desc) {
	ch <- spendMetric
	ch <- thresholdMetric
	ch <- storageMetric
	ch <- balanceErrorMetric
	ch <- countModeMetric
	ch <- effectiveCountModeMetric
}

func (s *service) Collect(ch chan<- prometheus.Metric) {
	ctx, cancel := context.WithTimeout(context.Background(), time.Second)
	defer cancel()
	domain := s.cfg.Domain
	var countMode float64
	if s.cfg.CountMode {
		countMode = 1
	}
	ch <- prometheus.MustNewConstMetric(countModeMetric, prometheus.GaugeValue, countMode, domain)

	at := s.now()
	pipeline := s.redis.Pipeline()
	balances := make([]*redis.StringCmd, 0, len(s.cfg.Budgets))
	for _, b := range s.cfg.Budgets {
		var effectiveCountMode float64
		if b.inCountMode(s.cfg.CountMode) {
			effectiveCountMode = 1
		}
		ch <- prometheus.MustNewConstMetric(effectiveCountModeMetric, prometheus.GaugeValue, effectiveCountMode, domain, b.ID)
		period, _ := b.period(at)
		balances = append(balances, pipeline.Get(ctx, s.spendKey(&b, period)))
		for tier, amount := range map[string]int64{"alert": b.alert, "soft": b.soft, "hard": b.hard} {
			if amount > 0 {
				ch <- prometheus.MustNewConstMetric(thresholdMetric, prometheus.GaugeValue, dollars(amount), domain, b.ID, b.Window, tier)
			}
		}
	}
	if len(balances) == 0 {
		return
	}
	// Read per-command errors so a wrong Redis value type cannot look like a missing key.
	_, _ = pipeline.Exec(ctx)
	storageUp := 1.0
	for i, b := range s.cfg.Budgets {
		value, err := balances[i].Result()
		var amount int64
		if errors.Is(err, redis.Nil) {
			value, err = "0", nil
		}
		if err == nil {
			amount, err = strconv.ParseInt(value, 10, 64)
		}
		if err != nil || amount < 0 || strconv.FormatInt(amount, 10) != value {
			storageUp = 0
			ch <- prometheus.MustNewConstMetric(balanceErrorMetric, prometheus.GaugeValue, 1, domain, b.ID, b.Window)
			continue
		}
		ch <- prometheus.MustNewConstMetric(balanceErrorMetric, prometheus.GaugeValue, 0, domain, b.ID, b.Window)
		ch <- prometheus.MustNewConstMetric(spendMetric, prometheus.GaugeValue, dollars(amount), domain, b.ID, b.Window)
	}
	ch <- prometheus.MustNewConstMetric(storageMetric, prometheus.GaugeValue, storageUp, domain)
}

func dollars(micros int64) float64 {
	return float64(micros) / float64(microsPerDollar)
}
