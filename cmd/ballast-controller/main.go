// Command ballast-controller runs Ballast inside a Kubernetes cluster.
//
// Every interval it observes the configured Deployments, lets the model decide
// through the guard, writes each service's HPA band and replica count, and prints
// one JSON decision record per tick to stdout for the cluster's log agent.
// Controller state (notes, strikes, escalations, modes) survives restarts in a
// ConfigMap. The human-owned config is a mounted file re-read every tick.
package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"log"
	"net/http"
	"os"
	"os/signal"
	"syscall"
	"time"

	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/client-go/kubernetes"
	"k8s.io/client-go/rest"
	"k8s.io/client-go/tools/clientcmd"
	metricsclient "k8s.io/metrics/pkg/client/clientset/versioned"

	"github.com/daggertheog/ballast/pkg/ballast"
	"github.com/daggertheog/ballast/pkg/k8s"
)

func main() {
	cfgPath := flag.String("config", "/etc/ballast/config.yaml", "config file")
	kubeconfig := flag.String("kubeconfig", "", "kubeconfig (out-of-cluster only)")
	once := flag.Bool("once", false, "run a single tick and exit")
	flag.Parse()
	log.SetOutput(os.Stderr) // stdout is reserved for JSONL records

	restCfg, err := rest.InClusterConfig()
	if err != nil {
		restCfg, err = clientcmd.BuildConfigFromFlags("", *kubeconfig)
		if err != nil {
			log.Fatalf("kube config: %v", err)
		}
	}
	kube := kubernetes.NewForConfigOrDie(restCfg)
	metrics := metricsclient.NewForConfigOrDie(restCfg)
	ns := os.Getenv("POD_NAMESPACE")
	if ns == "" {
		ns = "ballast-system"
	}

	cfg, err := k8s.LoadConfig(*cfgPath)
	if err != nil {
		log.Fatalf("config: %v", err)
	}
	cluster := k8s.NewCluster(cfg, kube, metrics)

	var decider ballast.Decider
	if key := os.Getenv("ANTHROPIC_API_KEY"); key != "" {
		decider = ballast.NewAnthropicDecider(key, cfg.ExecutorModel, cfg.AdvisorModel)
	} else {
		log.Printf("ANTHROPIC_API_KEY not set: every tick will use the classic fallback")
		decider = ballast.FailingDecider{Err: errors.New("no ANTHROPIC_API_KEY configured")}
	}

	store := stateStore{kube: kube, ns: ns, name: cfg.StateConfigMap}
	run := store.load()
	if run == nil {
		run = ballast.NewClusterRun("k8s", cluster, cfg.ExecutorModel, cfg.AdvisorModel)
	} else {
		run.SetCluster(cluster)
	}

	ctx, stop := signal.NotifyContext(context.Background(), syscall.SIGTERM, syscall.SIGINT)
	defer stop()
	webhook := os.Getenv("BALLAST_ESCALATION_WEBHOOK")
	out := json.NewEncoder(os.Stdout)
	log.Printf("ballast controller: %d services, interval %ds, executor %s, advisor %s", len(cfg.Services), cfg.IntervalSeconds, cfg.ExecutorModel, cfg.AdvisorModel)

	for {
		start := time.Now()
		if c, err := k8s.LoadConfig(*cfgPath); err == nil {
			cfg = c
			cluster.SetConfig(c)
			run.SetCluster(cluster)
		} else {
			log.Printf("config reload failed, keeping previous config: %v", err)
		}
		rec := run.Step(ctx, decider)
		out.Encode(map[string]any{"type": "decision", "record": rec})
		for _, id := range rec.EscalationsFiled {
			for _, e := range run.Escalations {
				if e.ID == id {
					out.Encode(map[string]any{"type": "escalation", "escalation": e})
					notify(webhook, e)
				}
			}
		}
		pruneEscalations(run)
		if err := store.save(run); err != nil {
			log.Printf("state save failed: %v", err)
		}
		if *once {
			return
		}
		wait := time.Duration(cfg.IntervalSeconds)*time.Second - time.Since(start)
		select {
		case <-ctx.Done():
			return
		case <-time.After(wait):
		}
	}
}

func notify(url string, e ballast.Escalation) {
	if url == "" {
		return
	}
	b, _ := json.Marshal(e)
	resp, err := (&http.Client{Timeout: 5 * time.Second}).Post(url, "application/json", bytes.NewReader(b))
	if err != nil {
		log.Printf("escalation webhook: %v", err)
		return
	}
	resp.Body.Close()
}

// pruneEscalations keeps resolved escalations for a while, then drops them.
func pruneEscalations(r *ballast.Run) {
	keep := r.Escalations[:0]
	for _, e := range r.Escalations {
		if !e.Resolved || r.TickN-e.ResolvedTick < 120 {
			keep = append(keep, e)
		}
	}
	r.Escalations = keep
}

// stateStore persists controller memory in a ConfigMap the controller owns.
type stateStore struct {
	kube kubernetes.Interface
	ns   string
	name string
}

func (s stateStore) load() *ballast.Run {
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	cm, err := s.kube.CoreV1().ConfigMaps(s.ns).Get(ctx, s.name, metav1.GetOptions{})
	if err != nil {
		return nil
	}
	var r ballast.Run
	if err := json.Unmarshal([]byte(cm.Data["state.json"]), &r); err != nil {
		log.Printf("ignoring unreadable state: %v", err)
		return nil
	}
	return &r
}

func (s stateStore) save(r *ballast.Run) error {
	b, err := json.Marshal(r)
	if err != nil {
		return err
	}
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	api := s.kube.CoreV1().ConfigMaps(s.ns)
	cm, err := api.Get(ctx, s.name, metav1.GetOptions{})
	if apierrors.IsNotFound(err) {
		_, err = api.Create(ctx, &corev1.ConfigMap{ObjectMeta: metav1.ObjectMeta{Name: s.name, Namespace: s.ns,
			Labels: map[string]string{"app.kubernetes.io/managed-by": "ballast"}}, Data: map[string]string{"state.json": string(b)}}, metav1.CreateOptions{})
		return err
	}
	if err != nil {
		return err
	}
	if cm.Data == nil {
		cm.Data = map[string]string{}
	}
	cm.Data["state.json"] = string(b)
	_, err = api.Update(ctx, cm, metav1.UpdateOptions{})
	if err != nil {
		return fmt.Errorf("update %s/%s: %w", s.ns, s.name, err)
	}
	return nil
}
