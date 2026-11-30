package main

import (
	"context"
	"errors"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	rate "github.com/envoyproxy/go-control-plane/envoy/extensions/common/ratelimit/v3"
	rls "github.com/envoyproxy/go-control-plane/envoy/service/ratelimit/v3"
	"github.com/prometheus/client_golang/prometheus"
	"github.com/prometheus/client_golang/prometheus/promhttp"
	"github.com/redis/go-redis/v9"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
	"google.golang.org/protobuf/types/known/wrapperspb"
)

const testConfig = `{
	"domain":"llm", "countMode":false,
	"budgets":[
		{"id":"team","members":["app-a","app-b"],"window":"day","alertUSD":"0.01","softUSD":"0.02","softRPM":2,"hardUSD":"0.03"},
		{"id":"solo","members":["app-c"],"window":"month","hardUSD":"1.00"}
	]
}`

func TestConfig(t *testing.T) {
	for _, example := range []struct {
		usd    string
		micros int64
	}{
		{"0.000001", 1}, {"0.01", 10_000}, {"1.250001", 1_250_001}, {"1000000", maxMicros},
	} {
		got, err := parseUSD(example.usd)
		if err != nil || got != example.micros {
			t.Fatalf("%s: %d, %v", example.usd, got, err)
		}
	}
	for _, invalid := range []string{"0", "-1", "1e2", ".1", "1.", "0.0000001", "1000000.000001"} {
		if _, err := parseUSD(invalid); err == nil {
			t.Errorf("accepted invalid amount %q", invalid)
		}
	}
	for _, change := range [][2]string{
		{`"app-c"`, `"app-a"`},
		{`"month"`, `"week"`},
		{`"0.03"`, `"0.02"`},
		{`"softRPM":2`, `"softRPM":0`},
		{`"hardUSD":"1.00"`, `"hardUSD":1.00`},
	} {
		if _, err := loadConfig(strings.NewReader(strings.Replace(testConfig, change[0], change[1], 1))); err == nil {
			t.Errorf("accepted invalid setting %s", change[1])
		}
	}
}

func TestUTCWindows(t *testing.T) {
	now := time.Date(2028, 2, 29, 22, 59, 59, 0, time.FixedZone("test", -3600))
	for _, example := range []struct{ window, before, after string }{
		{"day", "2028-02-29", "2028-03-01"},
		{"month", "2028-02", "2028-03"},
	} {
		b := budget{Window: example.window}
		before, reset := b.period(now)
		after, _ := b.period(reset)
		if before != example.before || after != example.after || reset.Sub(now) != time.Second {
			t.Errorf("%s: %s -> %s at %s", b.Window, before, after, reset)
		}
	}
}

func TestSharedBudget(t *testing.T) {
	server := newTestRedis(t)
	cfg, err := loadConfig(strings.NewReader(testConfig))
	if err != nil {
		t.Fatal(err)
	}
	now := time.Now().UTC().Truncate(24 * time.Hour).Add(36 * time.Hour)
	start := now
	clock := func() time.Time { return now }
	newService := func() *service {
		r := redis.NewClient(&redis.Options{Network: "unix", Addr: server.socket, MaxRetries: -1})
		t.Cleanup(func() { r.Close() })
		return &service{cfg: cfg, redis: r, now: clock, metrics: newMetrics(prometheus.NewRegistry(), cfg)}
	}
	a, b := newService(), newService()
	send := func(s *service, subject string, hits uint64, expected rls.RateLimitResponse_Code, reason string) {
		t.Helper()
		res, err := s.ShouldRateLimit(context.Background(), request(subject, hits))
		if err != nil || res.GetOverallCode() != expected {
			t.Fatalf("subject %s, hits %d: got %v, %v", subject, hits, res, err)
		}
		if reason != "" && (len(res.ResponseHeadersToAdd) != 2 || res.ResponseHeadersToAdd[1].GetValue() != reason || res.ResponseHeadersToAdd[0].GetValue() == "0") {
			t.Fatalf("expected retry-after and %s, got %v", reason, res)
		}
	}
	ok, denied := rls.RateLimitResponse_OK, rls.RateLimitResponse_OVER_LIMIT
	send(a, "app-a", 0, ok, "")
	send(a, "app-a", 1, ok, "")
	send(a, "app-a", 2, ok, "")
	send(a, "app-a", 20_002, ok, "")
	var admitted atomic.Int32
	var group sync.WaitGroup
	for i := 0; i < 12; i++ {
		group.Add(1)
		go func(s *service) {
			defer group.Done()
			result, err := s.ShouldRateLimit(context.Background(), request("app-b", 0))
			if err != nil {
				t.Error(err)
			}
			if result.GetOverallCode() == ok {
				admitted.Add(1)
			}
		}([]*service{a, b}[i%2])
	}
	group.Wait()
	if admitted.Load() != 2 {
		t.Fatalf("admitted %d requests above the shared soft threshold", admitted.Load())
	}
	send(a, "app-a", 0, denied, softLimit)
	send(a, "app-c", 0, ok, "")
	send(a, "unconfigured", 0, ok, "")
	now = now.Add(time.Minute)
	send(a, "app-a", 0, ok, "")
	send(b, "app-b", 10_002, ok, "")
	send(a, "app-a", 0, denied, hardLimit)
	a.cfg.CountMode = true
	send(a, "app-a", 0, ok, "")
	override := false
	a.cfg.byIdentity["app-a"].CountMode = &override
	send(a, "app-b", 0, denied, hardLimit)
	a.cfg.CountMode = false
	override = true
	send(a, "app-a", 0, ok, "")
	a.cfg.byIdentity["app-a"].CountMode = nil

	server.stop(t)
	_, err = a.ShouldRateLimit(context.Background(), request("app-a", 0))
	if status.Code(err) != codes.Unavailable {
		t.Fatalf("expected Redis outage to propagate via gRPC, got %v", err)
	}
	server.start(t)
	send(a, "app-a", 0, denied, hardLimit)
	_, now = cfg.Budgets[0].period(start)
	send(b, "app-b", 0, ok, "")
}

func request(subject string, hits uint64) *rls.RateLimitRequest {
	return &rls.RateLimitRequest{Domain: "llm", Descriptors: []*rate.RateLimitDescriptor{{
		Entries: []*rate.RateLimitDescriptor_Entry{{Key: "subject", Value: subject}}, HitsAddend: wrapperspb.UInt64(hits),
	}}}
}

type testRedis struct {
	path, dir, socket string
	cmd               *exec.Cmd
	args              []string
}

func TestRedisReadiness(t *testing.T) {
	server := newTestRedis(t, "--requirepass", "fixture-password")
	check := func(password string) func(int) {
		client := redis.NewClient(&redis.Options{
			Network: "unix", Addr: server.socket, Password: password,
			MaxRetries: -1, DialerRetries: 1, ContextTimeoutEnabled: true,
		})
		t.Cleanup(func() { client.Close() })
		return func(want int) {
			t.Helper()
			response := httptest.NewRecorder()
			redisReadiness(client)(response, httptest.NewRequest(http.MethodGet, "/readyz", nil))
			if response.Code != want {
				t.Fatalf("readiness returned %d, want %d", response.Code, want)
			}
		}
	}
	check("fixture-wrong-password")(http.StatusServiceUnavailable)
	ready := check("fixture-password")
	ready(http.StatusOK)
	server.stop(t)
	ready(http.StatusServiceUnavailable)
	server.start(t)
	ready(http.StatusOK)
}

func TestMalformedBalance(t *testing.T) {
	server := newTestRedis(t)
	cfg, err := loadConfig(strings.NewReader(strings.Replace(testConfig, `"id":"team"`, `"id":"team","countMode":true`, 1)))
	if err != nil {
		t.Fatal(err)
	}
	client := redis.NewClient(&redis.Options{Network: "unix", Addr: server.socket})
	defer client.Close()
	now := time.Now().UTC()
	s := &service{cfg: cfg, redis: client, now: func() time.Time { return now }}
	key := func(index int) string {
		b := &cfg.Budgets[index]
		period, _ := b.period(now)
		return s.spendKey(b, period)
	}
	ctx := context.Background()
	if err := client.Set(ctx, key(1), "125000", 0).Err(); err != nil {
		t.Fatal(err)
	}
	registry := prometheus.NewRegistry()
	s.metrics = newMetrics(registry, cfg)
	registry.MustRegister(s)
	handler := promhttp.HandlerFor(registry, promhttp.HandlerOpts{})
	for _, seed := range []func() error{
		func() error { return client.Set(ctx, key(0), "malformed", 0).Err() },
		func() error { return client.Set(ctx, key(0), "-1", 0).Err() },
		func() error { return client.Set(ctx, key(0), "01", 0).Err() },
		func() error { return client.Set(ctx, key(0), "9223372036854775808", 0).Err() },
		func() error {
			if err := client.Del(ctx, key(0)).Err(); err != nil {
				return err
			}
			return client.LPush(ctx, key(0), "wrong type").Err()
		},
	} {
		if err := seed(); err != nil {
			t.Fatal(err)
		}
		for _, hits := range []uint64{0, 3} {
			if _, err := s.ShouldRateLimit(ctx, request("app-a", hits)); status.Code(err) != codes.Unavailable {
				t.Fatalf("expected storage error for %d hits on invalid balance, got %v", hits, err)
			}
		}
		response := httptest.NewRecorder()
		handler.ServeHTTP(response, httptest.NewRequest(http.MethodGet, "/metrics", nil))
		got := response.Body.String()
		for _, line := range []string{
			`agentgateway_budget_storage_up{domain="llm"} 0`,
			`agentgateway_budget_count_mode_enabled{budget="team",domain="llm"} 1`,
			`agentgateway_budget_count_mode_enabled{budget="solo",domain="llm"} 0`,
			`agentgateway_budget_balance_read_error{budget="team",domain="llm",window="day"} 1`,
			`agentgateway_budget_balance_read_error{budget="solo",domain="llm",window="month"} 0`,
			`agentgateway_budget_spend_usd{budget="solo",domain="llm",window="month"} 0.125`,
		} {
			if response.Code != http.StatusOK || !strings.Contains(got, line+"\n") {
				t.Fatalf("expected a successful scrape containing %q, got %d:\n%s", line, response.Code, got)
			}
		}
		if strings.Contains(got, `agentgateway_budget_spend_usd{budget="team"`) {
			t.Fatal("invalid balance appeared as spend")
		}
	}
}

func newTestRedis(t *testing.T, args ...string) *testRedis {
	t.Helper()
	path, err := exec.LookPath("redis-server")
	if err != nil {
		t.Skip("redis-server is required for integration tests")
	}
	// Unix socket paths have a short limit on macOS.
	dir, err := os.MkdirTemp("", "agw-redis-")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { os.RemoveAll(dir) })
	server := &testRedis{path: path, dir: dir, socket: filepath.Join(dir, "redis"), args: args}
	server.start(t)
	t.Cleanup(func() { server.stop(t) })
	return server
}

func (r *testRedis) start(t *testing.T) {
	t.Helper()
	args := []string{"--port", "0", "--unixsocket", r.socket, "--dir", r.dir, "--appendonly", "yes", "--appendfsync", "always"}
	r.cmd = exec.Command(r.path, append(args, r.args...)...)
	if err := r.cmd.Start(); err != nil {
		t.Fatal(err)
	}
	deadline := time.Now().Add(3 * time.Second)
	for time.Now().Before(deadline) {
		conn, err := net.DialTimeout("unix", r.socket, 50*time.Millisecond)
		if err == nil {
			conn.Close()
			return
		}
		time.Sleep(10 * time.Millisecond)
	}
	r.stop(t)
	t.Fatal("Redis did not start")
}

func (r *testRedis) stop(t *testing.T) {
	t.Helper()
	if r.cmd == nil {
		return
	}
	err := r.cmd.Process.Kill()
	r.cmd.Wait()
	r.cmd = nil
	if err != nil && !errors.Is(err, os.ErrProcessDone) {
		t.Fatal(err)
	}
}

func TestClaimMembership(t *testing.T) {
	const input = `{"domain":"llm","claimMembership":true,"budgets":[{"id":"team","window":"day","hardUSD":"5"}]}`
	cfg, err := loadConfig(strings.NewReader(input))
	if err != nil {
		t.Fatal(err)
	}
	if cfg.descriptorKey != "budget" || cfg.byIdentity["team"] == nil {
		t.Fatalf("expected configured budget ID to resolve")
	}
	s := service{cfg: cfg}
	oldDescriptor := request("team", 0)
	if _, err := s.ShouldRateLimit(context.Background(), oldDescriptor); status.Code(err) != codes.InvalidArgument {
		t.Fatalf("expected subject descriptor to be rejected in claim mode, got %v", err)
	}
	unknown := request("unassigned", 0)
	unknown.Descriptors[0].Entries[0].Key = "budget"
	got, err := s.ShouldRateLimit(context.Background(), unknown)
	if err != nil || got.GetOverallCode() != rls.RateLimitResponse_OK {
		t.Fatalf("expected unknown budget to bypass enforcement, got %v, %v", got, err)
	}
	for _, invalid := range []string{
		strings.Replace(input, `"window"`, `"members":["app"],"window"`, 1),
		strings.Replace(input, "true", "false", 1),
	} {
		if _, err := loadConfig(strings.NewReader(invalid)); err == nil {
			t.Errorf("accepted mixed or empty explicit membership: %s", invalid)
		}
	}
}
