package agent

import (
	"regexp"
	"slices"
	"strings"
	"testing"

	agentv1 "yce/api/agent/v1"
	"yce/pkg/shared/metriccontract"
	"yce/pkg/shared/observability"
)

// TestRenderedScrapeConfigProducesDeclaredFamilies closes the loop between the
// Server's query catalogue and the scrape configuration the Agent really
// renders. The catalogue declares a job per metric family; this test renders
// the production configuration and checks the family is actually kept by that
// job. A family renamed on one side otherwise only shows up as an empty chart
// in a healthy Cluster.
//
// The kubelet jobs are allow lists, so they can be checked exactly. The
// exporters are scraped whole: their check is that the job exists and, for
// kube-state-metrics, that the container-state filter still admits every
// reason the Server selects.
func TestRenderedScrapeConfigProducesDeclaredFamilies(t *testing.T) {
	t.Parallel()

	contract, err := metriccontract.Load()
	if err != nil {
		t.Fatal(err)
	}
	request := &agentv1.MetricsCollectorRequest{
		ScrapeInterval:     "30s",
		KubeletMetricsPort: 10250,
		KubeStateMetrics:   &agentv1.MetricsCollectorComponent{},
		NodeExporter:       &agentv1.MetricsCollectorComponent{},
	}
	config := renderCollectorScrapeConfig(
		"yce-system",
		request,
		true,
		collectorTLSMaterial{ExportersEnabled: true},
		true,
	)
	jobs := scrapeJobBlocks(config)

	for family, declared := range contract.Families {
		if len(declared.Jobs) == 0 {
			t.Errorf("family %q declares no scrape job", family)
			continue
		}
		for _, job := range declared.Jobs {
			if job == metriccontract.SelfJob {
				if !strings.HasPrefix(family, "scrape_") && family != "up" {
					t.Errorf("family %q claims vmagent's self metrics", family)
				}
				continue
			}
			block, present := jobs[job]
			if !present {
				t.Errorf("family %q names job %q, which the rendered configuration does not contain",
					family, job)
				continue
			}
			if keep := jobKeepRegex(block); keep != "" {
				matched, err := regexp.MatchString("^(?:"+keep+")$", family)
				if err != nil {
					t.Fatalf("job %s keep regexp: %v", job, err)
				}
				if !matched {
					t.Errorf("family %q is declared under job %q, whose allow list drops it",
						family, job)
				}
			}
			if job == "kube-state-metrics" {
				if !strings.HasPrefix(family, "kube_") {
					t.Errorf("family %q is not a kube-state-metrics family", family)
				}
				if slices.Contains(observability.ContainerStateFamilies, family) &&
					!strings.Contains(block, family) {
					t.Errorf("family %q is filtered by a rule that no longer names it", family)
				}
			}
		}
	}

	// Every reason the Server selects must survive the kube-state filter.
	filter := jobs["kube-state-metrics"]
	for _, reason := range append(
		append([]string{}, observability.ContainerWaitingReasons...),
		observability.ContainerTerminatedReasons...,
	) {
		if !strings.Contains(filter, reason) {
			t.Errorf("the kube-state scrape filter drops selected reason %q", reason)
		}
	}
}

func scrapeJobBlocks(config string) map[string]string {
	jobs := map[string]string{}
	parts := strings.Split(config, "\n  - job_name: ")
	for _, part := range parts[1:] {
		name, body, found := strings.Cut(part, "\n")
		if !found {
			continue
		}
		jobs[strings.TrimSpace(name)] = body
	}
	return jobs
}

var keepRegexPattern = regexp.MustCompile(
	`(?m)^\s+- source_labels: \[__name__\]\n\s+regex: ([^\n]+)\n\s+action: keep$`,
)

func jobKeepRegex(block string) string {
	match := keepRegexPattern.FindStringSubmatch(block)
	if len(match) != 2 {
		return ""
	}
	return match[1]
}
