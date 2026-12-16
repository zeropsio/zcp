package bundle

import (
	"fmt"
	"regexp"
	"slices"
	"sort"
	"strings"

	"gopkg.in/yaml.v3"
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
// dev service or dev pool, or a stage the group environments run under
// another name — as a word or a reference (`http://apistage:9000`,
// `${apistage_zeropsSubdomain}`): one line per setup variable, saying what
// the environments call it instead and where the address belongs. None when
// no setup names one.
func MateHostsInSetups(runtimes []GroupRuntime) []string {
	renamed := map[string]string{}
	for _, r := range runtimes {
		if r.DevHostname != "" {
			renamed[r.DevHostname] = ""
		}
		for _, st := range r.Stages {
			if stem, ok := strings.CutSuffix(st.Hostname, "stage"); ok && stem != "" {
				renamed[st.Hostname] = stem
			}
		}
	}
	if len(renamed) == 0 {
		return nil
	}
	hosts := slices.Sorted(func(yield func(string) bool) {
		for h := range renamed {
			if !yield(h) {
				return
			}
		}
	})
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
					host := m[1]
					instead := "no group environment runs it"
					if stem := renamed[host]; stem != "" {
						instead = fmt.Sprintf("Stage and production call it %q", stem)
					}
					lines = append(lines, fmt.Sprintf(
						"setup %q of %s's zerops.yaml names %q in %s: %s, and zerops.yaml reaches every environment as written, so there it is an address nothing answers. Keep the address in the service's or the project's own variables (zerops_env), which zcp renames for each environment, and have the setup and the code read that variable",
						setup, r.DevHostname, host, v.path, instead))
				}
			}
		}
	}
	return slices.Compact(lines)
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
