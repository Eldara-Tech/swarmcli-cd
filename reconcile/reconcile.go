// SPDX-License-Identifier: Apache-2.0
// Copyright © 2026 Eldara Tech

// Package reconcile is the pull loop: for each application, fetch the
// repository, render it, plan against the swarm, and — when the sync policy
// says so — apply.
//
// Each application runs on its own schedule in its own goroutine. One
// application whose repository is unreachable must not stall the others, and a
// shared queue would make exactly that happen.
//
// The set of applications is mutable while the loop runs: Add, Remove and
// Replace start, stop and retune per-application loops under the reconciler's
// lock. This is what lets the app set itself be reconciled from git (issue #47);
// the loop that drives those operations from a diff is a separate concern.
//
// Every piece of work done for an application goes through that application's
// entry, and the only way to start any is to take its lease. That is what makes
// the set safely mutable: the entry knows what is running for it, can cancel all
// of it at once, and can be waited on until it has stopped — whether the work
// was started by the loop, by the API, or by anything added later. Keeping those
// three facts in three separate places is what issue #106 was.
package reconcile

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"maps"
	"runtime/debug"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/docker/docker/api/types/mount"
	"github.com/docker/docker/api/types/swarm"

	"github.com/Eldara-Tech/swarmcli/v2/charts"

	"github.com/Eldara-Tech/swarmcli-cd/application"
	"github.com/Eldara-Tech/swarmcli-cd/capability"
	"github.com/Eldara-Tech/swarmcli-cd/compose"
	"github.com/Eldara-Tech/swarmcli-cd/drift"
	"github.com/Eldara-Tech/swarmcli-cd/git"
	"github.com/Eldara-Tech/swarmcli-cd/health"
	"github.com/Eldara-Tech/swarmcli-cd/notify"
	"github.com/Eldara-Tech/swarmcli-cd/prune"
	"github.com/Eldara-Tech/swarmcli-cd/regauth"
	"github.com/Eldara-Tech/swarmcli-cd/source"
	"github.com/Eldara-Tech/swarmcli-cd/swarms"
)

const (
	// DefaultInterval matches ArgoCD's. Every tick costs a git fetch, a full
	// render of every release, and a read of the swarm's release records, so
	// the default is deliberately not aggressive; an application that needs to
	// be quicker sets its own.
	DefaultInterval = 3 * time.Minute

	// maxBackoff bounds how far a permanently broken application backs off.
	// Long enough to stop hammering a dead remote, short enough that fixing
	// the cause does not need a restart to be noticed.
	maxBackoff = 30 * time.Minute

	// maxBackoffShift caps the exponent so the shift cannot overflow.
	maxBackoffShift = 8
)

// maxPruneAttempts bounds how many consecutive reconciles will try to delete
// the same network, config or secret before this controller stops trying.
//
// Swarm refuses to remove anything still in use, and while a release's tasks
// drain that refusal is the ordinary answer rather than a fault — which is why
// the sweep retries at all. But some refusals never clear: a chart that drops a
// network another stack is still attached to gets swarmkit's FailedPrecondition
// (manager/controlapi/network.go:205), rendered as HTTP 400
// (api/server/httpstatus/status.go:87), on this reconcile and on every one
// after it. The two are indistinguishable from here — same code, same message
// shape — so the only thing that separates "draining" from "never" is how long
// it has been going on.
//
// Retrying for ever is not free, which is what the sweep's own docstring used
// to claim. Each pass costs a full observe including a walk of the release's
// history, an apply that deploys nothing because the gate was opened by a
// deletion that will not happen, a warning, a PruneFailed event, and — because
// an orphan marks the release as drifted — an application that reports out of
// sync until somebody intervenes, for ever. The escape the design assumed,
// history trimming past the revision that proves the claim, never arrives:
// pruneHistory only runs after a deploy that records a revision, and nothing
// here records one.
//
// Three, because two is within the range a slow drain genuinely takes and the
// cost of a fourth attempt is another whole interval of the above. Giving up is
// not forgetting: the resource is warned about on every reconcile that still
// finds it, which is how an operator finds a condition that needs a human — the
// same choice appset.Loop makes for a held prune. A variable so a test does not
// need to run three reconciles to observe the fourth.
//
// Attempts are counted at most once per the application's reconcile interval,
// because that is the spacing "two is within a slow drain" assumed. A webhook
// refresh, a manual sync and the pass after an edit are each a full reconcile
// that retries the deletion, and a few of them during one ordinary drain would
// otherwise spend the whole budget on what is still the same refusal — leaving
// the resource retained until a restart. They still retry; they do not count.
var maxPruneAttempts = 3

// pruneTries is one resource's refused deletions as maxPruneAttempts counts
// them, and when the last counted one was.
type pruneTries struct {
	counted int
	last    time.Time
}

// Fetcher brings an application's repository to a revision. *git.Sourcer
// implements it.
type Fetcher interface {
	Fetch(ctx context.Context, app string, src application.Source) (git.Checkout, error)
}

// Builder turns a working tree into a plan's inputs. *source.Builder
// implements it.
type Builder interface {
	Build(ctx context.Context, app string, spec application.Source, co git.Checkout) (*source.Built, error)
}

// Engine is the part of the chart engine this loop uses. *charts.Engine
// implements it.
type Engine interface {
	PlanApply(ctx context.Context, rf *charts.ReleaseFile, src charts.ChartSource, opts charts.PlanOptions) (*charts.Plan, error)
	Apply(ctx context.Context, plan *charts.Plan, opts charts.InstallOptions) ([]charts.ApplyResult, error)
	History(ctx context.Context, release string) ([]charts.Release, error)
	// Uninstall removes a release's stack and its recorded revisions, keeping
	// its volumes unless asked. Used only by prune, so an application whose
	// sync policy does not enable it never reaches this.
	Uninstall(ctx context.Context, release string, purgeVolumes bool) (*charts.UninstallResult, error)
}

// Options configures a Reconciler. Everything has a working default except the
// fetcher and the builder, which have no sensible one.
type Options struct {
	Fetcher   Fetcher
	Builder   Builder
	Swarms    swarms.Registry
	NewEngine func(charts.Backend) Engine
	Interval  time.Duration
	Log       *slog.Logger
	Now       func() time.Time
	// RegistryAuth resolves an application's image-pull credential, keyed by
	// application name. An application absent from the map deploys public images
	// only. Built at startup by regauth.Load, which is where a missing or
	// unparseable secret becomes a startup error.
	RegistryAuth map[string]regauth.Resolver
	// ForbiddenSecretMounts names the controller's own mounted secrets, which no
	// reconciled stack may mount. Controller-wide; built at startup from the
	// controller's /run/secrets. Empty disables the check.
	ForbiddenSecretMounts map[string]struct{}

	// ControllerID is the identity half of the owner stamp this reconciler
	// writes, so that a second controller on the same swarm does not read these
	// releases as its own. Empty is application.DefaultControllerID.
	ControllerID string
}

// Reconciler runs the loop and holds what it last observed.
type Reconciler struct {
	fetch      Fetcher
	build      Builder
	swarms     swarms.Registry
	newEngine  func(charts.Backend) Engine
	interval   time.Duration
	log        *slog.Logger
	now        func() time.Time
	forbidden  map[string]struct{}
	controller string

	mu sync.RWMutex
	// regAuth is the per-application image-pull credential, guarded by mu
	// because an application that joins the set at runtime brings one with it.
	regAuth map[string]regauth.Resolver
	// apps is the reconciled set, keyed by name; order is the sequence they were
	// declared or added in, which is the order Views reports them. Both are
	// guarded by mu.
	apps  map[string]*appEntry
	order []string
	// retiring holds the entries whose work outlived Remove's bounded wait, so
	// that Draining can report an application nothing is reconciling but
	// something is still writing. Guarded by mu; drained by Draining.
	retiring []*appEntry
	// root is the context Run supervises the set under. Loops do not derive from
	// it — each runs on its own entry's context, and startLoopLocked links the
	// two — so cancelling Run retires every entry, which stops a sync the API
	// started as well as the loop. It is nil until Run is called.
	//
	// wg tracks the live loop goroutines and the startup allowlist audit. It is
	// not the whole drain, because a sync started through the API belongs to no
	// goroutine it counts; the entries' leases are the other half. See drain.
	root context.Context
	wg   sync.WaitGroup
	// installing names, for each application whose apply is under way, the
	// releases that apply installs. Guarded by mu; see claimInstalls.
	installing map[*appEntry][]string
}

// New returns a Reconciler for the given applications.
func New(apps []application.Spec, o Options) *Reconciler {
	if o.Swarms == nil {
		o.Swarms = swarms.Get()
	}
	if o.NewEngine == nil {
		o.NewEngine = func(b charts.Backend) Engine { return charts.NewEngineWith(b) }
	}
	if o.Interval <= 0 {
		o.Interval = DefaultInterval
	}
	if o.Log == nil {
		o.Log = slog.Default()
	}
	if o.Now == nil {
		o.Now = time.Now
	}
	if o.ControllerID == "" {
		o.ControllerID = application.DefaultControllerID
	}

	r := &Reconciler{
		fetch:      o.Fetcher,
		build:      o.Builder,
		swarms:     o.Swarms,
		newEngine:  o.NewEngine,
		interval:   o.Interval,
		log:        o.Log,
		now:        o.Now,
		forbidden:  o.ForbiddenSecretMounts,
		controller: o.ControllerID,
		// Copied, not adopted: the map is written to as the set changes, and the
		// caller's copy — built once at startup — is not ours to mutate.
		regAuth:    make(map[string]regauth.Resolver, len(o.RegistryAuth)),
		apps:       make(map[string]*appEntry, len(apps)),
		order:      make([]string, 0, len(apps)),
		installing: map[*appEntry][]string{},
	}
	maps.Copy(r.regAuth, o.RegistryAuth)
	for _, spec := range apps {
		r.noteInterval(spec)
		r.apps[spec.Name] = newEntry(spec)
		r.order = append(r.order, spec.Name)
	}
	return r
}

// Run reconciles until ctx is cancelled.
//
// It starts a loop for every application in the set and then blocks, so that
// applications added while it runs are supervised under the same context and a
// removed one's loop is cancelled with it. A destination the swarm registry
// cannot resolve is not fatal here: it fails its own application on the next
// tick, surfaced on that application's status, rather than stopping the loop
// that observes every other one.
func (r *Reconciler) Run(ctx context.Context) error {
	r.mu.Lock()
	r.root = ctx
	specs := make([]application.Spec, 0, len(r.order))
	for _, name := range r.order {
		r.startLoopLocked(r.apps[name])
		specs = append(specs, r.apps[name].spec)
	}
	// Beside the loops rather than before them: it only warns, and a slow daemon
	// must not hold up the reconciles it is warning about.
	r.startAuditLocked(specs)
	r.mu.Unlock()

	<-ctx.Done()

	// Taking mu is the happens-before edge between startLoopLocked's wg.Add and
	// the Wait inside drain. Without it there is none: an Add that had passed
	// the guard below but not yet reached wg.Add could run concurrently with a
	// Wait that the last loop goroutine had just released, which is the runtime
	// panic "WaitGroup misuse: Add called concurrently with Wait". Holding it
	// once is enough — an Add already past the guard completes its wg.Add before
	// releasing mu, and one that is not past it finds the run context cancelled
	// and starts nothing.
	r.mu.Lock()
	entries := make([]*appEntry, 0, len(r.order))
	for _, name := range r.order {
		entries = append(entries, r.apps[name])
	}
	r.mu.Unlock()

	r.drain(entries)
	return ctx.Err()
}

// drain waits for every loop goroutine and every in-flight sync to stop, bounded
// by drainTimeout.
//
// The loop goroutines are what wg counts. The leases are what covers everything
// else, and the reason this is not just wg.Wait: a sync started through the API
// runs detached from any request and is registered with no wait group, so before
// the lease existed a shutdown could not see it at all.
//
// Nothing here cancels: the run context is already done, which retires every
// entry through the link startLoopLocked made, so this is only the waiting half.
func (r *Reconciler) drain(entries []*appEntry) {
	stopped := make(chan struct{})
	go func() {
		defer close(stopped)
		r.wg.Wait()
		for _, e := range entries {
			e.held <- struct{}{}
		}
	}()

	timer := time.NewTimer(drainTimeout)
	defer timer.Stop()

	select {
	case <-stopped:
	case <-timer.C:
		// The goroutine above is left parked on whichever lease it is waiting
		// for. That is deliberate: this is the shutdown path, the process is
		// about to exit, and the alternative — another channel to unwind it —
		// would only add a way for shutdown itself to go wrong.
		var busy []string
		for _, e := range entries {
			if e.busy() {
				busy = append(busy, e.name)
			}
		}
		r.log.Warn("gave up waiting for in-flight syncs to stop",
			"after", drainTimeout, "applications", busy)
	}
}

// startLoopLocked starts an application's reconcile loop. The caller holds mu.
// It is a no-op before Run has set the run context — an application added to a
// not-yet-running reconciler is simply recorded and started when Run is — and
// once that context is cancelled, so nothing is started into a shutdown that is
// already draining.
//
// The loop runs on the entry's own context rather than on a child of the run
// context, and the two are linked instead. That is what gives the application
// one cancel rather than two: Remove and the controller stopping both go through
// e.cancel, and so both stop a sync the API started as well as the loop.
func (r *Reconciler) startLoopLocked(e *appEntry) {
	if r.root == nil || r.root.Err() != nil || e.done != nil {
		return
	}
	unlink := context.AfterFunc(r.root, e.cancel)
	e.done = make(chan struct{})
	r.wg.Add(1)
	go func() {
		defer r.wg.Done()
		defer close(e.done)
		// Safe to unregister only because the loop returns when its context is
		// done, so by here e.cancel has either run or is no longer wanted.
		defer unlink()
		r.loop(e)
	}()
}

// Add starts reconciling a new application. It returns an error if one of that
// name is already present: the caller that drives the set from a git diff
// (issue #52) tells add from replace itself and does not rely on this being an
// upsert.
func (r *Reconciler) Add(spec application.Spec) error {
	r.mu.Lock()
	defer r.mu.Unlock()
	if _, ok := r.apps[spec.Name]; ok {
		return fmt.Errorf("application '%s' already present", spec.Name)
	}
	r.noteInterval(spec)
	e := newEntry(spec)
	r.apps[spec.Name] = e
	r.order = append(r.order, spec.Name)
	r.startLoopLocked(e)
	// An application arriving once the set is running — including every one, when
	// the set could not be read at startup — is checked as it arrives.
	r.startAuditLocked([]application.Spec{spec})
	return nil
}

// Replace swaps the spec a running application reconciles against, keyed by
// name, keeping its recorded status and its loop: the next tick reads the new
// spec, so a healthy loop is retuned rather than restarted. A change of name is
// not a replace — it is a Remove of the old and an Add of the new, which the
// caller does, because the two report as different applications.
func (r *Reconciler) Replace(spec application.Spec) error {
	r.mu.Lock()
	defer r.mu.Unlock()
	e, ok := r.apps[spec.Name]
	if !ok {
		return fmt.Errorf("no such application '%s'", spec.Name)
	}
	r.noteInterval(spec)
	e.spec = spec
	// A new spec is a new set of inputs — a different chart path, different
	// values files — so whatever the old one could not render reproducibly is no
	// longer evidence about this one. Held state that survived an edit meant to
	// fix it would need a manual sync to shift, which is the wrong way round.
	e.unstable, e.unstableReleases = "", nil
	// The backoff is that state too, and until #160 it was the one piece this
	// could not reach — it lived in the loop. So the count goes with the hold,
	// and the loop is woken rather than merely retuned: an application that had
	// failed four times was parked for thirty minutes, and the edit correcting it
	// waited them out. The argument above with nothing left over.
	e.failures = 0
	e.poke()
	return nil
}

// SetRegistryAuth installs the image-pull credential an application's images are
// pulled with, replacing whatever it had. A nil resolver removes it, which is
// what an application that has just dropped its registryAuth needs — otherwise
// the credential it no longer declares would keep being sent.
//
// It exists because the set is mutable: regauth.Load resolves the applications
// declared at startup, and an application that joins later brings a credential
// that map has never seen. The caller driving the set resolves it and puts it
// here before the application is added, so the first reconcile already has it.
func (r *Reconciler) SetRegistryAuth(app string, resolver regauth.Resolver) {
	r.mu.Lock()
	defer r.mu.Unlock()
	if resolver == nil {
		delete(r.regAuth, app)
		return
	}
	r.regAuth[app] = resolver
}

// registryAuth returns an application's credential, or nil for one that
// declared none.
func (r *Reconciler) registryAuth(app string) regauth.Resolver {
	r.mu.RLock()
	defer r.mu.RUnlock()
	return r.regAuth[app]
}

// Remove stops reconciling an application and drops what was observed of it. It
// cancels everything being done for the application — the loop and any sync in
// flight, whoever started it — and waits for all of it to stop. The deployed
// stack is left running and becomes unmanaged (D-e); pruning it is separate
// (issue #54).
//
// "Everything" is the change. This used to cancel and wait for the loop
// goroutine alone, while a sync started through the API ran detached from any
// context and was tracked by nothing — so the guarantee its comment made was
// false for precisely the caller relying on it, appset.Loop. With prune enabled
// the interleaving destroyed data: the sweep found the application gone,
// uninstalled its releases and volumes, and the sync still running then
// recreated the whole stack against volumes that were being deleted, writing
// fresh revision records for something reconciled by nobody.
//
// The wait is bounded, because cancellation does not reach every daemon call and
// removals run first in an app-set pass — an unbounded wait would hold up every
// other membership change behind one departing application. So this no longer
// promises quiescence: it promises removal. Whether the application's work has
// actually stopped is the separate question Draining answers, and a caller that
// deletes resources must ask it.
func (r *Reconciler) Remove(name string) error {
	r.mu.Lock()
	e, ok := r.apps[name]
	if !ok {
		r.mu.Unlock()
		return fmt.Errorf("no such application '%s'", name)
	}
	delete(r.apps, name)
	// With the entry goes the credential: a name that returns to the set later
	// is a new application as far as this reconciler is concerned, and must not
	// inherit a secret the departed one happened to declare.
	delete(r.regAuth, name)
	r.order = removeName(r.order, name)
	done := e.done
	r.mu.Unlock()

	// Outside the lock: the work being stopped takes mu to read its spec and to
	// record what it found, so waiting for it while holding mu would deadlock.
	e.cancel()
	if done != nil {
		<-done
	}
	if err := e.drain(removeDrain); err != nil {
		// Warn, not an error return: the removal succeeded and retrying it would
		// find nothing. What is left is a fact about the departed application
		// that the prune sweep has to know, so it is recorded where Draining can
		// report it rather than thrown at a caller that cannot act on it.
		r.log.Warn("an application left the set while it was still syncing; its resources will not be pruned until that stops",
			"application", name, "error", err)
		r.mu.Lock()
		r.retiring = append(r.retiring, e)
		r.mu.Unlock()
	}
	return nil
}

// Draining names the applications that have left the set but whose work has not
// stopped, and forgets the ones that have since finished.
//
// It is the gap Remove's bounded wait leaves, made visible. A departed
// application whose sync is still running is still deploying services and still
// writing revision records, so deleting its resources is the same interleaving
// Remove exists to prevent — one pass later. The app-set sweep consults this for
// the same reason it waits for every application to have planned once: what it
// is about to delete has to be something nobody is still writing.
//
// Sweeping on read rather than on a timer, because the only thing that needs the
// answer is the caller asking for it.
func (r *Reconciler) Draining() []string {
	r.mu.Lock()
	defer r.mu.Unlock()

	var names []string
	kept := r.retiring[:0]
	for _, e := range r.retiring {
		if !e.busy() {
			continue
		}
		kept = append(kept, e)
		names = append(names, e.name)
	}
	clear(r.retiring[len(kept):])
	r.retiring = kept
	return names
}

// removeName returns order without name, leaving the original backing array
// untouched so a Views slice taken earlier is not mutated underneath it.
func removeName(order []string, name string) []string {
	out := order[:0:0]
	for _, n := range order {
		if n != name {
			out = append(out, n)
		}
	}
	return out
}

// withRegistryAuth scopes a backend to one application's credential. A nil
// resolver — the application declared no registryAuth — or a backend that does
// not support the upgrade leaves it unchanged, so public-image applications and
// alternative backends are untouched.
func withRegistryAuth(b charts.Backend, auth regauth.Resolver) charts.Backend {
	if auth == nil {
		return b
	}
	if ab, ok := b.(capability.RegistryAuth); ok {
		return ab.WithRegistryAuth(auth)
	}
	return b
}

// withForbiddenSecrets scopes a backend to the controller's forbidden secret
// set. An empty set or a backend that does not support the upgrade leaves it
// unchanged.
func withForbiddenSecrets(b charts.Backend, names map[string]struct{}) charts.Backend {
	if len(names) == 0 {
		return b
	}
	if fb, ok := b.(capability.ForbidSecrets); ok {
		return fb.WithForbiddenSecrets(names)
	}
	return b
}

// withAllowedReferences scopes a backend to one application's permissions.
//
// Applied unconditionally, unlike its two neighbours above, and the difference is
// the point: an empty allowlist is not "no policy", it is the policy that permits
// nothing, so there is no empty case to short-circuit past. Skipping it would
// leave whichever application deployed last through this per-swarm backend having
// set the permissions for the next one.
//
// It is the only per-application fact the applier gets. Everything else it
// refuses — the controller's own secrets, configs, volume, network, and the
// engine's release records — is the same answer for every application and is
// derived where it is enforced, which is why #102 and #103 needed no wiring at
// all. This one cannot be: which application a deploy belongs to is knowledge
// that exists here and nowhere below.
//
// A backend that does not support the upgrade — a Phase 3 remote one — enforces
// its own, which is also why this is not a check the reconciler makes for itself:
// the manifest is refused where the specs are, so nothing can reach the swarm
// past a layer that did not look.
func withAllowedReferences(b charts.Backend, allow application.Allow) charts.Backend {
	if ab, ok := b.(capability.AllowedReferences); ok {
		return ab.WithAllowedReferences(allow)
	}
	return b
}

// withAdopt scopes a backend to taking over a stack already running under a
// release's namespace that it holds no record for, for the application that
// asked to and no other: the backend is shared by every application on the swarm.
//
// A backend that does not support the upgrade is left as it is and keeps refusing
// the takeover — the refusal the application would have had without the field.
func withAdopt(b charts.Backend, spec application.Spec) charts.Backend {
	if !spec.Adopt {
		return b
	}
	if ab, ok := b.(capability.Adopt); ok {
		return ab.WithAdopt()
	}
	return b
}

// withSelfRelease scopes a backend to deploying the stack this controller itself
// runs as, and gives it somewhere to hand back the write that replaces this
// process.
//
// Only for the application the app set marked, and unconditionally not for any
// other: an ordinary application's backend must be the one it has always been.
//
// A backend that does not support the upgrade fails the application here rather
// than being left alone like its neighbours. The other three lose a feature;
// this one cannot deploy at all — the self release would go to the swarm as an
// ordinary one and be refused by the guards that exist to refuse it. Failing
// early is the same outcome and says why: refused further down, what the
// operator reads is a message about the release name colliding with the
// controller's stack, which is true and is not the reason, and which sends them
// to rename the release — the one change that guarantees it never works (#245).
func withSelfRelease(b charts.Backend, spec application.Spec, hold capability.DeferSelf) (charts.Backend, error) {
	if !spec.Self {
		return b, nil
	}
	sb, ok := b.(capability.SelfRelease)
	if !ok {
		return nil, fmt.Errorf("this application is marked `self: true`, which needs a backend that can "+
			"deploy the stack this controller runs as, and the backend for destination '%s' cannot",
			destinationName(spec))
	}
	return sb.WithSelfRelease(hold), nil
}

// destinationName names the swarm an application deploys to for a message, and
// says "this one" for the destination nothing was written about — which in an
// Apache-2.0 build is every application.
func destinationName(spec application.Spec) string {
	if spec.Destination.Swarm == "" {
		return "the swarm this controller runs in"
	}
	return spec.Destination.Swarm
}

// replaceSelf issues the write that replaces this controller, and is the last
// thing this process does.
//
// Held back through the whole pass by design — see backend.deferSelf for why the
// deploy cannot make it — and issued here, after the apply, the drift
// correction, both sweeps and the confirming re-plan have all happened and been
// recorded. Swarm's update order is stop-first, so this task is stopped as the
// rollout starts: everything above this line is what the replacement will find,
// and anything below it would not have run.
//
// Not issued for a pass that failed, which is the whole of the decision here. A
// pass that got as far as deploying the controller's own release and then failed
// on something after it has already written the release record, so the desired
// state is durable and the running spec is not — which live drift sees on the
// next reconcile and converges. Replacing the controller in the middle of a
// failure trades a self-healing state for one where the operator's next
// diagnostic step is against a controller that has just been restarted.
//
// The event goes out before the write and not after: there is no after.
func (r *Reconciler) replaceSelf(ctx context.Context, spec application.Spec, revision string, apply func(context.Context) error) error {
	if apply == nil {
		return nil
	}
	dispatch(ctx, spec, notify.Event{
		Type:     notify.SelfUpdateIssued,
		Revision: revision,
		At:       r.now(),
		Message:  "replacing this controller with the revision just applied",
	})
	r.log.Warn("replacing this controller with the revision just applied; this task is stopped as the "+
		"rollout starts, so this is the last line of this controller's log",
		"application", spec.Name, "revision", revision)
	if err := apply(ctx); err != nil {
		return fmt.Errorf("replacing this controller: %w", err)
	}
	return nil
}

// dispatch sends one event, stamped with the application it is about, the
// destination it concerns and whoever asked for the work that raised it.
//
// Every event this package raises goes through here rather than through
// notify.Dispatch directly, and that is the whole of the fix for #131. The two
// fields it takes from the spec are properties of the *application* rather than
// of the thing that happened, so every literal had to remember them — and
// Event.Swarm was declared, documented and then left empty at all thirteen of
// them, because an Apache-2.0 build resolves one swarm and nothing it can test
// would ever notice. The companion that routes production alerts to one channel
// and staging to another is what notices, by which time the literals are
// somewhere else.
//
// Event.Actor is here for the same reason and comes from the context, because it
// is a property of neither: it belongs to whoever asked, and the API's sync
// handler is what marks their sync. Everything that sync then set off is theirs
// — its own events, and any prune or drift correction it performed — while a
// tick of the loop marks nothing and so names nobody. A dispatch site added
// later inherits both rules by existing here.
//
// Nothing else is filled in. At is the moment the event describes, which is not
// always now — a sync's outcome carries the time the sync finished — and a
// helper that guessed it would be wrong exactly where it mattered.
func dispatch(ctx context.Context, spec application.Spec, e notify.Event) {
	e.Application = spec.Name
	e.Swarm = spec.Destination.Swarm
	e.Actor = notify.ActorFrom(ctx)
	notify.Dispatch(ctx, e)
}

// withOutOfBandNotifier makes the backend report a write that raced one of ours.
//
// Swarm gives the controller exactly one signal that something else is writing
// to a service — ?version= is mandatory, so a mutation that loses the race is
// refused — and until now that signal was detected and thrown away: the backend
// called a no-op default because only this layer knows which application a
// write belongs to.
//
// The write is still retried and still lands, which is right: the desired spec
// is complete, so re-applying it *is* correcting the drift. What must not happen
// is the overwrite being silent, and this is what stops it being.
//
// Reported once per service per sync rather than once per attempt. The retry
// loop can fire three times for one conflict, and three identical notifications
// describe one event.
func (r *Reconciler) withOutOfBandNotifier(ctx context.Context, b charts.Backend, spec application.Spec) charts.Backend {
	ob, ok := b.(capability.OutOfBand)
	if !ok {
		return b
	}

	var mu sync.Mutex
	seen := map[string]struct{}{}
	return ob.WithOutOfBandNotifier(func(service string) {
		mu.Lock()
		_, already := seen[service]
		seen[service] = struct{}{}
		mu.Unlock()
		if already {
			return
		}
		dispatch(ctx, spec, notify.Event{
			Type: notify.LiveDriftDetected,
			At:   r.now(),
			Message: "service " + service + " was changed by something else while this sync was writing it; " +
				"the change has been overwritten with what the repository declares",
		})
	})
}

// stackServices reads one release's live services, keeping the read failure
// where the backend can tell one from an empty stack.
func stackServices(ctx context.Context, b charts.Backend, release string) ([]charts.ServiceState, error) {
	if sr, ok := b.(capability.StackServicesReader); ok {
		return sr.ReadStackServices(ctx, release)
	}
	return b.StackServices(ctx, release), nil
}

// readStacks reads several releases' live services at once.
//
// The contract is all-or-nothing, and deliberately so: a nil error means every
// requested release is in the map, and a non-nil one means the swarm could not
// be read and none of them are. That is what the underlying call actually does —
// one snapshot either arrives or does not — and it is the reading #107 settled
// on, where a daemon that could not be asked must never be published as a swarm
// with no services on it.
//
// The fallback for a backend without the batched seam keeps that contract rather
// than a weaker one: it stops at the first failure, because every one of its
// per-release calls is the same whole-swarm read and a failure of one is a
// failure of all.
func readStacks(ctx context.Context, b charts.Backend, releases []string) (map[string][]charts.ServiceState, error) {
	if len(releases) == 0 {
		return nil, nil
	}
	if sr, ok := b.(capability.StacksReader); ok {
		return sr.ReadStacks(ctx, releases)
	}

	out := make(map[string][]charts.ServiceState, len(releases))
	for _, release := range releases {
		states, err := stackServices(ctx, b, release)
		if err != nil {
			return nil, err
		}
		out[release] = states
	}
	return out, nil
}

// declaredReader returns the conversion to ask what a manifest declares.
//
// A backend that does not implement capability.DeclaredLister gets the resolving
// one, which is what both callers used before #87: the same answer, unavailable
// in the same narrow cases, rather than no sweep at all.
func declaredReader(ldb capability.LiveDrift) func(context.Context, capability.ManifestRequest) (*compose.Stack, error) {
	if dl, ok := ldb.(capability.DeclaredLister); ok {
		return dl.DeclaredResources
	}
	return ldb.DesiredServices
}

// releaseView is what both the live comparison and the service sweep need from
// one release: the specs the repository renders to, and the services actually
// running under its namespace.
type releaseView struct {
	// desired is the resolving conversion of the manifest, for the live-drift
	// comparison only: that diffs whole ServiceSpecs, so it must never be handed
	// a reference resolved to a placeholder id. Read only for a release live
	// drift will actually compare — a settled one — because it is also the
	// reading that cannot be made before a deploy has created what the manifest
	// newly declares.
	desired *compose.Stack
	// declared is the same manifest converted without resolving what its services
	// mount, which is the whole of what the sweep needs from it: the scoped names
	// a stored revision proves are this application's. It works on an upgraded
	// release too, whose new manifest may mount a config this deploy has not
	// created yet (#84, #87).
	declared *compose.Stack
	live     map[string]swarm.Service
	// networks, configs and secrets are the other three kinds carrying the
	// release's namespace label, by scoped name to id. Read only for a sweeping
	// application whose backend can list them; nil otherwise, which makes them
	// candidates for nothing.
	networks map[string]string
	configs  map[string]string
	secrets  map[string]string
	// err is whatever stopped the release's services being read, or its manifest
	// being read for names. Both features answer it the same way — report it and
	// change nothing — because neither rewrites nor deletes anything on the
	// strength of a read it could not make.
	err error
	// desiredErr is what stopped the resolving conversion, and is kept apart from
	// err for the reason resErr is: it costs live drift its comparison and the
	// sweep nothing. A config a settled release mounts having been deleted by hand
	// is exactly that — the manifest no longer resolves, while what it declares is
	// as legible as ever.
	desiredErr error
	// resErr is the same for the other three kinds, and is kept apart from err
	// on purpose: a backend that cannot list them should lose only that half.
	// Folding the two would make a failure to list configs stop the service
	// sweep as well, which is a strictly worse answer to the same problem.
	resErr error
}

// departedService is one service a sweep may delete: the scoped name to report
// it by, the id to delete it by, and the named volumes it was mounting.
//
// The id is read before the apply and stays valid across it. An apply only ever
// writes the services the manifest declares, and this is by definition one it
// does not.
type departedService struct {
	name    string
	id      string
	volumes []string
}

// departedResource is one network, config or secret a sweep may delete.
//
// No volumes field: a volume is only ever reachable through the service that
// mounts it, and #75 settled that those are reported and never deleted.
type departedResource struct {
	kind application.ResourceKind
	name string
	id   string
}

// doomedSet is everything one release has that a sweep may delete, plus what it
// has stopped trying to.
//
// The first two halves travel together because they are proved together, and are
// kept apart because they are written at different moments: pruneFirst orders
// the services, and the other three kinds always go after the apply.
//
// retained is proved in exactly the same way and is not acted on: see
// maxPruneAttempts. It is carried here rather than dropped so that the pass can
// report it and carry its failure count forward — a set with nothing but
// retained in it is a release with nothing left to do.
type doomedSet struct {
	services  []departedService
	resources []departedResource
	retained  []departedResource
}

// empty reports a set that will not delete anything, which is not the same as a
// set with nothing in it: everything in it may have been retained.
func (d doomedSet) empty() bool {
	return len(d.services) == 0 && len(d.resources) == 0
}

// actionable counts the releases a sweep would actually delete something from.
//
// It is what the apply gate asks, rather than the size of the map, because a
// release whose every candidate has been retained has nothing for an apply to
// do — and opening the gate for it would deploy a plan of unchanged releases,
// re-plan to confirm it, and find the same nothing on the next interval and for
// ever.
func actionable(doomed map[string]doomedSet) int {
	var n int
	for _, set := range doomed {
		if !set.empty() {
			n++
		}
	}
	return n
}

// pruneKey identifies one resource across reconciles, for the failure count.
// Release, kind and name together, because the four kinds share one namespace
// of scoped names and a name alone is not evidence about which one it is.
func pruneKey(release string, res departedResource) string {
	return release + "/" + string(res.kind) + "/" + res.name
}

// failedPrunes is a copy of an application's consecutive-failure counts, so the
// caller can work on it without holding the lock. An application that has been
// removed from the set has none, which is what a fresh map means.
func (r *Reconciler) failedPrunes(e *appEntry) map[string]pruneTries {
	r.mu.RLock()
	defer r.mu.RUnlock()
	if r.currentLocked(e) {
		return maps.Clone(e.pruneFailures)
	}
	return nil
}

// recordPruneFailures replaces an application's counts. Replaces rather than
// merges: the caller has just re-derived the whole candidate set, so a key it
// left out is a resource that is no longer there — deleted, re-declared by a
// commit, or removed by hand — and its history is over.
func (r *Reconciler) recordPruneFailures(e *appEntry, counts map[string]pruneTries) {
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.currentLocked(e) {
		e.pruneFailures = counts
	}
}

// resourceNames is one release's scoped names, by kind.
//
// Kinds are kept apart rather than merged into one list because the four share a
// single namespace of scoped names — a config and a service can both be
// "rel_app" — so a name is only ever evidence about its own kind.
type resourceNames struct {
	services []string
	networks []string
	configs  []string
	secrets  []string
}

func (n resourceNames) empty() bool {
	return len(n.services) == 0 && len(n.networks) == 0 && len(n.configs) == 0 && len(n.secrets) == 0
}

// observe reads what is running for the releases this application's settings ask
// about, and returns both the live-drift report and the services a sweep would
// delete.
//
// The two come back together because they read the same thing, and enabling both
// should not cost two reads of it. What they ask for differs in one way: live
// drift looks only at a settled release, while the sweep looks at an upgraded one
// too, because the pass that drops a service from a template is an upgrade and
// that is the case worth putting right at once rather than an interval later.
//
// That difference decides which conversion each gets, and it is not a detail.
// This runs *before* the apply, so an upgraded release's manifest is the new one —
// and converting a service resolves every config and secret it mounts against the
// daemon, which for a config this upgrade is about to create resolves against
// nothing. Asking the resolving conversion here would fail on exactly the upgrade
// that adds a mounted config, costing that release both its drift report and its
// sweep for the interval (#84, #87). So the sweep, which wants names, gets the
// conversion that needs nothing to exist; live drift, which diffs whole
// ServiceSpecs, gets the resolving one and only for the settled releases it
// actually compares — where everything it mounts is by definition already there.
//
// A release the plan would install is read for neither. Nothing of ours is
// deployed under that name, so there is nothing to compare against and nothing
// this controller could prove is its own to delete.
func (r *Reconciler) observe(ctx context.Context, e *appEntry, spec application.Spec, b charts.Backend, engine Engine, plan *charts.Plan) (map[string]*application.ReleaseDrift, map[string]doomedSet) {
	live := spec.DriftDetection == application.DriftLive
	sweep := spec.SyncPolicy.PruneResources
	if !live && !sweep {
		return nil, nil
	}
	ldb, ok := b.(capability.LiveDrift)
	if !ok {
		return unservable(live, plan), nil
	}
	// A backend that cannot list the other three kinds still sweeps services.
	// Losing the half it cannot answer is better than losing both.
	rl, _ := b.(capability.ResourceLister)
	readDeclared := declaredReader(ldb)
	// Per swarm rather than per release, so one read answers every release below.
	nets := r.networkNames(ctx, spec, ldb, live)

	views := make(map[string]releaseView, len(plan.Releases))
	for _, rp := range plan.Releases {
		if rp.Action == charts.ActionInstall {
			continue
		}
		if rp.Action != charts.ActionUnchanged && !sweep {
			continue
		}
		var v releaseView
		req := capability.ManifestRequest{Name: rp.Name, Manifest: rp.Manifest, Files: rp.Files}
		v.live, v.err = ldb.LiveServices(ctx, rp.Name)
		if v.err == nil && live && rp.Action == charts.ActionUnchanged {
			v.desired, v.desiredErr = ldb.DesiredServices(ctx, req)
		}
		if v.err == nil && sweep {
			// The resolving conversion, when there is one, has already answered
			// this: the two produce the same names, and the ids it also carries
			// are simply unread here. So a live-drifting sweeper converts once.
			if v.desired != nil {
				v.declared = v.desired
			} else {
				v.declared, v.err = readDeclared(ctx, req)
			}
		}
		if v.err == nil && sweep && rl != nil {
			v.networks, v.configs, v.secrets, v.resErr = liveResources(ctx, rl, rp.Name)
		}
		if v.err != nil {
			r.log.Warn("could not read a release's running services",
				"application", spec.Name, "release", rp.Name, "error", v.err)
		}
		if v.desiredErr != nil {
			// Not the sweep's problem, and said separately from err so that it
			// does not read as one: what a release declares is still legible.
			r.log.Warn("could not convert a release's manifest to compare its running services against",
				"application", spec.Name, "release", rp.Name, "error", v.desiredErr)
		}
		if v.resErr != nil {
			r.log.Warn("could not read a release's networks, configs and secrets, so none of them can be pruned",
				"application", spec.Name, "release", rp.Name, "error", v.resErr)
		}
		views[rp.Name] = v
	}

	drifts := r.liveDrift(spec, plan, views, nets)
	if !sweep {
		return drifts, nil
	}
	doomed := r.departed(ctx, e, spec, ldb, engine, plan, views)
	return withOrphans(drifts, doomed), doomed
}

// unservable reports the mode itself as unanswerable, for a backend that cannot
// serve it.
//
// The alternative was nil, and nil is the payload of an application that never
// asked: a dash in the DRIFT column, no Drift line in `app get`, and precisely
// the display of an operator who did not write driftDetection: live. Unknown is
// the state kept for asked-and-unanswerable, and a mode no backend under this
// destination can serve is the plainest case of it there is — it is also the one
// that never rights itself, so silence here is silence forever (#201).
//
// The settled releases and no others, which is the set liveDrift would have
// compared. A release the plan would install or upgrade reports nothing for
// reasons of its own, and those do not change because the backend is limited.
func unservable(live bool, plan *charts.Plan) map[string]*application.ReleaseDrift {
	if !live {
		return nil
	}
	out := make(map[string]*application.ReleaseDrift, len(plan.Releases))
	for _, rp := range plan.Releases {
		if rp.Action != charts.ActionUnchanged {
			continue
		}
		out[rp.Name] = &application.ReleaseDrift{
			State:   application.DriftStateUnknown,
			Message: "this backend cannot read service specs, so nothing can be compared against the repository",
		}
	}
	return out
}

// liveDrift compares each settled release against what is running, for an
// application that asked for it.
//
// Only releases the plan calls unchanged are compared, and that is the decision
// that makes the whole mode affordable and safe. A release the plan would
// install has nothing running to compare; one it would upgrade is about to have
// its spec overwritten, so a spec-level difference is noise against a manifest
// the sync axis already reports as out of date. What is left is exactly the
// case nothing else can see: a release git has not touched whose services no
// longer match it.
//
// A release that cannot be read reports Unknown rather than failing the
// reconcile — this is a read for a reporting axis, and a daemon hiccup does not
// make the deploy wrong. It is also not converged: the controller does not
// write on the strength of a read it could not make.
func (r *Reconciler) liveDrift(spec application.Spec, plan *charts.Plan, views map[string]releaseView, nets drift.NetworkNames) map[string]*application.ReleaseDrift {
	if spec.DriftDetection != application.DriftLive {
		return nil
	}

	out := make(map[string]*application.ReleaseDrift, len(plan.Releases))
	for _, rp := range plan.Releases {
		if rp.Action != charts.ActionUnchanged {
			continue
		}
		v, ok := views[rp.Name]
		if !ok {
			continue
		}
		// Either failure leaves nothing to compare: one is the running services,
		// the other the manifest they would be compared against.
		if err := errors.Join(v.err, v.desiredErr); err != nil {
			out[rp.Name] = &application.ReleaseDrift{
				State:   application.DriftStateUnknown,
				Message: err.Error(),
			}
			continue
		}
		out[rp.Name] = drift.Live(v.desired, v.live, nets)
	}
	return out
}

// networkNames reads the swarm's networks by id, for the one compared field that
// a spec stores as one.
//
// Read once per reconcile rather than per release, because it is a property of
// the swarm and not of a stack, and only in live mode because nothing else looks
// at it. A backend that does not implement the seam, or a listing that fails,
// yields nil and the attachment comparison is skipped: this is a read for a
// reporting axis, and losing one field is not a reason to fail a reconcile or to
// call an otherwise readable release unknown.
func (r *Reconciler) networkNames(ctx context.Context, spec application.Spec, ldb capability.LiveDrift, live bool) drift.NetworkNames {
	if !live {
		return nil
	}
	nn, ok := ldb.(capability.NetworkNamer)
	if !ok {
		return nil
	}
	names, err := nn.LiveNetworkNames(ctx)
	if err != nil {
		r.log.Warn("could not name the swarm's networks, so no release's attached networks can be compared",
			"application", spec.Name, "error", err)
		return nil
	}
	return names
}

// departed names the services running under each release that its manifest no
// longer declares and that a revision this controller stamped for this
// application did.
//
// That third clause is what makes deleting safe, and note what it is not: the
// stack's namespace label. The label is the only thing tying a service to a
// release, and anything can carry it — a sidecar somebody attached by hand reads
// exactly like a service we installed. A stored revision does not: this
// controller wrote it, it names the owner, and it never changes afterwards. The
// same rule as #62 one scope down — the label says where a service lives, the
// record says whose it is.
//
// A release with no candidates costs nothing beyond the read that has already
// happened. One with candidates reads its history once and walks it newest
// first, converting a revision's manifest only while something is still
// unaccounted for, so the ordinary case reads one revision rather than a whole
// history.
func (r *Reconciler) departed(ctx context.Context, e *appEntry, spec application.Spec, ldb capability.LiveDrift, engine Engine, plan *charts.Plan, views map[string]releaseView) map[string]doomedSet {
	var out map[string]doomedSet
	// The counts as they stand, and the counts this pass leaves behind. Only a
	// resource that is still a candidate is carried over, which is what keeps
	// the map from growing a key per resource this application has ever
	// dropped — and what lets a resource somebody removed by hand start again
	// from nothing if its name ever comes back.
	was, still := r.failedPrunes(e), map[string]pruneTries{}
	defer func() { r.recordPruneFailures(e, still) }()

	for _, rp := range plan.Releases {
		v, ok := views[rp.Name]
		if !ok || v.err != nil {
			continue
		}
		declared := declaredNames(v.declared)
		candidates := resourceNames{services: prune.Undeclared(runningNames(v.live), declared.services)}
		// A read that failed proves nothing either way, so the kinds it covered
		// are candidates for nothing while the services carry on.
		if v.resErr == nil {
			configs, secrets := inUse(v.live)
			candidates.networks = prune.Undeclared(names(v.networks), declared.networks)
			candidates.configs = unused(prune.Undeclared(names(v.configs), declared.configs), configs)
			candidates.secrets = unused(prune.Undeclared(names(v.secrets), declared.secrets), secrets)
		}
		if candidates.empty() {
			continue
		}
		claimed := r.claimed(ctx, spec, ldb, engine, rp.Name, candidates)
		if claimed.empty() {
			continue
		}

		var set doomedSet
		for _, name := range claimed.services {
			set.services = append(set.services, departedService{
				name:    name,
				id:      v.live[name].ID,
				volumes: mountedVolumes(v.live[name]),
			})
		}
		// Configs, then secrets, then networks: the order RemoveStack removes
		// them in, which is the order they stop being referenced in.
		for _, name := range claimed.configs {
			set.add(departedResource{application.ResourceConfig, name, v.configs[name]}, rp.Name, was, still)
		}
		for _, name := range claimed.secrets {
			set.add(departedResource{application.ResourceSecret, name, v.secrets[name]}, rp.Name, was, still)
		}
		for _, name := range claimed.networks {
			set.add(departedResource{application.ResourceNetwork, name, v.networks[name]}, rp.Name, was, still)
		}
		if len(set.retained) > 0 {
			// Every pass it is still there, not once when it was given up on.
			// This is a condition an operator has to be able to find rather than
			// one that scrolled past hours ago, and the sweep has no other way
			// to say so — it is deliberately absent from the status, which
			// reports what a sync will do and no longer intends to do anything
			// about these.
			r.log.Warn("resources the release no longer declares could not be removed and will not be tried again; "+
				"remove them by hand once whatever still references them is gone",
				"application", spec.Name, "release", rp.Name,
				"resources", resourceLabels(set.retained), "attempts", maxPruneAttempts)
		}

		if out == nil {
			out = make(map[string]doomedSet, len(plan.Releases))
		}
		out[rp.Name] = set
	}
	return out
}

// add files one proved resource under whichever of the two lists its history
// puts it in, and carries that history into the next pass.
func (d *doomedSet) add(res departedResource, release string, was, still map[string]pruneTries) {
	key := pruneKey(release, res)
	tries := was[key]
	if tries.counted > 0 {
		still[key] = tries
	}
	if tries.counted >= maxPruneAttempts {
		d.retained = append(d.retained, res)
		return
	}
	d.resources = append(d.resources, res)
}

// resourceLabels renders resources for a log line, kind included: the name
// alone does not say which of the three to go and look at.
func resourceLabels(res []departedResource) []string {
	out := make([]string, 0, len(res))
	for _, r := range res {
		out = append(out, string(r.kind)+" "+r.name)
	}
	return out
}

// claimed walks a release's stored revisions, newest first, and returns the
// candidates one of this application's own revisions declared.
//
// A history that cannot be read prunes nothing. So does a revision that cannot
// be converted — it is no evidence either way, and an older one may still claim
// what it could not.
//
// Which conversion answers that matters, and is why capability.DeclaredLister
// exists: this asks what a revision from the past declared, so it must not depend
// on any of it still existing. A backend that cannot answer that falls back to
// the resolving conversion, which is what this did before #87 — the same claims,
// lost in the same narrow case, rather than no sweep at all.
func (r *Reconciler) claimed(ctx context.Context, spec application.Spec, ldb capability.LiveDrift, engine Engine, release string, candidates resourceNames) resourceNames {
	readDeclared := declaredReader(ldb)

	revisions, err := engine.History(ctx, release)
	if err != nil {
		r.log.Warn("could not read a release's history, so none of its resources can be pruned",
			"application", spec.Name, "release", release, "error", err)
		return resourceNames{}
	}

	var claimed resourceNames
	rest := candidates
	for i := len(revisions) - 1; i >= 0 && !rest.empty(); i-- {
		rev := revisions[i]
		if app, ok := prune.Owner(rev, r.controller); !ok || app != spec.Name {
			continue
		}
		stack, err := readDeclared(ctx, capability.ManifestRequest{Name: release, Manifest: rev.Manifest, Files: rev.Files})
		if err != nil {
			r.log.Warn("could not read what a stored revision declared",
				"application", spec.Name, "release", release,
				"revision", rev.Revision, "error", err)
			continue
		}
		// One conversion answers all four kinds, so sweeping four costs what
		// sweeping one did.
		declared := declaredNames(stack)
		var found resourceNames
		found.services, rest.services = prune.Claim(rest.services, declared.services)
		found.networks, rest.networks = prune.Claim(rest.networks, declared.networks)
		found.configs, rest.configs = prune.Claim(rest.configs, declared.configs)
		found.secrets, rest.secrets = prune.Claim(rest.secrets, declared.secrets)
		claimed.services = append(claimed.services, found.services...)
		claimed.networks = append(claimed.networks, found.networks...)
		claimed.configs = append(claimed.configs, found.configs...)
		claimed.secrets = append(claimed.secrets, found.secrets...)
	}
	slices.Sort(claimed.services)
	slices.Sort(claimed.networks)
	slices.Sort(claimed.configs)
	slices.Sort(claimed.secrets)
	return claimed
}

// withOrphans records what the sweep found on the drift axis, so that a deletion
// is visible in the status and not only in the log.
//
// In live mode the services are already reported as unexpected and this only
// marks them, which is the difference between "something is running here that
// the manifest does not declare" and "this goes on the next sync". In manifest
// mode liveDrift does not run at all, so a report is built carrying the orphans
// and nothing else: no field comparison was performed and none is implied. That
// is the one place this feature adds a drift axis where manifest mode had none,
// and it is deliberate — deleting a service with no record of it anywhere but a
// log line would be worse.
//
// A release whose every candidate has been retained is skipped entirely, and
// with it the DriftStateDetected that record folds through to SyncOutOfSync.
// Both mean "the next sync puts this right", and for a resource this controller
// has stopped trying to delete that is false — saying it anyway is what leaves
// an application permanently out of sync over something nothing here will ever
// do. The record of it is the warning departed raises on every pass, which is
// the honest shape for a finding whose remedy is a person.
func withOrphans(drifts map[string]*application.ReleaseDrift, doomed map[string]doomedSet) map[string]*application.ReleaseDrift {
	if actionable(doomed) == 0 {
		return drifts
	}
	if drifts == nil {
		drifts = make(map[string]*application.ReleaseDrift, len(doomed))
	}

	for release, set := range doomed {
		if set.empty() {
			continue
		}
		rd := drifts[release]
		if rd == nil {
			rd = &application.ReleaseDrift{}
			drifts[release] = rd
		}
		for _, svc := range set.services {
			if !markOrphaned(rd, svc.name) {
				rd.Services = append(rd.Services, application.ServiceDrift{
					Name:     svc.name,
					Reason:   application.DriftUnexpected,
					Orphaned: true,
				})
			}
		}
		// Appended rather than marked: nothing else reports these kinds, so
		// there is never an existing entry to find. drift.Live compares
		// services and only services.
		for _, res := range set.resources {
			rd.Resources = append(rd.Resources, application.ResourceDrift{Kind: res.kind, Name: res.name})
		}
		rd.State = application.DriftStateDetected
	}
	return drifts
}

// markOrphaned marks an already-reported service and says whether it found one.
func markOrphaned(rd *application.ReleaseDrift, name string) bool {
	for i := range rd.Services {
		if rd.Services[i].Name == name {
			rd.Services[i].Orphaned = true
			return true
		}
	}
	return false
}

// runningNames is the scoped names of what is deployed.
func runningNames(live map[string]swarm.Service) []string {
	out := make([]string, 0, len(live))
	for name := range live {
		out = append(out, name)
	}
	return out
}

// inUse names the configs and secrets a running service references, in its spec
// or in the spec a rollback would return it to.
//
// Swarm refuses to remove a config or secret a service's spec references, and
// that is all it checks. PreviousSpec is what a rollback deploys — `docker
// service rollback`, or an update whose failure_action is rollback — so one
// referenced only there is removable, and removing it leaves the rollback nothing
// to start. The services were read before the apply, which moves each updated
// spec into PreviousSpec, so the spec read here is held as well: by the time the
// sweep runs it is the previous one.
//
// The cost is one generation per service: a superseded config or secret goes on
// the pass after the service's next update has moved it out of PreviousSpec,
// rather than straight after the update that superseded it.
func inUse(live map[string]swarm.Service) (configs, secrets map[string]struct{}) {
	configs, secrets = map[string]struct{}{}, map[string]struct{}{}
	for _, svc := range live {
		for _, spec := range []*swarm.ServiceSpec{&svc.Spec, svc.PreviousSpec} {
			if spec == nil || spec.TaskTemplate.ContainerSpec == nil {
				continue
			}
			for _, ref := range spec.TaskTemplate.ContainerSpec.Configs {
				if ref != nil {
					configs[ref.ConfigName] = struct{}{}
				}
			}
			for _, ref := range spec.TaskTemplate.ContainerSpec.Secrets {
				if ref != nil {
					secrets[ref.SecretName] = struct{}{}
				}
			}
		}
	}
	return configs, secrets
}

// unused is candidates less the names in use.
func unused(candidates []string, used map[string]struct{}) []string {
	return slices.DeleteFunc(candidates, func(name string) bool {
		_, held := used[name]
		return held
	})
}

// names is the keys of a scoped-name-to-id map.
func names(live map[string]string) []string {
	out := make([]string, 0, len(live))
	for name := range live {
		out = append(out, name)
	}
	return out
}

// declaredNames is the scoped names a manifest declares, by kind.
//
// The scoped name is what the live resource carries and the only key the two
// sides can be matched on, which is also why drift.Live keys on it. Every name
// here is already scoped: docker/cli's convert prefixes the namespace, and a
// manifest that set an explicit `name:` gets that name on both sides.
//
// External declarations are absent from all four lists, because convert drops
// them: an external resource is not ours to create and so is not ours to delete.
// That it is missing from the declared side is not a hazard — an external
// resource carries no namespace label either, so it is never a candidate, and no
// revision's manifest can claim one.
func declaredNames(stack *compose.Stack) resourceNames {
	if stack == nil {
		return resourceNames{}
	}
	out := resourceNames{
		services: make([]string, 0, len(stack.Services)),
		networks: make([]string, 0, len(stack.Networks)),
		configs:  make([]string, 0, len(stack.Configs)),
		secrets:  make([]string, 0, len(stack.Secrets)),
	}
	for _, svc := range stack.Services {
		out.services = append(out.services, svc.Spec.Name)
	}
	for _, nw := range stack.Networks {
		out.networks = append(out.networks, nw.Name)
	}
	for _, cfg := range stack.Configs {
		out.configs = append(out.configs, cfg.Name)
	}
	for _, sec := range stack.Secrets {
		out.secrets = append(out.secrets, sec.Name)
	}
	return out
}

// liveResources reads the other three kinds carrying a release's namespace.
//
// All three or none: a partial read cannot be told apart from a release that
// genuinely has none of that kind, and the difference decides whether something
// gets deleted.
func liveResources(ctx context.Context, rl capability.ResourceLister, release string) (networks, configs, secrets map[string]string, err error) {
	if networks, err = rl.LiveNetworks(ctx, release); err != nil {
		return nil, nil, nil, err
	}
	if configs, err = rl.LiveConfigs(ctx, release); err != nil {
		return nil, nil, nil, err
	}
	if secrets, err = rl.LiveSecrets(ctx, release); err != nil {
		return nil, nil, nil, err
	}
	return networks, configs, secrets, nil
}

// mountedVolumes names the volumes a service mounts, for reporting when it is
// pruned. Bind mounts and tmpfs are not named resources and are left out.
func mountedVolumes(s swarm.Service) []string {
	cs := s.Spec.TaskTemplate.ContainerSpec
	if cs == nil {
		return nil
	}
	var out []string
	for _, m := range cs.Mounts {
		if m.Type == mount.TypeVolume && m.Source != "" {
			out = append(out, m.Source)
		}
	}
	slices.Sort(out)
	return out
}

// driftedReleases names the releases matching want, in plan order.
func driftedReleases(plan *charts.Plan, live map[string]*application.ReleaseDrift, want func(*application.ReleaseDrift) bool) []string {
	if len(live) == 0 {
		return nil
	}
	var out []string
	for _, rp := range plan.Releases {
		if want(live[rp.Name]) {
			out = append(out, rp.Name)
		}
	}
	return out
}

// detected is a release whose live comparison found a difference. Unknown is
// deliberately not one: a comparison that could not be made has found nothing.
func detected(d *application.ReleaseDrift) bool {
	return d != nil && d.State == application.DriftStateDetected
}

// convergeable is a release that redeploying its manifest could actually put
// right.
//
// A modified service is rewritten and a missing one is created, so both are
// fixable. An *unexpected* service is not: applying deletes nothing — by design,
// established in Phase 1 and unchanged here — so a redeploy would leave it
// exactly where it is and the next reconcile would find it again. Treating it as
// convergeable would redeploy the whole stack on every tick forever, raising a
// correction event each time, while never removing the one thing it was
// reacting to.
//
// So it is reported and not converged. Putting it right means deleting the
// service, which is a different verb on a different list: syncPolicy.pruneResources
// and the sweep in departed, which deletes only what this controller can prove it
// installed. With that off — the default — the application stays out of sync,
// which is the truth.
//
// A RolledBack service goes further and vetoes the whole release, sibling
// differences included. Swarm reverted that spec because it would not converge,
// so re-applying the manifest re-applies the rejected spec — and a deploy is
// release-granular, with no way to rewrite the service beside it without also
// rewriting this one. Correcting anyway would push, be rolled back, and find the
// same drift next interval, for ever — a drift-converged event and a
// live-drift-detected event apiece, every interval, while nothing converges
// (swarmcli-cd#90). The release is reported, the daemon's reason is carried on the
// service, and the remedy is a commit — which arrives as an upgrade rather than as
// drift, and clears the state with it.
func convergeable(d *application.ReleaseDrift) bool {
	if !detected(d) {
		return false
	}
	for _, svc := range d.Services {
		if svc.Reason == application.DriftRolledBack {
			return false
		}
	}
	for _, svc := range d.Services {
		if svc.Reason == application.DriftModified || svc.Reason == application.DriftMissing {
			return true
		}
	}
	return false
}

// correcting names the services a redeploy of the release is being made for:
// the ones the comparison found modified or missing, and nothing else.
//
// It is what a correction may be judged by. An unexpected service — running
// under the release's namespace label and declared by nothing — is not in the
// deploy at all, because applying deletes nothing and writes only what the
// manifest declares. Judging the write by one of those means judging it by
// something it never touched.
func correcting(d *application.ReleaseDrift) []string {
	if d == nil {
		return nil
	}
	var out []string
	for _, svc := range d.Services {
		if svc.Reason == application.DriftModified || svc.Reason == application.DriftMissing {
			out = append(out, svc.Name)
		}
	}
	return out
}

// asDeclared names the services of a release the live comparison found running
// exactly what the repository declares: everything it read and did not report.
//
// It is this half of the reading that health needs and never had. drift/live.go
// already decides that a rollback which restored what git wants is history
// rather than a finding — that is what makes it not drift — and the health axis
// took the opposite view of the same service, because CE's Convergence reads
// rollback_completed as wedged. That is right for its own caller, waitReady
// polling a service it has just written. It is wrong here, where the polling
// never stops and the status can be weeks old: no drift, so no redeploy, so no
// ServiceUpdate, so nothing ever clears it and the release reads Degraded for
// ever (#130). What health does with this is health's; all this says is what was
// compared and found equal.
//
// A service the comparison reported at all is left out, unexpected ones
// included: one it found running nothing the repository declares is not one it
// found running what the repository declares.
//
// Nil whenever nothing was compared. Manifest mode makes no live comparison, and
// a release whose live state could not be read reports Unknown; neither proves
// anything about any service. "Equal" also means equal in the fields drift
// compares, which is an allowlist — the same evidence the whole mode acts on,
// and no weaker here than it is there.
func asDeclared(states []charts.ServiceState, rd *application.ReleaseDrift) []string {
	if rd == nil || rd.State == application.DriftStateUnknown {
		return nil
	}
	out := make([]string, 0, len(states))
	for _, s := range states {
		if !slices.ContainsFunc(rd.Services, func(sd application.ServiceDrift) bool { return sd.Name == s.Name }) {
			out = append(out, s.Name)
		}
	}
	return out
}

// loop reconciles one application on its own schedule, reading its current spec
// each tick so a Replace is picked up without the loop being restarted.
//
// It runs on the entry's context, so it stops when the application is removed
// and when the controller does, through the same cancel.
//
// A poke short-circuits whatever wait it is in, because that wait is a backoff
// earned by a spec this loop is no longer reconciling. Without it the one edit
// that could fix a failing application was the one thing that could not shorten
// its backoff — the timer is a local here, so clearing the count Replace can now
// reach would still leave the current window running — and the wait grows with
// how long the mistake went unnoticed, which is the shape appset.Loop.Run
// rejects one tier up for the same reason (#160).
func (r *Reconciler) loop(e *appEntry) {
	timer := time.NewTimer(0)
	defer timer.Stop()

	for {
		select {
		case <-e.ctx.Done():
			return
		case <-timer.C:
		case <-e.wake:
			// Nothing to stop or drain. The Reset at the bottom is the only place
			// this loop's schedule is set, and since Go 1.23 a timer channel holds
			// no value for a fire nobody was waiting on — so the timer still armed
			// from the old schedule cannot deliver a tick after this one.
		}

		err := r.sync(e.ctx, e, false)
		// A cancelled context is a shutdown, not a failure to back off from.
		if err != nil && e.ctx.Err() != nil {
			return
		}
		failures := r.noteFailure(e, err)
		if err != nil {
			r.log.Error("reconcile failed", "application", e.name, "failures", failures, "error", err)
		}

		timer.Reset(backoff(r.intervalFor(r.currentSpec(e)), failures))
	}
}

// noteFailure records how one reconcile went and returns how many have failed in
// a row, which is what the loop's backoff is computed from. A success clears the
// count, and so does Replace.
//
// An application that has left the set counts nothing and reports none: its loop
// is already cancelled, and the entry it would be writing to is no longer the one
// that name resolves to.
func (r *Reconciler) noteFailure(e *appEntry, err error) int {
	r.mu.Lock()
	defer r.mu.Unlock()
	if !r.currentLocked(e) {
		return 0
	}
	if err == nil {
		e.failures = 0
	} else {
		e.failures++
	}
	return e.failures
}

// intervalFor is how long this application waits between ticks: its own
// syncPolicy.interval, floored, or the controller-wide one.
//
// The floor is on the application's number and not on the controller's, because
// only one of the two is untrusted. syncPolicy.interval arrives in the app set,
// which is itself reconciled from git — so whoever can commit to that repository
// chooses it — while the controller-wide interval is set once by whoever runs
// the controller, and a deployment that wants to reconcile everything every
// second is entitled to say so about its own machine.
//
// Clamped rather than refused. Refusing at load time would stop the whole file
// from being applied, so one bad interval would freeze every other application's
// updates — a worse failure than the one being prevented. The `validate` command
// refuses it instead, which is where an operator finds out before committing,
// and noteInterval says so once at the point the spec is adopted so a clamped
// application is not silently slower than it asked to be.
func (r *Reconciler) intervalFor(spec application.Spec) time.Duration {
	if d := time.Duration(spec.SyncPolicy.Interval); d > 0 {
		return max(d, application.MinInterval)
	}
	return r.interval
}

// noteInterval says once that an application asked to reconcile faster than the
// floor allows.
//
// At the three points a spec enters the set rather than in intervalFor, which
// runs every tick: at the floor a warning there would be several thousand
// identical lines a day, and the thing an operator needs to know is that the
// number they wrote is not the number in force.
func (r *Reconciler) noteInterval(spec application.Spec) {
	if d := time.Duration(spec.SyncPolicy.Interval); d > 0 && d < application.MinInterval {
		r.log.Warn("syncPolicy.interval is below the floor and has been clamped",
			"application", spec.Name, "declared", d, "using", application.MinInterval)
	}
}

// backoff doubles the interval per consecutive failure, up to maxBackoff.
func backoff(interval time.Duration, failures int) time.Duration {
	if failures <= 0 {
		return interval
	}
	if failures > maxBackoffShift {
		failures = maxBackoffShift
	}
	d := interval << failures
	if d > maxBackoff || d <= 0 {
		return maxBackoff
	}
	return d
}

// cancelled reports that an error is the controller stopping rather than
// something going wrong.
//
// loop above already makes that judgement for the backoff, and everything that
// reports needs the same one. Two routine triggers made it a lie: every rolling
// restart cancels each application's context mid-flight — near-certain under
// syncPolicy.wait, where an apply blocks for as long as the rollout takes — and
// Remove cancels the application it is retiring. Both arrived as context.Canceled
// wrapped in whatever the call was doing at the time, were dispatched as
// sync-failed and recorded as an application-level error, and so paged somebody
// for a clean shutdown or for one application cleanly retired (#107).
//
// context.Canceled only. A deadline that expired is a timeout, which is a real
// failure and exactly what syncPolicy.timeout exists to report.
func cancelled(err error) bool { return errors.Is(err, context.Canceled) }

// entry resolves an application name to the entry that currently holds it.
func (r *Reconciler) entry(app string) (*appEntry, error) {
	r.mu.RLock()
	defer r.mu.RUnlock()
	if e, ok := r.apps[app]; ok {
		return e, nil
	}
	return nil, fmt.Errorf("no such application '%s'", app)
}

// Refresh asks one application's loop to reconcile now rather than when its
// timer says so. It is what a webhook delivery triggers.
//
// A wake rather than SyncNow, because a push says the repository moved, not
// that anybody decided to deploy it: the pass is the loop's own, so a manual
// policy plans and reports the drift without applying it, exactly as a tick
// would. It returns without waiting, and a refresh arriving while one is
// already pending is the same refresh (see poke).
func (r *Reconciler) Refresh(app string) error {
	e, err := r.entry(app)
	if err != nil {
		return err
	}
	e.poke()
	return nil
}

// Sync reconciles one application now, applying if its policy allows.
func (r *Reconciler) Sync(ctx context.Context, app string) error {
	e, err := r.entry(app)
	if err != nil {
		return err
	}
	return r.sync(ctx, e, false)
}

// SyncNow reconciles one application now and applies whatever the plan
// contains, whether or not the policy is automated. It is what the API's sync
// action calls: a manual policy means "do not deploy on a schedule", not "never
// deploy".
//
// Requests that arrive while one is already running collapse onto the single
// one already queued, and the extras return application.ErrSyncPending. Without
// that, N requests all serialised on the lease and redeployed the swarm N
// times, with the scheduled tick queued behind all of them — at twenty requests
// under a wait policy the application went unobserved for over an hour.
//
// The queue slot goes back the moment this sync starts rather than when it
// finishes. A request arriving while one runs is asking about a repository this
// one has already read, so coalescing it there would silently drop a fix
// somebody had just pushed.
func (r *Reconciler) SyncNow(ctx context.Context, app string) error {
	run, err := r.AcceptSync(app)
	if err != nil {
		return err
	}
	return run(ctx)
}

// AcceptSync reserves an application's manual-sync slot and returns the sync to
// run, or application.ErrSyncPending if one is already running with another
// queued behind it.
//
// The split exists so the caller can detach the work and still answer honestly.
// The API returns 202 before the sync has done anything, so if the decision to
// coalesce were made inside the detached goroutine the response would already
// have gone out claiming a sync was started that never was.
func (r *Reconciler) AcceptSync(app string) (func(context.Context) error, error) {
	e, err := r.entry(app)
	if err != nil {
		return nil, err
	}

	select {
	case e.pending <- struct{}{}:
	default:
		return nil, application.ErrSyncPending
	}

	return func(ctx context.Context) error {
		work, release, err := e.acquire(ctx)
		<-e.pending
		if err != nil {
			return err
		}
		defer release()
		return r.reconcile(work, e, true)
	}, nil
}

// sync takes the application's lease and reconciles it.
func (r *Reconciler) sync(ctx context.Context, e *appEntry, force bool) error {
	work, release, err := e.acquire(ctx)
	if err != nil {
		return err
	}
	defer release()
	return r.reconcile(work, e, force)
}

// reconcile is one pass over one application, with the lease already held.
//
// The recover is what keeps one application's panic from being every
// application's outage. Nothing in this repository recovered anywhere, so a
// panic in one loop took down the process — every other application's reconcile,
// the app-set loop, and the API that would have explained it — which is exactly
// the blast radius this package's own doc comment rejects for an unreachable
// repository. Under Swarm the task restarts, so the symptom was a controller
// restart-looping on one bad application with the trace only in the daemon's
// logs and no per-application attribution.
//
// It becomes an ordinary reconcile failure, which needs no new state: setError
// records it against the application, the loop counts it and backs off, and a
// deterministic panic therefore settles at one stack trace every thirty minutes
// on the one application rather than a restart loop. Fixing the cause is picked
// up on the next tick, with no restart needed.
func (r *Reconciler) reconcile(ctx context.Context, e *appEntry, force bool) (err error) {
	defer func() {
		if p := recover(); p != nil {
			err = fmt.Errorf("panic reconciling '%s': %v", e.name, p)
			// The stack is the only thing that makes a recovered panic
			// diagnosable, and it is not in the error because the error is what
			// the status endpoint publishes.
			r.log.Error("recovered a panic reconciling an application",
				"application", e.name, "panic", p, "stack", string(debug.Stack()))
		}
		if err != nil {
			r.setError(e, err)
		}
	}()

	// Read the current spec now: a Replace may have swapped it while this
	// reconcile waited for the lease, and the swapped-in spec is the one to act
	// on.
	return r.reconcileHeld(ctx, e, r.currentSpec(e), force)
}

func (r *Reconciler) reconcileHeld(ctx context.Context, e *appEntry, spec application.Spec, force bool) error {
	checkout, err := r.fetch.Fetch(ctx, spec.Name, spec.Source)
	if err != nil {
		return fmt.Errorf("fetching source: %w", err)
	}

	built, err := r.build.Build(ctx, spec.Name, spec.Source, checkout)
	if err != nil {
		return fmt.Errorf("reading source: %w", err)
	}

	backend, err := r.swarms.Backend(ctx, swarms.Target{Swarm: spec.Destination.Swarm})
	if err != nil {
		return fmt.Errorf("resolving destination: %w", err)
	}
	// The cached revisions are one swarm's records, and a Replace may have moved
	// the destination since they were read.
	if e.revisionsSwarm != spec.Destination.Swarm {
		e.revisions, e.revisionsSwarm = nil, spec.Destination.Swarm
	}
	backend = withRegistryAuth(backend, r.registryAuth(spec.Name))
	backend = withForbiddenSecrets(backend, r.forbidden)
	backend = withAllowedReferences(backend, spec.Allow)
	backend = withAdopt(backend, spec)
	backend = r.withOutOfBandNotifier(ctx, backend, spec)
	// One sink for the whole pass, not one per deploy. The write that replaces
	// this controller can be handed back by the apply or by a drift correction —
	// converge writes through DeployStack directly — and a deferral taken by
	// whichever ran second would otherwise be the only one issued.
	var replaceSelf func(context.Context) error
	backend, err = withSelfRelease(backend, spec, func(apply func(context.Context) error) { replaceSelf = apply })
	if err != nil {
		return err
	}
	engine := r.newEngine(backend)

	plan, err := engine.PlanApply(ctx, built.ReleaseFile, built.Charts, charts.PlanOptions{
		// The controller's own namespace. The command line stamps "apply/", so
		// a release file applied by hand and an application reconciled here can
		// never claim each other's releases — and classifying against this id
		// rather than the file's is what lets this application recognise the
		// releases it installed itself.
		Owner:    application.OwnerID(r.controller, spec.Name),
		ReadFile: built.ReadFile,
	})
	if err != nil {
		return fmt.Errorf("planning: %w", err)
	}

	live, doomed := r.observe(ctx, e, spec, backend, engine, plan)
	// Two lists, because reporting and acting are not the same set: everything
	// found is reported, and only what a redeploy could actually put right is
	// acted on. A third thing is acted on and is not a redeploy at all — doomed
	// names the services this application installed and no longer declares,
	// which no deploy can remove because applying deletes nothing.
	drifted := driftedReleases(plan, live, detected)
	fixable := driftedReleases(plan, live, convergeable)
	// An interrupted release is redeployed through the engine below, never by a
	// converge, which would deploy its whole manifest at once — so it is taken
	// out of what converge acts on, and of the live reading converge re-derives
	// that from.
	resumed, resume := resuming(plan, r.interruptedSet(e))
	applyLive := live
	if len(resume) > 0 {
		fixable = slices.DeleteFunc(fixable, func(name string) bool { return slices.Contains(resume, name) })
		applyLive = maps.Clone(live)
		for _, name := range resume {
			delete(applyLive, name)
		}
	}

	// Read before recording: record overwrites the states this compares
	// against, so asking afterwards would always find them equal and drift
	// would never look like a transition.
	was := r.syncState(e)
	wasLive := r.driftState(e)
	r.record(ctx, e, backend, engine, plan, checkout, nil, live)

	// Both notifications come before the gate below, because something found and
	// not correctable is exactly the case an operator has to be told about: the
	// controller will not act on it, so nothing else will say so.
	//
	// The git one is gated on the plan rather than on the state, because the
	// state now goes out-of-sync for live drift too. One change must not produce
	// two notifications saying different things about it.
	install, upgrade, _ := plan.Counts()
	if install+upgrade > 0 && was != application.SyncOutOfSync {
		// Only on the transition. A manual-policy application sits out of
		// sync indefinitely by design, and notifying every tick would train
		// an operator to ignore the one that matters.
		dispatch(ctx, spec, notify.Event{
			Type:     notify.DriftDetected,
			Revision: checkout.Revision,
			At:       r.now(),
		})
	}
	if len(drifted) > 0 && wasLive != application.DriftStateDetected {
		dispatch(ctx, spec, notify.Event{
			Type:     notify.LiveDriftDetected,
			Revision: checkout.Revision,
			At:       r.now(),
			Message:  "the running services of " + strings.Join(drifted, ", ") + " no longer match the repository",
		})
	}

	if install+upgrade == 0 {
		// This render matched what is stored, so whatever the last apply could
		// not reproduce, this plan did. Clearing here rather than only after the
		// next apply is what keeps a chart that renders unstably *sometimes* —
		// a date rolling over at midnight is the honest version of it — from
		// staying held, and with it its drift correction, at a revision it has
		// since settled at.
		r.setUnstable(e, "", nil)
	}
	// An automated pass does not resume a rollout while a service in the
	// release is not running. The engine holds back only the marked services
	// that are up, so resuming while a peer is still down rolls the next peer
	// with it down: two members of a three-node cluster out at once. record has
	// just decided which releases wait; an explicit sync is not held.
	if !force {
		resumed = holding(resumed, r.waitingToResume(e))
	}
	rInstall, rUpgrade, _ := resumed.Counts()
	if rInstall+rUpgrade+len(fixable)+actionable(doomed) == 0 {
		return nil
	}
	if !spec.SyncPolicy.Automated && !force {
		return nil
	}
	// Before checkCompat and before anything is written: an application whose
	// last apply did not settle is held here. A forced sync is not subject to it
	// — an operator asking explicitly is the way past.
	if !force {
		if err := r.checkReproducible(e, checkout.Revision); err != nil {
			return err
		}
	}
	// The resumed plan from here on: what is checked, claimed and applied is
	// what will be deployed, interrupted releases included.
	if err := checkCompat(resumed); err != nil {
		return err
	}
	release, err := r.claimInstalls(e, resumed)
	if err != nil {
		return err
	}
	defer release()
	if err := r.apply(ctx, e, spec, backend, engine, resumed, built, checkout, applyLive, doomed); err != nil {
		return err
	}
	return r.replaceSelf(ctx, spec, checkout.Revision, replaceSelf)
}

// checkCompat refuses a plan containing a release this build's chart engine is
// too old for.
//
// PlanApply records the finding and never acts on it, because the layer that
// knows whether refusing is appropriate is the caller. Here it always is: this
// is an unattended reconciler with no operator to ask, and a chart declaring an
// engine floor usually fails inside Render anyway — with whatever error the
// missing feature happens to produce, minutes later and pointing at the wrong
// thing. Refusing names the version to upgrade to instead.
//
// The whole plan is gated before any of it is applied, matching PlanApply's
// contract and CE's own gate in cli/apply.go: a release that cannot run must
// not leave the swarm half converged. Releases that would be unchanged are
// exempt — they are already deployed, and applying will not touch them.
func checkCompat(plan *charts.Plan) error {
	var refused []string
	for _, release := range plan.Releases {
		if release.Action == charts.ActionUnchanged {
			continue
		}
		if release.Compat.Status == charts.CompatIncompatible {
			refused = append(refused, release.Compat.Message(""))
		}
	}
	if len(refused) == 0 {
		return nil
	}
	return fmt.Errorf("refusing to apply: %s", strings.Join(refused, "; "))
}

// claimInstalls marks the releases a plan installs as being installed by e, and
// returns the call that clears the mark. It refuses the plan while another
// application is installing a release whose name collides with one of them
// (application.ReleasesCollide).
//
// The backend refuses an install that collides with a release that has records
// (rejectRecordedCollision), but the chart engine writes those only after
// DeployStack returns, and applications deploy in their own goroutines: two
// colliding installs at once would both find none. So the mark is taken and
// compared under one lock, and held until the apply is over — by when the
// release that got there first has records, and the other is refused by those.
// An apply that deployed and then failed to write the record leaves none behind,
// which lets the other install in, and the first is then refused by its records.
// Only what is being installed marks and is compared: a release another
// application declares and has not installed holds nothing, so declaring a name
// is not a way to hold one, and a release already installed keeps deploying.
//
// Keyed by entry rather than by name, so that a retired entry still finishing
// its apply and its successor under the same name each clear only their own. An
// entry's own marks are never there to compare against: it holds its lease, and
// its last apply cleared them.
func (r *Reconciler) claimInstalls(e *appEntry, plan *charts.Plan) (func(), error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	var mine []string
	for _, rp := range plan.Releases {
		if rp.Action != charts.ActionInstall {
			continue
		}
		var held []string
		for _, names := range r.installing {
			for _, name := range names {
				if application.ReleasesCollide(rp.Name, name) {
					held = append(held, name)
				}
			}
		}
		if len(held) > 0 {
			return nil, fmt.Errorf("refusing to install release '%s' while release '%s' is being installed: Swarm "+
				"cannot keep apart what the two scope — names differing only in case are one name to it, and a "+
				"name followed by '_' is the other's prefix — so only one of them may be installed. Give the "+
				"release a name of its own", rp.Name, slices.Min(held))
		}
		mine = append(mine, rp.Name)
	}
	r.installing[e] = mine
	return func() {
		r.mu.Lock()
		defer r.mu.Unlock()
		delete(r.installing, e)
	}, nil
}

// unsettled names the releases a plan would still change, in plan order.
func unsettled(plan *charts.Plan) []string {
	var out []string
	for _, rp := range plan.Releases {
		if rp.Action != charts.ActionUnchanged {
			out = append(out, rp.Name)
		}
	}
	return out
}

// setUnstable records — or, with an empty revision, clears — the finding that an
// application's render is not reproducible.
func (r *Reconciler) setUnstable(e *appEntry, revision string, releases []string) {
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.currentLocked(e) {
		e.unstable, e.unstableReleases = revision, releases
	}
}

// checkReproducible refuses to deploy an application whose last apply did not
// settle at this revision.
//
// A chart that renders differently every time — `{{ now }}` in a label, uuidv4,
// randAlphaNum, all ordinary Helm idioms, and CE's renderFuncs removes only env,
// expandenv and getHostByName — makes every plan an upgrade. Nothing converges:
// each reconcile rewrites every service in the release, rolls every task, and
// writes another revision into raft. At the three-minute default that is a full
// rolling restart every three minutes and some 480 Docker Configs per release per
// day, indefinitely, on the manager node this controller runs on.
//
// The confirming re-plan has always been able to see it and only ever said so.
// This is the acting half: deployed once, still out of date on the very next
// render, is not a state another deploy improves. So the application is held at
// that revision, and the hold is released by the thing that could actually change
// the answer — a new commit, a changed spec, or an operator forcing a sync.
//
// The whole application is held rather than the offending release. An apply is
// not release-granular in the way that would help: the prune, the drift
// correction and the resource sweep all key off the same plan, and letting them
// act on a render nobody can reproduce is how a config gets deleted on the
// strength of one render and recreated by the next.
//
// It is not a backoff on top of a backoff. The reconcile loop already doubles its
// interval per consecutive failure, so returning an error here is what turns a
// three-minute redeploy loop into a thirty-minute one that deploys nothing while
// the status and the log say why.
func (r *Reconciler) checkReproducible(e *appEntry, revision string) error {
	r.mu.RLock()
	defer r.mu.RUnlock()

	if !r.currentLocked(e) || e.unstable == "" || e.unstable != revision {
		return nil
	}
	return fmt.Errorf("refusing to deploy %s again at %s: it was deployed and the very next render planned it as out of date once more, "+
		"so this chart does not render the same twice — a template using now, uuidv4 or randAlphaNum does exactly this. "+
		"Redeploying would roll every task and store another revision on every interval without ever converging, so it is held "+
		"until the revision changes, the application is edited, or a sync is requested",
		strings.Join(e.unstableReleases, ", "), revision)
}

// apply deploys the plan and then re-plans.
//
// Re-planning costs a second render, and it is worth it: it is the difference
// between reporting that a sync was attempted and observing that it landed. It
// also surfaces a chart whose render is not deterministic — one that would
// otherwise sit permanently out of sync, deploying on every single tick — on
// the first sync rather than never.
func (r *Reconciler) apply(ctx context.Context, e *appEntry, spec application.Spec, backend charts.Backend, engine Engine, plan *charts.Plan, built *source.Built, checkout git.Checkout, live map[string]*application.ReleaseDrift, doomed map[string]doomedSet) error {
	started := r.now()
	// Before sync-started, not after it. The event is what tells a screen to
	// re-read the status, and a re-read that beat this write would show the
	// previous sync's result with nothing saying another one is running.
	r.setInProgress(e, &application.SyncAttempt{
		Revision:  checkout.Revision,
		Subject:   checkout.Subject,
		StartedAt: started,
	})
	// Every exit, including the cancelled one that records no outcome. The
	// outcome paths have already cleared it by then — recordResult does — so
	// this is the backstop rather than the mechanism.
	defer r.setInProgress(e, nil)
	dispatch(ctx, spec, notify.Event{
		Type:     notify.SyncStarted,
		Revision: checkout.Revision,
		At:       started,
	})

	// Before the apply, for a workload where two instances at once is worse
	// than none: the departing release is gone before its replacement exists,
	// so a rename cannot make them overlap. A failure here stops the apply,
	// which is the point — proceeding would create the overlap this ordering
	// was chosen to avoid.
	if spec.SyncPolicy.PruneFirst {
		// Both sweeps, because pruneFirst is about not overlapping and a service
		// renamed within a template overlaps exactly as a renamed release does.
		// They are independent, so one failing is no reason not to attempt the
		// other, and either failing stops the apply.
		if err := errors.Join(
			r.prune(ctx, spec, backend, engine, plan.Orphaned),
			r.pruneServices(ctx, spec, backend, doomed),
		); err != nil {
			// Reported as a failed sync, which the other ordering's identical
			// failure deliberately is not. The asymmetry is the whole point of
			// the option: this sweep runs before the apply and stops it, so
			// nothing was deployed and the sync delivered none of what the
			// repository asked for. Below, the deploy has already landed and only
			// the cleanup did not, so its result stands.
			//
			// Returning bare left a sync-started with no outcome on the event
			// stream and a status still showing the *previous* sync's result —
			// so the one ordering that guarantees nothing is running was also the
			// one that reported the last time something was (#107).
			r.failSync(ctx, e, spec, checkout, started, err)
			return err
		}
	}

	// Whatever it writes, including a part of a plan that then fails, moves a
	// revision the status has cached.
	e.revisions = nil
	results, applyErr := engine.Apply(ctx, plan, charts.InstallOptions{
		// From the plan, not recomputed: apply must stamp the same owner it
		// classified against, or a release is installed under one id and the
		// next plan goes looking for its orphans under another.
		Owner:   plan.Owner,
		Wait:    spec.SyncPolicy.Wait,
		Timeout: time.Duration(spec.SyncPolicy.Timeout),
		// Resolved rather than passed straight through: an application that says
		// nothing gets application.DefaultHistoryMax, and only one that writes 0
		// down gets the engine's keep-everything.
		HistoryMax: spec.SyncPolicy.Retention(),
	})
	for _, res := range results {
		r.log.Info("release applied", "application", spec.Name, "release", res.Name, "action", res.Action, "revision", res.Revision)
	}

	// After the apply because the two are disjoint — a release the plan would
	// install or upgrade is never one this compared — and because a failed
	// apply is the wrong moment to start correcting something else.
	if applyErr == nil {
		applyErr = r.converge(ctx, spec, backend, engine, plan, live)
	}

	// A cancelled context is not an outcome and is dispatched as neither. The
	// controller is stopping, or Remove is retiring this application; both used
	// to arrive here as sync-failed carrying "context canceled" through every
	// notifier the deployment has, and to be written down as a failed sync. With
	// syncPolicy.wait an apply blocks for as long as the rollout takes, so a
	// clean `docker service update` of the controller paged somebody for each
	// application it caught mid-apply — which is most of them (#107).
	if cancelled(applyErr) {
		return fmt.Errorf("applying: %w", applyErr)
	}
	r.noteInterruptions(e, plan, results, checkout.Revision, applyErr)

	result := &application.SyncResult{
		Revision:   checkout.Revision,
		Subject:    checkout.Subject,
		StartedAt:  started,
		FinishedAt: r.now(),
		Succeeded:  applyErr == nil,
	}
	if applyErr != nil {
		result.Error = applyErr.Error()
	}

	notified := notify.Event{
		Type:     notify.SyncSucceeded,
		Revision: checkout.Revision,
		At:       result.FinishedAt,
	}
	if applyErr != nil {
		notified.Type = notify.SyncFailed
		notified.Message = applyErr.Error()
	}
	// Recorded before it is announced, on both sides. The outcome event is what
	// makes a screen re-read the status, and announcing first raced that read
	// against this write: it could find the previous sync's result and — once
	// InProgress existed — a sync still running that had already finished.
	//
	// On success this is ahead of the sweeps and the confirming re-plan below,
	// and that is deliberate: the result is the deploy's, and the comments
	// below already say why neither a stuck sweep nor a failed re-plan changes
	// it. record publishes the re-planned state over it when that is ready.
	r.recordResult(e, result)
	dispatch(ctx, spec, notified)

	if applyErr != nil {
		return fmt.Errorf("applying: %w", applyErr)
	}

	// After the apply and before the confirming re-plan. After, so a failed
	// apply leaves the old release running rather than already deleted — the
	// recoverable half of the two failure modes, and the right default for
	// everything that is not harmed by a moment of overlap. Before, so the
	// re-plan below observes the swarm as prune left it rather than reporting
	// the releases it has just deleted straight back as orphans.
	//
	// Held rather than returned on the spot, so that the resource sweep below is
	// still reached. That is the whole of the change here: returning early meant
	// one release whose teardown was stuck silenced the config, secret and
	// network sweep for every release in the plan, under a comment claiming the
	// sweep ran "always here, under both orderings" (#107).
	var swept error
	if !spec.SyncPolicy.PruneFirst {
		swept = errors.Join(
			r.prune(ctx, spec, backend, engine, plan.Orphaned),
			r.pruneServices(ctx, spec, backend, doomed),
		)
	}

	// Always here, under both orderings, and never before the apply.
	//
	// pruneFirst exists because two instances of a workload at once is worse
	// than none; a network or a config has no such hazard, and none of the three
	// can be removed before the service holding it has gone anyway. Running them
	// after the apply means that under pruneFirst the departing services are
	// already gone by the time their configs are attempted, which is the best
	// order available rather than a compromise.
	r.pruneResources(ctx, e, spec, backend, doomed)

	// The result is already recorded, above the sync-succeeded it announces, so
	// neither of these returns has anything left to write.
	if swept != nil {
		return swept
	}

	after, err := engine.PlanApply(ctx, built.ReleaseFile, built.Charts, charts.PlanOptions{
		Owner:    application.OwnerID(r.controller, spec.Name),
		ReadFile: built.ReadFile,
	})
	if err != nil {
		// The deploy landed; only the confirmation failed. Reporting the sync
		// as failed would be wrong, so the result stands and the error is the
		// reconcile's.
		return fmt.Errorf("re-planning after apply: %w", err)
	}
	// The re-plan's other answer, and the acting half of what its comment above
	// only surfaced. A release this apply has just deployed and that the very
	// next render still calls out of date will not be reached by deploying it
	// again, so it is recorded and the next reconcile at this revision refuses.
	if stuck := unsettled(after); len(stuck) > 0 {
		r.setUnstable(e, checkout.Revision, stuck)
		r.log.Warn("a release was deployed and immediately planned as out of date again, so its chart does not render the same twice; it will not be deployed again at this revision",
			"application", spec.Name, "releases", stuck, "revision", checkout.Revision)
	} else {
		r.setUnstable(e, "", nil)
	}
	// Re-observed, not carried forward: the correction and the sweep above are
	// exactly the things this needs to confirm, and reporting the pre-apply
	// reading would leave an application that has just been put right still
	// showing drifted services and orphans that are already gone. The second
	// reading is cheap in the case that matters — a sweep that worked leaves no
	// candidates, so no history is read at all.
	afterLive, _ := r.observe(ctx, e, spec, backend, engine, after)
	r.record(ctx, e, backend, engine, after, checkout, result, afterLive)
	return nil
}

// failSync terminates a sync that delivered nothing: it dispatches sync-failed
// and records the outcome, so that a notifier pairing sync-started with an
// outcome gets one and the status stops reporting the sync before this.
//
// Only the pruneFirst sweep uses it. The path below it needs a result on the
// success side too, for record to commit alongside the confirming re-plan, and a
// helper that produced both would be the shape this file had when a cleanup
// failure was being reported as a failed deploy. This one says one thing.
//
// A cancelled context is not a failure and gets neither event nor result, for
// the reason apply gives: a shutdown caught mid-sweep is the controller
// stopping, not the sweep failing.
func (r *Reconciler) failSync(ctx context.Context, e *appEntry, spec application.Spec, checkout git.Checkout, started time.Time, err error) {
	if cancelled(err) {
		return
	}

	result := &application.SyncResult{
		Revision:   checkout.Revision,
		Subject:    checkout.Subject,
		StartedAt:  started,
		FinishedAt: r.now(),
		Succeeded:  false,
		Error:      err.Error(),
	}
	// recordResult and not record: reconcileHeld published this pass's plan,
	// revision, drift and releases before apply was called, and nothing has been
	// deployed since, so the outcome is the only thing missing. Re-reading the
	// swarm would ask about a state that has not moved. Health catches up on the
	// next reconcile, when record reads this result as SyncFailed — exactly how a
	// failed apply already behaves.
	//
	// Before the event, for the reason apply records its own outcome first: the
	// event is what makes a screen re-read the status.
	r.recordResult(e, result)
	dispatch(ctx, spec, notify.Event{
		Type:     notify.SyncFailed,
		Revision: checkout.Revision,
		At:       result.FinishedAt,
		Message:  err.Error(),
	})
}

// converge redeploys the releases whose running services no longer match the
// repository.
//
// It cannot go through the engine. Engine.Apply skips a release it planned as
// unchanged, and a live-drifted release is unchanged by construction — that is
// what made it comparable in the first place. Forcing its action to Upgrade to
// get it through would write a new chart revision on every correction, filling
// the history with identical entries and churning HistoryMax. So this deploys
// the release's manifest directly, and no revision is recorded: the desired
// state did not change, the swarm was put back to it. The record is
// Sync.LastSync and the event below.
//
// The resolve mode is the one the apply path uses, which is what keeps a
// correction a correction. Asking the registry to re-resolve here would let a
// moving tag change the running image as a side effect of fixing someone's
// replica count.
//
// The files are the plan's as well: they are the content of the configs the
// manifest names, which the engine attaches on the apply path and nothing else
// would attach here, so a correction deploys exactly what the apply did.
//
// Failures are collected rather than returned at the first: one release that
// will not converge is no reason to leave the others drifted, and the caller
// fails the sync on whatever comes back.
//
// It takes the whole comparison rather than the list of releases derived from
// it, and re-derives that list here, because the wait below needs the other half
// of the same reading: which *services* each correction is for. Deriving the
// releases from the report and passing the services beside them would be two
// parameters that must agree, for a walk over the plan that costs nothing.
func (r *Reconciler) converge(ctx context.Context, spec application.Spec, backend charts.Backend, engine Engine, plan *charts.Plan, live map[string]*application.ReleaseDrift) error {
	drifted := driftedReleases(plan, live, convergeable)
	if len(drifted) == 0 {
		return nil
	}

	manifests := make(map[string]string, len(plan.Releases))
	for _, rp := range plan.Releases {
		manifests[rp.Name] = rp.Manifest
	}
	wanted := make(map[string]struct{}, len(drifted))
	for _, release := range drifted {
		wanted[release] = struct{}{}
	}

	var errs []error
	var converged []string
	waves := waveGroups(plan.Releases)
	for i, wave := range waves {
		// scopes is what this wave corrected, and the services each correction
		// was made for. The barrier below waits on exactly that: a release this
		// wave did not touch, or one it could not write, is not something a later
		// wave should be held up by.
		scopes := map[string][]string{}
		for _, rp := range wave {
			if _, drifting := wanted[rp.Name]; !drifting {
				continue
			}
			if err := ctx.Err(); err != nil {
				return err
			}
			if err := redeploy(ctx, spec, backend, engine, rp.Name, manifests[rp.Name], rp.Files); err != nil {
				errs = append(errs, fmt.Errorf("converging release '%s': %w", rp.Name, err))
				continue
			}
			scope := correcting(live[rp.Name])
			if err := r.awaitConverged(ctx, spec, backend, rp.Name, scope); err != nil {
				// Deployed but not settled. Not counted as converged: the write
				// landed, the correction did not finish, and the sync says so.
				errs = append(errs, fmt.Errorf("converging release '%s': %w", rp.Name, err))
				continue
			}
			scopes[rp.Name] = scope
			converged = append(converged, rp.Name)
			r.log.Warn("redeployed a release whose running services had been changed outside the repository",
				"application", spec.Name, "release", rp.Name)
		}

		// The wave boundary, and it holds whether or not the policy says wait —
		// the same rule the apply path follows, so `wait` means one thing across
		// both. A correction is a deploy, and the dependency that makes an
		// install ordered makes a correction ordered too: putting a migration
		// back before the API that reads it is the whole of why the release file
		// declared a wave.
		//
		// Not after the last wave: there is no later correction whose safety
		// depends on it, and under `wait` awaitConverged has already waited for
		// each release individually.
		if i == len(waves)-1 || len(scopes) == 0 {
			continue
		}
		if err := r.awaitSettled(ctx, spec, backend, scopes); err != nil {
			// Everything after this wave is left drifted and reported as such.
			// Said out loud because the status cannot say it: a release in wave 2
			// that was never corrected looks exactly like one whose correction
			// was attempted and failed.
			errs = append(errs, fmt.Errorf("waiting for wave %d to settle: %w", wave[0].Wave, err))
			if skipped := remaining(waves[i+1:], wanted); len(skipped) > 0 {
				r.log.Warn("a wave did not settle, so the releases in the waves after it were not corrected; "+
					"they stay drifted until a later sync gets past this one",
					"application", spec.Name, "wave", wave[0].Wave, "notCorrected", skipped)
			}
			break
		}
	}

	if len(converged) > 0 {
		dispatch(ctx, spec, notify.Event{
			Type:    notify.DriftConverged,
			At:      r.now(),
			Message: "redeployed " + strings.Join(converged, ", "),
		})
	}
	return errors.Join(errs...)
}

// redeployer is the chart engine's deploy of a release that records nothing and
// rolls the services marked `com.swarmcli.rollout: sequential` one at a time, as
// its upgrade does. Asserted for, like releaseLister, so an engine without it
// still converges.
type redeployer interface {
	Redeploy(ctx context.Context, release, manifest string, files map[string][]byte, opts charts.InstallOptions) error
}

var _ redeployer = (*charts.Engine)(nil)

// redeploy puts one drifted release back to its manifest.
//
// Through the engine when it can, because a single DeployStack updates every
// drifted service at once: with several peers of a clustered database changed
// by hand, the correction restarted all of them together — the outage the
// sequential label exists to prevent (#361). The resolve mode stays the apply
// path's, so a correction never re-resolves a moving tag.
func redeploy(ctx context.Context, spec application.Spec, backend charts.Backend, engine Engine, release, manifest string, files map[string][]byte) error {
	if rd, ok := engine.(redeployer); ok {
		return rd.Redeploy(ctx, release, manifest, files, charts.InstallOptions{Timeout: time.Duration(spec.SyncPolicy.Timeout)})
	}
	return backend.DeployStack(ctx, charts.DeployRequest{Name: release, Manifest: manifest, Resolve: "", Files: files})
}

// waveGroups splits a plan's releases into contiguous runs of equal wave.
//
// It mirrors the chart engine's own grouping and relies on the same thing:
// PlanApply returns releases sorted by wave, so a run of equal waves is a wave.
// This repository has its own copy because the correction path cannot go through
// Engine.Apply at all — see converge — not because the rule differs.
func waveGroups(releases []charts.ReleasePlan) [][]charts.ReleasePlan {
	var groups [][]charts.ReleasePlan
	for i, start := 0, 0; i < len(releases); i++ {
		if i+1 < len(releases) && releases[i+1].Wave == releases[start].Wave {
			continue
		}
		groups = append(groups, releases[start:i+1])
		start = i + 1
	}
	return groups
}

// remaining names the releases in later waves that a correction would have
// reached, for the warning that says what a stalled wave cost.
func remaining(waves [][]charts.ReleasePlan, wanted map[string]struct{}) []string {
	var out []string
	for _, wave := range waves {
		for _, rp := range wave {
			if _, drifting := wanted[rp.Name]; drifting {
				out = append(out, rp.Name)
			}
		}
	}
	return out
}

// convergePollInterval is how often a correction re-reads the swarm while
// waiting for it to settle. A variable so tests do not have to spend it.
var convergePollInterval = 2 * time.Second

// defaultConvergeTimeout bounds a wait the application did not bound itself,
// matching the chart engine's own default for the same policy.
const defaultConvergeTimeout = 5 * time.Minute

// awaitConverged blocks until a corrected release has settled, when the
// application's sync policy asks it to.
//
// A drift correction is a deploy, so syncPolicy.wait has to mean the same thing
// for it as for any other. Without this it did not: converging writes through
// Backend.DeployStack rather than Engine.Apply — because the engine skips a
// release it planned as unchanged, which every drifted release is — and the
// engine is where the wait lives (charts.Engine.deployAndRecord). So a
// correction returned the moment the daemon accepted the write.
//
// That mattered for reporting rather than for data. A correction that deploys
// and then wedges recorded a successful sync, and because health turns a slow
// rollout into a broken one only on the back of a failed sync
// (health.serviceHealth), the release then read as progressing indefinitely
// instead of degraded — the exact failure the wait policy exists to convert into
// something an operator is told about.
//
// The judgement is the chart engine's own exported rollup, not a second copy.
// Every rule in it was corrected at least once — the running count by actual
// rather than desired state, the target over active nodes, a completed one-shot
// job, the stability window measured from task creation — and a reimplementation
// would diverge silently in both directions.
//
// What it is asked about is this correction's own work, which is the one thing
// this differs from waitReady in. StackServices answers for everything carrying
// the release's namespace label, and a correction writes only what the manifest
// declares — so a service somebody attached by hand, or one the chart dropped
// and the sweep has given up on (maxPruneAttempts), was rolled up into the
// verdict on a write that never touched it. The permanent version of that is
// Swarm's UpdateStatus, which persists until a service's *next* update: an
// undeclared service that was once rolled back carries rollback_completed for
// ever, so every correction of that release reported "did not converge" over
// somebody else's history (#130). A service the deploy does write has its status
// cleared by that write (manager/controlapi.UpdateService resets it), so nothing
// here can hide a rollback of our own.
//
// An empty scope rolls up everything, which is the state before a comparison
// narrowed it and cannot arise from convergeable: a release is only corrected
// when something was found modified or missing on it.
//
// It is no longer what orders the correction path. This used to note that with
// wait set a later release is not redeployed until an earlier one is live, which
// was true and was the only ordering there was. Sync waves are that ordering now,
// they hold whether or not wait is set, and the barrier between them is
// awaitSettled — see converge.
func (r *Reconciler) awaitConverged(ctx context.Context, spec application.Spec, backend charts.Backend, release string, wrote []string) error {
	if !spec.SyncPolicy.Wait {
		return nil
	}
	return r.awaitSettled(ctx, spec, backend, map[string][]string{release: wrote})
}

// awaitSettled is the waiting itself, for one release or for a whole wave.
//
// It is separate from awaitConverged because the two callers differ in exactly
// one thing: whether the wait is conditional. A per-release wait happens only
// under syncPolicy.wait, which is what that policy has always meant. A wave
// boundary happens regardless — a wave whose predecessor has not settled is the
// one thing waves exist to prevent, so making it opt-in would leave a declared
// ordering silently doing nothing.
//
// One deadline covers everything it was given, rather than one per release. The
// releases in a wave were corrected one after another without waiting, so their
// rollouts overlap; charging the wave the sum of what it spends in parallel would
// make syncPolicy.timeout mean something different depending on how many releases
// happened to share a wave. It is the same choice charts.waitWave makes.
//
// scopes maps each release to the services its correction actually wrote, and
// keeping it per release is the whole of #130: a rollup over everything sharing a
// namespace label folds in services this write never touched, and Swarm's
// UpdateStatus persists until a service's *next* update — so an undeclared
// service that was once rolled back would report "did not converge" over somebody
// else's history, forever.
func (r *Reconciler) awaitSettled(ctx context.Context, spec application.Spec, backend charts.Backend, scopes map[string][]string) error {
	if len(scopes) == 0 {
		return nil
	}

	timeout := time.Duration(spec.SyncPolicy.Timeout)
	if timeout <= 0 {
		timeout = defaultConvergeTimeout
	}
	deadline := r.now().Add(timeout)
	// Sorted so a message names releases in a stable order rather than the map's.
	releases := slices.Sorted(maps.Keys(scopes))
	pending := make([]string, 0, len(releases))

	for {
		pending = pending[:0]
		for _, release := range releases {
			switch c := charts.Rollup(scopedTo(backend.StackServices(ctx, release), scopes[release])); c.Phase {
			case charts.PhaseWedged:
				// Swarm has given up and will not continue on its own, so waiting
				// out the deadline would only delay the same answer.
				return fmt.Errorf("release '%s' did not converge: %s", release, c.Reason)
			case charts.PhaseConverged:
			default:
				pending = append(pending, release)
			}
		}
		if len(pending) == 0 {
			return nil
		}
		if !r.now().Before(deadline) {
			return fmt.Errorf("timed out after %s waiting for %s to converge", timeout, releaseList(pending))
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(convergePollInterval):
		}
	}
}

// releaseList renders what a wait gave up on, singular or plural. One release
// produces exactly the phrase this wait produced before it could take more than
// one, so nothing reading that text has to change.
func releaseList(releases []string) string {
	if len(releases) == 1 {
		return fmt.Sprintf("release '%s'", releases[0])
	}
	quoted := make([]string, 0, len(releases))
	for _, release := range releases {
		quoted = append(quoted, fmt.Sprintf("'%s'", release))
	}
	return "releases " + strings.Join(quoted, ", ")
}

// scopedTo keeps the states of the named services, so a rollup answers about
// them and not about everything sharing their namespace label.
//
// A name the swarm has nothing under is simply absent, and that is the answer
// rather than a gap: a service the comparison found missing has not been created
// yet, and a rollup of nothing is progressing — which is the correct verdict on
// a deploy whose service has not appeared.
func scopedTo(states []charts.ServiceState, names []string) []charts.ServiceState {
	if len(names) == 0 {
		return states
	}
	out := make([]charts.ServiceState, 0, len(names))
	for _, s := range states {
		if slices.Contains(names, s.Name) {
			out = append(out, s)
		}
	}
	return out
}

// prune deletes the releases this application used to declare and no longer
// does, when its sync policy asks for it.
//
// orphaned is charts' own classification: it names releases carrying this
// application's owner stamp that its release file has stopped declaring. A
// release belonging to another application, or applied from the command line,
// fails that ownership check and is reported as unmanaged instead.
//
// That is one signal short of enough, and declaredElsewhere is the second. The
// stamp says who installed a release; it does not say who is responsible for it
// now, and where two applications have claimed one release name the stamp is
// simply whichever of them deployed last. So the one that stops declaring the
// release reads the other's live stack as its own orphan and deletes it, with
// its volumes if pruneVolumes is on. Asking whether anybody else still declares
// it is the same second question prune.Departed already asks for exactly this
// reason (#62), which the per-application sweep was missing.
//
// The sync is not failed by a prune that does not work. The deploy landed, and
// what is left behind is a release that will be classified as orphaned again on
// the next tick and retried then. The error is still returned, as the re-plan's
// is, because the reconcile did not do everything it set out to.
func (r *Reconciler) prune(ctx context.Context, spec application.Spec, backend charts.Backend, engine Engine, orphaned []string) error {
	if !spec.SyncPolicy.Prune || len(orphaned) == 0 {
		return nil
	}

	elsewhere := r.declaredElsewhere(spec.Name)

	var errs []error
	var pruned []string
	for _, release := range orphaned {
		if other, shared := elsewhere[release]; shared {
			r.log.Warn("not pruning a release another application in the set still declares; "+
				"a release name is the stack namespace, so give each application one of its own",
				"application", spec.Name, "release", release, "declaredBy", other)
			continue
		}
		result, err := prune.Release(ctx, r.log, backend, engine, release, prune.VolumePurge{
			Enabled:  spec.SyncPolicy.PruneVolumes,
			Registry: r.swarms,
			Target:   swarms.Target{Swarm: spec.Destination.Swarm},
		})
		if err != nil {
			errs = append(errs, fmt.Errorf("pruning release '%s': %w", release, err))
			continue
		}
		pruned = append(pruned, release)
		// Nothing about volumes here: prune.Release reports what its purge
		// actually reached, which on a multi-node swarm is not the same as what
		// the setting asked for.
		r.log.Warn("pruned a release the application no longer declares",
			"application", spec.Name, "release", release)
		if result != nil && len(result.OrphanedNetworks) > 0 {
			// Left in place by the chart engine because they may be shared.
			// Reported, or an operator believes the cleanup was complete.
			r.log.Warn("networks created for the release were left in place; they may be shared",
				"application", spec.Name, "release", release, "networks", result.OrphanedNetworks)
		}
	}

	if len(pruned) > 0 {
		dispatch(ctx, spec, notify.Event{
			Type:    notify.ResourcesPruned,
			At:      r.now(),
			Message: "pruned " + strings.Join(pruned, ", "),
		})
	}
	err := errors.Join(errs...)
	// Not for a cancellation: a teardown the controller stopped part-way through
	// has not failed, and prune.purgeVolumes builds its error straight out of
	// ctx.Err().
	if err != nil && !cancelled(err) {
		dispatch(ctx, spec, notify.Event{
			Type:    notify.PruneFailed,
			At:      r.now(),
			Message: err.Error(),
		})
	}
	return err
}

// pruneServices deletes the services this application installed under a release
// it still declares and whose chart has stopped declaring them.
//
// What may be deleted was decided in departed, against the swarm, git and this
// controller's own revision records together. Nothing is re-derived here: this
// is the write, and separating it from the proof is what keeps the proof
// testable without a daemon.
//
// A backend that cannot delete a single service reports the orphans and removes
// nothing, rather than failing the sync over a capability the deployment does
// not have.
//
// The sync is not failed by a sweep that does not work, for the same reason the
// release sweep is not: the deploy landed, and a service that would not go is a
// candidate again on the next tick, since nothing about the evidence changed.
// The error is still returned, because the reconcile did not do everything it
// set out to.
func (r *Reconciler) pruneServices(ctx context.Context, spec application.Spec, backend charts.Backend, doomed map[string]doomedSet) error {
	if !spec.SyncPolicy.PruneResources || len(doomed) == 0 {
		return nil
	}
	remover, ok := backend.(capability.ResourceRemover)
	if !ok {
		r.log.Warn("this swarm's backend cannot remove a single resource, so what the chart no longer declares was left in place",
			"application", spec.Name)
		return nil
	}

	elsewhere := r.declaredElsewhere(spec.Name)

	var errs []error
	var removed []string
	for _, release := range slices.Sorted(maps.Keys(doomed)) {
		if other, shared := elsewhere[release]; shared {
			// The release-level rule one scope down, and said once for both
			// sweeps. A service this application dropped from its template may
			// be one the other application still declares, and inside a shared
			// namespace there is nothing to tell the two apart. Departed reports
			// them either way — only the deletion is held.
			r.log.Warn("not pruning what a release stopped declaring; another application in the set declares that release too, "+
				"so give each application a release name of its own",
				"application", spec.Name, "release", release, "declaredBy", other)
			continue
		}
		for _, svc := range doomed[release].services {
			if err := remover.RemoveService(ctx, svc.id); err != nil {
				errs = append(errs, fmt.Errorf("pruning service '%s' of release '%s': %w", svc.name, release, err))
				continue
			}
			removed = append(removed, svc.name)
			// Warn rather than Info, like every other deletion here: this is the
			// controller removing somebody's running service, and it is the log
			// line an operator goes looking for afterwards.
			r.log.Warn("pruned a service the release no longer declares",
				"application", spec.Name, "release", release, "service", svc.name)

			// Reported and never deleted. pruneVolumes means "when a whole
			// release goes, its data goes with it", which is a boundary an
			// operator can hold in their head; a service leaving a template is a
			// far more frequent event, and nothing here can prove another stack
			// does not mount the same volume. Saying so is the difference between
			// a cleanup an operator can finish and one they believe is complete.
			if len(svc.volumes) > 0 {
				r.log.Warn("volumes the pruned service mounted were left in place",
					"application", spec.Name, "release", release,
					"service", svc.name, "volumes", svc.volumes)
			}
		}
	}

	if len(removed) > 0 {
		dispatch(ctx, spec, notify.Event{
			Type:    notify.ResourcesPruned,
			At:      r.now(),
			Message: "pruned " + strings.Join(removed, ", "),
		})
	}
	err := errors.Join(errs...)
	// Not for a cancellation, for the reason the release sweep gives.
	if err != nil && !cancelled(err) {
		dispatch(ctx, spec, notify.Event{
			Type:    notify.PruneFailed,
			At:      r.now(),
			Message: err.Error(),
		})
	}
	return err
}

// pruneResources deletes the networks, configs and secrets this application
// installed under a release it still declares and whose chart has stopped
// declaring them.
//
// The same rule as pruneServices, proved in the same walk, written separately
// because it is written at a different moment — see the call site.
//
// It returns nothing, and that is the decision rather than an oversight. Swarm
// refuses to remove a config, secret or network that is still in use, and a
// resource whose service was removed moments ago is still in use while its tasks
// drain. That refusal is the ordinary case, not a fault: failing the reconcile
// on it would report an error on every interval for something that is working
// exactly as intended. So a failure is warned and raised as an event, and the
// next interval tries again.
//
// It does not try for ever, though, which the sweep used to and which is not
// the same thing as costing nothing — see maxPruneAttempts for what a permanent
// refusal costs in aggregate and why three passes is where this stops. The
// count is kept per resource here and read back in departed, which is what
// decides whether the resource arrives in resources or in retained.
//
// This is also why there is no retry loop here, unlike prune.purgeVolumes. That
// one has to settle within the pass because the uninstall around it is about to
// delete the very records that prove ownership; here nothing is being deleted
// that a later sweep would need.
func (r *Reconciler) pruneResources(ctx context.Context, e *appEntry, spec application.Spec, backend charts.Backend, doomed map[string]doomedSet) {
	if !spec.SyncPolicy.PruneResources || len(doomed) == 0 {
		return
	}
	remover, ok := backend.(capability.ResourceRemover)
	if !ok {
		return // pruneServices has already said so.
	}

	counts := r.failedPrunes(e)
	if counts == nil {
		counts = map[string]pruneTries{}
	}
	// The same hold as pruneServices, which has already said so — one release
	// held is one log line, not one per sweep.
	elsewhere := r.declaredElsewhere(spec.Name)

	var errs []error
	var removed []string
	for _, release := range slices.Sorted(maps.Keys(doomed)) {
		if _, shared := elsewhere[release]; shared {
			continue
		}
		for _, res := range doomed[release].resources {
			var err error
			switch res.kind {
			case application.ResourceConfig:
				err = remover.RemoveConfig(ctx, res.id)
			case application.ResourceSecret:
				err = remover.RemoveSecret(ctx, res.id)
			case application.ResourceNetwork:
				err = remover.RemoveNetwork(ctx, res.id)
			}
			if err != nil {
				key := pruneKey(release, res)
				// Counted once an interval at most; see maxPruneAttempts.
				tries := counts[key]
				if now := r.now(); tries.counted == 0 || now.Sub(tries.last) >= r.intervalFor(spec) {
					tries.counted++
					tries.last = now
				}
				counts[key] = tries
				// Warn, not error: still in use is the expected answer while the
				// services that referenced it are shutting down. The attempt and
				// the limit say where this one stands rather than the line
				// promising another go — it may have just used its last, and
				// departed says so on the next pass.
				r.log.Warn("could not prune a resource the release no longer declares",
					"application", spec.Name, "release", release,
					"kind", string(res.kind), "resource", res.name, "error", err,
					"attempt", tries.counted, "limit", maxPruneAttempts)
				errs = append(errs, fmt.Errorf("pruning %s '%s' of release '%s': %w", res.kind, res.name, release, err))
				continue
			}
			// Cleared, not merely left alone: a resource that went on the fourth
			// attempt after three refusals must not carry those three into a
			// name that comes back.
			delete(counts, pruneKey(release, res))
			removed = append(removed, string(res.kind)+" "+res.name)
			r.log.Warn("pruned a resource the release no longer declares",
				"application", spec.Name, "release", release,
				"kind", string(res.kind), "resource", res.name)
		}
	}
	r.recordPruneFailures(e, counts)

	if len(removed) > 0 {
		dispatch(ctx, spec, notify.Event{
			Type:    notify.ResourcesPruned,
			At:      r.now(),
			Message: "pruned " + strings.Join(removed, ", "),
		})
	}
	// Not for a cancellation, for the reason the release sweep gives.
	if err := errors.Join(errs...); err != nil && !cancelled(err) {
		dispatch(ctx, spec, notify.Event{
			Type:    notify.PruneFailed,
			At:      r.now(),
			Message: err.Error(),
		})
	}
}

// declaredElsewhere maps each release some application in the set other than
// app declares to the application declaring it. Nothing named here is deleted by
// app's sweeps, whatever its owner stamp says.
//
// The declaring application is carried rather than a bare set because it is half
// of what the operator has to fix: a log line naming only the release says a
// collision exists and not where the other end of it is.
//
// Two applications sharing a release name is a misconfiguration and the config
// loader refuses the case it can see — two chart or compose sources. It cannot
// see a releaseFile's releases, which are in a repository it has not fetched, so
// this is the half that covers a set the loader accepted. It is deliberately not a
// second refusal: holding a deletion costs an operator a stack they have to
// remove by hand, and refusing to deploy would break the one legitimate way two
// applications transiently declare one release — moving it from one to the
// other, which is two commits and a window in between.
//
// Both halves of what an application declares are read. The spec answers for a
// chart or compose source before it has ever planned, which matters because an
// application that has not reconciled yet reports no releases and would
// otherwise protect none of them; the status answers for a releaseFile source, whose releases are
// not knowable until it has been rendered. That leaves one gap, and it is the
// narrow one: a releaseFile application in its very first interval. The app-set
// loop's own sweep holds for exactly that condition (appset.unreconciled) and
// this deliberately does not — a per-application prune that stalled on a sibling
// nobody has looked at yet would be a cleanup silently not happening, which is
// the failure mode #107 was about.
//
// A retiring entry is not consulted. An application that has left the set has
// its releases swept by prune.Departed, which asks the same question across the
// whole set and holds while anything is still draining.
func (r *Reconciler) declaredElsewhere(app string) map[string]string {
	r.mu.RLock()
	defer r.mu.RUnlock()

	out := make(map[string]string, len(r.apps))
	for name, e := range r.apps {
		if name == app {
			continue
		}
		if release := e.spec.Source.Release(); release != "" {
			out[release] = name
		}
		for _, rel := range e.status.Releases {
			out[rel.Name] = name
		}
	}
	return out
}

// currentLocked reports whether e is still the entry the set holds under its
// name. The caller holds mu.
//
// It is the identity check that a name lookup cannot make. A name that leaves
// the set and returns gets a fresh entry with a fresh lease, so the departed
// application's sync — which may still be running, having been cancelled but not
// yet noticed — passes any test of the form "is this name present". It then
// overwrote the *new* application's status and plan with the departed one's
// readings. Comparing the pointer covers both cases at once: a name that never
// returned fails the map lookup, and one that did fails the comparison.
func (r *Reconciler) currentLocked(e *appEntry) bool { return r.apps[e.name] == e }

// syncState reports what was last observed for an application, or unknown if it
// has left the set.
func (r *Reconciler) syncState(e *appEntry) application.SyncState {
	r.mu.RLock()
	defer r.mu.RUnlock()
	if r.currentLocked(e) {
		return e.status.Sync.State
	}
	return application.SyncUnknown
}

// currentSpec returns an application's spec as it stands now, or the zero spec
// if it has left the set. The loop reads through it so a Replace takes effect on
// the next tick.
func (r *Reconciler) currentSpec(e *appEntry) application.Spec {
	r.mu.RLock()
	defer r.mu.RUnlock()
	if r.currentLocked(e) {
		return e.spec
	}
	return application.Spec{}
}

// record stores the status a plan implies. A nil result leaves whatever the
// last sync recorded in place. An application that has left the set while its
// sync was in flight is skipped, so a late write does not resurrect it or land
// on the successor of its name.
//
// live is the per-release comparison against what is running, keyed by release
// name, and is nil for an application not using that mode — which leaves the
// whole axis absent from the status rather than present and empty.
//
// The swarm is read *before* the lock is taken, and that is the point of the
// two-phase shape below. This used to hold the exclusive global lock across a
// live daemon call per release — each one a whole-swarm snapshot on an
// uncancellable context — so one application whose daemon was slow blocked every
// API read, every lifecycle mutation and every other application's reconcile,
// with RWMutex parking later readers behind the waiting writer. /healthz touches
// none of it and kept answering, so nothing restarted the container. Reading
// first is safe because the caller holds the application's lease: no other sync
// for it can be writing the fields this reads.
func (r *Reconciler) record(ctx context.Context, e *appEntry, backend charts.Backend, engine Engine, plan *charts.Plan, checkout git.Checkout, result *application.SyncResult, live map[string]*application.ReleaseDrift) {
	sync, releases := drift.FromPlan(plan)
	sync.Revision, sync.Subject = checkout.Revision, checkout.Subject

	r.mu.RLock()
	present := r.currentLocked(e)
	sync.LastSync = e.status.Sync.LastSync
	// Carried like LastSync, so that a status rebuilt from a plan cannot drop a
	// sync that is still running; an outcome ends it, as recordResult's does.
	sync.InProgress = e.status.Sync.InProgress
	interrupted := maps.Clone(e.interrupted)
	automated := e.spec.SyncPolicy.Automated
	last := e.plan
	r.mu.RUnlock()
	planned := make(map[string]charts.ReleasePlan, len(plan.Releases))
	for _, rp := range plan.Releases {
		planned[rp.Name] = rp
	}
	if !present {
		return
	}
	if result != nil {
		sync.LastSync = result
		sync.InProgress = nil
	}

	// Read the swarm before taking a view on it. A sync that did not succeed is
	// what separates a rollout that is slow from one that is broken, so the
	// health of each release is decided against the outcome recorded above
	// rather than against the previous tick's.
	syncFailed := sync.LastSync != nil && !sync.LastSync.Succeeded

	// One read for every release that has one, rather than one read each. A
	// release the plan would install is declared and not deployed, which is
	// knowable from the plan, so it is left out of the request rather than asked
	// about and ignored.
	deployed := make([]string, 0, len(releases))
	for i := range releases {
		if releases[i].Action != application.ActionInstall {
			deployed = append(deployed, releases[i].Name)
		}
	}
	states, readErr := readStacks(ctx, backend, deployed)
	if readErr != nil {
		r.log.Warn("reading the swarm failed; publishing this application's releases as unread",
			"application", e.name, "error", readErr)
	}
	if e.revisions == nil || deployedMoved(last, plan) {
		e.revisions = r.currentRevisions(ctx, e.name, engine)
	}

	for i := range releases {
		rel := &releases[i]
		// Absent, and so 0, for a release that has never been installed.
		rel.Revision = e.revisions[rel.Name]
		rel.Health, rel.Services = health.Release(health.Input{
			States: states[rel.Name],
			// A release the plan would install is declared and not deployed.
			// That is knowable from the plan, so it costs no call to the swarm.
			Installed:  rel.Action != application.ActionInstall,
			SyncFailed: syncFailed,
			// This is the one caller that must not read an unavailable daemon as
			// an empty swarm: it asks once and publishes the answer, rather than
			// polling until one arrives. See capability.StackServicesReader.
			// readStacks is all-or-nothing, so a release that was asked about
			// and is absent from the answer was not read at all.
			ReadFailed: readErr != nil && rel.Action != application.ActionInstall,
			// The live comparison's other answer: what it read and did not
			// report. It is folded into the sync axis below, and this is the
			// one thing it settles on the health axis — whether a rollback a
			// service is still carrying is about anything outstanding.
			AsDeclared: asDeclared(states[rel.Name], live[rel.Name]),
		})

		// Fold the live comparison into the sync axis. A release whose running
		// services no longer match the repository is out of sync in the plainest
		// sense of the word, and saying so is what makes the sync button, the
		// CLI's exit code and any alerting already watching that field work
		// without knowing this mode exists. What drifted, and that it was the
		// swarm rather than git that moved, is the Drift axis beside it.
		rel.Drift = live[rel.Name]
		if rel.Drift != nil && rel.Drift.State == application.DriftStateDetected {
			rel.Sync = application.SyncOutOfSync
			sync.State = application.SyncOutOfSync
			sync.Summary.Drifted++
		}

		// Out of sync whatever the plan says: a release the last sync stopped
		// part-way through can plan as unchanged with services still on the
		// previous spec, and that is the one reading this must not give (#357).
		if in, ok := interrupted[rel.Name]; ok {
			rel.Interrupted = &in
			rel.Sync = application.SyncOutOfSync
			sync.State = application.SyncOutOfSync
			sync.Summary.Interrupted++
		}
		// Decided here because this is where health is known; the gate in
		// reconcileHeld acts on it. Only for an automated application: nothing
		// resumes a manual one but the sync button, which does not wait.
		_, marked := interrupted[rel.Name]
		if automated && onlyToFinish(planned[rel.Name], marked) && rel.Health.State != application.HealthHealthy {
			rel.ResumeWaiting = true
		}
	}

	status := application.Status{
		Sync:       sync,
		Health:     health.Application(releases),
		Drift:      drift.Application(releases),
		Releases:   releases,
		ObservedAt: r.now(),
	}

	// Re-checked rather than assumed: the reads above are where the time goes,
	// and an application can leave the set during them.
	r.mu.Lock()
	defer r.mu.Unlock()
	if !r.currentLocked(e) {
		return
	}
	e.status = status
	e.plan = plan
	// A release the repository no longer declares cannot be resumed, and
	// pruning it is not this marker's business.
	for name := range e.interrupted {
		if !slices.ContainsFunc(plan.Releases, func(rp charts.ReleasePlan) bool { return rp.Name == name }) {
			delete(e.interrupted, name)
		}
	}
}

// currentRevisions reads the revision every release on the swarm is at, keyed by
// name: the newest its history records, which is the top row History serves.
//
// One read answers every release, rather than a History each, and record makes it
// only when a revision can have moved — the first pass, after an apply, after a
// change of swarm, and when the deployed side of the plan has moved — because it
// lists every release record on the swarm, as the plan has just done. Records
// that cannot be read leave every revision at 0 and fail nothing, as an unread
// stack does not.
func (r *Reconciler) currentRevisions(ctx context.Context, app string, engine Engine) map[string]int {
	lister, ok := engine.(releaseLister)
	if !ok {
		return nil
	}
	releases, err := lister.List(ctx)
	if err != nil {
		r.log.Warn("reading the release records failed; publishing this application's releases without a revision",
			"application", app, "error", err)
		return nil
	}
	out := make(map[string]int, len(releases))
	for _, rel := range releases {
		out[rel.Name] = rel.Revision
	}
	return out
}

// deployedMoved reports whether the deployed side of plan differs from last's: a
// release last did not plan, or one whose action, deployed version or deployed
// manifest has changed. What the repository asks for is the other side, and
// moving it moves no revision; an application held out of sync therefore reads
// the records once rather than on every pass.
func deployedMoved(last, plan *charts.Plan) bool {
	if last == nil {
		return true
	}
	was := make(map[string]charts.ReleasePlan, len(last.Releases))
	for _, rp := range last.Releases {
		was[rp.Name] = rp
	}
	for _, rp := range plan.Releases {
		prev, ok := was[rp.Name]
		if !ok || prev.Action != rp.Action || prev.FromVersion != rp.FromVersion || prev.CurrentManifest != rp.CurrentManifest {
			return true
		}
	}
	return false
}

// driftState reports the live-drift state last observed for an application.
// Unknown covers both "not using this mode" and "left the set", neither of which
// is a transition worth reporting.
func (r *Reconciler) driftState(e *appEntry) application.DriftState {
	r.mu.RLock()
	defer r.mu.RUnlock()
	if r.currentLocked(e) && e.status.Drift != nil {
		return e.status.Drift.State
	}
	return application.DriftStateUnknown
}

// recordResult records a sync's outcome, which also ends it: the attempt
// InProgress described is now LastSync.
func (r *Reconciler) recordResult(e *appEntry, result *application.SyncResult) {
	r.mu.Lock()
	defer r.mu.Unlock()
	if !r.currentLocked(e) {
		return
	}
	e.status.Sync.LastSync = result
	e.status.Sync.InProgress = nil
	e.status.ObservedAt = r.now()
}

// interruptedSet names the releases an application's last sync stopped before
// finishing with. A copy, so the caller can read it without the lock.
func (r *Reconciler) interruptedSet(e *appEntry) map[string]bool {
	r.mu.RLock()
	defer r.mu.RUnlock()
	if !r.currentLocked(e) || len(e.interrupted) == 0 {
		return nil
	}
	out := make(map[string]bool, len(e.interrupted))
	for name := range e.interrupted {
		out[name] = true
	}
	return out
}

// noteInterruptions settles the marker after an apply: every release the apply
// finished with is cleared, and when it failed, every release it was due to
// change and did not finish with is marked.
//
// Marked without asking the engine whether its record was written. A release
// whose deploy was refused before the record was written still plans as an
// upgrade, so the next sync deploys it anyway and the mark only says why; one
// whose rollout stopped after the record plans as unchanged, and the mark is
// the only thing that brings it back. Telling the two apart would cost a
// re-plan to learn something that changes nothing about what to do.
func (r *Reconciler) noteInterruptions(e *appEntry, plan *charts.Plan, results []charts.ApplyResult, revision string, applyErr error) {
	finished := make(map[string]bool, len(results))
	for _, res := range results {
		// Apply lists the releases it skipped as well, and skipping one is
		// not finishing it.
		if res.Action != charts.ActionUnchanged {
			finished[res.Name] = true
		}
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	if !r.currentLocked(e) {
		return
	}
	for name := range finished {
		delete(e.interrupted, name)
	}
	if applyErr == nil {
		return
	}
	for _, rp := range plan.Releases {
		if rp.Action == charts.ActionUnchanged || finished[rp.Name] {
			continue
		}
		if e.interrupted == nil {
			e.interrupted = map[string]application.Interruption{}
		}
		in := application.Interruption{Revision: revision, Error: applyErr.Error()}
		// The engine names the services a stopped rollout never reached, and
		// they belong to the release whose service it stopped at.
		var re *charts.RolloutError
		if errors.As(applyErr, &re) && strings.HasPrefix(re.Service, rp.Name+"_") {
			in.Pending = slices.Clone(re.Pending)
		}
		e.interrupted[rp.Name] = in
	}
}

// resuming returns plan with every interrupted release it calls unchanged
// planned as an upgrade instead, and the names it changed.
//
// An upgrade, through the engine, rather than a converge: the engine's upgrade
// is what holds a chart's marked services back and rolls them one at a time,
// so a resumed rollout continues the way it started. converge deploys the
// whole manifest in one call, which for a clustered database restarts every
// peer at once. It costs one revision record per resumed release, the price of
// any upgrade.
func resuming(plan *charts.Plan, interrupted map[string]bool) (*charts.Plan, []string) {
	var names []string
	for _, rp := range plan.Releases {
		if rp.Action == charts.ActionUnchanged && interrupted[rp.Name] {
			names = append(names, rp.Name)
		}
	}
	if len(names) == 0 {
		return plan, nil
	}
	out := *plan
	out.Releases = slices.Clone(plan.Releases)
	for i := range out.Releases {
		if slices.Contains(names, out.Releases[i].Name) {
			out.Releases[i].Action = charts.ActionUpgrade
		}
	}
	return &out, names
}

// onlyToFinish reports that the one thing a sync would do to a release is finish
// a rollout an earlier one stopped part-way through: the engine records that as
// a failed revision and plans it with the single reason ChangeUnfinished, and a
// release this controller marked interrupted plans as unchanged. A release with
// anything new to deploy is an ordinary upgrade, and is not held.
func onlyToFinish(rp charts.ReleasePlan, marked bool) bool {
	if marked && rp.Action == charts.ActionUnchanged {
		return true
	}
	return len(rp.Changes) == 1 && rp.Changes[0].Kind == charts.ChangeUnfinished
}

// waitingToResume names the releases record found waiting for every service to
// run before an automated sync resumes them.
func (r *Reconciler) waitingToResume(e *appEntry) []string {
	r.mu.RLock()
	defer r.mu.RUnlock()
	if !r.currentLocked(e) {
		return nil
	}
	var out []string
	for _, rel := range e.status.Releases {
		if rel.ResumeWaiting {
			out = append(out, rel.Name)
		}
	}
	return out
}

// holding returns plan with the named releases planned as unchanged, so that the
// engine skips them, and plan itself when none of them would be deployed.
func holding(plan *charts.Plan, names []string) *charts.Plan {
	if !slices.ContainsFunc(plan.Releases, func(rp charts.ReleasePlan) bool {
		return rp.Action != charts.ActionUnchanged && slices.Contains(names, rp.Name)
	}) {
		return plan
	}
	out := *plan
	out.Releases = slices.Clone(plan.Releases)
	for i := range out.Releases {
		if slices.Contains(names, out.Releases[i].Name) {
			out.Releases[i].Action = charts.ActionUnchanged
		}
	}
	return &out
}

// setInProgress records — or, with nil, clears — the sync an application is
// running now. See Sync.InProgress.
func (r *Reconciler) setInProgress(e *appEntry, attempt *application.SyncAttempt) {
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.currentLocked(e) {
		e.status.Sync.InProgress = attempt
	}
}

// setError records why a reconcile failed without discarding what was last
// observed. A repository that cannot be reached does not make the swarm's
// state unknown — it makes it unverified, which is what the error says.
//
// A cancellation is not one of those and is dropped: the controller stopping,
// or this application being removed from the set, is not a reason to leave
// "context canceled" as the last word on every application in the list.
func (r *Reconciler) setError(e *appEntry, err error) {
	if cancelled(err) {
		return
	}

	r.mu.Lock()
	defer r.mu.Unlock()
	if !r.currentLocked(e) {
		return
	}
	e.status.Error = err.Error()
	e.status.ObservedAt = r.now()
}

// View returns one application's spec and last observed status.
//
// The status is cloned, so what the caller gets is a snapshot it owns. A Status
// is handed out by value but carries slices and pointers, so without this every
// caller shared the store's backing array and its *ReleaseDrift, *Compat and
// *SyncResult — safe only while nobody sorted, appended or wrote through them,
// which is an invariant nothing stated and nothing enforced. See Status.Clone.
func (r *Reconciler) View(app string) (application.View, bool) {
	r.mu.RLock()
	defer r.mu.RUnlock()
	e, ok := r.apps[app]
	if !ok {
		return application.View{}, false
	}
	return application.View{Spec: e.spec.Clone(), Status: e.status.Clone()}, true
}

// Views returns every application, in the order they were declared or added,
// each a snapshot the caller owns for the reason View gives.
func (r *Reconciler) Views() []application.View {
	r.mu.RLock()
	defer r.mu.RUnlock()

	out := make([]application.View, 0, len(r.order))
	for _, name := range r.order {
		e := r.apps[name]
		out = append(out, application.View{Spec: e.spec.Clone(), Status: e.status.Clone()})
	}
	return out
}

// Diffs returns the manifest changes the last plan found. It does not
// re-render: what it reports is what the status reports, which is the point.
func (r *Reconciler) Diffs(app string) ([]application.ReleaseDiff, error) {
	r.mu.RLock()
	e, ok := r.apps[app]
	var plan *charts.Plan
	if ok {
		plan = e.plan
	}
	r.mu.RUnlock()

	if !ok {
		return nil, fmt.Errorf("no such application '%s'", app)
	}
	if plan == nil {
		return nil, application.ErrNotPlanned
	}
	return drift.Diffs(plan, r.interruptedSet(e)), nil
}

// History returns the recorded revisions of every release the application
// declares, newest first.
//
// It reads the swarm rather than the status cache: history is the one thing
// that survives a controller restart with no database of its own, because the
// engine keeps one Docker Config per revision in Raft. Serving it from memory
// would make it disappear on exactly the restart it is most useful after.
func (r *Reconciler) History(ctx context.Context, app string) (application.History, error) {
	r.mu.RLock()
	e, ok := r.apps[app]
	var (
		spec application.Spec
		plan *charts.Plan
	)
	if ok {
		spec = e.spec
		plan = e.plan
	}
	r.mu.RUnlock()

	if !ok {
		return application.History{}, fmt.Errorf("no such application '%s'", app)
	}
	if plan == nil {
		return application.History{}, application.ErrNotPlanned
	}

	backend, err := r.swarms.Backend(ctx, swarms.Target{Swarm: spec.Destination.Swarm})
	if err != nil {
		return application.History{}, fmt.Errorf("resolving destination: %w", err)
	}
	engine := r.newEngine(backend)

	out := application.History{Releases: make([]application.ReleaseHistory, 0, len(plan.Releases))}
	for _, rp := range plan.Releases {
		revs, err := engine.History(ctx, rp.Name)
		if err != nil {
			// The engine has no record of it. That is expected precisely when
			// the plan would install it, and only then — anything else is a
			// real failure and is not worth hiding behind an empty table.
			if rp.Action == charts.ActionInstall {
				out.Releases = append(out.Releases, application.ReleaseHistory{Name: rp.Name})
				continue
			}
			return application.History{}, fmt.Errorf("reading the history of release '%s': %w", rp.Name, err)
		}
		out.Releases = append(out.Releases, application.ReleaseHistory{Name: rp.Name, Revisions: revisions(revs)})
	}
	return out, nil
}

// revisions maps the engine's records to the wire shape, newest first.
//
// The engine returns them ascending, which is the order they were written; a
// history view reads the other way round, and reversing here means every client
// does not.
func revisions(revs []charts.Release) []application.Revision {
	out := make([]application.Revision, 0, len(revs))
	for i := len(revs) - 1; i >= 0; i-- {
		rel := revs[i]
		out = append(out, application.Revision{
			Revision: rel.Revision,
			Chart:    rel.Chart.Name,
			Version:  rel.Chart.Version,
			Status:   rel.Status,
			Created:  rel.Created,
			Owner:    rel.Owner,
		})
	}
	return out
}

// Nodes describes the swarm this controller applies to.
//
// It is what makes *Reconciler an api.NodeLister, so the endpoint's 501 branch
// is unreachable on this build. The branch stays because the interface is the
// seam a Phase 3 reconciler is written against, and one that cannot answer must
// still be able to say so.
//
// The empty target rather than any application's destination. The roster is the
// controller's own swarm — the one its docker.sock reaches and the one every
// unqualified destination resolves to — and asking per application would make
// the answer depend on which applications happen to be in the set.
//
// Reported unqualified for the same reason: swarms.Target names the local swarm
// with an empty string, so that is what NodesResponse.Swarm carries here. A
// multi-swarm registry naming its destinations fills it; this one has no name
// to give, and inventing the cluster ID would put an identifier in a field that
// means a destination everywhere else.
func (r *Reconciler) Nodes(ctx context.Context) (application.NodesResponse, error) {
	target := swarms.Target{}
	backend, err := r.swarms.Backend(ctx, target)
	if err != nil {
		return application.NodesResponse{}, fmt.Errorf("resolving the local swarm: %w", err)
	}

	roster, ok := backend.(capability.NodeRoster)
	if !ok {
		// Not a failure, and not silently degraded either. Every other optional
		// capability here falls back to doing less of something the caller was
		// already doing; this one is the whole of what the caller asked for, so
		// the fallback is to say the destination cannot answer and let the API
		// report that as the same 501 a reconciler with no roster at all gives.
		return application.NodesResponse{}, application.ErrUnsupported
	}

	nodes, err := roster.SwarmNodeRoster(ctx)
	if err != nil {
		return application.NodesResponse{}, fmt.Errorf("reading the swarm's node roster: %w", err)
	}
	return application.NodesResponse{Swarm: target.Swarm, Nodes: nodes}, nil
}

// ServiceLogs tails the container output of one of an application's services.
//
// The destination is the application's own, unlike Nodes, which asks the swarm
// this controller runs in: logs belong to a deployed service, and an
// application can name a swarm.
//
// A backend with no reader behind it answers application.ErrUnsupported, which
// the API reports as the same 501 a reconciler with no method at all gives.
func (r *Reconciler) ServiceLogs(ctx context.Context, app, svc string, req application.ServiceLogRequest) (<-chan application.ServiceLogEvent, error) {
	view, ok := r.View(app)
	if !ok {
		return nil, fmt.Errorf("no such application '%s'", app)
	}

	// The API resolves svc against this same set before it ever reaches here,
	// and this is deliberately the second copy of that check rather than a
	// trust in the first. The rule it enforces — a caller authorised for one
	// application may name that application's services and no others — is a
	// property of the reconciler, and stating it only in one HTTP handler would
	// make it a property of that handler instead.
	name, ok := declaredService(view, svc)
	if !ok {
		return nil, fmt.Errorf("application '%s' declares no service '%s'", app, svc)
	}

	backend, err := r.swarms.Backend(ctx, swarms.Target{Swarm: view.Spec.Destination.Swarm})
	if err != nil {
		return nil, fmt.Errorf("resolving destination: %w", err)
	}
	reader, ok := backend.(capability.ServiceLogReader)
	if !ok {
		return nil, application.ErrUnsupported
	}
	// Field by field rather than by conversion. The two structs happen to line
	// up today and are owned by different layers, so a conversion would compile
	// for exactly as long as that coincidence lasts and then start carrying a
	// field neither side meant to share.
	return reader.ServiceLogs(ctx, capability.ServiceLogRequest{
		Service: name,
		Tail:    req.Tail,
		Since:   req.Since,
		Follow:  req.Follow,
	})
}

// declaredService reports whether the application's own status names svc, and
// returns the name as that status spelled it.
//
// The name it returns is what reaches the daemon, rather than the caller's
// string: the two are equal here, and keeping the returned one is what makes
// that a fact of the code rather than of this function staying a comparison.
func declaredService(view application.View, svc string) (string, bool) {
	for _, release := range view.Status.Releases {
		for _, s := range release.Services {
			if s.Name == svc {
				return s.Name, true
			}
		}
	}
	return "", false
}
