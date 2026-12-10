package k8s

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"sigs.k8s.io/yaml"

	"github.com/daggertheog/ballast/pkg/ballast"
)

// The example spec shown on the website must be a config the controller accepts.
func TestScenarioHelmValuesAreValidConfig(t *testing.T) {
	for _, sc := range ballast.Scenarios() {
		var v struct {
			Services []Service `json:"services"`
		}
		if err := yaml.Unmarshal([]byte(ballast.HelmValues(sc, "shop")), &v); err != nil {
			t.Fatalf("%s: %v", sc.ID, err)
		}
		b, _ := yaml.Marshal(map[string]any{"services": v.Services})
		p := filepath.Join(t.TempDir(), "c.yaml")
		os.WriteFile(p, b, 0o600)
		c, err := LoadConfig(p)
		if err != nil {
			t.Fatalf("%s: %v", sc.ID, err)
		}
		if len(c.Services) != len(sc.Policies) || !strings.Contains(c.Services[0].Policy.Profile, " ") {
			t.Fatalf("%s: services lost in round trip", sc.ID)
		}
	}
}
