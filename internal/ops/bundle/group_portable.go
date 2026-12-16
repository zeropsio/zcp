package bundle

import (
	"fmt"
	"maps"
	"regexp"
	"slices"
	"sort"
	"strings"

	"gopkg.in/yaml.v3"

	"github.com/zeropsio/zcp/internal/recipe"
)

// One zerops.yaml serves every environment: the Mate's main's preview runs a
// part's stage setup as `apistage`, Stage and production run the same setup
// as `api`. The composer renames the Mate's hostnames in every variable a
// tier writes — a service's or the project's — so an address kept there
// reaches each environment under its own names. It never rewrites the
// repository's zerops.yaml, so a Mate hostname written in a stage setup's
// envVariables reaches Stage and production as an address nothing answers.

// MateHostsInSetups is, for each stage setup of the Mate's parts, every
// envVariables value that names one of the Mate's own runtime hostnames — a
// dev service or dev pool, or a stage a tier the environments are made from
// runs under another name or not at all — as a word or a reference
// (`http://apistage:9000`, `${apistage_zeropsSubdomain}`): one line per setup
// variable, saying what those tiers of layout, as the composer named them,
// call it instead and where the address belongs. None when no setup names
// one.
func MateHostsInSetups(runtimes []GroupRuntime, layout recipe.Layout) []string {
	tiers := environmentTiers(layout)
	instead := map[string]string{}
	for _, r := range runtimes {
		for _, host := range append([]string{r.DevHostname}, stageHostnames(r)...) {
			if line := tierNamesOf(tiers, host); host != "" && line != "" {
				instead[host] = line
			}
		}
	}
	if len(instead) == 0 {
		return nil
	}
	hosts := slices.Sorted(maps.Keys(instead))
	words := make([]string, len(hosts))
	for i, h := range hosts {
		words[i] = regexp.QuoteMeta(h)
	}
	named := regexp.MustCompile(`(?:^|[^A-Za-z0-9])(` + strings.Join(words, "|") + `)(?:[^A-Za-z0-9]|$)`)
	var lines []string
	for _, r := range runtimes {
		var setups []string
		for _, st := range r.Stages {
			if st.SetupName != "" && !slices.Contains(setups, st.SetupName) {
				setups = append(setups, st.SetupName)
			}
		}
		for _, setup := range setups {
			for _, v := range setupEnvValues(r.ZeropsYAMLBody, setup) {
				for _, m := range named.FindAllStringSubmatch(v.value, -1) {
					lines = append(lines, fmt.Sprintf(
						"setup %q of %s's zerops.yaml names %q in %s: %s, and zerops.yaml reaches every environment as written, so there it is an address nothing answers. Keep the address in the service's or the project's own variables (zerops_env), which zcp renames for each environment, and have the setup and the code read that variable",
						setup, r.DevHostname, m[1], v.path, instead[m[1]]))
				}
			}
		}
	}
	return slices.Compact(lines)
}

// environmentTiers are the tiers of layout the application's environments
// are made from: every tier but the one re-creating a Mate's own project.
func environmentTiers(layout recipe.Layout) []recipe.Tier {
	var tiers []recipe.Tier
	for _, tier := range layout.Tiers {
		if !slices.ContainsFunc(groupTiers, func(p groupTierPolicy) bool { return p.pairs && p.index == tier.Index }) {
			tiers = append(tiers, tier)
		}
	}
	return tiers
}

// stageHostnames are r's stages' hostnames.
func stageHostnames(r GroupRuntime) []string {
	hosts := make([]string, 0, len(r.Stages))
	for _, st := range r.Stages {
		hosts = append(hosts, st.Hostname)
	}
	return hosts
}

// tierNamesOf says what each of tiers calls the Mate's service host, by the
// composer's names (recipe.Tier.Hostnames, else its own where the tier
// carries it): "" when every tier runs it under its own name, which reaches
// them as written.
func tierNamesOf(tiers []recipe.Tier, host string) string {
	names := make([]string, len(tiers))
	same := true
	for i, tier := range tiers {
		switch {
		case tier.Hostnames[host] != "":
			names[i] = tier.Hostnames[host]
		case slices.Contains(TierHostnames(tier.ImportYAML), host):
			names[i] = host
		}
		same = same && names[i] == host
	}
	if same {
		return ""
	}
	titles := func(pick func(string) bool) []string {
		var out []string
		for i, tier := range tiers {
			if pick(names[i]) {
				out = append(out, tier.Title)
			}
		}
		return out
	}
	if run := titles(func(n string) bool { return n != "" }); len(run) == 0 {
		return strings.Join(titles(func(string) bool { return true }), " and ") + " do not run it: it serves this Mate alone"
	}
	if run := titles(func(n string) bool { return n == names[0] }); len(run) == len(tiers) {
		return fmt.Sprintf("%s call it %q", strings.Join(run, " and "), names[0])
	}
	var says []string
	for i, tier := range tiers {
		if names[i] == "" {
			says = append(says, tier.Title+" does not run it")
			continue
		}
		says = append(says, fmt.Sprintf("%s calls it %q", tier.Title, names[i]))
	}
	return strings.Join(says, ", ")
}

// setupEnv is one envVariables value of a setup, with where it stands.
type setupEnv struct{ path, value string }

// setupEnvValues is every build and run envVariables value of setup in body,
// sorted by where it stands; none when the body does not parse or holds no
// such setup.
func setupEnvValues(body, setup string) []setupEnv {
	var doc struct {
		Zerops []struct {
			Setup string `yaml:"setup"`
			Build struct {
				EnvVariables map[string]string `yaml:"envVariables"`
			} `yaml:"build"`
			Run struct {
				EnvVariables map[string]string `yaml:"envVariables"`
			} `yaml:"run"`
		} `yaml:"zerops"`
	}
	if yaml.Unmarshal([]byte(body), &doc) != nil {
		return nil
	}
	var out []setupEnv
	for _, s := range doc.Zerops {
		if s.Setup != setup {
			continue
		}
		for phase, vars := range map[string]map[string]string{"build": s.Build.EnvVariables, "run": s.Run.EnvVariables} {
			for key, value := range vars {
				out = append(out, setupEnv{path: phase + ".envVariables." + key, value: value})
			}
		}
	}
	sort.Slice(out, func(i, j int) bool { return out[i].path < out[j].path })
	return out
}
