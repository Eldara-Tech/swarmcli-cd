// SPDX-License-Identifier: Apache-2.0
// Copyright © 2026 Eldara Tech

package source

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/Eldara-Tech/swarmcli/v2/charts"
	"github.com/docker/docker/client"

	"github.com/Eldara-Tech/swarmcli-cd/application"
	"github.com/Eldara-Tech/swarmcli-cd/compose"
)

// A compose file the way SwarmCD and `docker stack deploy` take it: an obsolete
// version key, an extension field merged into a service, a Swarm template the
// chart engine must not execute, `{{` in a comment, and a `$$` escape the
// container's shell is meant to see as one `$`.
const stackFile = `version: "3.8"

x-log-options: &log
  logging:
    driver: loki:latest
    options:
      loki-url: https://loki.example.com/push

# Not a chart: {{secrets.db_host}} is a comment, not an action.
services:
  db:
    <<: *log
    image: postgres:15
    hostname: "{{.Service.Name}}"
    command: ["sh", "-c", "export PASS=\"$$(cat /run/secrets/db)\"; exec postgres"]
    deploy:
      replicas: 2
`

// versionOnly is the one call conversion makes of a daemon for a stack that
// names no secret or config; any other is a nil-interface panic.
type versionOnly struct{ client.APIClient }

func (versionOnly) ClientVersion() string { return "1.51" }

func buildCompose(t *testing.T, files map[string]string, c application.ComposeSource) (*Built, error) {
	t.Helper()
	return builder(t).Build(context.Background(), "edge", application.Source{Compose: &c}, tree(t, files))
}

// The file reaches the swarm as written: through the engine's own Render, the
// same call PlanApply makes, and then the conversion every manifest takes.
func TestComposeSourceRendersTheFileUnchanged(t *testing.T) {
	got, err := buildCompose(t, map[string]string{"devops/db.yaml": stackFile},
		application.ComposeSource{Release: "postgres-ha", Path: "devops/db.yaml"})
	if err != nil {
		t.Fatalf("Build = %v, want nil", err)
	}

	rf := got.ReleaseFile
	if len(rf.Releases) != 1 || rf.Releases[0].Name != "postgres-ha" {
		t.Fatalf("releases = %+v, want the one release 'postgres-ha'", rf.Releases)
	}
	spec := rf.Releases[0]
	if !charts.IsPathRef(spec.Chart) {
		t.Errorf("chart ref %q is not a path reference", spec.Chart)
	}
	ch, err := got.Charts.Load(rf.ChartRef(spec), spec.Version)
	if err != nil {
		t.Fatalf("Load = %v, want nil", err)
	}
	if ch.Metadata.Name != "postgres-ha" || ch.Metadata.Version != composeVersion {
		t.Errorf("chart = %s %s, want postgres-ha %s", ch.Metadata.Name, ch.Metadata.Version, composeVersion)
	}

	manifest, err := charts.Render(ch, charts.RenderContext{Release: charts.ReleaseMeta{Name: "postgres-ha", Namespace: "postgres-ha"}})
	if err != nil {
		t.Fatalf("Render = %v, want nil", err)
	}
	// Still escaped here: unescaping is the conversion's, as it is for a chart.
	if !strings.Contains(manifest, `$$(cat /run/secrets/db)`) {
		t.Errorf("manifest lost the $$ escape:\n%s", manifest)
	}

	stack, err := compose.Convert(context.Background(), manifest, "postgres-ha", nil, versionOnly{}, application.Allow{})
	if err != nil {
		t.Fatalf("Convert = %v, want nil", err)
	}
	if len(stack.Services) != 1 {
		t.Fatalf("services = %+v, want db alone", stack.Services)
	}
	svc := stack.Services[0].Spec
	if got := svc.TaskTemplate.ContainerSpec.Hostname; got != "{{.Service.Name}}" {
		t.Errorf("hostname = %q, want the Swarm template as written", got)
	}
	if got := svc.TaskTemplate.ContainerSpec.Args; len(got) != 3 || got[2] != `export PASS="$(cat /run/secrets/db)"; exec postgres` {
		t.Errorf("command = %q, want one unescaped $", got)
	}
	if d := svc.TaskTemplate.LogDriver; d == nil || d.Name != "loki:latest" || d.Options["loki-url"] == "" {
		t.Errorf("log driver = %+v, want the merged x-log-options", d)
	}
	if r := svc.Mode.Replicated; r == nil || r.Replicas == nil || *r.Replicas != 2 {
		t.Errorf("mode = %+v, want 2 replicas", svc.Mode)
	}
}

// A value `docker stack deploy` would fill from its environment would be filled
// from nobody's here, so it is refused before anything is planned, naming the
// application, the file and the key.
func TestComposeSourceRefusesInterpolation(t *testing.T) {
	for name, value := range map[string]string{
		"braced":  "nginx:${TAG}",
		"bare":    "nginx:$TAG",
		"default": "nginx:${TAG:-1.27}",
		// Not a reference at all, and the CLI refuses it as one it cannot parse.
		"invalid": "nginx:$1",
	} {
		t.Run(name, func(t *testing.T) {
			file := "services:\n  web:\n    image: \"" + value + "\"\n"
			_, err := buildCompose(t, map[string]string{"web.yaml": file},
				application.ComposeSource{Release: "web", Path: "web.yaml"})
			if err == nil {
				t.Fatal("Build = nil, want the interpolation refused")
			}
			for _, want := range []string{"'edge'", "web.yaml", "services.web.image", "'$$'"} {
				if !strings.Contains(err.Error(), want) {
					t.Errorf("error %q does not contain %s", err, want)
				}
			}
		})
	}

	// Inside a list the key path names the element, which is the line to fix.
	file := "services:\n  web:\n    image: nginx\n    command: [\"sh\", \"-c\", \"echo $$HOME ${GREETING}\"]\n"
	_, err := buildCompose(t, map[string]string{"web.yaml": file}, application.ComposeSource{Release: "web", Path: "web.yaml"})
	if err == nil || !strings.Contains(err.Error(), "services.web.command[2]") {
		t.Errorf("Build = %v, want the third command element named", err)
	}
}

func TestComposeSourceErrors(t *testing.T) {
	for name, tc := range map[string]struct {
		files map[string]string
		path  string
		want  string
	}{
		"missing file": {nil, "absent.yaml", "not in the repository at this revision"},
		"a directory":  {map[string]string{"devops/web.yaml": stackFile}, "devops", "is a directory"},
		"not YAML":     {map[string]string{"web.yaml": "services: [\n"}, "web.yaml", "web.yaml: yaml:"},
		"config file": {map[string]string{"web.yaml": "services:\n  web: {image: nginx}\nconfigs:\n  site: {file: ./site.conf}\n"},
			"web.yaml", "configs.site.file: a compose source is deployed alone, with nothing beside it to read — create the config on the swarm and declare it external: true"},
		"secret file": {map[string]string{"web.yaml": "services:\n  web: {image: nginx}\nsecrets:\n  pw: {file: ./pw}\n"},
			"web.yaml", "secrets.pw.file: a compose source is deployed alone, with nothing beside it to read — create the secret"},
		"env file": {map[string]string{"web.yaml": "services:\n  web: {image: nginx, env_file: [web.env]}\n"},
			"web.yaml", "services.web.env_file: a compose source is deployed alone"},
	} {
		t.Run(name, func(t *testing.T) {
			_, err := buildCompose(t, tc.files, application.ComposeSource{Release: "web", Path: tc.path})
			if err == nil {
				t.Fatalf("Build = nil, want an error containing %q", tc.want)
			}
			if !strings.Contains(err.Error(), tc.want) || !strings.Contains(err.Error(), "'edge'") {
				t.Errorf("error %q does not contain %q and the application", err, tc.want)
			}
		})
	}

	// The release name reaches the engine's parser, as a chart source's does.
	_, err := buildCompose(t, map[string]string{"web.yaml": stackFile}, application.ComposeSource{Release: "Not A Stack Name", Path: "web.yaml"})
	if err == nil || !strings.Contains(err.Error(), "'edge'") || !strings.Contains(err.Error(), "Not A Stack Name") {
		t.Errorf("Build = %v, want the engine to reject the release name, naming the application and the name", err)
	}
}

// The compose file is repository content, so a symlink out of the tree is
// refused rather than read — it would otherwise put any file the controller can
// read into a manifest stored in a Docker config.
func TestComposeSourceSymlinkOutOfTheTreeIsRefused(t *testing.T) {
	outside := filepath.Join(t.TempDir(), "stolen.yaml")
	if err := os.WriteFile(outside, []byte(stackFile), 0o600); err != nil {
		t.Fatal(err)
	}
	co := tree(t, nil)
	if err := os.Symlink(outside, filepath.Join(co.Dir, "stack.yaml")); err != nil {
		t.Skipf("symlinks unavailable: %v", err)
	}

	_, err := builder(t).Build(context.Background(), "edge", application.Source{
		Compose: &application.ComposeSource{Release: "web", Path: "stack.yaml"},
	}, co)
	if err == nil {
		t.Fatal("Build = nil, want the escaping symlink refused")
	}
	if !strings.Contains(err.Error(), "outside the repository") {
		t.Errorf("error %q does not say the path escaped", err)
	}
}
