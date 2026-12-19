// SPDX-License-Identifier: Apache-2.0
// Copyright © 2026 Eldara Tech

// Package config reads the applications the controller reconciles.
//
// Applications are declared in a file, not a database. A GitOps controller
// whose own desired state lives in mutable storage has a bootstrap problem: the
// file is the only source of truth and the API serves it read-only.
//
// # What reloads and what does not
//
// This package parses the file; where it comes from, and whether it can change
// under a running controller, is the bootstrap's answer and not this one's
// (see package appset). The two tiers behave differently on purpose:
//
// A file mounted as a Docker config cannot change under the process. Docker
// configs are immutable, so changing one means creating a new config object and
// updating the service to reference it, which replaces the container — a
// watcher would never fire, because the process that would notice the change
// does not outlive it. Restart is not a limitation there; it is the only thing
// that can happen.
//
// A file the controller sources from git, or from a directory something else
// keeps current, is re-read on an interval and swapped in once it validates.
// That is the whole of issue #47: the set of applications became an ordinary
// git commit rather than a redeploy. The API stays read-only either way, since
// the way to change the set is to change the file.
//
// # Everything else is environment
//
// This file holds applications and nothing else. The listen address, the admin
// token, where the set itself lives — those are flags and environment
// variables, matching how swarmcli-rbac-proxy is configured and keeping the one
// file an operator edits about the one thing they think about.
package config

import (
	"bytes"
	"errors"
	"fmt"
	"io"
	"os"
	"path"
	"regexp"
	"strings"

	"gopkg.in/yaml.v3"

	"github.com/Eldara-Tech/swarmcli-cd/application"
)

// File is a parsed applications file.
type File struct {
	// APIVersion is "v1", or absent meaning the same. It mirrors the chart
	// engine's release file so the two read alike.
	APIVersion string `yaml:"apiVersion,omitempty"`

	Applications []application.Spec `yaml:"applications"`

	// Path is the file this was read from. It prefixes error messages and is
	// not part of the document.
	Path string `yaml:"-"`
}

// nameRE is what an application may be called. It becomes a URL path segment
// and part of an owner stamp — "cd/<controller>/<name>:release/<release>" —
// and the chart engine rejects an owner id containing a colon, so the charset
// is narrow on purpose rather than by convention.
var nameRE = regexp.MustCompile(`^[a-z0-9][a-z0-9._-]*$`)

// secretNameRE is what registryAuth may name. It is a Docker secret name, and
// it is joined onto /run/secrets to find the mounted file — so the charset that
// keeps it a valid secret name also keeps it from escaping that directory: no
// slash, and a leading dot (hence "..") is rejected.
var secretNameRE = regexp.MustCompile(`^[a-zA-Z0-9][a-zA-Z0-9._-]*$`)

// allowNameRE is what an `allow` entry may name. It is the charset Docker holds
// a secret, config, volume or network name to, so a name outside it can never
// match anything on the swarm.
//
// Checked rather than shrugged at because an allowlist fails silently in the one
// direction that is hard to notice: a mistyped entry does not permit something
// wrong, it permits nothing, and the deploy is then refused with a message about
// the name in the chart rather than about the typo in the app set.
var allowNameRE = regexp.MustCompile(`^[a-zA-Z0-9][a-zA-Z0-9._-]*$`)

// Load reads and validates the applications file at path.
func Load(path string) (*File, error) {
	data, err := os.ReadFile(path)
	if err != nil {
		return nil, fmt.Errorf("reading applications file: %w", err)
	}
	return Parse(data, path)
}

// Parse validates an applications file that has already been read. Unknown
// keys are an error: a misspelled key that was quietly ignored would leave a
// setting an operator believes they configured silently doing nothing.
func Parse(data []byte, path string) (*File, error) {
	var f File

	dec := yaml.NewDecoder(bytes.NewReader(data))
	dec.KnownFields(true)
	// io.EOF is what an empty document decodes to. It is swallowed so the
	// failure is the specific "no applications declared" below rather than a
	// bare "EOF".
	if err := dec.Decode(&f); err != nil && !errors.Is(err, io.EOF) {
		return nil, fmt.Errorf("%s: %w", path, err)
	}
	// The decoder drops a null entry, so a list of blank entries — `[~]`, or
	// one cut off after its first dash — comes out as empty as `[]`, and it
	// reads only the first document. Neither is a declaration of none, so an
	// empty list is kept only when declaresNone says the file is one.
	if f.Applications != nil && len(f.Applications) == 0 && !declaresNone(data) {
		f.Applications = nil
	}

	f.Path = path
	f.applyDefaults()
	if err := f.validate(); err != nil {
		return nil, fmt.Errorf("%s: %w", path, err)
	}
	return &f, nil
}

// declaresNone reports whether data, which has already decoded to an empty list
// of applications, is a single document whose list has no entries at all.
func declaresNone(data []byte) bool {
	dec := yaml.NewDecoder(bytes.NewReader(data))
	var doc struct {
		Applications yaml.Node `yaml:"applications"`
	}
	if err := dec.Decode(&doc); err != nil || len(doc.Applications.Content) != 0 {
		return false
	}
	return errors.Is(dec.Decode(&yaml.Node{}), io.EOF)
}

func (f *File) applyDefaults() {
	for i := range f.Applications {
		app := &f.Applications[i]
		if app.DriftDetection == "" {
			app.DriftDetection = application.DriftManifest
			// Except for the controller's own application, which is defaulted to
			// live and refused anything else below. Without the running-spec
			// comparison a self-update Swarm rolled back is invisible: the plan
			// reads unchanged, because the release record already names the
			// revision that failed, and nothing else looks at what is actually
			// running.
			if app.Self {
				app.DriftDetection = application.DriftLive
			}
		}
		// A chart or compose source that names no release installs one named
		// after the application. See ChartSource.Release for why that is the
		// default; what matters here is that it is resolved once, before
		// validation, so that the duplicate check below, the API, the CLI and
		// the synthesised release file all see the name that will reach the
		// swarm rather than each deriving it again.
		//
		// An application whose name is empty or malformed is refused by
		// validateApplication for its name a moment later, which is the error
		// worth reporting; whatever this copied never reaches a swarm. Nothing
		// else is needed to keep a defaulted release name legal — the charset an
		// application name is held to is a subset of the engine's release-name
		// charset.
		if c := app.Source.Chart; c != nil && c.Release == "" {
			c.Release = app.Name
		}
		if c := app.Source.Compose; c != nil && c.Release == "" {
			c.Release = app.Name
		}
	}
}

func (f *File) validate() error {
	if f.APIVersion != "" && f.APIVersion != "v1" {
		return fmt.Errorf("unsupported apiVersion '%s', want v1", f.APIVersion)
	}
	// Nil, not empty. An empty file, one with no applications key and one whose
	// list is null all leave the slice nil, and they are what a truncated or
	// emptied file looks like — loading one would stop every application, and
	// with prune delete them. `applications: []` decodes to an empty slice and
	// says "none" on purpose, so it loads.
	if f.Applications == nil {
		return errors.New("no applications declared; write 'applications: []' to run none")
	}

	set := newSetCheck()
	for i, app := range f.Applications {
		if err := validateApplication(app); err != nil {
			return fmt.Errorf("applications[%d]: %w", i, err)
		}
		if err := set.add("", i, app); err != nil {
			return err
		}
	}
	return nil
}

// Document is one file of an app set split across several: its name within the
// set, which its errors are reported against, and its content.
type Document struct {
	Name string
	Data []byte
}

// ParseSet validates an app set split across several files, each of them a whole
// applications file declaring zero or more applications. The set is their
// applications in the order given. Path names the set: it prefixes every error
// and becomes the File's Path.
//
// Each file is held to everything Parse holds one to, under its own name. The
// rules that span a set — a name used twice, two applications both self, one
// chart release claimed twice — then run over all of them, because two files
// that are each valid alone can still be a set that cannot be obeyed, and those
// errors name both files.
func ParseSet(docs []Document, path string) (*File, error) {
	// No files is not a declaration of none, for the reason validate gives: it is
	// what an emptied directory looks like.
	if len(docs) == 0 {
		return nil, fmt.Errorf("%s: no applications declared; write 'applications: []' to run none", path)
	}
	// Not nil, even when every file declares none: each one said so on purpose.
	f := &File{Path: path, Applications: []application.Spec{}}
	set := newSetCheck()
	for _, doc := range docs {
		part, err := Parse(doc.Data, doc.Name)
		if err != nil {
			return nil, fmt.Errorf("%s: %w", path, err)
		}
		for i, app := range part.Applications {
			if err := set.add(doc.Name, i, app); err != nil {
				return nil, fmt.Errorf("%s: %w", path, err)
			}
		}
		f.Applications = append(f.Applications, part.Applications...)
	}
	return f, nil
}

// setCheck holds the rules that span a set rather than one application. They
// are the only ones that need every file of a set split across several, so each
// application carries the file it was declared in — empty for a set that is one
// file, whose errors name no file and read as they always have.
type setCheck struct {
	// seen is the file each name was declared in.
	seen map[string]string
	// Keyed by the release name in lower case: Swarm compares the names a stack
	// deploy creates without regard to case, so two releases differing only in
	// case collide wherever the names they scope match, and on their release
	// records.
	claimed  map[string]claim
	selfApp  string
	selfFile string
}

func newSetCheck() *setCheck {
	return &setCheck{seen: map[string]string{}, claimed: map[string]claim{}}
}

// add checks the application at index i of file against everything added
// before it.
func (s *setCheck) add(file string, i int, app application.Spec) error {
	at := fmt.Sprintf("applications[%d]", i)
	if file != "" {
		at = file + ": " + at
	}

	if other, dup := s.seen[app.Name]; dup {
		if other != "" {
			return fmt.Errorf("%s: duplicate application name '%s', also declared in %s", at, app.Name, other)
		}
		return fmt.Errorf("%s: duplicate application name '%s'", at, app.Name)
	}
	s.seen[app.Name] = file

	// One controller runs as one stack, so two applications claiming to be
	// it is a file that cannot be obeyed either way round. Named rather than
	// resolved by order: whichever this took, the other would deploy the
	// controller's chart as an ordinary release and be refused for mounting
	// the controller's secrets, which reads like a different bug.
	if app.Self {
		if s.selfApp != "" {
			return fmt.Errorf("%s: '%s'%s and '%s' both declare self, and this controller runs as one stack", at, s.selfApp, inFile(s.selfFile), app.Name)
		}
		s.selfApp, s.selfFile = app.Name, file
	}

	// Two applications may not claim one release. A release name is the
	// Swarm stack namespace, so a shared one is a shared stack: each
	// application deploys its own manifest over the other's on every
	// interval, and each takes the owner stamp from the other as it goes —
	// after which the one that stops declaring the release reads it as its
	// own orphan and, with pruneVolumes, takes the data too.
	//
	// Only chart and compose sources are visible from here: what a
	// releaseFile declares is in a repository this has not fetched. The
	// reconciler holds the other half — it refuses to delete a release
	// another application in the set declares — but this is the half with an
	// operator present to fix it, which is where a name collision belongs.
	if release := app.Source.Release(); release != "" {
		key := strings.ToLower(release)
		if other, taken := s.claimed[key]; taken {
			if other.release != release {
				return fmt.Errorf("%s: '%s'%s and '%s' declare the releases '%s' and '%s', which differ only in case, and Swarm compares the names a stack creates without regard to case, so they would collide on their release records and wherever the names they scope match", at, other.app, inFile(other.file), app.Name, other.release, release)
			}
			return fmt.Errorf("%s: '%s'%s and '%s' both declare the release '%s', and a release name is the Swarm stack namespace, so they would share one stack", at, other.app, inFile(other.file), app.Name, release)
		}
		s.claimed[key] = claim{app: app.Name, release: release, file: file}
	}
	return nil
}

// inFile names the file an application was declared in, for a set split across
// several. A set that is one file names none.
func inFile(file string) string {
	if file == "" {
		return ""
	}
	return " in " + file
}

// claim is the application holding a release name, that name as it wrote it,
// and the file it wrote it in.
type claim struct{ app, release, file string }

func validateApplication(app application.Spec) error {
	if app.Name == "" {
		return errors.New("name is required")
	}
	if !nameRE.MatchString(app.Name) {
		return fmt.Errorf("invalid name '%s': lowercase letters, digits, dot, dash and underscore only, starting with a letter or digit", app.Name)
	}
	if !app.DriftDetection.Valid() {
		return fmt.Errorf("'%s': unsupported driftDetection '%s', this build implements '%s' and '%s'",
			app.Name, app.DriftDetection, application.DriftManifest, application.DriftLive)
	}
	if app.RegistryAuth != "" && !secretNameRE.MatchString(app.RegistryAuth) {
		return fmt.Errorf("'%s': invalid registryAuth '%s': it names a Docker secret, so letters, digits, dot, dash and underscore only", app.Name, app.RegistryAuth)
	}
	if err := validateAllow(app.Allow); err != nil {
		return fmt.Errorf("'%s': %w", app.Name, err)
	}
	if err := validateSource(app.Source); err != nil {
		return fmt.Errorf("'%s': %w", app.Name, err)
	}
	if err := validateSelf(app); err != nil {
		return fmt.Errorf("'%s': %w", app.Name, err)
	}
	// A takeover is consent the app set gives to a stack it can name. A release
	// file names its releases itself, in the repository the application points
	// at, so `adopt` there would let whoever writes that file name a release after
	// any unrecorded stack on the swarm and take it over.
	if app.Adopt && app.Source.Release() == "" {
		return fmt.Errorf("'%s': adopt needs a chart or compose source: a releaseFile's release names are its repository's choice, not the app set's", app.Name)
	}
	if app.SyncPolicy.Interval < 0 || app.SyncPolicy.Timeout < 0 {
		return fmt.Errorf("'%s': syncPolicy interval and timeout cannot be negative", app.Name)
	}
	// Nil is "not set", which means the default; only a number written down can
	// be wrong. An explicit 0 is legal and means keep every revision.
	if app.SyncPolicy.HistoryMax != nil && *app.SyncPolicy.HistoryMax < 0 {
		return fmt.Errorf("'%s': syncPolicy historyMax cannot be negative", app.Name)
	}
	// Refused rather than ignored. Obeying half of a destructive instruction is
	// the wrong failure mode in both directions: taken as "prune with volumes"
	// it deletes data nobody asked to lose, and taken as "prune nothing" it
	// leaves an operator believing cleanup is on when it is not.
	if app.SyncPolicy.PruneVolumes && !app.SyncPolicy.Prune {
		return fmt.Errorf("'%s': syncPolicy pruneVolumes means nothing without prune", app.Name)
	}
	// pruneFirst orders both prunes — the release sweep and the resource sweep —
	// so either gate gives it something to order. pruneResources needs no gate of
	// its own: it is a sibling of prune rather than an extension of it.
	if app.SyncPolicy.PruneFirst && !app.SyncPolicy.Prune && !app.SyncPolicy.PruneResources {
		return fmt.Errorf("'%s': syncPolicy pruneFirst means nothing without prune or pruneResources", app.Name)
	}
	return nil
}

// validateSelf holds the controller's own application to what a file can be held
// to.
//
// Two rules, and neither is the important one. The important rule is that the
// release name must be the stack namespace this controller was deployed under,
// and nothing here can check it: that name is a label on the controller's own
// service, so it takes a daemon to read, and the backend refuses a mismatch at
// deploy time naming both values (swarmcli-cd#235). What is left is the pair
// that would otherwise produce a confusing refusal much later.
//
// A release file is several releases and cannot be the one the controller runs
// as. It would be planned, rendered and deployed as an ordinary set of releases,
// and whichever of them mounted the admin token would be refused for mounting
// the controller's secrets — an error about a chart, for a mistake in the source
// type.
//
// And live drift is required rather than merely defaulted, because an operator
// who writes `manifest` down means it. Under manifest a self-update that Swarm
// rolled back leaves the release record naming the revision that failed and the
// plan therefore reading unchanged, so the controller reports itself synced
// while running the previous image, for ever.
func validateSelf(app application.Spec) error {
	if !app.Self {
		return nil
	}
	if app.Source.Compose != nil {
		return errors.New("self needs a chart source: the controller's own stack is not deployed from a compose file")
	}
	if app.Source.Chart == nil {
		return errors.New("self needs a chart source: a releaseFile application is several releases and cannot be the single stack this controller runs as")
	}
	if app.DriftDetection != application.DriftLive {
		return fmt.Errorf("self needs driftDetection '%s', not '%s': without it a self-update the swarm rolled back is invisible, because the release record already names the revision that failed and the plan reads unchanged",
			application.DriftLive, app.DriftDetection)
	}
	return nil
}

// validateAllow holds an application's allowlist to the shapes that can match
// anything, so that an entry which will never permit what its author meant is a
// startup failure rather than a refused deploy weeks later.
//
// A host path is held to being absolute and already clean. Absolute because it
// names a path on whichever node runs the task and there is nothing else for a
// relative one to be resolved against; clean because the comparison cleans the
// bind source but reports the entry as written, and "/srv/app/" silently
// permitting "/srv/app" is the kind of near-miss that teaches an operator the
// wrong rule. Both are one edit to fix and the message says which.
//
// Nothing here can tell whether an entry names something that exists, or
// something the operator should not have granted. It is a charset and a shape,
// not a policy: the policy is the operator's, which is the whole point of the
// field.
func validateAllow(a application.Allow) error {
	for i, p := range a.HostPaths {
		switch {
		case p == "":
			return fmt.Errorf("allow.hostPaths[%d] is empty", i)
		case !path.IsAbs(p):
			return fmt.Errorf("allow.hostPaths[%d] '%s' must be absolute: it names a path on whichever node runs the task, so there is nothing for a relative one to resolve against", i, p)
		case path.Clean(p) != p:
			return fmt.Errorf("allow.hostPaths[%d] '%s' is not written in its simplest form; use '%s'", i, p, path.Clean(p))
		}
	}
	for _, kind := range []struct {
		field string
		names []string
	}{
		{"allow.secrets", a.Secrets},
		{"allow.configs", a.Configs},
		{"allow.volumes", a.Volumes},
		{"allow.networks", a.Networks},
	} {
		for i, name := range kind.names {
			// A cluster mount may name a whole CSI volume group rather than one
			// volume, as "group:<name>", and is permitted by that same string.
			if kind.field == "allow.volumes" {
				name = strings.TrimPrefix(name, "group:")
			}
			if !allowNameRE.MatchString(name) {
				return fmt.Errorf("%s[%d]: invalid name '%s': it is compared against a name on the swarm, so letters, digits, dot, dash and underscore only, starting with a letter or digit", kind.field, i, name)
			}
		}
	}
	return nil
}

func validateSource(src application.Source) error {
	if src.RepoURL == "" {
		return errors.New("source.repoURL is required")
	}
	if src.Revision == "" {
		return errors.New("source.revision is required: an unpinned source would deploy whatever the default branch happens to be")
	}

	var set []string
	if src.ReleaseFile != "" {
		set = append(set, "releaseFile")
	}
	if src.Chart != nil {
		set = append(set, "chart")
	}
	if src.Compose != nil {
		set = append(set, "compose")
	}
	switch {
	case len(set) > 1:
		return fmt.Errorf("source sets more than one of releaseFile, chart and compose (%s), so which source type is meant is ambiguous", strings.Join(set, ", "))
	case src.ReleaseFile != "":
		return repoPath("source.releaseFile", src.ReleaseFile)
	case src.Chart != nil:
		return validateChart(*src.Chart)
	case src.Compose != nil:
		return repoPath("source.compose.path", src.Compose.Path)
	default:
		return errors.New("source needs one of releaseFile, chart or compose")
	}
}

// validateChart holds a chart source to the rules the engine's own parser
// applies, so that a set fails to load rather than failing to deploy.
//
// It does not check that a release name is present: applyDefaults has filled it
// from the application's name, and an application with no usable name has
// already been refused for that.
func validateChart(c application.ChartSource) error {
	switch {
	case c.Path != "" && c.Ref != "":
		return errors.New("source.chart has both path and ref, so which chart is meant is ambiguous")

	case c.Path != "":
		// The chart's own Chart.yaml carries its version, so selecting one
		// here would be a second answer to a settled question. The chart
		// engine rejects the same combination.
		if c.Version != "" {
			return errors.New("source.chart.version cannot be set with a path: the chart's Chart.yaml is its version")
		}
		if err := repoPath("source.chart.path", c.Path); err != nil {
			return err
		}

	case c.Ref != "":
		// A floating pin would silently upgrade production on the next
		// reconcile, which is the failure this whole controller exists to
		// prevent. The chart engine requires it for the same reason.
		if c.Version == "" {
			return errors.New("source.chart.version is required with a ref: an unpinned chart would silently upgrade on the next reconcile")
		}
		if !strings.Contains(c.Ref, "/") {
			return fmt.Errorf("invalid source.chart.ref '%s', want repository/chart", c.Ref)
		}
		if len(c.Repositories) == 0 {
			return fmt.Errorf("source.chart.ref '%s' needs source.chart.repositories to resolve it", c.Ref)
		}

	default:
		return errors.New("source.chart needs one of path or ref")
	}

	for i, r := range c.Repositories {
		if r.Name == "" || r.URL == "" {
			return fmt.Errorf("source.chart.repositories[%d] needs both name and url", i)
		}
		// The name becomes a filesystem path in the chart engine, so it is held
		// to a charset rather than only to being non-empty. Package source runs
		// the same check over a release file's own repositories, which never
		// pass through here.
		if !application.ValidRepositoryName(r.Name) {
			return fmt.Errorf("source.chart.repositories[%d]: invalid name '%s': it becomes a file in the chart cache, so letters, digits, dot, dash and underscore only, starting with a letter or digit", i, r.Name)
		}
	}
	for i, v := range c.Values {
		if err := repoPath(fmt.Sprintf("source.chart.values[%d]", i), v); err != nil {
			return err
		}
	}
	return nil
}

// repoPath rejects anything that does not stay inside the checkout. The paths
// in this file are operator-supplied, but they are resolved against a working
// tree, and a path escaping it would read whatever the controller can — which,
// for a process holding the docker socket, is everything.
func repoPath(field, p string) error {
	if p == "" {
		return fmt.Errorf("%s is required", field)
	}
	if path.IsAbs(p) {
		return fmt.Errorf("%s '%s' must be relative to the repository root", field, p)
	}
	clean := path.Clean(p)
	if clean == ".." || strings.HasPrefix(clean, "../") {
		return fmt.Errorf("%s '%s' escapes the repository", field, p)
	}
	return nil
}
