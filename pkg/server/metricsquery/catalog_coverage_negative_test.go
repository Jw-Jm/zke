package metricsquery

import (
	"encoding/json"
	"math"
	"os"
	"strings"
	"testing"

	"yce/pkg/shared/metriccontract"
)

// TestCoverageContractRejectsIncompleteDeclarations proves every part of the
// declaration is load-bearing. Without this, a validator that silently skipped
// a check would look exactly like a complete one.
func TestCoverageContractRejectsIncompleteDeclarations(t *testing.T) {
	t.Parallel()

	contract, err := metriccontract.Load()
	if err != nil {
		t.Fatal(err)
	}
	coverage := loadCoverage(t)
	if problems := validateCoverage(Catalog(), coverage, contract); len(problems) != 0 {
		t.Fatalf("baseline coverage does not validate: %v", problems)
	}
	definition := Catalog()[0]
	firstFamily := coverage.Queries[definition.Name].Families[0]

	cases := []struct {
		name   string
		mutate func(*coverageFile, *metriccontract.Contract)
		want   string
	}{
		{
			name: "missing query expectation",
			mutate: func(file *coverageFile, _ *metriccontract.Contract) {
				delete(file.Queries, definition.Name)
			},
			want: "has no entry",
		},
		{
			name: "stale query expectation",
			mutate: func(file *coverageFile, _ *metriccontract.Contract) {
				file.Queries["not_a_query"] = file.Queries[definition.Name]
			},
			want: "is not in the catalogue",
		},
		{
			name: "unit drift",
			mutate: func(file *coverageFile, _ *metriccontract.Contract) {
				query := file.Queries[definition.Name]
				query.Unit = "count"
				file.Queries[definition.Name] = query
			},
			want: "does not match the catalogue unit",
		},
		{
			name: "family drift",
			mutate: func(file *coverageFile, _ *metriccontract.Contract) {
				query := file.Queries[definition.Name]
				query.Families = []string{"renamed_family_total"}
				file.Queries[definition.Name] = query
			},
			want: "expression reads",
		},
		{
			name: "source drift",
			mutate: func(file *coverageFile, _ *metriccontract.Contract) {
				query := file.Queries[definition.Name]
				query.Sources = []string{"a_job_that_does_not_exist"}
				file.Queries[definition.Name] = query
			},
			want: "does not scrape any family",
		},
		{
			name: "missing expected series",
			mutate: func(file *coverageFile, _ *metriccontract.Contract) {
				query := file.Queries[definition.Name]
				query.Series = nil
				file.Queries[definition.Name] = query
			},
			want: "declares no expected series",
		},
		{
			name: "label outside the declared dimensions",
			mutate: func(file *coverageFile, _ *metriccontract.Contract) {
				query := file.Queries[definition.Name]
				query.Series[0].Labels = map[string]string{"not_a_dimension": "x"}
				file.Queries[definition.Name] = query
			},
			want: "not a declared dimension",
		},
		{
			name: "missing expected value",
			mutate: func(file *coverageFile, _ *metriccontract.Contract) {
				query := file.Queries[definition.Name]
				query.Series[0].Value = nil
				file.Queries[definition.Name] = query
			},
			want: "has no expected value",
		},
		{
			name: "missing declared unit",
			mutate: func(file *coverageFile, _ *metriccontract.Contract) {
				query := file.Queries[definition.Name]
				query.Unit = ""
				file.Queries[definition.Name] = query
			},
			want: "does not match the catalogue unit",
		},
		{
			name: "non-finite expected value",
			mutate: func(file *coverageFile, _ *metriccontract.Contract) {
				query := file.Queries[definition.Name]
				query.Series[0].Value = floatPointer(math.NaN())
				file.Queries[definition.Name] = query
			},
			want: "non-finite",
		},
		{
			name: "family missing from the sources contract",
			mutate: func(_ *coverageFile, sources *metriccontract.Contract) {
				delete(sources.Families, firstFamily)
			},
			want: "is not declared in the metric sources contract",
		},
	}
	for _, testCase := range cases {
		testCase := testCase
		t.Run(testCase.name, func(t *testing.T) {
			mutatedCoverage := cloneCoverage(coverage)
			mutatedContract := cloneContract(contract)
			mutatedCoverage.Queries[definition.Name] = cloneQuery(mutatedCoverage.Queries[definition.Name])
			testCase.mutate(&mutatedCoverage, &mutatedContract)
			problems := strings.Join(validateCoverage(Catalog(), mutatedCoverage, mutatedContract), "\n")
			if !strings.Contains(problems, testCase.want) {
				t.Fatalf("mutation produced %q, want a problem containing %q", problems, testCase.want)
			}
		})
	}
}

func cloneCoverage(source coverageFile) coverageFile {
	clone := coverageFile{Version: source.Version, Queries: map[string]coverageQuery{}}
	for name, query := range source.Queries {
		clone.Queries[name] = cloneQuery(query)
	}
	return clone
}

func cloneQuery(source coverageQuery) coverageQuery {
	clone := source
	clone.Families = append([]string(nil), source.Families...)
	clone.Sources = append([]string(nil), source.Sources...)
	clone.Series = append([]coverageSeries(nil), source.Series...)
	for index, series := range clone.Series {
		labels := make(map[string]string, len(series.Labels))
		for name, value := range series.Labels {
			labels[name] = value
		}
		clone.Series[index].Labels = labels
		if series.Value != nil {
			clone.Series[index].Value = floatPointer(*series.Value)
		}
	}
	return clone
}

func floatPointer(value float64) *float64 {
	return &value
}

func cloneContract(source metriccontract.Contract) metriccontract.Contract {
	clone := metriccontract.Contract{Families: map[string]metriccontract.Family{}}
	for name, family := range source.Families {
		clone.Families[name] = metriccontract.Family{Jobs: append([]string(nil), family.Jobs...)}
	}
	return clone
}

// TestCoverageExpectationsRequireExplicitValue checks the JSON boundary: a
// missing or null value field must not decode as the legal zero expectation,
// while a query whose fixture genuinely answers zero still validates.
func TestCoverageExpectationsRequireExplicitValue(t *testing.T) {
	t.Parallel()

	contract, err := metriccontract.Load()
	if err != nil {
		t.Fatal(err)
	}
	raw, err := os.ReadFile("testdata/catalog_expectations.json")
	if err != nil {
		t.Fatal(err)
	}
	target := Catalog()[0].Name
	for _, mutation := range []struct {
		name   string
		mutate func(map[string]any)
	}{
		{
			name: "missing value field",
			mutate: func(series map[string]any) {
				delete(series, "value")
			},
		},
		{
			name: "null value field",
			mutate: func(series map[string]any) {
				series["value"] = nil
			},
		},
	} {
		mutation := mutation
		t.Run(mutation.name, func(t *testing.T) {
			var document map[string]any
			if err := json.Unmarshal(raw, &document); err != nil {
				t.Fatal(err)
			}
			queries := document["queries"].(map[string]any)
			query := queries[target].(map[string]any)
			series := query["series"].([]any)[0].(map[string]any)
			mutation.mutate(series)
			encoded, err := json.Marshal(document)
			if err != nil {
				t.Fatal(err)
			}
			coverage, err := parseCoverage(encoded)
			if err != nil {
				t.Fatal(err)
			}
			if coverage.Queries[target].Series[0].Value != nil {
				t.Fatalf("%s decoded to a value instead of nil", mutation.name)
			}
			problems := strings.Join(validateCoverage(Catalog(), coverage, contract), "\n")
			if !strings.Contains(problems, "has no expected value") {
				t.Fatalf("%s produced %q, want a missing-value problem", mutation.name, problems)
			}
		})
	}

	coverage := loadCoverage(t)
	if problems := validateCoverage(Catalog(), coverage, contract); len(problems) != 0 {
		t.Fatalf("baseline coverage does not validate: %v", problems)
	}
	foundZero := false
	for _, query := range coverage.Queries {
		for _, series := range query.Series {
			if series.Value != nil && *series.Value == 0 {
				foundZero = true
				break
			}
		}
		if foundZero {
			break
		}
	}
	if !foundZero {
		t.Fatal("baseline expectations contain no explicit legal zero sample")
	}
}

// TestAssertCoverageResultRejectsMismatches proves the real-storage assertion
// checks labels, missing series, missing values and values rather than only
// confirming that a query returned something.
func TestAssertCoverageResultRejectsMismatches(t *testing.T) {
	t.Parallel()

	definition := Definition{Name: "probe_query"}
	result := func(labels map[string]string, value *float64) Result {
		return Result{Series: []Series{{
			Labels: labels,
			Points: []Point{{Value: value}},
		}}}
	}
	expectation := func(labels map[string]string, value *float64) coverageQuery {
		return coverageQuery{Series: []coverageSeries{{Labels: labels, Value: value}}}
	}
	cases := []struct {
		name        string
		expectation coverageQuery
		result      Result
		want        string
	}{
		{
			name:        "legal zero matches",
			expectation: expectation(map[string]string{"node": "probe-node"}, floatPointer(0)),
			result:      result(map[string]string{"node": "probe-node"}, floatPointer(0)),
		},
		{
			name:        "missing sample",
			expectation: expectation(map[string]string{"node": "probe-node"}, floatPointer(1)),
			result:      Result{},
			want:        "is missing the expected series",
		},
		{
			name:        "label mismatch",
			expectation: expectation(map[string]string{"node": "probe-node"}, floatPointer(1)),
			result:      result(map[string]string{"node": "other-node"}, floatPointer(1)),
			want:        "is missing the expected series node=probe-node",
		},
		{
			name:        "wrong value",
			expectation: expectation(map[string]string{"node": "probe-node"}, floatPointer(1)),
			result:      result(map[string]string{"node": "probe-node"}, floatPointer(2)),
			want:        "= 2, want 1",
		},
		{
			name:        "missing declared value",
			expectation: expectation(map[string]string{"node": "probe-node"}, nil),
			result:      result(map[string]string{"node": "probe-node"}, floatPointer(0)),
			want:        "declares no expected value",
		},
	}
	for _, testCase := range cases {
		testCase := testCase
		t.Run(testCase.name, func(t *testing.T) {
			problems := strings.Join(
				coverageResultProblems(definition, testCase.expectation, testCase.result), "\n")
			if testCase.want == "" {
				if problems != "" {
					t.Fatalf("unexpected problems: %s", problems)
				}
				return
			}
			if !strings.Contains(problems, testCase.want) {
				t.Fatalf("mutation produced %q, want a problem containing %q", problems, testCase.want)
			}
		})
	}
}
