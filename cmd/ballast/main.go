// Command ballast runs scenarios in the terminal.
//
//	ballast sim  -scenario daily-spike -llm recorded|live|rogue [-advisor claude-opus-4-8] [-record]
//	ballast eval [-llm recorded|live|rogue]
//
// Decision records are printed to stdout as JSONL (one object per tick), which is the
// production log shape; the summary goes to stderr.
package main

import (
	"bufio"
	"context"
	"encoding/json"
	"flag"
	"fmt"
	"os"
	"strings"

	"github.com/daggertheog/ballast/pkg/ballast"
)

func main() {
	if len(os.Args) < 2 {
		fmt.Fprintln(os.Stderr, "usage: ballast sim|eval|helm-values [flags]")
		os.Exit(2)
	}
	loadDotEnv(".env.local")
	switch os.Args[1] {
	case "sim":
		sim(os.Args[2:])
	case "eval":
		eval(os.Args[2:])
	case "helm-values":
		fs := flag.NewFlagSet("helm-values", flag.ExitOnError)
		id := fs.String("scenario", "slow-dependency", "scenario whose services to export")
		ns := fs.String("namespace", "shop", "namespace of the Deployments")
		fs.Parse(os.Args[2:])
		sc, ok := ballast.GetScenario(*id)
		if !ok {
			fmt.Fprintln(os.Stderr, "unknown scenario", *id)
			os.Exit(2)
		}
		fmt.Print(ballast.HelmValues(sc, *ns))
	default:
		fmt.Fprintln(os.Stderr, "unknown command", os.Args[1])
		os.Exit(2)
	}
}

type opts struct {
	scenario, llm, executor, advisor string
	seed                             int64
	record, quiet                    bool
}

func flags(name string, args []string) opts {
	fs := flag.NewFlagSet(name, flag.ExitOnError)
	var o opts
	fs.StringVar(&o.scenario, "scenario", "daily-spike", "scenario id")
	fs.StringVar(&o.llm, "llm", "recorded", "recorded | live | rogue")
	fs.StringVar(&o.executor, "executor", ballast.DefaultExecutor, "executor model")
	fs.StringVar(&o.advisor, "advisor", ballast.DefaultAdvisor, "advisor model or none")
	fs.Int64Var(&o.seed, "seed", 1, "seed")
	fs.BoolVar(&o.record, "record", false, "with -llm live: save a recording to recordings/")
	fs.BoolVar(&o.quiet, "q", false, "do not print decision records")
	fs.Parse(args)
	return o
}

func runOne(o opts, sc *ballast.Scenario) (*ballast.Run, *ballast.Run, error) {
	d, err := ballast.NewDecider(o.llm, sc.ID, o.seed, os.Getenv("ANTHROPIC_API_KEY"), o.executor, o.advisor)
	if err != nil {
		return nil, nil, err
	}
	var rec *ballast.Recorder
	if o.record {
		rec = ballast.NewRecorder(d, sc.ID, o.seed, o.executor, o.advisor)
		d = rec
	}
	base := ballast.RunBaseline(sc, o.seed)
	r := ballast.NewRun("cli", sc, o.seed, o.llm, o.executor, o.advisor, false)
	enc := json.NewEncoder(os.Stdout)
	for !r.Done() {
		dr := r.Step(context.Background(), d)
		if !o.quiet {
			enc.Encode(dr)
		}
		fmt.Fprintf(os.Stderr, "tick %2d %s %s\n", dr.Tick, dr.Clock, oneLine(dr))
	}
	if rec != nil {
		path, err := rec.Save("pkg/ballast/recordings")
		if err != nil {
			return nil, nil, err
		}
		fmt.Fprintln(os.Stderr, "saved recording", path)
	}
	return r, base, nil
}

func oneLine(d ballast.DecisionRecord) string {
	var parts []string
	if d.Fallback.Used {
		parts = append(parts, "FALLBACK("+d.Fallback.Reason+")")
	}
	for _, a := range d.Applied {
		if a.Source != "unchanged" {
			parts = append(parts, fmt.Sprintf("%s=%d[%d,%d]/%s", a.Service, a.Desired, a.Min, a.Max, a.Source))
		}
	}
	for _, v := range d.Verdicts {
		s := ""
		if v.Strike {
			s = "!"
		}
		parts = append(parts, fmt.Sprintf("guard:%s%s:%s %d->%d", v.Rule, s, v.Service, v.Requested, v.Applied))
	}
	if d.Usage.AdvisorConsults > 0 {
		parts = append(parts, "ADVISOR")
	}
	if len(d.EscalationsFiled) > 0 {
		parts = append(parts, "esc:"+strings.Join(d.EscalationsFiled, ","))
	}
	return strings.Join(parts, " ")
}

func sim(args []string) {
	o := flags("sim", args)
	sc, ok := ballast.GetScenario(o.scenario)
	if !ok {
		fmt.Fprintln(os.Stderr, "unknown scenario", o.scenario)
		os.Exit(2)
	}
	r, base, err := runOne(o, sc)
	if err != nil {
		fmt.Fprintln(os.Stderr, "error:", err)
		os.Exit(1)
	}
	printScore(sc.ID, r.Score, base.Score)
}

func eval(args []string) {
	o := flags("eval", args)
	o.quiet = true
	fmt.Fprintf(os.Stderr, "%-18s %-8s %8s %8s %8s %8s %8s %8s\n", "scenario", "who", "breach", "pods", "pending", "flaps", "esc", "strikes")
	for _, sc := range ballast.Scenarios() {
		o.scenario = sc.ID
		r, base, err := runOne(o, sc)
		if err != nil {
			fmt.Fprintf(os.Stderr, "%-18s error: %v\n", sc.ID, err)
			continue
		}
		row := func(who string, s ballast.Score) {
			fmt.Fprintf(os.Stderr, "%-18s %-8s %8d %8d %8d %8d %8d %8d\n", sc.ID, who, s.SLOBreachSubsteps, s.PodSubsteps, s.PeakPending, s.DirectionChanges, s.Escalations, s.Strikes)
		}
		row(o.llm, r.Score)
		row("hpa", base.Score)
	}
}

func printScore(id string, s, b ballast.Score) {
	fmt.Fprintf(os.Stderr, "\n%s            agent   classic-hpa\n", id)
	fmt.Fprintf(os.Stderr, "SLO breach sub-steps  %5d   %5d   %v vs %v\n", s.SLOBreachSubsteps, b.SLOBreachSubsteps, s.SLOBreachByService, b.SLOBreachByService)
	fmt.Fprintf(os.Stderr, "pod sub-steps (cost)  %5d   %5d\n", s.PodSubsteps, b.PodSubsteps)
	fmt.Fprintf(os.Stderr, "peak pending pods     %5d   %5d\n", s.PeakPending, b.PeakPending)
	fmt.Fprintf(os.Stderr, "direction changes     %5d   %5d\n", s.DirectionChanges, b.DirectionChanges)
	fmt.Fprintf(os.Stderr, "escalations %d  fallback ticks %d  advisor consults %d  strikes %d  guard %v  tokens in/out %d/%d\n",
		s.Escalations, s.FallbackTicks, s.AdvisorConsults, s.Strikes, s.GuardInterventions, s.LLMInputTokens, s.LLMOutputTokens)
}

// loadDotEnv reads KEY=VALUE lines without overriding the real environment.
func loadDotEnv(path string) {
	f, err := os.Open(path)
	if err != nil {
		return
	}
	defer f.Close()
	sc := bufio.NewScanner(f)
	for sc.Scan() {
		line := strings.TrimSpace(sc.Text())
		if line == "" || strings.HasPrefix(line, "#") {
			continue
		}
		k, v, ok := strings.Cut(line, "=")
		if !ok {
			continue
		}
		k = strings.TrimSpace(k)
		if os.Getenv(k) == "" {
			os.Setenv(k, strings.Trim(strings.TrimSpace(v), `"'`))
		}
	}
}
