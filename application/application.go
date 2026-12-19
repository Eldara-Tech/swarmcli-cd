// SPDX-License-Identifier: Apache-2.0
// Copyright © 2026 Eldara Tech

// Package application defines the Application spec, its observed status, and
// the JSON both serialise to. It is the wire contract shared by the config
// loader, the reconciler, the HTTP API and the CLI.
//
// Per D3 the API is designed UI-first, and these types are that design: a
// shape that is awkward to render is a bug here rather than in a handler.
//
// The package is deliberately top-level rather than internal. Per D6 a private
// companion repository imports this one, and Go's internal rule is per-module,
// so anything the companion touches cannot live under internal/ — the same
// reason Eldara-Tech/swarmcli has no internal/ directory at all.
//
// It depends on nothing but the standard library and a YAML decoder: not on
// Docker, not on the reconciler, not on the CE charts package. The types that
// mirror charts concepts are re-expressed here so that the API's shape does
// not move when CE's does.
package application

import (
	"path"
	"regexp"
	"strings"
	"time"
)

// Spec is what an operator declares in applications.yaml. It is read-only over
// the API: the file is the only source of truth, whether it is mounted at
// deploy time or committed to git, and the API serves it rather than owning it.
type Spec struct {
	Name   string `json:"name" yaml:"name"`
	Source Source `json:"source" yaml:"source"`

	// RegistryAuth names a Docker secret holding a docker config.json
	// ({"auths":{...}}). The controller uses only this application's secret to
	// authenticate the pulls its images need, so one application cannot pull
	// another's private images even though both credentials are mounted in the
	// same controller. Empty means the application's images are public.
	//
	// It is a secret name, not a path: the controller reads it from the default
	// mount /run/secrets/<name>, so the secret must be mounted there — the
	// short form `secrets: [<name>]` in stack.yml does exactly that.
	RegistryAuth string `json:"registryAuth,omitempty" yaml:"registryAuth,omitempty"`

	// Self marks the one application that deploys the stack this controller
	// itself runs as, so that upgrading the controller is a commit like every
	// other deployment's rather than a `docker stack deploy` somebody has to
	// remember.
	//
	// It is the highest privilege this file grants. Every other application is
	// refused the controller's own secrets, configs, volume and networks
	// whatever Allow says; the one marked here is not, because for it those are
	// the release's own — the release namespace *is* the controller's namespace,
	// and what hides that is only that a cluster-global secret carries no
	// namespace prefix to say so. Marking an application whose chart is not this
	// controller's therefore hands that chart the admin token, which is
	// root-equivalent on the swarm. That is not a new boundary — Allow.HostPaths
	// can already grant the docker socket, and the app set has always been
	// root-equivalent for that reason — but it is a sharper one, and it is the
	// reason this is a field of Spec and not something a chart can ask for.
	//
	// What a file can say about it is checked by the config loader: at most one
	// application, a chart source rather than a release file, and live drift.
	// The rest cannot be: the release name has to be the stack namespace the
	// controller was actually deployed under, which only a backend holding a
	// daemon can answer, so it is refused at deploy time instead. That half, and
	// everything the guards above do about this field, is swarmcli-cd#235.
	Self bool `json:"self,omitempty" yaml:"self,omitempty"`

	// Adopt lets this application's releases take over, in place, a stack that
	// is already running under their namespace and that this controller holds no
	// release record for — one put there by `docker stack deploy`, by another
	// GitOps tool, or by hand. Without it that deploy is refused, and the remedy
	// is to remove the stack and let the controller install it, which is an
	// outage for anything stateful.
	//
	// Only a chart or compose source may say it, which the config loader
	// enforces: a release file names its releases in the repository, where the
	// app set cannot see which stacks it would be consenting to.
	//
	// It is consent to one takeover rather than a standing exemption: the first
	// deploy writes the release record, and from then on the release is the
	// controller's like any other and this changes nothing. It lifts no other
	// refusal — the controller's own stack, its secrets, a release another
	// application claims — and it is no new privilege: Allow.HostPaths can already
	// grant the docker socket.
	Adopt bool `json:"adopt,omitempty" yaml:"adopt,omitempty"`

	// Allow is what this application's charts may reach outside the releases
	// they install. Absent means nothing, which is the safe reading of a field
	// nobody wrote.
	Allow Allow `json:"allow" yaml:"allow,omitempty"`

	Destination    Destination    `json:"destination" yaml:"destination"`
	SyncPolicy     SyncPolicy     `json:"syncPolicy" yaml:"syncPolicy"`
	DriftDetection DriftDetection `json:"driftDetection" yaml:"driftDetection"`
}

// Source locates the desired state in git. Exactly one of ReleaseFile, Chart
// and Compose is set, and which one is present is the source type — a separate
// discriminator field would be a second thing to keep consistent with it.
type Source struct {
	RepoURL  string `json:"repoURL" yaml:"repoURL"`
	Revision string `json:"revision" yaml:"revision"` // branch, tag or SHA, as written

	ReleaseFile string         `json:"releaseFile,omitempty" yaml:"releaseFile,omitempty"` // path within the repo
	Chart       *ChartSource   `json:"chart,omitempty" yaml:"chart,omitempty"`
	Compose     *ComposeSource `json:"compose,omitempty" yaml:"compose,omitempty"`
}

// Release is the one release a chart or compose source installs, and "" for a
// releaseFile source, whose releases are in a file this has not read.
func (s Source) Release() string {
	switch {
	case s.Chart != nil:
		return s.Chart.Release
	case s.Compose != nil:
		return s.Compose.Release
	}
	return ""
}

// ComposeSource is a plain compose file — what `docker stack deploy -c` takes —
// deployed as it stands. It is the source a stack written for that command, or
// for a controller that runs it, arrives with: no chart, no values, no
// templating. Package source wraps the file as a chart whose one template prints
// it unchanged, so it is planned, recorded, diffed and pruned exactly as a chart
// release is.
//
// It is not interpolated. `docker stack deploy` fills $VAR and ${VAR} from the
// environment of whoever runs it; here that would be the controller's, an input
// no commit shows, so a value that would interpolate is refused and `$$` is the
// way to write a literal `$`.
type ComposeSource struct {
	// Release is the release name, and so the Swarm stack namespace, exactly
	// as ChartSource.Release is — including its default, the application's
	// name, which the config loader resolves.
	Release string `json:"release" yaml:"release"`
	Path    string `json:"path" yaml:"path"` // the compose file within the repo
}

// ChartSource is the "one application, one chart" case that does not deserve a
// release file in the repository. Its rules are the ones charts itself
// enforces: Version is required for a repository reference and forbidden for a
// path, because a floating pin would silently upgrade production on the next
// reconcile.
type ChartSource struct {
	// Release is the release name to install as, and a release name *is* the
	// Swarm stack namespace — so this, and not the application's Name, is what
	// `docker stack ls` shows. The two are separate on purpose: a releaseFile
	// application installs several releases under one name, so the application
	// cannot be the release.
	//
	// Empty means the application's name. That is Argo CD's default for
	// `source.helm.releaseName`, which is the reflex an operator arrives with
	// (#139), and it is the one choice that cannot collide: application names
	// are unique within an app set, so a set that never writes this down can
	// never have two applications claiming one namespace.
	//
	// The config loader resolves the default, so by the time a spec is served,
	// planned or synthesised this holds the name that will reach the swarm.
	// Deriving it again anywhere downstream would be a second copy of the rule.
	Release      string           `json:"release" yaml:"release"`
	Path         string           `json:"path,omitempty" yaml:"path,omitempty"` // chart directory within the repo
	Ref          string           `json:"ref,omitempty" yaml:"ref,omitempty"`   // repo/chart
	Version      string           `json:"version,omitempty" yaml:"version,omitempty"`
	Values       []string         `json:"values,omitempty" yaml:"values,omitempty"` // paths within the repo
	Repositories []RepositorySpec `json:"repositories,omitempty" yaml:"repositories,omitempty"`
}

// RepositorySpec names a chart repository a ChartSource resolves Ref against.
type RepositorySpec struct {
	Name string `json:"name" yaml:"name"`
	URL  string `json:"url" yaml:"url"`
}

// repoNameRE is the charset a chart repository name is held to: no separator,
// and a leading dot — hence ".." — rejected.
var repoNameRE = regexp.MustCompile(`^[a-zA-Z0-9][a-zA-Z0-9._-]*$`)

// ValidRepositoryName reports whether a chart repository may be called name.
//
// Declaring a name is not all it does. The chart engine builds its cache file
// by concatenating the name into "index-<name>.yaml" and joining that onto its
// store directory, so the name is a path component before it is an identifier.
// The concatenation is what makes it dangerous: "index-.." is an ordinary
// segment, so Join's Clean does not neutralise a traversal, it only costs one
// extra "../" — and a name that escapes writes attacker-chosen YAML wherever a
// process holding the docker socket can reach, up to and including the app set
// naming every repository the controller then deploys from.
//
// It lives here, in the wire contract, rather than in the config loader,
// because a name reaches the engine by two routes and only one of them is the
// operator's file: a release file committed to a tenant's repository carries
// repositories of its own, and package source checks those on the way past.
// Two copies of this charset that drifted apart would leave one route open,
// which is the whole of #100.
//
// The engine validates the name itself since Eldara-Tech/swarmcli#531, so the
// traversal above is no longer open at the pin this module carries. This is kept
// as the outer of two checks rather than deleted: it is stricter — the engine
// permits a leading '.', '-' or '_' — and it is the one this repository owns,
// which is what makes the guarantee independent of a version in go.mod.
func ValidRepositoryName(name string) bool { return repoNameRE.MatchString(name) }

// Allow is what an operator permits one application's charts to reach outside
// the releases they install: paths on the nodes those releases run on, and the
// cluster-global names of resources some other stack owns.
//
// # An allowlist, and why it is not a denylist
//
// Anything not named here is refused. The other direction leaves whatever
// nobody thought of permitted, and the family of holes swarmcli-cd#103 closed —
// a bind of the docker socket, a mount of the controller's own volume, a join of
// its network — was "nobody thought of it" in each case until somebody did. The
// compose language keeps growing and the swarm's namespace of names is shared by
// every tenant on it, so the set of things worth forbidding is not one anybody
// can finish enumerating; the set an application actually needs is.
//
// # Why it lives in the app set
//
// The app-set repository is root-equivalent and is meant to be protected as
// such, separately from any application's own chart repository, "so that being
// able to change an app's chart is not the same permission as being able to add
// an app" (docs/configuration.md). A chart author who could widen their own
// permissions — a field in a release file, a value in a chart — would collapse
// those two into one, which is the boundary the whole design rests on. So this
// is a field of Spec and there is deliberately no equivalent anywhere a chart
// can write.
//
// # What it cannot say
//
// It cannot name the controller's own secrets, configs, volume or network, or
// the chart engine's release records. Those are refused before this is consulted
// (backend.rejectForbiddenResources), and no entry here changes that. The one
// application that may reach them is the one marked Self, and it reaches them by
// being the controller's own release rather than by being permitted anything —
// there is deliberately no way to write that permission down here. Permitting
// one would not be an operator granting an application something of the
// operator's; it would be handing the chart author the controller's own
// credentials and, with them, the app set — the boundary above, approached from
// the other side. An operator who wants an application on the controller's
// network attaches the controller to a shared network instead, which is a
// topology decision and was never refused.
type Allow struct {
	// HostPaths are the paths on a node that this application's charts may bind.
	//
	// A listed path permits itself and everything under it, because that is what
	// a bind of a directory already is: a container given /srv/app has
	// /srv/app/data. So "/var/run" grants the docker socket and "/" grants the
	// node, both of which are the operator having said so.
	//
	// This is the one entry that gives a capability back rather than only
	// narrowing one. A bind of /var/run/docker.sock is what Traefik's swarm
	// provider, a Portainer agent and an autoheal sidecar *are*, and #103 had to
	// refuse all three flat because there was nowhere to say otherwise.
	HostPaths []string `json:"hostPaths,omitempty" yaml:"hostPaths,omitempty"`

	// Secrets are the Docker secrets a chart may reference without declaring.
	Secrets []string `json:"secrets,omitempty" yaml:"secrets,omitempty"`
	// Configs are the Docker configs a chart may reference without declaring.
	Configs []string `json:"configs,omitempty" yaml:"configs,omitempty"`
	// Volumes are the named volumes a chart may mount that are not its own, and
	// those of its own it gives a driver other than local or non-empty driver_opts.
	Volumes []string `json:"volumes,omitempty" yaml:"volumes,omitempty"`
	// Networks are the networks a chart may join that it does not create.
	Networks []string `json:"networks,omitempty" yaml:"networks,omitempty"`
}

// PermitsPath reports whether source is a host path this application's charts
// may bind.
//
// Containment rather than equality, in one direction only: a listed path permits
// everything under it, and nothing above it. Permitting /srv/app therefore does
// not permit /srv or /, which contain it — the entry an operator wrote is a
// ceiling, not a hint.
//
// Lexical, and on the path package rather than path/filepath deliberately: the
// string names a filesystem on whichever node runs the task, which is the one
// filesystem this controller cannot read, so there is no symlink to resolve and
// no separator but "/" that could apply. Clean folds "..", doubled separators
// and a trailing slash, which is the whole of what a manifest can vary without
// naming somewhere else.
//
// It takes an absolute source, which is what the caller has already established:
// a relative bind source is refused before this, because it has no referent at
// all rather than an impermissible one.
func (a Allow) PermitsPath(source string) bool {
	clean := path.Clean(source)
	for _, allowed := range a.HostPaths {
		root := path.Clean(allowed)
		if root == "/" || clean == root || strings.HasPrefix(clean, root+"/") {
			return true
		}
	}
	return false
}

// Destination names the swarm, resolved through the SwarmRegistry seam. Empty
// means the local swarm, which is the only one Phase 1 can resolve.
type Destination struct {
	Swarm string `json:"swarm,omitempty" yaml:"swarm,omitempty"`
}

// MinInterval is the floor under syncPolicy.interval.
//
// A tick is a git fetch, a full render of every release the application
// declares, and a read of that application's release records off the swarm.
// Below this the controller spends its time asking rather than doing, and one
// application can starve every other — the app set is reconciled from git, so
// the number is not necessarily written by whoever runs the controller.
//
// Ten seconds rather than something rounder: it is far enough below the
// three-minute default to leave a demo or a tight feedback loop room, and far
// enough above zero that the pathological case is bounded. It is a floor, not a
// default; an application that asks for less is clamped to it and told so.
const MinInterval = 10 * time.Second

// SyncPolicy governs when and how a plan is applied. Wait, Timeout and
// HistoryMax map onto charts.InstallOptions; Interval overrides the
// controller-wide poll interval for one application.
type SyncPolicy struct {
	Automated bool     `json:"automated" yaml:"automated"`
	Interval  Duration `json:"interval,omitempty" yaml:"interval,omitempty"`
	Wait      bool     `json:"wait,omitempty" yaml:"wait,omitempty"`
	Timeout   Duration `json:"timeout,omitempty" yaml:"timeout,omitempty"`

	// HistoryMax bounds a release's stored revision history: the newest N are
	// kept and the rest deleted after a deploy that succeeded. Absent means
	// DefaultHistoryMax; an explicit 0 means keep every revision, which is the
	// chart engine's own reading of the number.
	//
	// A pointer for exactly that reason. "Not set" and "set to keep all" have to
	// stay different answers, and they were the same one — zero — while the
	// default was to keep all, which is how a controller ends up writing one
	// Docker config per deploy into a manager's raft log for ever. See Retention.
	HistoryMax *int `json:"historyMax,omitempty" yaml:"historyMax,omitempty"`

	// Prune deletes the resources of a release this application used to declare
	// and no longer does. Off by default: reporting an orphan is safe and
	// deleting one is not, so it is a deliberate choice per application.
	//
	// It governs only this application's own releases — those carrying its
	// owner stamp. A release another application or the command line installed
	// is unmanaged here and is never touched, whatever this says.
	//
	// Not to be confused with HistoryMax, which prunes an individual release's
	// revision history rather than the release itself. Two senses of the word,
	// one of which is the chart engine's; see the prune package.
	Prune bool `json:"prune,omitempty" yaml:"prune,omitempty"`

	// PruneVolumes extends Prune to the named volumes of what it deletes, and
	// means nothing without it — a config declaring one and not the other is
	// refused rather than half-obeyed.
	//
	// Separate from Prune because it is the one irreversible part. Everything
	// else prune removes can be recreated from git on the next reconcile; the
	// data in a volume cannot be recreated from anything.
	PruneVolumes bool `json:"pruneVolumes,omitempty" yaml:"pruneVolumes,omitempty"`

	// PruneResources deletes a service, network, config or secret that this
	// application's own chart used to declare and no longer does. Off by
	// default, for the same reason as Prune.
	//
	// It is a sibling of Prune rather than an extension of it, and deliberately
	// does not require it: Prune decides what happens to a whole release the
	// application stopped declaring, this decides what happens inside a release
	// it still declares, and an operator may reasonably want the second without
	// the first. Applying deletes nothing, so without this a resource dropped
	// from a template stays until somebody removes it by hand.
	//
	// One consent covers all four kinds because it is one statement: this
	// chart is authoritative about what exists in its own release. Configs and
	// secrets are the ones that accumulate fastest — they are immutable, so a
	// chart that hashes content into the name as the applier tells it to
	// strands the previous copy on every value change, not only when a
	// declaration is removed.
	//
	// A resource is deleted only when the swarm, git and this controller's own
	// records all agree: it carries the release's stack namespace label, the
	// rendered manifest does not declare it, and a revision this controller
	// stamped for this application did. The namespace label alone is not
	// evidence — anything can carry it — which is why the third clause exists.
	// See the prune package.
	//
	// Volumes are never included, and neither are the external networks
	// swarmcli auto-created for a release: both are reported and left in place.
	PruneResources bool `json:"pruneResources,omitempty" yaml:"pruneResources,omitempty"`

	// PruneFirst deletes before installing, instead of after.
	//
	// The default order applies and then prunes, so a failed apply leaves the
	// old release running rather than nothing at all. The cost is that a
	// renamed release briefly coexists with the name it replaced: the new name
	// is an install and the old one an orphan, and between the two steps both
	// are deployed.
	//
	// For a workload where two instances running at once is worse than none —
	// a blockchain validator that would double-sign and be slashed, a job
	// runner that must not process a queue twice — that trade is the wrong way
	// round. This inverts it: the departing release is deleted before its
	// replacement is installed, so they never overlap, and a failed apply
	// leaves a gap instead.
	//
	// It bounds the overlap this controller creates deliberately; it is not a
	// distributed lock. Nothing here can prevent two instances during a network
	// partition or a node recovering with stale state, so a workload that
	// cannot tolerate that at all needs an external guard — a remote signer
	// with an anti-slashing record, or a lease.
	//
	// Means nothing without Prune or PruneResources — it orders whichever of
	// them is on — and is refused rather than ignored.
	PruneFirst bool `json:"pruneFirst,omitempty" yaml:"pruneFirst,omitempty"`
}

// DefaultHistoryMax is how many revisions of each release are kept when an
// application does not say.
//
// Every revision is one Docker Config in the swarm's raft log carrying the whole
// rendered manifest, written by every deploy that changes anything. Left
// unbounded that is one of the two ways this controller can fill the disk of the
// manager it runs on — a chart whose render is not reproducible being the other,
// and the two compound: at the three-minute default such a chart writes some 480
// of them per release per day. Ten is Helm's own --history-max default and is far
// more than is ever read back; rollback context is the last few revisions, and
// the record of what was deployed when is git's.
const DefaultHistoryMax = 10

// Retention is how many revisions of each release to keep: what HistoryMax says,
// or DefaultHistoryMax when it says nothing. Zero — which only an explicit
// `historyMax: 0` produces — keeps every revision, as the chart engine reads it.
//
// It lives on the type rather than in the config loader's defaults so that every
// way a spec is built gets the same answer, including the ones that never pass
// through a file.
func (p SyncPolicy) Retention() int {
	if p.HistoryMax == nil {
		return DefaultHistoryMax
	}
	return *p.HistoryMax
}

// View is what every API read returns: the declared spec beside what the
// controller last observed. Keeping them separate is what lets applications
// become writable later without moving anything.
type View struct {
	Spec   Spec   `json:"spec"`
	Status Status `json:"status"`
}

// Status is one application as last observed. The list view renders it without
// Releases and the detail view renders it with. Releases is never legitimately
// empty once populated — charts rejects a release file declaring no releases —
// so its absence unambiguously means "not requested" rather than "none".
type Status struct {
	Sync   Sync   `json:"sync"`
	Health Health `json:"health"`

	// Drift is the live-drift rollup, and is nil for an application whose
	// driftDetection is manifest — the mode that does not ask the question. Nil
	// rather than an Unknown state so that a manifest-mode payload is exactly
	// what it was before this axis existed, and so that "not asked" and "asked,
	// could not tell" stay distinguishable.
	Drift *Drift `json:"drift,omitempty"`

	Releases   []ReleaseStatus `json:"releases,omitempty"`
	Error      string          `json:"error,omitempty"` // last reconcile error; not a failed sync
	ObservedAt time.Time       `json:"observedAt"`
}

// Sync answers "does the swarm match git".
//
// Revision is the commit the assessment was made against; LastSync.Revision is
// what was actually deployed. When the two differ there is a newer commit that
// has not been applied, which is a different condition from being OutOfSync,
// and a UI shows both.
//
// Subject is Revision's commit subject, and LastSync.Subject its own commit's:
// what a short SHA cannot tell an operator about either (#329).
type Sync struct {
	State    SyncState   `json:"state"`
	Revision string      `json:"revision,omitempty"` // resolved SHA, never a branch name
	Subject  string      `json:"subject,omitempty"`
	Summary  SyncSummary `json:"summary"`
	LastSync *SyncResult `json:"lastSync,omitempty"`

	// InProgress is the sync running now, absent when none is. It is set as
	// the apply starts and cleared as its outcome is recorded, and for as long
	// as the rollout takes it says what nothing else here can: that LastSync is
	// the sync before this one, and that State and the releases are the plan
	// this one is applying.
	//
	// Under syncPolicy.wait, or with a chart that rolls its peers out one at a
	// time, that is many minutes, and a status read during them used to show
	// the previous sync's outcome as though nothing were happening (#357).
	InProgress *SyncAttempt `json:"inProgress,omitempty"`
}

// SyncAttempt is a sync that has started and not finished: the commit it is
// applying and when it began.
type SyncAttempt struct {
	Revision  string    `json:"revision"`
	Subject   string    `json:"subject,omitempty"`
	StartedAt time.Time `json:"startedAt"`
}

// SyncSummary is the plan that made the state OutOfSync, counted by action.
//
// Install, Upgrade and Unchanged describe the plan; Drifted describes the
// verdict on top of it, and the two are deliberately not exclusive. A release
// the manifest leaves alone but whose running services were changed by hand is
// both Unchanged and Drifted — the plan really would do nothing to it, and it
// really does not match git.
type SyncSummary struct {
	Install   int `json:"install"`
	Upgrade   int `json:"upgrade"`
	Unchanged int `json:"unchanged"`
	// Drifted counts releases whose live services differ from the manifest,
	// under driftDetection: live. Omitted rather than zero when there is none,
	// unlike its three neighbours: a plan always has counts, whereas this
	// question is only asked in one mode, and omitting it keeps a manifest-mode
	// payload exactly what it was before this axis existed.
	Drifted int `json:"drifted,omitempty"`
	// Interrupted counts releases whose last sync stopped before it finished
	// with them. Omitted when zero, like Drifted.
	Interrupted int `json:"interrupted,omitempty"`
}

// SyncResult records the outcome of the last sync that was actually attempted.
type SyncResult struct {
	Revision   string    `json:"revision"`
	Subject    string    `json:"subject,omitempty"`
	StartedAt  time.Time `json:"startedAt"`
	FinishedAt time.Time `json:"finishedAt"`
	Succeeded  bool      `json:"succeeded"`
	Error      string    `json:"error,omitempty"`
}

// Health answers "is what is running actually working". It is a separate axis
// from Sync — a stack can be synced and degraded at once, and collapsing the
// two loses the distinction that makes the view useful. Services carries the
// counts a list row renders without descending into Releases.
type Health struct {
	State    HealthState   `json:"state"`
	Message  string        `json:"message,omitempty"`
	Services ServiceCounts `json:"services"`
}

// ServiceCounts is the "3/4" a list row shows.
type ServiceCounts struct {
	Healthy int `json:"healthy"`
	Total   int `json:"total"`
}

// ReleaseStatus is one release of one application.
type ReleaseStatus struct {
	Name     string          `json:"name"`
	Chart    string          `json:"chart"`
	Version  string          `json:"version"`
	Revision int             `json:"revision"` // charts revision number; 0 when never installed or unread; see docs/api.md
	Action   SyncAction      `json:"action"`
	Sync     SyncState       `json:"sync"`
	Health   Health          `json:"health"`
	Services []ServiceStatus `json:"services,omitempty"`
	Compat   *Compat         `json:"compat,omitempty"`

	// Wave is the release file's `wave:`, the group this release is applied in.
	// Releases are listed in wave order, every release in a wave converges before
	// the next wave starts, and a wave that does not converge stops the ones
	// after it — so this is how a reader tells which releases a stalled sync
	// never reached.
	//
	// Omitted when zero, which is both the default and "explicitly first"; there
	// is no unset wave to tell apart from wave 0. An application whose release
	// file declares no wave therefore serves exactly the payload it always has.
	Wave int `json:"wave,omitempty"`

	// Drift is what the live comparison found for this release, nil when it was
	// not asked for: manifest mode, or a release the plan would install or
	// upgrade (there is nothing settled to compare against).
	//
	// A backend that cannot read service specs is not one of those — the
	// application asked and cannot be answered, which is what Unknown is for, so
	// that reports a record rather than nothing (#201).
	Drift *ReleaseDrift `json:"drift,omitempty"`

	// Interrupted is the sync that stopped before it finished with this
	// release, nil when none did. The chart engine records a release before
	// rolling it out, so after a rollout that timed out the plan finds the
	// record current and calls the release unchanged while services after the
	// one that stalled still run the previous spec. This is what keeps it out
	// of sync until a sync redeploys it and finishes (#357).
	//
	// Held in memory, like LastSync: a controller restart forgets it.
	Interrupted *Interruption `json:"interrupted,omitempty"`

	// ResumeWaiting says this release has a rollout to finish and an automated
	// sync will not finish it yet, because not every service in it is running.
	// The engine holds back only the marked services that are up, so resuming
	// while a database peer is still down would restart the next peer with it
	// down. It resumes on its own once the release is healthy; a manual sync
	// resumes it now (#361).
	ResumeWaiting bool `json:"resumeWaiting,omitempty"`
}

// Drift is the live-drift rollup for a whole application.
//
// It is a separate axis from Sync in the same way Health is: Sync.State says
// the application does not match git, and this says the reason is that the
// swarm moved rather than that git did. Those need different actions from an
// operator — one is a commit to review, the other is a change nobody recorded.
type Drift struct {
	State DriftState `json:"state"`
	// Services counts the services that differ, across every release. It is the
	// number a list row shows without descending into Releases.
	Services int `json:"services"`
	// Resources counts the networks, configs and secrets a sync will delete,
	// across every release. Separate from Services because they are different
	// findings: a service here differs from what the repository declares,
	// whereas a resource here is one the repository has stopped declaring at
	// all.
	Resources int `json:"resources,omitempty"`
	// Message names the worst release, or says why the comparison could not be
	// made when State is Unknown.
	Message string `json:"message,omitempty"`
}

// ReleaseDrift is what the live comparison found for one release.
type ReleaseDrift struct {
	State    DriftState     `json:"state"`
	Services []ServiceDrift `json:"services,omitempty"`
	// Resources are the networks, configs and secrets a sync will delete:
	// carrying the release's namespace label, absent from the render, and
	// declared by a revision this controller stamped for this application.
	//
	// Every entry is an orphan by construction, which is why there is no
	// Orphaned field to set. Unlike a service, none of these kinds is compared
	// field by field — Swarm cannot update a network in place, and configs and
	// secrets are immutable — so a difference in one is already a manifest-level
	// difference and there is nothing else a resource entry could mean.
	Resources []ResourceDrift `json:"resources,omitempty"`
	// Message is why State is Unknown. A release whose live state could not be
	// read is not converged, so this is the only record that the question was
	// asked and went unanswered.
	Message string `json:"message,omitempty"`
}

// ResourceDrift is one network, config or secret a sync will delete.
//
// Name is namespace-scoped, as it is on the swarm — the name docker network ls
// or docker config ls shows, and what an operator would type to remove it by
// hand. Kind is needed because the three share one namespace of names and a
// name alone does not say what to look at.
type ResourceDrift struct {
	Kind ResourceKind `json:"kind"`
	Name string       `json:"name"`
}

// ResourceKind names the kind of a ResourceDrift entry.
type ResourceKind string

const (
	ResourceNetwork ResourceKind = "network"
	ResourceConfig  ResourceKind = "config"
	ResourceSecret  ResourceKind = "secret"
)

// ServiceDrift is one service that does not match.
//
// Name is namespace-scoped — "<release>_<service>", what `docker service ls`
// shows and what an operator would type. Descoping would be a guess for a
// service whose own name contains the separator, and there is no unscoped name
// at all for one the manifest does not declare.
type ServiceDrift struct {
	Name   string       `json:"name"`
	Reason DriftReason  `json:"reason"`
	Fields []FieldDrift `json:"fields,omitempty"`
	// Truncated counts the differences beyond those listed. A service whose
	// every field was rewritten would otherwise put an unbounded list into a
	// status payload served on every poll.
	Truncated int `json:"truncated,omitempty"`
	// Orphaned marks an Unexpected service this application provably installed
	// and no longer declares: a revision carrying its owner stamp declared it,
	// which the stack's namespace label alone could never establish. Read it as
	// "this goes on the next sync".
	//
	// Only ever set when SyncPolicy.PruneResources is on, because that is the
	// only case where the proof is worth computing. An unexpected service on an
	// application that has not enabled it carries no marker and is not a
	// candidate for anything — the same distinction charts.Plan draws between
	// an orphaned release and an unmanaged one.
	Orphaned bool `json:"orphaned,omitempty"`
	// Message is the daemon's own account of why a RolledBack service was
	// reverted, verbatim from the service's UpdateStatus ("update paused due to
	// failure or early termination of task …").
	//
	// Passed through rather than reworded: it names the task that failed, which
	// is the thread an operator pulls next, and this controller did not observe
	// the failure and has nothing to add to it. Empty for every other reason.
	Message string `json:"message,omitempty"`
}

// FieldDrift is one field that differs, rendered rather than typed: this
// package deliberately depends on nothing but the standard library, so a
// swarm.ServiceSpec value cannot appear here.
//
// Environment values are never rendered. What is running is whatever an
// operator set out of band, this is served to anyone with read scope, and an
// environment variable is exactly where a credential would be — so an env
// difference reports "set", "absent" or "differs" and never the value itself.
type FieldDrift struct {
	Field   string `json:"field"`
	Desired string `json:"desired"`
	Live    string `json:"live"`
}

// Compat is a chart's declared swarmcliVersion verdict. Planning records it
// and never enforces it, so an unattended controller has to surface it or the
// operator never learns the chart wanted a newer engine.
type Compat struct {
	Status   CompatState `json:"status"`
	Required string      `json:"required,omitempty"`
	Engine   string      `json:"engine,omitempty"`
	Reason   string      `json:"reason,omitempty"`
}

// Interruption is a sync that stopped before it finished with a release: the
// commit it was deploying and why it stopped.
type Interruption struct {
	Revision string `json:"revision"`
	Error    string `json:"error"`
	// Pending names the services the stopped rollout never reached, by swarm
	// name, in the order it would have rolled them. Empty when the engine did
	// not say — a deploy refused outright, or a rollout that stopped at its
	// last service.
	Pending []string `json:"pending,omitempty"`
}

// Change is one reason the chart engine plans an upgrade: the chart version,
// the manifest, the chart's files, values (by key, never by value) or the owner
// stamp. Text is the engine's own wording — "chart 0.1.2 → 0.1.3",
// "values (image.tag)" — so every client says it the same way; Kind and the
// rest are there for a client that wants to do more than print it.
type Change struct {
	Kind  string   `json:"kind"`
	From  string   `json:"from,omitempty"`
	To    string   `json:"to,omitempty"`
	Paths []string `json:"paths,omitempty"`
	Text  string   `json:"text"`
}

// ReleaseDiff is the manifest change one release would undergo.
//
// It is deliberately not part of ReleaseStatus: a diff carries whole
// manifests, and a list view rendering twenty applications must not drag them
// along. It is served by its own endpoint, for one application at a time.
type ReleaseDiff struct {
	Release string     `json:"release"`
	Action  SyncAction `json:"action"`
	// FromVersion is the chart version deployed now, absent for an install;
	// ToVersion is the one a sync deploys. A chart bump that renders the same
	// manifest is still an upgrade, and these are how a reader learns that is
	// what it is (#356).
	FromVersion string `json:"fromVersion,omitempty"`
	ToVersion   string `json:"toVersion"`
	// ManifestChanged reports whether the rendered manifest differs from the
	// deployed one. When it does not, Diff is the whole manifest as unchanged
	// context and the upgrade is for something the manifest does not show:
	// the chart version, its values, its files or its owner.
	//
	// The controller decides it rather than leaving each client to find no
	// added or removed line in Diff, because "no change" was the one reading
	// both clients got wrong: they tested for an empty diff, and textdiff never
	// produces one for a deployed release.
	ManifestChanged bool `json:"manifestChanged"`
	// Interrupted marks a release listed because the last sync stopped before
	// it finished with it, not because the plan would change it: a sync
	// redeploys it so its rollout can complete. See ReleaseStatus.Interrupted.
	Interrupted bool `json:"interrupted,omitempty"`
	// Changes is every reason the engine plans this upgrade, empty for an
	// install and for an interrupted release it would otherwise leave alone.
	// It is what names the reason when ManifestChanged is false.
	Changes []Change `json:"changes,omitempty"`
	Diff    string   `json:"diff"`
}

// DiffResponse is what the diff endpoint answers with.
//
// A declared type rather than the map literal the handler used to build. A map
// carries no JSON tags, and the tags are the only authority a client can be
// written against: the browser UI's TypeScript types and the fixtures it checks
// them against are both generated from these declarations, so a response shape
// stated only as a literal would be mirrored by hand and drift in silence.
type DiffResponse struct {
	// Releases is null when nothing would change, and that is the success case,
	// not an error one: drift.Diffs starts from a nil slice and appends only the
	// releases a sync would touch, so a converged application has none. An empty
	// list means the opposite thing — the application has not been reconciled
	// yet, so there is nothing to compare — and Planned is what says which.
	//
	// No omitempty, deliberately: a key that vanished for the converged case
	// would leave a client unable to tell it from a response that predates the
	// field.
	Releases []ReleaseDiff `json:"releases"`
	// Planned distinguishes "nothing would change" from "nothing is known yet".
	Planned bool `json:"planned"`
}

// ServiceStatus is one Swarm service under a release.
type ServiceStatus struct {
	Name        string      `json:"name"`
	Mode        string      `json:"mode"`
	Running     int         `json:"running"`
	Desired     int         `json:"desired"`
	Completed   int         `json:"completed,omitempty"`
	Health      HealthState `json:"health"`
	UpdateState string      `json:"updateState,omitempty"` // "" means never updated, not finished
	Message     string      `json:"message,omitempty"`
}
