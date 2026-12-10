// Package k8s runs the Ballast controller against a real Kubernetes cluster.
package k8s

import (
	"fmt"
	"os"
	"strings"

	"sigs.k8s.io/yaml"

	"github.com/daggertheog/ballast/pkg/ballast"
)

// Config is the human-owned configuration, mounted from a ConfigMap the
// controller's RBAC cannot write.
type Config struct {
	IntervalSeconds int    `json:"interval_seconds"`
	ExecutorModel   string `json:"executor_model"`
	AdvisorModel    string `json:"advisor_model"`
	StateConfigMap  string `json:"state_config_map"`
	// AcknowledgedEscalations: escalation ids the on-call has acknowledged (co-sign).
	AcknowledgedEscalations []string   `json:"acknowledged_escalations"`
	Prometheus              Prometheus `json:"prometheus"`
	Services                []Service  `json:"services"`
}

// Prometheus is optional. Queries are templates: {{namespace}} and {{deployment}}
// are substituted per service. Without it, request rate, latency, errors and history
// are unavailable and SLO rules are skipped.
type Prometheus struct {
	URL     string `json:"url"`
	RPS     string `json:"rps"`
	P95Ms   string `json:"p95_ms"`
	ErrRate string `json:"error_rate"`
}

// Service is one watched Deployment.
type Service struct {
	Name       string         `json:"name"`
	Namespace  string         `json:"namespace"`
	Deployment string         `json:"deployment"`
	Policy     ballast.Policy `json:"policy"`
	Profile    string         `json:"profile"`
}

// LoadConfig reads and validates the config file.
func LoadConfig(path string) (*Config, error) {
	b, err := os.ReadFile(path)
	if err != nil {
		return nil, err
	}
	var c Config
	if err := yaml.UnmarshalStrict(b, &c); err != nil {
		return nil, fmt.Errorf("config %s: %w", path, err)
	}
	if c.IntervalSeconds <= 0 {
		c.IntervalSeconds = 60
	}
	if c.ExecutorModel == "" {
		c.ExecutorModel = ballast.DefaultExecutor
	}
	if c.AdvisorModel == "" {
		c.AdvisorModel = ballast.DefaultAdvisor
	}
	if c.StateConfigMap == "" {
		c.StateConfigMap = "ballast-state"
	}
	seen := map[string]bool{}
	for i := range c.Services {
		s := &c.Services[i]
		if s.Name == "" || s.Namespace == "" || s.Deployment == "" {
			return nil, fmt.Errorf("service %d: name, namespace and deployment are required", i)
		}
		if seen[s.Name] {
			return nil, fmt.Errorf("duplicate service name %q", s.Name)
		}
		seen[s.Name] = true
		p := &s.Policy
		p.Service = s.Name
		if p.Profile == "" {
			p.Profile = s.Profile
		}
		if p.Tier == "" {
			p.Tier = ballast.TierStandard
		}
		if p.Mode == "" {
			p.Mode = ballast.ModeShadow // trust is granted explicitly
		}
		def := func(v *float64, d float64) {
			if *v == 0 {
				*v = d
			}
		}
		def(&p.TargetUtilization, 0.6)
		def(&p.FloorTargetUtil, 0.9)
		def(&p.MaxScaleDownFraction, 0.3)
		def(&p.SLOLatencyMs, 500)
		def(&p.SLOErrorRate, 0.02)
		if p.HoldBudgetTicks == 0 {
			p.HoldBudgetTicks = 3
		}
		if p.HardFloor < 1 || p.HardCeiling < p.HardFloor {
			return nil, fmt.Errorf("service %s: need 1 <= hard_floor <= hard_ceiling", s.Name)
		}
		switch p.Mode {
		case ballast.ModeOff, ballast.ModeShadow, ballast.ModeGuardedAuto:
		default:
			return nil, fmt.Errorf("service %s: mode must be off, shadow or guarded-auto", s.Name)
		}
		switch p.Tier {
		case ballast.TierCritical, ballast.TierStandard, ballast.TierSheddable:
		default:
			return nil, fmt.Errorf("service %s: tier must be critical, standard or sheddable", s.Name)
		}
	}
	return &c, nil
}

func (p Prometheus) render(q string, s Service) string {
	return strings.NewReplacer("{{namespace}}", s.Namespace, "{{deployment}}", s.Deployment).Replace(q)
}
