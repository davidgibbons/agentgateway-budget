import json
import sys
import time
import urllib.error
import urllib.request


gateway_port, gateway_metrics_port, budget_metrics_port = map(int, sys.argv[1:])


def request(app, model, expected=200, stream=False, budget_limit=None):
    data = json.dumps({
        "model": model,
        "stream": stream,
        "messages": [{"role": "user", "content": "fixture"}],
    }).encode()
    headers = {"Authorization": f"Bearer fixture-{app}", "Content-Type": "application/json"}
    call = urllib.request.Request(f"http://127.0.0.1:{gateway_port}/v1/chat/completions", data, headers)
    try:
        response = urllib.request.urlopen(call, timeout=5)
    except urllib.error.HTTPError as error:
        response = error
    with response:
        raw_body = response.read()
        assert response.code == expected, (app, model, response.code, raw_body)
        if stream:
            assert b"data: [DONE]" in raw_body
        if budget_limit:
            assert response.headers["X-Budget-Limit"] == budget_limit, response.headers
            assert int(response.headers["Retry-After"]) > 0


def wait_for_metric(url, metric, expected, **labels):
    deadline = time.monotonic() + 10
    while time.monotonic() < deadline:
        with urllib.request.urlopen(url, timeout=3) as response:
            for line in response.read().decode().splitlines():
                if not line.startswith(metric + "{"):
                    continue
                names, value = line.rsplit(" ", 1)
                if all(f'{key}="{val}"' in names for key, val in labels.items()):
                    if abs(float(value) - expected) < 1e-9:
                        return
        time.sleep(0.1)
    raise AssertionError(f"{metric} {labels} did not reach {expected}")


def spend(budget, amount):
    wait_for_metric(f"http://127.0.0.1:{budget_metrics_port}/metrics", "agentgateway_budget_spend_usd", amount, budget=budget)


deadline = time.monotonic() + 10
while True:
    try:
        request("app-new", "exempt")
        break
    except AssertionError:
        if time.monotonic() >= deadline:
            raise
        time.sleep(0.2)

request("app-a", "priced")
spend("app-a", 0.01)
seconds_in_minute = time.time() % 60
if seconds_in_minute > 55:
    time.sleep(61 - seconds_in_minute)
request("app-a", "unpriced")
request("app-new", "priced", expected=429, budget_limit="soft")
spend("app-a", 0.01)
request("app-b", "priced")
request("app-b", "priced", stream=True)
spend("app-b", 0.02)
request("app-b", "priced", expected=429, budget_limit="hard")
request("app-b", "exempt")
request("app-c", "priced")
wait_for_metric(
    f"http://127.0.0.1:{gateway_metrics_port}/metrics", "agentgateway_gen_ai_client_cost_usd_total", 0.02,
    app="app-b", gen_ai_response_model="priced",
)
print("Verified USD settlement, soft and hard limits, exemptions, and gateway telemetry.")
