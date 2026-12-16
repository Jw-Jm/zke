// Package metriccontract holds the one declaration both sides of the metrics
// pipeline have to agree on: which scrape job produces each metric family.
//
// The Agent renders the collector's scrape configuration from its own code and
// the Server composes the query catalogue from its own. Nothing at build time
// stops one side from naming a family the other never produces; the result is a
// chart that is empty on a healthy Cluster. The catalogue gate reads this file
// from both packages and compares it with the rendered configuration, so the
// two independently maintained halves fail together instead of drifting apart.
package metriccontract

import (
	_ "embed"
	"encoding/json"
	"fmt"
	"sort"
)

//go:embed sources.json
var sourcesJSON []byte

// SelfJob names the metrics vmagent reports about its own scrapes. It is not a
// scrape job in the generated configuration: vmagent writes them itself.
const SelfJob = "vmagent-self"

// Family is one metric family and the generated jobs that scrape it.
type Family struct {
	Jobs []string `json:"jobs"`
}

type sourcesFile struct {
	Version  int               `json:"version"`
	Families map[string]Family `json:"families"`
}

// Contract is the parsed declaration.
type Contract struct {
	Families map[string]Family
}

// Load parses the embedded declaration.
func Load() (Contract, error) {
	var source sourcesFile
	if err := json.Unmarshal(sourcesJSON, &source); err != nil {
		return Contract{}, fmt.Errorf("parse metric sources contract: %w", err)
	}
	if source.Version != 1 {
		return Contract{}, fmt.Errorf("metric sources contract version %d is not supported", source.Version)
	}
	if len(source.Families) == 0 {
		return Contract{}, fmt.Errorf("metric sources contract declares no families")
	}
	for name, family := range source.Families {
		if name == "" {
			return Contract{}, fmt.Errorf("metric sources contract has an unnamed family")
		}
		if len(family.Jobs) == 0 {
			return Contract{}, fmt.Errorf("metric family %q declares no scrape job", name)
		}
		sort.Strings(family.Jobs)
		source.Families[name] = family
	}
	return Contract{Families: source.Families}, nil
}

// Jobs returns the declared jobs for one family, and whether it is declared.
func (contract Contract) Jobs(family string) ([]string, bool) {
	declared, present := contract.Families[family]
	if !present {
		return nil, false
	}
	return declared.Jobs, true
}
