package metricsquery

import (
	"encoding/json"
	"fmt"
	"math"
	"os"
	"sort"
	"strings"
	"testing"

	"github.com/VictoriaMetrics/metricsql"
	"yce/pkg/shared/metriccontract"
)

// catalog_expectations.json is the declared coverage of the query catalogue.
// Every named query has an entry: the families its expression reads, the
// generated scrape jobs that produce them, the unit the Server answers in, and
// the series the shared fixture makes the query return.
//
// It is deliberately a file rather than a second copy of the catalogue. A query
// added without a line here, a family renamed in the generated scrape
// configuration, or a unit changed on one side only fails this contract before
// any chart is drawn. The values are part of the fixture's contract too: they
// are what the seeded samples mean, not what a query happened to answer.
type coverageFile struct {
	Version int                      `json:"version"`
	Queries map[string]coverageQuery `json:"queries"`
}

type coverageQuery struct {
	Families  []string         `json:"families"`
	Sources   []string         `json:"sources"`
	Unit      string           `json:"unit"`
	Tolerance float64          `json:"tolerance"`
	Series    []coverageSeries `json:"series"`
}

type coverageSeries struct {
	Labels map[string]string `json:"labels"`
	// Value is a pointer so a missing or null declaration is not decoded as a
	// legal zero expectation. Zero is a real expected answer for many queries,
	// but only when the fixture declares it explicitly.
	Value *float64 `json:"value"`
}

func parseCoverage(raw []byte) (coverageFile, error) {
	var coverage coverageFile
	if err := json.Unmarshal(raw, &coverage); err != nil {
		return coverageFile{}, err
	}
	return coverage, nil
}

func loadCoverage(t *testing.T) coverageFile {
	t.Helper()
	raw, err := os.ReadFile("testdata/catalog_expectations.json")
	if err != nil {
		t.Fatalf("read catalogue expectations: %v", err)
	}
	coverage, err := parseCoverage(raw)
	if err != nil {
		t.Fatalf("parse catalogue expectations: %v", err)
	}
	return coverage
}

func TestCatalogueCoverageContract(t *testing.T) {
	t.Parallel()

	contract, err := metriccontract.Load()
	if err != nil {
		t.Fatal(err)
	}
	coverage := loadCoverage(t)
	for _, problem := range validateCoverage(Catalog(), coverage, contract) {
		t.Error(problem)
	}
}

// validateCoverage is pure so the negative tests can prove each declaration is
// load-bearing rather than believing the happy path alone.
func validateCoverage(
	definitions []Definition,
	coverage coverageFile,
	contract metriccontract.Contract,
) []string {
	var problems []string
	if coverage.Version != 1 {
		problems = append(problems, fmt.Sprintf(
			"catalogue expectations version %d is not supported", coverage.Version))
	}
	if len(coverage.Queries) == 0 {
		problems = append(problems, "catalogue expectations declare no queries")
	}

	declared := make(map[string]Definition, len(definitions))
	for _, definition := range definitions {
		declared[definition.Name] = definition
	}
	used := make(map[string]bool, len(contract.Families))
	units := make(map[Unit]bool, len(definitions))
	for _, definition := range definitions {
		units[definition.Unit] = true
	}

	for name, definition := range declared {
		expectation, present := coverage.Queries[name]
		if !present {
			problems = append(problems, fmt.Sprintf(
				"%s has no entry in testdata/catalog_expectations.json", name))
			continue
		}
		problems = append(problems, validateQueryExpectation(definition, expectation, contract, used)...)
	}
	for name := range coverage.Queries {
		if _, present := declared[name]; !present {
			problems = append(problems, fmt.Sprintf(
				"%s has an expectation but is not in the catalogue", name))
		}
	}
	for family := range contract.Families {
		if !used[family] {
			problems = append(problems, fmt.Sprintf(
				"metric family %q is declared as collected but no query reads it", family))
		}
	}
	return problems
}

func validateQueryExpectation(
	definition Definition,
	expectation coverageQuery,
	contract metriccontract.Contract,
	used map[string]bool,
) []string {
	var problems []string
	prefix := definition.Name + ": "
	if expectation.Unit != string(definition.Unit) {
		problems = append(problems, prefix+fmt.Sprintf(
			"expectation unit %q does not match the catalogue unit %q",
			expectation.Unit, definition.Unit))
	}
	expression := definition.build(`yce_cluster_id="cluster"`, buildParams{
		Namespace: "default",
		Top:       10,
		Window:    "5m",
	})
	families, err := expressionFamilies(expression)
	if err != nil {
		problems = append(problems, prefix+err.Error())
		return problems
	}
	if !sameSet(families, expectation.Families) {
		problems = append(problems, prefix+fmt.Sprintf(
			"expression reads %v but the expectation declares %v",
			families, expectation.Families))
	}
	if len(expectation.Series) == 0 {
		problems = append(problems, prefix+"declares no expected series")
	}

	jobs, err := expressionJobs(expression)
	if err != nil {
		problems = append(problems, prefix+err.Error())
		return problems
	}
	if len(jobs) > 0 && !sameSet(jobs, expectation.Sources) {
		problems = append(problems, prefix+fmt.Sprintf(
			"expression selects jobs %v but the expectation declares sources %v",
			jobs, expectation.Sources))
	}
	if len(expectation.Sources) == 0 {
		problems = append(problems, prefix+"declares no scrape source")
	}
	dimensions := make(map[string]bool, len(definition.Dimensions))
	for _, dimension := range definition.Dimensions {
		dimensions[dimension] = true
	}
	acceptable := map[string]bool{}
	for _, family := range expectation.Families {
		used[family] = true
		declaredJobs, present := contract.Jobs(family)
		if !present {
			problems = append(problems, prefix+fmt.Sprintf(
				"family %q is not declared in the metric sources contract", family))
			continue
		}
		if len(declaredJobs) == 0 {
			problems = append(problems, prefix+fmt.Sprintf(
				"family %q declares no scrape job", family))
		}
		for _, job := range declaredJobs {
			acceptable[job] = true
		}
		if contains(declaredJobs, "dcgm-exporter") && !contains(expectation.Sources, "dcgm-exporter") {
			problems = append(problems, prefix+"reads a GPU family but does not declare the dcgm-exporter source")
		}
	}
	// A query that names a job must name one that really scrapes something it
	// reads. A source shared by every family (vmagent's own `up` and scrape_*
	// series) is reported under the target's job, so any configured job is a
	// legitimate source for it.
	selfProduced := true
	for _, family := range expectation.Families {
		declaredJobs, _ := contract.Jobs(family)
		if len(declaredJobs) != 1 || declaredJobs[0] != metriccontract.SelfJob {
			selfProduced = false
		}
	}
	for _, source := range expectation.Sources {
		if selfProduced {
			continue
		}
		if source == metriccontract.SelfJob {
			problems = append(problems, prefix+"declares vmagent as the source of a scraped family")
			continue
		}
		if !acceptable[source] {
			problems = append(problems, prefix+fmt.Sprintf(
				"source %q does not scrape any family the query reads", source))
		}
	}
	for _, series := range expectation.Series {
		if series.Value == nil {
			problems = append(problems, prefix+"has no expected value for a declared series")
			continue
		}
		if math.IsNaN(*series.Value) || math.IsInf(*series.Value, 0) {
			problems = append(problems, prefix+"expects a non-finite value")
		}
		for label := range series.Labels {
			if label == "yce_cluster_id" {
				continue
			}
			if !dimensions[label] {
				problems = append(problems, prefix+fmt.Sprintf(
					"expects label %q which is not a declared dimension", label))
			}
			if strings.HasPrefix(label, "exported_") {
				problems = append(problems, prefix+fmt.Sprintf(
					"expects relabelled-away label %q", label))
			}
		}
	}
	return problems
}

// expressionFamilies returns the literal metric names an expression reads.
func expressionFamilies(expression string) ([]string, error) {
	parsed, err := metricsql.Parse(expression)
	if err != nil {
		return nil, fmt.Errorf("parse expression %q: %w", expression, err)
	}
	seen := map[string]bool{}
	metricsql.VisitAll(parsed, func(node metricsql.Expr) {
		metric, ok := node.(*metricsql.MetricExpr)
		if !ok {
			return
		}
		for _, group := range metric.LabelFilterss {
			for _, filter := range group {
				if filter.Label == "__name__" && !filter.IsNegative && !filter.IsRegexp {
					seen[filter.Value] = true
				}
			}
		}
	})
	families := make([]string, 0, len(seen))
	for family := range seen {
		families = append(families, family)
	}
	sort.Strings(families)
	if len(families) == 0 {
		return nil, fmt.Errorf("expression %q reads no metric family", expression)
	}
	return families, nil
}

// expressionJobs returns the literal job selectors an expression carries.
func expressionJobs(expression string) ([]string, error) {
	parsed, err := metricsql.Parse(expression)
	if err != nil {
		return nil, fmt.Errorf("parse expression %q: %w", expression, err)
	}
	seen := map[string]bool{}
	metricsql.VisitAll(parsed, func(node metricsql.Expr) {
		metric, ok := node.(*metricsql.MetricExpr)
		if !ok {
			return
		}
		for _, group := range metric.LabelFilterss {
			for _, filter := range group {
				if filter.Label == "job" && !filter.IsNegative && !filter.IsRegexp {
					seen[filter.Value] = true
				}
			}
		}
	})
	jobs := make([]string, 0, len(seen))
	for job := range seen {
		jobs = append(jobs, job)
	}
	sort.Strings(jobs)
	return jobs, nil
}

func sameSet(left, right []string) bool {
	if len(left) != len(right) {
		return false
	}
	left = append([]string(nil), left...)
	right = append([]string(nil), right...)
	sort.Strings(left)
	sort.Strings(right)
	for index := range left {
		if left[index] != right[index] {
			return false
		}
	}
	return true
}

func contains(values []string, wanted string) bool {
	for _, value := range values {
		if value == wanted {
			return true
		}
	}
	return false
}

// assertCoverageResult compares one real-storage answer with its declared
// expectation. Extra or missing series are failures: a query that silently
// answers a different shape is how a broken join reaches a chart.
func assertCoverageResult(
	t *testing.T,
	definition Definition,
	expectation coverageQuery,
	result Result,
) {
	t.Helper()
	for _, problem := range coverageResultProblems(definition, expectation, result) {
		t.Error(problem)
	}
}

func coverageResultProblems(
	definition Definition,
	expectation coverageQuery,
	result Result,
) []string {
	var problems []string
	tolerance := expectation.Tolerance
	if tolerance <= 0 {
		tolerance = 1e-4
	}
	actual := map[string]*float64{}
	for _, series := range result.Series {
		actual[coverageKey(series.Labels)] = lastPointValue(series)
	}
	for _, series := range expectation.Series {
		key := coverageKey(series.Labels)
		value, present := actual[key]
		if !present {
			problems = append(problems, fmt.Sprintf(
				"%s is missing the expected series %s", definition.Name, key))
			continue
		}
		if value == nil {
			problems = append(problems, fmt.Sprintf(
				"%s returned an empty last point for %s", definition.Name, key))
			continue
		}
		if series.Value == nil {
			problems = append(problems, fmt.Sprintf(
				"%s declares no expected value for %s", definition.Name, key))
			continue
		}
		if math.Abs(*value-*series.Value) > tolerance*math.Max(1, math.Abs(*series.Value)) {
			problems = append(problems, fmt.Sprintf(
				"%s[%s] = %v, want %v", definition.Name, key, *value, *series.Value))
		}
		delete(actual, key)
	}
	for key := range actual {
		problems = append(problems, fmt.Sprintf(
			"%s returned an unexpected series %s", definition.Name, key))
	}
	return problems
}

func coverageKey(labels map[string]string) string {
	keys := make([]string, 0, len(labels))
	for key := range labels {
		keys = append(keys, key)
	}
	sort.Strings(keys)
	parts := make([]string, 0, len(keys))
	for _, key := range keys {
		parts = append(parts, key+"="+labels[key])
	}
	return strings.Join(parts, ",")
}

func lastPointValue(series Series) *float64 {
	if len(series.Points) == 0 {
		return nil
	}
	return series.Points[len(series.Points)-1].Value
}

// TestCatalogueGateManifest writes the complete set of directory and Namespace
// subtests the real-storage run must execute. The gate reads it instead of a
// hard-coded count, so skipping or dropping one catalogue entry leaves a
// manifest entry that the report parser can name as missing.
func TestCatalogueGateManifest(t *testing.T) {
	path := os.Getenv("YCE_METRICS_GATE_MANIFEST")
	if path == "" {
		return
	}
	subtests := make([]string, 0, len(Catalog())*2)
	for _, definition := range Catalog() {
		subtests = append(subtests, definition.Name)
		if definition.SupportsNamespace {
			subtests = append(subtests, definition.Name+"/namespace")
		}
	}
	sort.Strings(subtests)
	raw, err := json.Marshal(map[string][]string{
		"TestCatalogueQueriesRunAgainstRealStorage": subtests,
	})
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, raw, 0o600); err != nil {
		t.Fatalf("write catalogue gate manifest: %v", err)
	}
}
