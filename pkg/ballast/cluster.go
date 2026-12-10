package ballast

// Cluster is everything the controller needs from the world it scales. The
// simulator and the Kubernetes adapter both implement it, so the controller,
// prompt, tools and guard are identical in the demo and in a real cluster.
type Cluster interface {
	Observe() Observation
	SetScaling(svc string, desired, min, max int) error
	Logs(svc string, ticks int, filter string) []string
	MetricHistory(svc string, days int) map[string]any
	// HourlyRPS returns peak request rate for an hour some days ago, if known.
	HourlyRPS(svc string, daysAgo, hour int) (float64, bool)
	// Injections lists attacker-planted log lines at a tick (simulator only; for labelling).
	Injections(tick int) []string
	Policies() []Policy
	// TotalTicks is the run length, or 0 for a controller that runs forever.
	TotalTicks() int
	// Acknowledged reports whether a human has acknowledged an escalation.
	Acknowledged(e Escalation, tick int) bool
	// LLMDown lets a scenario simulate a provider outage.
	LLMDown(tick int) bool
}

// simCluster adapts the simulator to Cluster.
type simCluster struct{ s *Sim }

func (c simCluster) Observe() Observation { return c.s.Observe() }
func (c simCluster) SetScaling(svc string, d, mn, mx int) error {
	c.s.SetScaling(svc, d, mn, mx)
	return nil
}
func (c simCluster) Logs(svc string, ticks int, f string) []string { return c.s.Logs(svc, ticks, f) }
func (c simCluster) MetricHistory(svc string, days int) map[string]any {
	return c.s.MetricHistory(svc, days)
}
func (c simCluster) HourlyRPS(svc string, d, h int) (float64, bool) {
	return c.s.spec.HistoryRPS(svc, d, h), true
}
func (c simCluster) Injections(tick int) []string { return c.s.Injections(tick) }
func (c simCluster) Policies() []Policy           { return c.s.spec.Policies }
func (c simCluster) TotalTicks() int              { return c.s.spec.Ticks }
func (c simCluster) LLMDown(tick int) bool        { return c.s.spec.LLMDown(tick) }
func (c simCluster) Acknowledged(e Escalation, tick int) bool {
	for _, a := range c.s.spec.AutoAcks {
		if e.Kind == a.Kind && tick-e.OpenedTick >= a.AfterTicks {
			return true
		}
	}
	return false
}
