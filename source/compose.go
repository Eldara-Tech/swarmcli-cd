// SPDX-License-Identifier: Apache-2.0
// Copyright © 2026 Eldara Tech

package source

import (
	"fmt"
	"maps"
	"os"
	"slices"
	"strconv"
	"strings"

	"github.com/Eldara-Tech/swarmcli/v2/charts"
	"github.com/docker/cli/cli/compose/loader"
	"github.com/docker/cli/cli/compose/template"

	"github.com/Eldara-Tech/swarmcli-cd/application"
)

// composeVersion is the chart version a compose release records. A compose file
// has no version of its own, and a fixed one leaves the manifest as the only
// thing a plan can see change — which is what changed.
const composeVersion = "0.0.0"

// composeChart returns the chart source of a compose application: the one chart
// its release file names is the compose file, as a chart whose only template
// prints the file unchanged.
//
// Unchanged is the point. The template is the file as a single Go string
// constant, so text/template parses no action out of it: a Swarm template such
// as `hostname: "{{.Service.Name}}"`, or `{{` in a comment, reaches the swarm
// as written rather than being executed or failing to parse as a chart's
// would. What the engine does to it after that is what it does to every
// rendered manifest — decode, re-encode, validate — so anchors and merge keys
// resolve as `docker stack deploy` resolves them, and `$$` is unescaped by
// package compose as it is for a chart.
//
// Interpolation is refused here, before anything is planned: a value `docker
// stack deploy` would fill from its environment would be filled from nobody's
// here, and deploying it literally would be the silent version of the same
// mistake. The engine's own refusal for the command line (charts.EnvLookups) is
// not reused because it also refuses merge keys, which compose files written for
// `docker stack deploy` use freely and which the engine's render resolves.
//
// path is the compose file as its release file names it, which Build has already
// held to the repository (containedChart).
func composeChart(app string, c application.ComposeSource, path string) (charts.ChartSource, error) {
	data, err := os.ReadFile(path)
	if err != nil {
		return nil, fmt.Errorf("application '%s': compose: %w", app, err)
	}
	doc, err := loader.ParseYAML(data)
	if err == nil {
		err = refuseFiles(doc)
	}
	if err == nil {
		err = refuseInterpolation(doc, "")
	}
	if err != nil {
		return nil, fmt.Errorf("application '%s': %s: %w", app, c.Path, err)
	}
	return composeSource{
		Metadata:  charts.Chartfile{APIVersion: "v1", Name: c.Release, Version: composeVersion},
		Templates: map[string]string{"templates/stack.yaml": "{{" + strconv.Quote(string(data)) + "}}"},
	}, nil
}

// composeSource is a ChartSource holding one chart. Its release file names one
// release, whose chart is this, so there is no reference to resolve.
type composeSource charts.Chart

func (s composeSource) Load(string, string) (*charts.Chart, error) {
	ch := charts.Chart(s)
	return &ch, nil
}

// refuseFiles refuses what a compose file reads from beside itself: a config's
// or secret's file:, and env_file:. The engine refuses them too, but it answers
// as it would a chart — "reference it as files/…" — and a compose source has no
// files/ for the reference to name.
func refuseFiles(doc map[string]any) error {
	for _, section := range []string{"configs", "secrets"} {
		entries, _ := doc[section].(map[string]any)
		for _, name := range slices.Sorted(maps.Keys(entries)) {
			if entry, _ := entries[name].(map[string]any); entry["file"] != nil {
				return fmt.Errorf("%s.%s.file: a compose source is deployed alone, with nothing beside it to read — create the %s on the swarm and declare it external: true",
					section, name, strings.TrimSuffix(section, "s"))
			}
		}
	}
	services, _ := doc["services"].(map[string]any)
	for _, name := range slices.Sorted(maps.Keys(services)) {
		if svc, _ := services[name].(map[string]any); svc["env_file"] != nil {
			return fmt.Errorf("services.%s.env_file: a compose source is deployed alone, with nothing beside it to read — set the variables under environment:", name)
		}
	}
	return nil
}

// refuseInterpolation refuses the first value under v that `docker stack deploy`
// would interpolate, naming it by its key path, at. It reads the document as the
// CLI does — decoded, merge keys applied — and values only, since keys are not
// interpolated.
func refuseInterpolation(v any, at string) error {
	switch v := v.(type) {
	case map[string]any:
		for _, k := range slices.Sorted(maps.Keys(v)) {
			key := k
			if at != "" {
				key = at + "." + k
			}
			if err := refuseInterpolation(v[k], key); err != nil {
				return err
			}
		}
	case []any:
		for i, e := range v {
			if err := refuseInterpolation(e, fmt.Sprintf("%s[%d]", at, i)); err != nil {
				return err
			}
		}
	case string:
		// The CLI's own substitution, with a mapping that answers nothing and
		// notes that it was asked: a lookup is a reference, and an error is a
		// '$' the CLI could not parse either.
		asked := false
		_, err := template.Substitute(v, func(string) (string, bool) {
			asked = true
			return "", false
		})
		if asked || err != nil {
			return fmt.Errorf("%s: the value has a '$' that is not escaped, and this controller does not interpolate — escape '$' as '$$' for a literal dollar sign", at)
		}
	}
	return nil
}
