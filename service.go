package main

import (
	"context"
	"errors"
	"log/slog"
	"strconv"
	"time"

	common "github.com/envoyproxy/go-control-plane/envoy/config/core/v3"
	rls "github.com/envoyproxy/go-control-plane/envoy/service/ratelimit/v3"
	"github.com/redis/go-redis/v9"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
)

const (
	allow     = "allow"
	softLimit = "soft"
	hardLimit = "hard"
)

var updateBudget = redis.NewScript(`
local balance = redis.call('GET', KEYS[1]) or '0'
-- Compare the int64 boundary as text before Lua rounds it to a double.
if balance ~= '0' and (#balance > 19 or not balance:match('^[1-9][0-9]*$')
    or (#balance == 19 and balance > '9223372036854775807')) then
    return redis.error_reply('invalid budget balance')
end
local debit = tonumber(ARGV[1])
if debit > 0 then
    redis.call('INCRBY', KEYS[1], ARGV[1])
    redis.call('EXPIREAT', KEYS[1], ARGV[2])
    return 'allow'
end
local spend = tonumber(balance)
local hard = tonumber(ARGV[3])
if hard > 0 and spend >= hard then
    return 'hard'
end
local soft = tonumber(ARGV[4])
if soft > 0 and spend >= soft then
    local used = tonumber(redis.call('GET', KEYS[2]) or '0')
    if used >= tonumber(ARGV[5]) then
        return 'soft'
    end
    redis.call('INCR', KEYS[2])
    redis.call('EXPIREAT', KEYS[2], ARGV[6])
end
return 'allow'
`)

type service struct {
	rls.UnimplementedRateLimitServiceServer
	cfg     config
	redis   *redis.Client
	now     func() time.Time
	metrics *metrics
}

func (s *service) spendKey(b *budget, period string) string {
	return "agw-budget:" + s.cfg.Domain + ":{" + b.ID + "}:" + period
}

func (s *service) ShouldRateLimit(ctx context.Context, req *rls.RateLimitRequest) (*rls.RateLimitResponse, error) {
	ctx, cancel := context.WithTimeout(ctx, 300*time.Millisecond)
	defer cancel()
	if req.GetDomain() != s.cfg.Domain || req.GetHitsAddend() != 0 || len(req.GetDescriptors()) != 1 {
		return nil, status.Error(codes.InvalidArgument, "expected one budget descriptor in the configured domain")
	}
	d := req.GetDescriptors()[0]
	if d.GetHitsAddend() == nil || d.GetLimit() != nil || len(d.GetEntries()) != 1 || d.GetEntries()[0].GetKey() != s.cfg.descriptorKey {
		return nil, status.Error(codes.InvalidArgument, "expected the configured identity key and a nonnegative per-descriptor debit")
	}
	b := s.cfg.byIdentity[d.GetEntries()[0].GetValue()]
	if b == nil {
		return permitted(), nil
	}

	hits := d.GetHitsAddend().GetValue()
	switch {
	case hits == 0:
		return s.admit(ctx, b)
	case hits == 1:
		s.metrics.settlements.WithLabelValues(b.ID, "missing_cost").Inc()
	case hits == 2:
		s.metrics.settlements.WithLabelValues(b.ID, "zero_cost").Inc()
	case hits-2 > uint64(maxMicros):
		s.metrics.settlements.WithLabelValues(b.ID, "invalid_cost").Inc()
		return nil, status.Error(codes.OutOfRange, "settlement exceeds the supported debit")
	default:
		if _, _, err := s.evaluate(ctx, b, int64(hits-2)); err != nil {
			s.metrics.settlements.WithLabelValues(b.ID, "storage_error").Inc()
			slog.Warn("budget settlement failed", "budget", b.ID)
			return nil, status.Error(codes.Unavailable, "budget storage unavailable")
		}
		s.metrics.settlements.WithLabelValues(b.ID, "priced").Inc()
	}
	return permitted(), nil
}

func (s *service) evaluate(ctx context.Context, b *budget, debit int64) (string, int64, error) {
	at := s.now().UTC()
	period, reset := b.period(at)
	minuteReset := at.Truncate(time.Minute).Add(time.Minute)
	key := s.spendKey(b, period)
	minuteKey := key + ":rpm:" + strconv.FormatInt(minuteReset.Unix(), 10)
	// Retain completed balances briefly so late Redis operations never recreate nonexpiring keys.
	result, err := updateBudget.Run(ctx, s.redis, []string{key, minuteKey}, debit,
		reset.Add(24*time.Hour).Unix(), b.hard, b.soft, b.SoftRPM, minuteReset.Add(time.Minute).Unix()).Text()
	if err != nil {
		return "", 0, err
	}
	switch result {
	case allow:
		return allow, 0, nil
	case softLimit:
		return softLimit, minuteReset.Unix() - at.Unix(), nil
	case hardLimit:
		return hardLimit, reset.Unix() - at.Unix(), nil
	default:
		return "", 0, errors.New("unexpected budget decision")
	}
}

func (s *service) admit(ctx context.Context, b *budget) (*rls.RateLimitResponse, error) {
	decision, retryAfter, err := s.evaluate(ctx, b, 0)
	if err != nil {
		s.metrics.decisions.WithLabelValues(b.ID, "storage_error").Inc()
		return nil, status.Error(codes.Unavailable, "budget storage unavailable")
	}
	if decision == allow {
		s.metrics.decisions.WithLabelValues(b.ID, allow).Inc()
		return permitted(), nil
	}
	if b.inCountMode(s.cfg.CountMode) {
		s.metrics.decisions.WithLabelValues(b.ID, "count_"+decision).Inc()
		return permitted(), nil
	}
	s.metrics.decisions.WithLabelValues(b.ID, decision).Inc()
	return &rls.RateLimitResponse{
		OverallCode: rls.RateLimitResponse_OVER_LIMIT,
		Statuses:    []*rls.RateLimitResponse_DescriptorStatus{{Code: rls.RateLimitResponse_OVER_LIMIT}},
		ResponseHeadersToAdd: []*common.HeaderValue{
			{Key: "retry-after", Value: strconv.FormatInt(retryAfter, 10)},
			{Key: "x-budget-limit", Value: decision},
		},
	}, nil
}

func permitted() *rls.RateLimitResponse {
	return &rls.RateLimitResponse{
		OverallCode: rls.RateLimitResponse_OK,
		Statuses:    []*rls.RateLimitResponse_DescriptorStatus{{Code: rls.RateLimitResponse_OK}},
	}
}
