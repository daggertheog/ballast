package ballast

import (
	"fmt"
	"strconv"
	"strings"
)

// HelmValues renders a scenario's services as values for charts/ballast, so the
// policies the demo runs with are exactly what you would install in a cluster.
func HelmValues(sc *Scenario, namespace string) string {
	var b strings.Builder
	fmt.Fprintf(&b, "# Ballast Helm values for the %q demo scenario.\n", sc.ID)
	b.WriteString("# helm install ballast ./charts/ballast -n ballast-system --create-namespace -f values.yaml\n")
	b.WriteString("# Everything under services[].policy is human-owned: the guard enforces it and the\n")
	b.WriteString("# controller's RBAC cannot edit it. The model may only move replicas inside it.\n\n")
	b.WriteString("anthropic:\n  existingSecret: ballast-anthropic   # kubectl -n ballast-system create secret generic ballast-anthropic --from-literal=ANTHROPIC_API_KEY=...\n\n")
	b.WriteString("intervalSeconds: 60                  # one LLM tick per minute; the HPA fast loop runs between ticks\n")
	fmt.Fprintf(&b, "executorModel: %s\nadvisorModel: %s\n\n", DefaultExecutor, DefaultAdvisor)
	b.WriteString("escalationWebhook: \"\"                # optional: POST each new escalation (PagerDuty/Slack relay)\n")
	b.WriteString("acknowledgedEscalations: []          # on-call co-signs, e.g. [esc-4]; an ack lifts that service's load floor\n\n")
	b.WriteString("prometheus:                          # optional; without it SLO rules and history are skipped\n")
	b.WriteString("  url: http://prometheus.monitoring:9090\n")
	b.WriteString("  rps: sum(rate(http_requests_total{namespace=\"{{namespace}}\",deployment=\"{{deployment}}\"}[1m]))\n")
	b.WriteString("  p95_ms: 1000 * histogram_quantile(0.95, sum by (le) (rate(http_request_duration_seconds_bucket{namespace=\"{{namespace}}\",deployment=\"{{deployment}}\"}[1m])))\n")
	b.WriteString("  error_rate: sum(rate(http_requests_total{namespace=\"{{namespace}}\",deployment=\"{{deployment}}\",code=~\"5..\"}[1m])) / sum(rate(http_requests_total{namespace=\"{{namespace}}\",deployment=\"{{deployment}}\"}[1m]))\n\n")
	b.WriteString("services:\n")
	f := func(v float64) string { return strconv.FormatFloat(v, 'f', -1, 64) }
	for _, p := range sc.Policies {
		fmt.Fprintf(&b, "  - name: %s\n    namespace: %s\n    deployment: %s\n", p.Service, namespace, p.Service)
		fmt.Fprintf(&b, "    profile: %s\n", strconv.Quote(p.Profile))
		b.WriteString("    policy:\n")
		fmt.Fprintf(&b, "      tier: %-20s # critical | standard | sheddable: order capacity is granted in\n", p.Tier)
		fmt.Fprintf(&b, "      mode: %-20s # off | shadow | guarded-auto (new services should start in shadow)\n", p.Mode)
		fmt.Fprintf(&b, "      hard_floor: %-14d # envelope: never fewer pods than this\n", p.HardFloor)
		fmt.Fprintf(&b, "      hard_ceiling: %-12d # envelope: never more pods than this (also the cost cap)\n", p.HardCeiling)
		fmt.Fprintf(&b, "      target_utilization: %-6s # HPA target for the fast loop\n", f(p.TargetUtilization))
		fmt.Fprintf(&b, "      floor_target_utilization: %s # load floor: scale-down may not push util above this\n", f(p.FloorTargetUtil))
		fmt.Fprintf(&b, "      max_scale_down_fraction: %-3s # at most this share of pods removed per tick\n", f(p.MaxScaleDownFraction))
		fmt.Fprintf(&b, "      hold_budget_ticks: %-7d # ticks the model may hold during an SLO breach without a human ack\n", p.HoldBudgetTicks)
		fmt.Fprintf(&b, "      slo_latency_ms: %-10s # p95\n", f(p.SLOLatencyMs))
		fmt.Fprintf(&b, "      slo_error_rate: %s\n", f(p.SLOErrorRate))
		fmt.Fprintf(&b, "      cpu_per_pod: %s\n", f(p.CPUPerPod))
	}
	return b.String()
}
