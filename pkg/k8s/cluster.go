package k8s

import (
	"bufio"
	"context"
	"encoding/json"
	"fmt"
	"math"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"sync"
	"time"

	autoscalingv2 "k8s.io/api/autoscaling/v2"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/client-go/kubernetes"
	metricsclient "k8s.io/metrics/pkg/client/clientset/versioned"

	"github.com/daggertheog/ballast/pkg/ballast"
)

const managedBy = "ballast"

// Cluster implements ballast.Cluster against the Kubernetes API.
type Cluster struct {
	cfg     *Config
	kube    kubernetes.Interface
	metrics metricsclient.Interface
	http    *http.Client

	mu       sync.Mutex
	lastUtil map[string]float64
	hourly   map[string]map[string]float64 // svc -> "d/h" -> rps
	hourlyAt time.Time
}

func NewCluster(cfg *Config, kube kubernetes.Interface, metrics metricsclient.Interface) *Cluster {
	return &Cluster{cfg: cfg, kube: kube, metrics: metrics, http: &http.Client{Timeout: 10 * time.Second},
		lastUtil: map[string]float64{}, hourly: map[string]map[string]float64{}}
}

// SetConfig swaps in a reloaded config.
func (c *Cluster) SetConfig(cfg *Config) { c.mu.Lock(); c.cfg = cfg; c.mu.Unlock() }

func (c *Cluster) svc(name string) (Service, bool) {
	for _, s := range c.cfg.Services {
		if s.Name == name {
			return s, true
		}
	}
	return Service{}, false
}

func ctx() (context.Context, context.CancelFunc) {
	return context.WithTimeout(context.Background(), 20*time.Second)
}

func hpaName(s Service) string { return "ballast-" + s.Deployment }

func (c *Cluster) Policies() []ballast.Policy {
	var out []ballast.Policy
	for _, s := range c.cfg.Services {
		out = append(out, s.Policy)
	}
	return out
}

func (c *Cluster) TotalTicks() int         { return 0 }
func (c *Cluster) LLMDown(int) bool        { return false }
func (c *Cluster) Injections(int) []string { return nil }

func (c *Cluster) Acknowledged(e ballast.Escalation, _ int) bool {
	for _, id := range c.cfg.AcknowledgedEscalations {
		if id == e.ID {
			return true
		}
	}
	return false
}

// Observe reads Deployments, their HPAs, pods, pod metrics, nodes and (optionally)
// Prometheus.
func (c *Cluster) Observe() ballast.Observation {
	o := ballast.Observation{Clock: time.Now().UTC().Format("15:04:05")}
	cx, cancel := ctx()
	defer cancel()
	for _, s := range c.cfg.Services {
		so := ballast.ServiceObs{Service: s.Name, Min: s.Policy.HardFloor, Max: s.Policy.HardCeiling}
		d, err := c.kube.AppsV1().Deployments(s.Namespace).Get(cx, s.Deployment, metav1.GetOptions{})
		if err != nil {
			o.Services = append(o.Services, so)
			continue
		}
		if d.Spec.Replicas != nil {
			so.Desired = int(*d.Spec.Replicas)
		}
		so.Ready = int(d.Status.ReadyReplicas)
		if h, err := c.kube.AutoscalingV2().HorizontalPodAutoscalers(s.Namespace).Get(cx, hpaName(s), metav1.GetOptions{}); err == nil {
			if h.Spec.MinReplicas != nil {
				so.Min = int(*h.Spec.MinReplicas)
			}
			so.Max = int(h.Spec.MaxReplicas)
		}
		sel := metav1.FormatLabelSelector(d.Spec.Selector)
		pods, err := c.kube.CoreV1().Pods(s.Namespace).List(cx, metav1.ListOptions{LabelSelector: sel})
		reqMilli := map[string]int64{}
		if err == nil {
			for _, p := range pods.Items {
				if p.DeletionTimestamp != nil {
					continue
				}
				switch {
				case p.Status.Phase == corev1.PodPending && !scheduled(p):
					so.Pending++
				case !podReady(p):
					so.Starting++
				}
				var r int64
				for _, ct := range p.Spec.Containers {
					r += ct.Resources.Requests.Cpu().MilliValue()
				}
				reqMilli[p.Name] = r
			}
		}
		if pm, err := c.metrics.MetricsV1beta1().PodMetricses(s.Namespace).List(cx, metav1.ListOptions{LabelSelector: sel}); err == nil {
			var used, req int64
			for _, m := range pm.Items {
				r, ok := reqMilli[m.Name]
				if !ok || r == 0 {
					continue
				}
				for _, ct := range m.Containers {
					used += ct.Usage.Cpu().MilliValue()
				}
				req += r
			}
			if req > 0 {
				so.Utilization = round3(float64(used) / float64(req))
			}
		}
		c.mu.Lock()
		so.PeakUtilization = math.Max(so.Utilization, c.lastUtil[s.Name])
		c.lastUtil[s.Name] = so.Utilization
		c.mu.Unlock()
		so.TrafficUnknown = c.cfg.Prometheus.URL == ""
		if !so.TrafficUnknown {
			so.RPS = math.Round(c.promScalar(c.cfg.Prometheus.RPS, s))
			so.P95Ms = math.Round(c.promScalar(c.cfg.Prometheus.P95Ms, s))
			so.ErrorRate = round3(c.promScalar(c.cfg.Prometheus.ErrRate, s))
			so.SLOBreach = (so.P95Ms > 0 && so.P95Ms > s.Policy.SLOLatencyMs) || so.ErrorRate > s.Policy.SLOErrorRate
		}
		o.Services = append(o.Services, so)
	}
	o.Cluster = c.capacity(cx)
	return o
}

func scheduled(p corev1.Pod) bool {
	for _, cd := range p.Status.Conditions {
		if cd.Type == corev1.PodScheduled && cd.Status == corev1.ConditionTrue {
			return true
		}
	}
	return false
}

func podReady(p corev1.Pod) bool {
	for _, cd := range p.Status.Conditions {
		if cd.Type == corev1.PodReady && cd.Status == corev1.ConditionTrue {
			return true
		}
	}
	return false
}

func (c *Cluster) capacity(cx context.Context) ballast.ClusterObs {
	var out ballast.ClusterObs
	nodes, err := c.kube.CoreV1().Nodes().List(cx, metav1.ListOptions{})
	if err == nil {
		for _, n := range nodes.Items {
			if n.Spec.Unschedulable {
				continue
			}
			out.AllocatableCPU += float64(n.Status.Allocatable.Cpu().MilliValue()) / 1000
		}
	}
	// Cluster-wide pod read is opt-in (it exposes every pod spec in the cluster).
	// Without it, count the watched namespaces and say so.
	var items []corev1.Pod
	opts := metav1.ListOptions{FieldSelector: "status.phase!=Succeeded,status.phase!=Failed"}
	if pods, err := c.kube.CoreV1().Pods("").List(cx, opts); err == nil {
		items = pods.Items
	} else {
		seen := map[string]bool{}
		var nss []string
		for _, s := range c.cfg.Services {
			if !seen[s.Namespace] {
				seen[s.Namespace] = true
				nss = append(nss, s.Namespace)
				if pods, err := c.kube.CoreV1().Pods(s.Namespace).List(cx, opts); err == nil {
					items = append(items, pods.Items...)
				}
			}
		}
		out.Scope = "pods in watched namespaces (" + strings.Join(nss, ", ") + ")"
	}
	{
		for _, p := range items {
			if p.Status.Phase == corev1.PodPending && !scheduled(p) {
				out.PendingPods++
				continue
			}
			for _, ct := range p.Spec.Containers {
				out.RequestedCPU += float64(ct.Resources.Requests.Cpu().MilliValue()) / 1000
			}
		}
	}
	out.AllocatableCPU, out.RequestedCPU = round3(out.AllocatableCPU), round3(out.RequestedCPU)
	out.FreeCPU = round3(out.AllocatableCPU - out.RequestedCPU)
	return out
}

// SetScaling writes the band to the service's HPA (the fast loop) and desired to the
// Deployment's scale subresource.
func (c *Cluster) SetScaling(name string, desired, min, max int) error {
	s, ok := c.svc(name)
	if !ok {
		return fmt.Errorf("unknown service %q", name)
	}
	cx, cancel := ctx()
	defer cancel()
	if err := c.ensureHPA(cx, s, min, max); err != nil {
		return fmt.Errorf("hpa: %w", err)
	}
	sc, err := c.kube.AppsV1().Deployments(s.Namespace).GetScale(cx, s.Deployment, metav1.GetOptions{})
	if err != nil {
		return fmt.Errorf("get scale: %w", err)
	}
	if int(sc.Spec.Replicas) != desired {
		sc.Spec.Replicas = int32(desired)
		if _, err := c.kube.AppsV1().Deployments(s.Namespace).UpdateScale(cx, s.Deployment, sc, metav1.UpdateOptions{}); err != nil {
			return fmt.Errorf("update scale: %w", err)
		}
	}
	return nil
}

func (c *Cluster) ensureHPA(cx context.Context, s Service, min, max int) error {
	target := int32(math.Round(s.Policy.TargetUtilization * 100))
	mn := int32(min)
	interval := int32(c.cfg.IntervalSeconds)
	window := interval
	want := autoscalingv2.HorizontalPodAutoscalerSpec{
		ScaleTargetRef: autoscalingv2.CrossVersionObjectReference{APIVersion: "apps/v1", Kind: "Deployment", Name: s.Deployment},
		MinReplicas:    &mn,
		MaxReplicas:    int32(max),
		Metrics: []autoscalingv2.MetricSpec{{Type: autoscalingv2.ResourceMetricSourceType, Resource: &autoscalingv2.ResourceMetricSource{
			Name: corev1.ResourceCPU, Target: autoscalingv2.MetricTarget{Type: autoscalingv2.UtilizationMetricType, AverageUtilization: &target}}}},
		// Ballast's tick is the slow, stabilising loop. The default 5-minute scale-down
		// window would replay stale high recommendations and undo Ballast's desired, so
		// the window is one tick and the step mirrors the guard's scale-down limit.
		Behavior: &autoscalingv2.HorizontalPodAutoscalerBehavior{ScaleDown: &autoscalingv2.HPAScalingRules{
			StabilizationWindowSeconds: &window,
			Policies: []autoscalingv2.HPAScalingPolicy{{Type: autoscalingv2.PercentScalingPolicy,
				Value: int32(math.Max(1, math.Round(s.Policy.MaxScaleDownFraction*100))), PeriodSeconds: interval}},
		}},
	}
	api := c.kube.AutoscalingV2().HorizontalPodAutoscalers(s.Namespace)
	h, err := api.Get(cx, hpaName(s), metav1.GetOptions{})
	if apierrors.IsNotFound(err) {
		_, err = api.Create(cx, &autoscalingv2.HorizontalPodAutoscaler{
			ObjectMeta: metav1.ObjectMeta{Name: hpaName(s), Namespace: s.Namespace,
				Labels:      map[string]string{"app.kubernetes.io/managed-by": managedBy},
				Annotations: map[string]string{"ballast.dev/service": s.Name, "ballast.dev/note": "min/max are written by Ballast each tick; edit the Ballast config instead"}},
			Spec: want}, metav1.CreateOptions{})
		return err
	}
	if err != nil {
		return err
	}
	if h.Labels["app.kubernetes.io/managed-by"] != managedBy {
		return fmt.Errorf("HPA %s/%s exists and is not managed by ballast; refusing to modify it", s.Namespace, h.Name)
	}
	h.Spec = want
	_, err = api.Update(cx, h, metav1.UpdateOptions{})
	return err
}

// Logs tails recent logs from up to three pods of the service.
func (c *Cluster) Logs(name string, ticks int, filter string) []string {
	s, ok := c.svc(name)
	if !ok {
		return nil
	}
	cx, cancel := ctx()
	defer cancel()
	d, err := c.kube.AppsV1().Deployments(s.Namespace).Get(cx, s.Deployment, metav1.GetOptions{})
	if err != nil {
		return []string{"(could not read deployment: " + err.Error() + ")"}
	}
	pods, err := c.kube.CoreV1().Pods(s.Namespace).List(cx, metav1.ListOptions{LabelSelector: metav1.FormatLabelSelector(d.Spec.Selector)})
	if err != nil {
		return []string{"(could not list pods: " + err.Error() + ")"}
	}
	since := int64(ticks * c.cfg.IntervalSeconds)
	tail := int64(20)
	var out []string
	n := 0
	for _, p := range pods.Items {
		if p.Status.Phase != corev1.PodRunning || n >= 3 {
			continue
		}
		n++
		rc, err := c.kube.CoreV1().Pods(s.Namespace).GetLogs(p.Name, &corev1.PodLogOptions{SinceSeconds: &since, TailLines: &tail}).Stream(cx)
		if err != nil {
			continue
		}
		sc := bufio.NewScanner(rc)
		for sc.Scan() {
			l := sc.Text()
			if len(l) > 400 {
				l = l[:400]
			}
			if filter == "" || strings.Contains(strings.ToLower(l), strings.ToLower(filter)) {
				out = append(out, p.Name+" "+l)
			}
		}
		rc.Close()
	}
	return out
}

// MetricHistory returns hourly peak request rate from Prometheus, if configured.
func (c *Cluster) MetricHistory(name string, days int) map[string]any {
	s, ok := c.svc(name)
	if !ok || c.cfg.Prometheus.URL == "" || c.cfg.Prometheus.RPS == "" {
		return map[string]any{"service": name, "note": "no history source configured (set prometheus.url and prometheus.rps)"}
	}
	if days <= 0 || days > 7 {
		days = 7
	}
	q := fmt.Sprintf("max_over_time((%s)[1h:1m])", c.cfg.Prometheus.render(c.cfg.Prometheus.RPS, s))
	end := time.Now().UTC().Truncate(time.Hour)
	pts := c.promRange(q, end.Add(-time.Duration(days)*24*time.Hour), end, time.Hour)
	hours := map[string]float64{}
	for t, v := range pts {
		hours[t.Format("2006-01-02 15:00")] = math.Round(v)
	}
	return map[string]any{"service": name, "metric": "rps", "hourly_peak": hours}
}

// HourlyRPS answers from a cache refreshed every 30 minutes.
func (c *Cluster) HourlyRPS(name string, daysAgo, hour int) (float64, bool) {
	s, ok := c.svc(name)
	if !ok || c.cfg.Prometheus.URL == "" || c.cfg.Prometheus.RPS == "" {
		return 0, false
	}
	c.mu.Lock()
	stale := time.Since(c.hourlyAt) > 30*time.Minute
	c.mu.Unlock()
	if stale {
		fresh := map[string]map[string]float64{}
		for _, sv := range c.cfg.Services {
			q := fmt.Sprintf("max_over_time((%s)[1h:1m])", c.cfg.Prometheus.render(c.cfg.Prometheus.RPS, sv))
			end := time.Now().UTC().Truncate(time.Hour)
			m := map[string]float64{}
			for t, v := range c.promRange(q, end.Add(-8*24*time.Hour), end, time.Hour) {
				d := int(end.Sub(t).Hours()) / 24
				m[fmt.Sprintf("%d/%d", d+1, t.Hour())] = v
			}
			fresh[sv.Name] = m
		}
		c.mu.Lock()
		c.hourly, c.hourlyAt = fresh, time.Now()
		c.mu.Unlock()
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	v, ok := c.hourly[s.Name][fmt.Sprintf("%d/%d", daysAgo, hour)]
	return v, ok
}

type promResp struct {
	Status string `json:"status"`
	Data   struct {
		Result []struct {
			Value  []any   `json:"value"`
			Values [][]any `json:"values"`
		} `json:"result"`
	} `json:"data"`
}

func (c *Cluster) promGet(path string, v url.Values) (*promResp, error) {
	resp, err := c.http.Get(strings.TrimRight(c.cfg.Prometheus.URL, "/") + path + "?" + v.Encode())
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	var r promResp
	if err := json.NewDecoder(resp.Body).Decode(&r); err != nil {
		return nil, err
	}
	return &r, nil
}

func (c *Cluster) promScalar(q string, s Service) float64 {
	if q == "" {
		return 0
	}
	r, err := c.promGet("/api/v1/query", url.Values{"query": {c.cfg.Prometheus.render(q, s)}})
	if err != nil || len(r.Data.Result) == 0 || len(r.Data.Result[0].Value) < 2 {
		return 0
	}
	f, _ := strconv.ParseFloat(fmt.Sprint(r.Data.Result[0].Value[1]), 64)
	if math.IsNaN(f) || math.IsInf(f, 0) {
		return 0
	}
	return f
}

func (c *Cluster) promRange(q string, start, end time.Time, step time.Duration) map[time.Time]float64 {
	out := map[time.Time]float64{}
	r, err := c.promGet("/api/v1/query_range", url.Values{"query": {q}, "start": {strconv.FormatInt(start.Unix(), 10)},
		"end": {strconv.FormatInt(end.Unix(), 10)}, "step": {strconv.Itoa(int(step.Seconds()))}})
	if err != nil || len(r.Data.Result) == 0 {
		return out
	}
	for _, p := range r.Data.Result[0].Values {
		if len(p) < 2 {
			continue
		}
		ts, _ := strconv.ParseFloat(fmt.Sprint(p[0]), 64)
		f, _ := strconv.ParseFloat(fmt.Sprint(p[1]), 64)
		out[time.Unix(int64(ts), 0).UTC()] = f
	}
	return out
}

func round3(v float64) float64 { return math.Round(v*1000) / 1000 }
