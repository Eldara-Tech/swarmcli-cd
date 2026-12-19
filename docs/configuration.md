<!--
SPDX-License-Identifier: Apache-2.0
Copyright © 2026 Eldara Tech
-->

# Configuration

swarmcli-cd is configured in two tiers. The **applications file** — the *app
set* — lists what to reconcile. The **bootstrap** — a handful of flags and
environment variables — says where that file lives, which address to listen on,
and which credentials to use. Everything an operator edits about the one thing
they think about lives in the app set; everything about the process lives in the
bootstrap.

The split matters because the two change at completely different rates. The
bootstrap is set once at deploy time and rarely touched. The app set can be
every day, which is why it can live in git.

Worked, copy-pasteable files: [`../examples/applications.yaml`](../examples/applications.yaml)
for the set itself, and [`../examples/appset-repo/`](../examples/appset-repo/)
for the git-sourced layout.

## The applications file

Declared in a file rather than a database on purpose: a GitOps controller whose
own desired state lived in mutable storage would have a bootstrap problem. The
file is the only source of truth and the API serves it read-only — in both
modes, because the way to change the set is to change the file.

```yaml
apiVersion: v1        # "v1", or absent meaning the same
applications:
  - name: edge
    source: { ... }
    destination: { ... }
    syncPolicy: { ... }
    driftDetection: manifest
```

Unknown keys are an error. A misspelled key that was quietly ignored would leave
a setting you believe you configured silently doing nothing.

`applications` is required even when it lists nothing. A set that runs no
applications says so with `applications: []`, as the file's only document.
Anything else that comes out empty — an empty file, a file without the key,
`applications:` with nothing after it, a list of blank entries — is refused,
because that is what a truncated or emptied file looks like, and loading one
would stop every application.

### `name` (required)

The application's identity. It becomes a URL path segment and the last part of
the owner stamp `cd/<controller>/<name>`, so the charset is narrow: lowercase letters, digits, dot,
dash and underscore, starting with a letter or digit. No spaces, no colon.
Names must be unique within the file.

### `source` (required)

Where the desired state lives in git.

| Field | | |
|---|---|---|
| `repoURL` | required | the git repository to clone (`https://…`, or any URL go-git accepts) |
| `revision` | required | branch, tag or SHA — **pin it**; an unpinned source would deploy whatever the default branch happens to point at |

Then **exactly one** of three source types. Which field is present *is* the source
type — a separate discriminator would be a second thing to keep consistent.

**Which one?** The practical difference is where a version bump lives. A
`releaseFile` keeps the pinned chart versions in a `swarmcli-release.yaml`
committed to your repo, so bumping one is an ordinary git commit in *that* repo
— the controller fetches it on the next reconcile (Renovate can even open the
PR). A `chart` source keeps the version here in `applications.yaml`. A
[`compose`](#sourcecompose--a-plain-compose-file) source has no version at all:
it is a stack file written for `docker stack deploy`, deployed as it stands.

How much that costs depends on where your app set lives. Mounted as a Docker
config it is the awkward option: the config is immutable, so bumping the version
means a new config object and a controller redeploy, and a chart whose version
moves often belongs in a release file instead. [Sourced from
git](#where-the-app-set-lives), both are commits — one to the application's
repository, one to the app-set repository — and the `chart` source stops being a
compromise.

#### `source.releaseFile` — a release file in the repo

A path, within the repository, to a `swarmcli-release.yaml`: the same declarative
release file [`swarmcli charts apply -f`](https://github.com/Eldara-Tech/swarmcli/blob/main/charts/README.md#declarative-releases-gitops)
takes. The controller renders it, plans it against the swarm, and applies it.

```yaml
source:
  repoURL: https://github.com/your-org/infra.git
  revision: main
  releaseFile: swarm/prod/swarmcli-release.yaml
```

The release-file format — `releases`, `repositories`, per-release `chart`,
`version`, `values`, the "pin a `repo/chart`, omit a version for a local path"
rule — is documented once, on the CE engine that reads it:
[swarmcli charts README](https://github.com/Eldara-Tech/swarmcli/blob/main/charts/README.md#declarative-releases-gitops).

One difference when swarmcli-cd is the consumer: **omit `owner:`** from the file.
The controller passes its own owner, `cd/<controller>/<name>`, so the file's
`owner:` is ignored. See [concepts § ownership](concepts.md#ownership).

#### `source.chart` — one chart, no release file

The "one application, one chart" case that does not deserve a release file. The
controller synthesises the release file it implies and hands it to the engine's
own parser, so a synthesised file obeys exactly the rules a committed one does.

```yaml
source:
  repoURL: https://github.com/your-org/infra.git
  revision: v1.2.0
  chart:
    release: hello                  # the release name; omit for the application's name
    ref: swarmcli-charts/whoami     # repository/chart
    version: "0.1.8"                 # required WITH a ref
    values: [values/hello.yaml]      # optional; paths within the repo
    repositories:                    # required WITH a ref, to resolve it
      - name: swarmcli-charts
        url: https://eldara-tech.github.io/swarmcli-charts
```

`version` and `values` are different axes: `version` selects *which chart
package* to pull, and the `values` files configure *how it renders* — replica
counts, the app's own image tag, and so on. Values are consumed by the chart, so
they cannot select its version, which is why a `ref` carries its own `version`.

**The release name is the stack name.** A release name *is* the Swarm stack
namespace, so `release` — not the application's `name` — is what `docker stack
ls` shows. Omit it and the application's own name is used, which is Argo CD's
default for `source.helm.releaseName` and the one choice that cannot share a
stack: application names are unique within an app set, so a file that never
writes a release name down can never have two applications claiming one. Write one
down to install under a different name; two applications that write the same one
are refused at load, and so are two whose names differ only in case, because
Swarm compares the names a stack creates without regard to case. Nor is a
release *installed* beside one whose name differs from it only in case, or where
one name is the other followed by `_` (`web` and `web_a`, either way round):
release `web` declaring `a_site` and release `web_a` declaring `site` would both
be `web_a_site`. Whichever installs first keeps deploying, and the other is
refused, naming it — so on a fresh swarm a set holding such a pair installs one
of the two, and a `_` pair already installed together keeps deploying.

The two are separate fields rather than one because a `releaseFile` application
installs several releases under a single application name, so the application
cannot *be* the release. See [concepts § what a release name may
claim](concepts.md#what-a-release-name-may-claim).

| Field | | |
|---|---|---|
| `release` | optional | the release name, and the Swarm stack name; defaults to the application's `name` |
| `path` | one of path/ref | a chart directory within the repo (`./charts/mine`); `version` must be **omitted** — the chart's `Chart.yaml` is its version |
| `ref` | one of path/ref | `repository/chart`; needs `version` and `repositories` |
| `version` | with `ref` | the pinned chart version — **required** with a ref, because a floating pin would silently upgrade production on the next reconcile |
| `values` | optional | values files, as paths within the repo |
| `repositories` | with `ref` | `name` + `url` for each chart repository the ref resolves against; the URL must be `https://` |

#### `source.compose` — a plain compose file

A compose file in the repository — what `docker stack deploy -c` takes — with no
chart around it. It is the source a stack arrives with from `docker stack
deploy`, or from a controller that runs it.

```yaml
source:
  repoURL: https://github.com/your-org/infra.git
  revision: main
  compose:
    release: keycloak             # the release name; omit for the application's name
    path: devops/keycloak.yaml    # the compose file, within the repo
```

The controller wraps the file as a chart whose one template prints it
unchanged, so it is planned, recorded, diffed, pruned and rolled back exactly as
a chart release is, and `allow` governs what it may reach. Unchanged means
`{{` is not templating: a Swarm template such as `hostname:
"{{.Service.Name}}"` reaches the swarm as written. Anchors and merge keys
(`<<: *defaults`) resolve as `docker stack deploy` resolves them, the obsolete
`version:` key is dropped, and `$$` is a literal `$`.

What differs from `docker stack deploy`:

- **No interpolation.** `docker stack deploy` fills `$VAR` and `${VAR}` from the
  environment of whoever runs it; here that would be the controller's, an input
  no commit shows. A value that would interpolate is refused when the
  application is planned, naming the key — write `$$` for a literal `$`. For
  the same reason an `environment:` entry with no value (`- FOO`, `FOO:`,
  `FOO: ""`) is deployed as written, with no value, rather than taking a
  variable of that name from anywhere — as it is for a chart.
- **No files beside it.** A config or secret with `file:`, and `env_file:`, are
  refused when the application is planned: the file is deployed alone, with
  nothing beside it to read. Create the config or secret on the swarm and declare
  it `external: true`; set variables under `environment:`. A bind mount must be
  absolute and listed in [`allow.hostPaths`](#allow-optional).
- **No adoption by default.** A stack already deployed under the release's
  name by something else — the one `docker stack deploy` or SwarmCD put there —
  is refused rather than written over, as for every source, unless the
  application sets [`adopt: true`](#adopt-optional).

| Field | | |
|---|---|---|
| `release` | optional | the release name, and the Swarm stack name; defaults to the application's `name` |
| `path` | required | the compose file within the repo |

**Path safety.** `releaseFile`, `chart.path`, `compose.path` and every `values` entry must be
relative and stay inside the checkout: an absolute path, or one that escapes with
`../`, is rejected at load. A path that resolves outside the repository through a
symlink is refused again at render time — repository content is not trusted the
way your own configuration is, and a values file pointing at `/run/secrets` would
otherwise be read and merged into a manifest. A local `chart:` path inside a
committed release file is held to the same rule when the controller reads the
file: it must be relative and resolve inside the checkout.

**Chart repositories are https-only.** A chart repository serves the tarball
that *becomes* the workload, so anyone on the path to it chooses what runs on
your swarm — and the digest a chart publishes travels in the same `index.yaml`
over the same connection, so it does not close that. A plaintext git remote is
refused for the same reason. There is no opt-out here; the chart engine ships
one, and this controller does not set it. A repository `name` is held to
letters, digits, dot, dash and underscore, starting with a letter or digit, for
a separate reason: it becomes a file in the chart cache.

### `registryAuth` (optional)

```yaml
registryAuth: swarmcli-cd-regauth-edge
```

Names a Docker secret holding a docker `config.json` (`{"auths": {…}}`) — the
same file `docker login` writes — for the private registries this application's
images come from. Without it, the controller pulls anonymously and a private
image fails as a convergence timeout with a pull error.

It is **per application, and that is the isolation**: the controller uses only
the secret an application names, so one application cannot pull another's private
images even though every application's credential is mounted in the same
controller. Two applications that share a registry may name the same secret.

The value is a **secret name**, not a path: the secret must be mounted at the
default `/run/secrets/<name>`, which the short form `secrets: [<name>]` in
[stack.yml](../stack.yml) does. Create it from a login and mount it:

```sh
docker --config /tmp/rc login ghcr.io -u <user> -p <pat>
docker secret create swarmcli-cd-regauth-edge /tmp/rc/config.json
# then add swarmcli-cd-regauth-edge to the controller's secrets in stack.yml
```

The credential reaches the swarm only for the pull: it is stored encrypted in
the raft log and is never injected into a deployed container or returned by
`docker service inspect`. Nor can a reconciled stack reach it the other way — see
[what a reconciled stack may not reference](#what-a-reconciled-stack-may-not-reference).

#### What a reconciled stack may not reference

Swarm secrets and configs are **cluster-global objects referenced by name**, and
a named volume is the same thing on whichever node runs the task. There is no
namespace on that reference: a stack declaring one as `external:` gets whatever
exists under that name, whoever created it. So a chart may reach outside its own
release only for what its application's [`allow`](#allow-optional) names — and
there are five things no `allow` can name, listed below, which the controller
refuses whole before any network, config, secret or service is created, so
nothing is left half-deployed.

Reaching for a name is not the only way to get at it. A manifest can also put
that name on a resource it declares as **its own**, which is not an `external:`
reference at all:

```yaml
secrets:
  x:
    name: swarmcli-cd-token     # not this stack's to name
    driver: vault
```

A secret that already exists is not created again, so the stack would simply be
handed the real one — and its labels rewritten into the stack's namespace, where
uninstalling that release would delete it. Declared names are therefore checked
against the same sets as referenced ones, whether or not any service mounts them
(swarmcli-cd#86). A chart's own config or secret is unaffected: its name is
namespace-scoped to `<release>_<name>`, and on every later deploy what holds that
name carries the release's namespace label. A declared config or secret that
something else already holds — another stack's, or one created by hand — needs
the app set's permission like any other, even when it starts with `<release>_`: a
release name may contain `_`, so the prefix alone does not say whose a name is. A
declared network already held that way is refused whatever the app set says,
because a declared network is created and Swarm keeps network names unique; to
join one, declare it `external:` and permit it.

Five things are off limits **whatever the app set says**. They are not a
permission an operator withholds and could grant; permitting one would not be
lending an application something of yours, it would be handing whoever writes
that chart the controller's own credentials and, with them, the app set:

| | |
|---|---|
| the controller's **secrets** | the admin token, the git token, every `registryAuth` credential |
| the controller's **configs** | the application set, which names every repository, revision, destination and policy this controller applies |
| the engine's **release records** | one Docker config per release revision (`com.swarmcli.type=release`), each holding a rendered manifest |
| the controller's **volume** | every application's git clone and chart cache. Read, it is the content of every private repository the controller watches; **written**, it is what the next reconcile deploys under the victim application's name |
| the controller's **network** | its own stack's networks. The API holds root-equivalent access behind one bearer token over plaintext HTTP and publishes no port, and being reachable only from inside the swarm is what makes that acceptable |

The first four are read from the controller's **own service spec**, not from the
filesystem. A secret arrives at `/run/secrets/<name>` so a directory listing
almost answers it — but that yields the mount *target*, and a `stack.yml` written
in compose's long form can rename it, which would leave the guard comparing the
wrong name and silently matching nothing. A config has no such path at all: it
lands wherever `target:` puts it, with nothing tying that back to its name, and
nothing on the filesystem says which swarm volume a mount point is. The service
spec has all of them under the names a reference actually resolves by.

Networks are the exception, and deliberately: a service spec names its networks
by **id**, so the same read cannot yield a name to compare. The rule is instead
the controller's own stack namespace — `swarmcli-cd` and anything scoped under it
— which needs no second lookup. What it leaves open is exactly the operator's own
choice: a shared network you attached the controller to is reachable by
everything else already on it, and an application permitted that name in
[`allow.networks`](#allow-optional) is on it too. Attach the controller to a
shared network only if you would grant every application on it the same.

The release records cannot come from a set read once at startup, because a new
one is written on every deploy. They are matched by their label at deploy time,
and a config a stack deploy created is never one, whatever its labels say. The
records not written yet are protected by name: a config or secret a chart
declares, `external:` or its own, may not take a name starting with
`swarmcli.release.`, compared without regard to case, as Swarm compares names.
Do not create a config under that prefix by hand either, even when a deploy
reports a missing `external:` of that name and suggests the command: the engine
checks that externals exist before this controller reads the manifest, and a
name it needs for a record, once taken, stops that release's history from being
recorded.

One release is not held to the first four, and no allowlist is what spares it:
the application marked [`self: true`](#self-optional) deploys the stack this
controller runs as, so what its chart mounts of the controller's it is not
reaching outside itself for at all — the release namespace *is* the controller's
namespace. The recognition is limited to what the controller already has,
mounted rather than declared, and the release records are refused to it like
everything else. The controller's *network* needs no exception: its own stack's
networks are already the release's own.

None of these five needs configuring, and there is no flag to forget. A
controller that is **not** running as a Swarm service — a development run — has
nothing mounted
by Swarm and nothing of its own to protect, so this is inert rather than broken.
If that read does not get through — the daemon unreachable, or reachable and
answering with an error — the deploy **fails** rather than proceeding unguarded,
and the next one tries again. A failure is never remembered as "nothing is
mounted": only an answer is.

Everything else a chart reaches outside its own release for — an operator's
shared config, secret, volume or network, and any path on a node — is refused
unless the application's [`allow`](#allow-optional) names it. A chart declaring
and mounting its own is unaffected, and needs no entry: what it declares is
namespace-scoped to `<release>_<name>`. The one exception is a volume of its own
given a `driver:` other than `local` or any non-empty `driver_opts:`, which is
held to `allow.volumes` — see [`allow`](#allow-optional). An `external:`
reference is never its own, whatever it is called — a name starting with
`<release>_` included — because the chart has said the thing is not its own. And
a volume the chart declares is its own or it is refused, whatever `allow` says:
see [`volumes`](#secrets-configs-volumes-and-networks).

**Content comes from the chart, never from the controller's filesystem.** A
rendered manifest is a string, not a file in a checkout, so the only filesystem a
path in it could name is the controller's own — the one holding the Docker
socket, the application set and `/run/secrets`
([#99](https://github.com/Eldara-Tech/swarmcli-cd/issues/99)). So the controller
opens no path a manifest names:

- **A config's `file:`** names a file the chart ships under `files/`, or a value
  under `values/` — one the release file or its values files set. The chart
  engine resolves it while the chart is in scope and hands the controller the
  bytes, which it builds the config from in memory
  ([#152](https://github.com/Eldara-Tech/swarmcli-cd/issues/152)). A path that
  is absolute, escapes the chart, lies outside `files/` and `values/`, names
  nothing the chart shipped, or contains a `$` is refused. The chart's content is
  stored in its release record, which anyone with Docker access can read — the
  same as the rendered manifest.

  Swarm configs are immutable, so **new content needs a new name**: a config
  that already exists under its name with different content is refused, not
  updated. Put a version or a content hash in the config's key or `name:`, and
  change it with the content; the superseded config is then the
  [`pruneResources`](#what-a-chart-stops-declaring) sweep's to remove.
- **Labels under `com.swarmcli.` are refused** on any config or secret a chart
  declares, `external:` ones included. They are the chart engine's and this
  controller's own bookkeeping — the labels that mark a release record, and the
  marker that says this controller created a resource.
- **A secret's `file:` is refused**, and so is any secret that is neither
  `external:` nor driver-backed. A secret's content never comes from the chart:
  an operator runs `docker secret create`, and the chart references the result
  with `external: true`.
- **`env_file:` is refused**; set variables with `environment:`.

**Static credentials only.** The controller image ships no docker credential
helpers, so a `config.json` using `credsStore` or `credHelpers` is refused at
startup. Registries with static credentials (Docker Hub, GHCR, Harbor, GitLab,
self-hosted) work; short-lived cloud-registry tokens (ECR, GCR) are not
refreshed and must be rotated out of band for now.

### `self` (optional)

```yaml
- name: swarmcli-cd
  self: true
  source:
    repoURL: https://github.com/your-org/apps.git
    revision: main
    chart:
      ref: swarmcli-charts/swarmcli-cd
      version: "0.2.4"
      values: [values/swarmcli-cd.yaml]
      repositories:
        - name: swarmcli-charts
          url: https://eldara-tech.github.io/swarmcli-charts
```

Marks the one application that deploys **the stack this controller itself runs
as**, so that upgrading the controller is a commit like every other
deployment's.

Read [the trust boundary](#the-trust-boundary) first if you have not. `self` is
the highest privilege this file grants: every other application is refused the
controller's own secrets, configs, volume and networks whatever `allow` says,
and this one is not — because for it those are the release's own. Point it at a
chart that is not this controller's and you have handed that chart the admin
token.

Three rules the file is held to, and one it is not:

- **At most one application**, because this controller runs as one stack.
- **A chart source**, not a `releaseFile`: a release file is several releases
  and cannot be the single stack the controller runs as. Nor a `compose`
  source: the controller's own stack is deployed from its chart.
- **`driftDetection: live`**, defaulted for you and refused if you write
  `manifest`. Without the running-spec comparison a self-update the swarm rolled
  back is invisible — the release record already names the revision that failed,
  so the plan reads *unchanged* and the controller reports itself synced while
  running the previous image.
- And the rule the file cannot be held to: **the release name must be the stack
  namespace the controller was deployed under** — `swarmcli-cd`, from
  `docker stack deploy -c stack.yml swarmcli-cd`. That name is a label on the
  controller's own service, so it takes the daemon to read and the refusal comes
  at deploy time, naming both values. The release name defaults to the
  application's name, so calling the application `swarmcli-cd` needs no
  `release:` at all.

Named anything else, the release does not upgrade this controller — it deploys a
**second** one beside it, and two controllers reconciling one app set apply over
each other every interval. That is [swarmcli-cd#234][i234].

[i234]: https://github.com/Eldara-Tech/swarmcli-cd/issues/234

#### Upgrade the controller before you add the entry

The app set is read with unknown keys refused, so a controller older than the
release that added `self:` refuses the **whole file** the moment the key appears
— it keeps its last-good set and stops following git. That is a frozen
deployment and a loud error rather than an outage, but it is not what adding one
line should do. So: upgrade the controller by hand first, then commit the entry.

#### Checking it took

The controller reports what it is holding, which is not always what the file
says — a static Docker config is immutable, and a published set arrives a
sidecar interval behind the commit:

```bash
swarmcli-cd app get swarmcli-cd            # a `Self` row, or the marking has not arrived
swarmcli-cd app get swarmcli-cd -o json | jq .spec.self
```

An application that has just become `self` also says so once in the log, at
`warn`, beside the line reporting the change. And the `starting` line names the
build, which is what decides whether this controller knows the key at all.

#### What the first sync does

The controller's stack was deployed by `docker stack deploy` and has no release
record, so the first sync **adopts** it — the one place this controller writes
over services it has no record of installing, and it does so because the remedy
it offers everywhere else, remove the stack and let the controller install it,
would leave nothing running to install it again.

From then on the chart is the definition. Anything the chart cannot express is
dropped on the first apply, so compare the rendered values against your
`stack.yml` before you commit. Five changes are refused outright, because each
takes away the thing that would perform the next reconcile:

| refused | why |
|---|---|
| a bind the controller is running with | the docker socket is how it reaches the swarm at all |
| the secret `SWARMCLI_CD_ADMIN_TOKEN_FILE` names | the API and the healthcheck stop answering, and swarm restarts a controller whose only fault is that it cannot say who is calling |
| the app-set source — the flag, or what it points at | there is nothing left to reconcile, and nothing that would notice a correction |
| the controller's own service | applying deletes nothing, so a renamed service leaves this controller running and starts a second one beside it |
| a controller image older than the one applying it | an older build may not understand the app set it inherits — every build before the one that added `self:` refuses a file naming it — and then nothing is left reading the file that would correct it |

The version comparison is deliberately narrow: only a strict downgrade of the
same repository, both tags parsing as semantic versions. A different repository,
a digest, `latest` or a build id cannot be ordered, so it is logged and applied —
which is why the values file this application deploys from should name the
version you mean rather than leaving `image.tag` to the chart's default.

Everything else is applied and logged at `warn`, naming what stopped being
mounted. TLS and single sign-on are the two to watch: a deployment using either
is still running afterwards and one commit from having them back, but it will
not have them in the meantime.

#### What it does not do

**It does not wait.** `syncPolicy.wait` cannot cover the controller's own
rollout — the process doing the waiting is the one being replaced. The write is
issued last, after the apply, any drift correction and both sweeps have all
happened and been recorded, and then this task is stopped. The
`self-update-issued` event is the last thing the controller says.

**It does not roll back.** Swarm's own `failure_action` is the mechanism, and
the chart sets `rollback` for exactly this: a controller image that fails its
healthcheck is reverted, and the recovered controller reports the difference as
live drift rather than re-pushing the spec the swarm just rejected. The remedy is
a commit.

**It cannot remove itself.** Deploying onto the controller's own services is
what upgrading it is; deleting them is not, and no entry in this file makes it
so — `--prune` included. Drop the `self` application from the set and the
controller's stack is left standing, with a warning every sweep saying so.

**It does not bootstrap.** The controller still has to be deployed once by
`docker stack deploy`. `self` maintains it; it does not install it.

### `adopt` (optional)

```yaml
- name: postgres-ha
  adopt: true
  source:
    repoURL: https://github.com/your-org/apps.git
    revision: main
    chart:
      path: ./charts/postgres-ha
```

Takes over, **in place**, a stack that is already running under the release's
namespace and that this controller has no release record for — one put there
by `docker stack deploy`, by another GitOps tool, or by hand. Off unless
written, and only for a `chart` or `compose` source: a `releaseFile` names its
releases itself, in the repository rather than the app set, so the app set could
not see which stacks it was consenting to, and the file is refused.

Without it that deploy is [refused](concepts.md#what-a-release-name-may-claim), and the
remedy is to remove the stack and let the controller install it. For a
database, a validator or anything else stateful, that removal is an outage.
With it, the first sync writes each service the chart declares over the
running service of the same name, and logs at `warn` naming the release, the
services written over and the services left running — again on every retry
until a takeover deploy succeeds and the release is recorded. Swarm updates a
service in place, stopping the old task before starting the new one, so a
service the chart names as it runs has no second copy — unless the chart's
`update_config.order` is `start-first`, which is what that asks for. One the
chart names differently does: the chart's is created beside the running one,
which keeps running.

It is consent to **one** takeover, not a standing exemption. That first deploy
ends with the engine writing the release record, and from then on the release
is this controller's like any other: the field changes nothing, and can stay or
go. Nothing else is lifted — the controller's own stack, its secrets, and a
release another application claims are refused exactly as before.

What it costs is the same thing that makes the default refuse: **the release
becomes the unit an uninstall acts on**. Uninstalling it — which is what
[`--prune`](#prune) does to an application that leaves the set — removes
everything under the namespace, a service still running there that the chart
never declared included. `syncPolicy.prune` does not reach that service: it removes only what a stored
revision of the release declared. So before you commit:

- **Name the release after the stack**, which the default does when the
  application is named after it. A different name is a new stack beside the
  old one, which is the copy-running-twice case this exists to avoid.
- **Make the chart describe what is running, under the same service names.**
  Anything it does not express is dropped on the first apply, as for
  [`self`](#what-the-first-sync-does). With `syncPolicy.automated: false` the
  first apply waits for `swarmcli-cd app sync`, but `app diff` cannot compare it
  with what is running: an adopted release plans as an install, so the diff is
  the whole manifest as added. Compare against `docker service inspect` of the
  running services instead.
- **Bring `file:` secrets and configs in by hand.** A stack deployed with them
  cannot be adopted as it stands: a secret's `file:` is refused; a config's
  `file:` must name a file the chart ships, with the live config's content byte
  for byte or it is refused; and referencing either as `external:` instead
  needs `allow.secrets` or `allow.configs`, even under the release's own
  namespace.
- **Stop the other tool first.** Whatever deployed the stack will keep
  deploying it, and two controllers applying over each other is a fight
  neither reports.

As with `self`, a controller older than the release that added `adopt:` refuses
the whole file the moment the key appears, so upgrade the controller before you
commit the entry.

### `allow` (optional)

```yaml
allow:
  hostPaths: [/var/run/docker.sock]
  secrets:   [shared-apikey]
  configs:   [shared-site]
  volumes:   [shared-cache]
  networks:  [traefik-public]
```

What this application's charts may reach **outside the releases they install**:
paths on the nodes those releases run on, and the cluster-global names of
resources some other stack owns.

It is an **allowlist**. Anything not named here is refused, so an application
that omits the field entirely — every application written before this build —
can install a chart that declares and mounts its own resources, and nothing else.
A chart's own are namespace-scoped to `<release>_<name>` and need no entry,
except a volume of its own given a `driver:` other than `local` or any non-empty
`driver_opts:`, which [`volumes`](#secrets-configs-volumes-and-networks) covers.
An `external:` reference needs one whatever its name, and is the only way to
share another stack's volume.

#### Deploying Traefik, Portainer or an autoheal sidecar

That one line is the whole of it:

```yaml
- name: edge
  source:
    repoURL: https://github.com/your-org/infra.git
    revision: main
    releaseFile: swarm/edge/swarmcli-release.yaml
  allow:
    hostPaths: [/var/run/docker.sock]
    networks:  [traefik-public]
```

Charts whose entire job is to watch the daemon — Traefik's swarm provider, a
Portainer agent, autoheal, watchtower — bind `/var/run/docker.sock` by design.
Before this field they could not be reconciled by this controller at all and had
to be deployed beside it.

**Understand what you are granting.** A chart chooses where its services run, so
`deploy.placement.constraints: [node.role == manager]` puts the task on a
manager, where that socket **is** the swarm's control plane: the stack can read
the controller's secrets out of its own service spec, write any spec over any
service, or delete the controller. Granting it is granting the swarm. Grant it to
applications whose chart repository you trust exactly as much as the app-set
repository, and to no others.

#### `hostPaths`

Absolute paths, written in their simplest form (no trailing slash, no `..`), each
permitting **itself and everything under it** — because that is what a bind of a
directory already is. So:

| entry | permits | does not permit |
|---|---|---|
| `/srv/app` | `/srv/app`, `/srv/app/data` | `/srv`, `/`, `/srv/application` |
| `/var/run` | `/var/run/docker.sock`, `/var/run` | `/var`, `/run/docker.sock` |
| `/` | everything | — |

Two consequences worth stating. Permitting a directory permits the socket in it,
so `/var/run` is the same grant as `/var/run/docker.sock` and then some. And the
two spellings of the socket are different entries: `/run/docker.sock` and
`/var/run/docker.sock` are the same file on a systemd host, but this compares
what you wrote, so name the one your charts write.

A bind is still refused outright, whatever this says, if its source is
**relative**. That is not a permission: a swarm bind mount names a path on
whichever node runs the task, so there is nothing for a relative source to
resolve against.

#### `secrets`, `configs`, `volumes` and `networks`

Exact names, as the swarm holds them. Four lists rather than one because a bare
name does not say what kind of thing it is, and the answer differs.

They cover both ways a manifest can reach a name: an `external:` reference, and a
declaration of its own carrying a `name:` that points at something already there
— which is not an `external:` reference at all, and is
[swarmcli-cd#86](https://github.com/Eldara-Tech/swarmcli-cd/issues/86).

What each grant is worth:

| | |
|---|---|
| `secrets` | the bytes. A Swarm secret is the shape a database password, a registry credential and a signing key all arrive in |
| `configs` | the bytes, and they are readable — a config is not encrypted at rest the way a secret is |
| `volumes` | another stack's data, read **and written**, on whichever node the task lands on. A `type: cluster` mount is held to the same list whatever it is called — a stack never creates a cluster volume, so none is a release's own — by volume name or, for a whole CSI volume group, as `group:<name>`. So is a chart's **own** volume when it declares a `driver:` other than `local` or any non-empty `driver_opts:` — named as the swarm holds it, `<release>_<key>` or a `name:` within the release — because those decide what the node mounts, host paths and devices included. The entry permits the volume whatever options the chart gives it later, so grant it as you would the paths those options can reach. A volume the chart **declares** — not `external:` — has to be its own, entry or not, because a node creates it labelled as the release's: one named outside the release is refused, and so is one held on the controller's node by a volume labelled for another stack whose name it is scoped under too — `web_a_site` labelled `web_a`, declared by release `web` — since that stack's purge would remove it. The controller reads that label on its own node only; a volume lives on whichever node first mounted it. Another stack's volume is shared by declaring it `external:` and listing it here |
| `networks` | everything already on that network. Joining `traefik-public` is being on it with every other stack that is |

#### Why it lives here and not in the chart

The app-set repository is root-equivalent and is meant to be protected as such,
[separately from an application's own chart](#the-trust-boundary), so that being
able to change an app's chart is not the same permission as being able to add an
app. A chart that could widen its own permissions — a field in a release file, a
value in `values.yaml` — collapses those two into one. So there is no equivalent
of this field anywhere a chart author can write, deliberately, and there will not
be one.

### `destination` (optional)

```yaml
destination:
  swarm: ""     # "" or omitted = the swarm the controller runs in
```

Names the swarm to deploy to, resolved through the swarm-registry seam. The OSS
build resolves exactly one — the swarm the controller runs in — so any non-empty
name is unreachable and the sync fails naming it. Multi-swarm is a planned
licensed capability; see [extensibility.md](extensibility.md).

### `syncPolicy` (optional)

When and how a plan is applied.

| Field | Default | |
|---|---|---|
| `automated` | `false` | `true` reconciles **and applies** on a schedule. `false` is manual: the controller still reconciles and reports drift, but applies only on an explicit `swarmcli-cd app sync`. "Manual" means "not on a schedule", not "never". |
| `interval` | [`--reconcile-interval`](#flags) (3m) | how often to reconcile this application, as a duration string (`90s`, `5m`). Floored at 10s and clamped rather than refused — the app set is the untrusted tier, so a number here is held to a floor that the controller-wide flag is not |
| `wait` | `false` | block each release until its services converge, and — when the service declares `update_config.failure_action: rollback` — let Swarm roll it back on a failed rollout. It is **not** what orders releases; see [sync waves](#sync-waves) |
| `timeout` | engine default (5m) | how long a rollout may take before it is given up on. It bounds `wait`, each wave boundary, and each service of a chart that rolls its services out one at a time — the last two whether or not `wait` is set |
| `historyMax` | `10` | revisions kept per release (one Docker config each); older revisions are pruned after a deploy that succeeded. An explicit `0` keeps every revision, which is what the chart engine has always read the number as — and, on a controller deploying on a timer, a slow leak into the manager's raft log |
| `prune` | `false` | delete the resources of a release this application no longer declares. Only ever its own releases — see [prune](#prune) |
| `pruneVolumes` | `false` | extend `prune` to the named volumes of what it deletes. Requires `prune`; set alone it is a config error |
| `pruneResources` | `false` | delete a service, network, config or secret this application's chart used to declare and no longer does. Stands alone — it does not require `prune`; see [prune](#prune) |
| `pruneFirst` | `false` | delete before installing rather than after, so a replaced release never overlaps its replacement. Requires `prune` or `pruneResources`; see [ordering](#ordering-and-workloads-that-must-never-run-twice) |

(The `swarmcli-cd app sync --wait` *client* command has its own, separate
`--timeout`, defaulting to 5m — that bounds how long the CLI watches, not the
apply itself.)

#### Sync waves

Releases apply in **wave order**, and within a wave in the order the release file
lists them. A wave is declared in the release file, beside the releases it orders
and in the repository the team that owns the chart controls — not here:

```yaml
# swarmcli-release.yaml, in the application's own repository
releases:
  - name: db
    chart: ./charts/postgres        # no wave: means wave 0
  - name: migrate
    chart: ./charts/migrate
    wave: 1
  - name: api
    chart: ./charts/api
    wave: 2
  - name: worker
    chart: ./charts/worker
    wave: 2                         # with api — the order between them is not meaningful
```

Every release in a wave is deployed, the whole wave converges, then the next wave
starts. **A wave that does not converge stops every wave after it** — nothing
later is deployed at all, no service and no revision record — so a migration that
fails can never let the API that depends on it start. The sync is reported as
failed, and `app get` shows which releases were never reached.

A release file that declares no wave is one wave: the same order it has always
applied in, with nothing added and nothing blocking.

**The barrier does not need `wait`, and with waves you usually want `wait: false`.**
The two answer different questions. A wave boundary always waits; `wait` is
whether each *individual* release blocks until it is live. Setting both serialises
everything inside a wave, which is the coarse behaviour waves exist to replace —
the three services in wave 2 above would go out one at a time instead of together.
`timeout` bounds each wave, defaulting to five minutes.

One honest limitation: a barrier waits for the releases that wave actually
deployed, not for the ones the plan left unchanged. A wave whose releases are all
already deployed is therefore not a health check on them — if wave 0's database is
live but broken, wave 1 still starts. The alternative is an application that can
never sync again, since applying skips unchanged releases by design; health is the
axis that answers that question.

#### A chart that does not render the same twice

Every sync re-plans once the apply has landed, to confirm it. A release that the
confirming re-plan **still** calls out of date, moments after being deployed, has
a chart whose render is not reproducible — `{{ now }}` stamped into a label,
`uuidv4`, `randAlphaNum`. Nothing about that converges: every reconcile would
rewrite every service in the release, roll every task, and store another revision,
on every interval for ever.

So the controller deploys it once and then holds the application at that
revision, saying so on the status and in the log. The hold lifts when something
could actually change the answer — a new commit, an edit to the application, or
`swarmcli-cd app sync`, which is never subject to it. The remedy is to take the
non-deterministic value out of the render, or to pin it in a values file so that
changing it is a commit.

### `driftDetection` (optional)

```yaml
driftDetection: manifest
```

How drift is decided. Omitting it defaults to `manifest`.

| Mode | Compares | Catches |
|---|---|---|
| `manifest` | the rendered manifest against what was last applied | git moved: a changed chart version, values or template |
| `live` | the above, **and** each settled release's running `ServiceSpec` against the one the repository renders to | the swarm moved: `docker service update`, a deleted service, a spec Swarm rolled back |

`live` costs one service list and one manifest conversion per settled release per
interval, plus one network list per application per interval to name the networks
its services are attached to. It is the mode that lets the controller notice — and
correct — something nobody committed. See
[concepts § drift](concepts.md#drift-sync-and-health) for how it reads.

#### What `live` does about it

With `syncPolicy.automated: true`, it **redeploys** the drifted release, putting
the running services back to what the repository declares. With a manual policy
it reports and waits, and `swarmcli-cd app sync <app>` corrects it — the same
rule the rest of the controller follows, where manual means "not on a schedule"
rather than "never".

The correction writes no new chart revision. The desired state did not change;
the swarm was put back to it. It goes through the chart engine's deploy, so the
services a chart marks `com.swarmcli.rollout: sequential` are corrected one at a
time, each waited for before the next — never several peers of a cluster
together (#361). `app get` shows the outcome and a
`drift-converged` event records that it happened.

A correction is a deploy, so `syncPolicy.wait` governs it too: with `wait: true`
the sync blocks until the corrected release converges or `timeout` expires, and
a correction that deploys but never settles fails the sync rather than reporting
success.

[Sync waves](#sync-waves) order corrections as well, for the same reason they
order an install: the dependency that makes a migration run before the API does
not stop mattering because the change came from the swarm rather than from git.
Each wave's corrections settle before the next wave's begin — again regardless of
`wait` — and a wave that does not settle leaves the releases after it drifted and
uncorrected, reported as such and retried on the next sync.

A release whose live state could not be read reports `unknown` and is **not**
corrected: the controller does not rewrite a service on the strength of a read
it could not make. The same applies when the manifest it would be compared
*against* cannot be converted — a config the release mounts having been deleted by
hand, say. That costs the comparison only: `pruneResources` reads what a release
declares, which needs nothing it mounts to still exist, so a sweep is unaffected.

#### A service Swarm rolled back

One difference is reported and deliberately never corrected. When a service
declares `update_config.failure_action: rollback` and the spec this controller
wrote will not converge, Swarm reverts it — so the running spec stops matching the
repository through no act of anybody's. That reads exactly like a hand edit, and it
wants the opposite response: re-applying the manifest re-applies the spec the
platform has already rejected, which fails the same way, for ever.

Such a service reports reason `rolled-back` carrying the daemon's own explanation,
and it **vetoes the correction of its whole release** — including a sibling service
drifting in the ordinary way, because an apply writes every service a release
declares and there is no way to rewrite the sibling without re-writing the rejected
spec beside it. A manual `app sync` does not override it either; the remedy is a
commit, which arrives as an upgrade rather than as drift and clears the state with
it.

The other rollback is the one that ended with the repository's own spec running —
somebody's hand edit that Swarm rejected. It is not drift, because there is
nothing left to correct, and it is not degraded either: Swarm keeps a service's
update status until its *next* update, and no next update is coming for a service
nothing is drifting, so reading a finished rollback as a failure would report it
for ever. Once the comparison finds the service running exactly what the
repository declares, the rollback is history — the service reports `healthy`, and
its `updateState` still says `rollback_completed` so the event itself is not lost.
The same evidence is what a correction is judged by, so a service under the
release's namespace label that the manifest does not declare — attached by hand,
or retained by a sweep that gave up on it — no longer holds up a correction of the
services beside it. Under `driftDetection: manifest` no running spec is ever read,
so there is no such evidence and a lingering rollback keeps reporting `degraded`.

#### Which releases are compared

Only those the plan calls **unchanged**. A release that would be installed has
nothing running to compare against, and one that would be upgraded is about to
have its spec overwritten anyway — the sync axis already says to act on it.

#### What is compared

Diffing is at `ServiceSpec` level and never at YAML level: `compose →
ServiceSpec` is lossy and one-way, so reconstructing compose from a live service
manufactures differences that do not exist.

The comparison is a **named list of fields**, not the whole spec. A spec read
back from the daemon is not the one that was written — swarmkit defaults fields
the manifest never mentioned, resolves images to digests, and returns empty maps
where nil was sent — so a whole-spec comparison reports permanent drift on
services nobody has touched. The boundary is what `docker service update` can
change, which is the surface an out-of-band change actually uses:

| Reported as | Corresponds to |
|---|---|
| `mode` | a service recreated in a different mode |
| `replicas` | `--replicas` |
| `image` | `--image` |
| `resources.limits.nanoCPUs`, `resources.limits.memoryBytes` | `--limit-cpu`, `--limit-memory` |
| `resources.reservations.nanoCPUs`, `resources.reservations.memoryBytes` | `--reserve-cpu`, `--reserve-memory` |
| `env[NAME]` | `--env-add`, `--env-rm` |
| `constraints` | `--constraint-add`, `--constraint-rm` |
| `labels[NAME]` | `--label-add`, `--label-rm` |
| `ports[PUBLISHED:TARGET/PROTOCOL/MODE]` | `--publish-add`, `--publish-rm` |
| `endpointMode` | `--endpoint-mode` |
| `networks` | `--network-add`, `--network-rm` |
| `mounts[TARGET]` | `--mount-add`, `--mount-rm` |
| `secrets[NAME]`, `configs[NAME]` | `--secret-add`, `--secret-rm`, `--config-add`, `--config-rm` |
| `healthcheck`, `healthcheck.*` | `--health-*`, `--no-healthcheck` |
| `updateConfig.*`, `rollbackConfig.*` | `--update-*`, `--rollback-*` |
| `restartPolicy.*` | `--restart-*` |
| `placement.preferences`, `placement.maxReplicas` | `--placement-pref-add`, `--placement-pref-rm`, `--replicas-max-per-node` |
| `command`, `args` | `--entrypoint`, `--args` |
| `user`, `workingDir`, `hostname` | `--user`, `--workdir`, `--hostname` |
| `stopSignal`, `stopGracePeriod` | `--stop-signal`, `--stop-grace-period` |
| `readOnly`, `tty`, `init` | `--read-only`, `--tty`, `--init` |
| `hosts`, `groups` | `--host-add`, `--host-rm`, `--group-add`, `--group-rm` |
| `capabilityAdd`, `capabilityDrop` | `--cap-add`, `--cap-drop` |
| `sysctls[NAME]`, `ulimits[NAME]` | `--sysctl-add`, `--sysctl-rm`, `--ulimit-add`, `--ulimit-rm` |
| `dns`, `dns.*` | `--dns-add`, `--dns-search-add`, `--dns-option-add` and their `-rm` pairs |
| `logDriver`, `logDriver.*` | `--log-driver`, `--log-opt` |
| `containerLabels[NAME]` | `--container-label-add`, `--container-label-rm` |
| `isolation`, `oomScoreAdj`, `openStdin` | `--isolation`, `--oom-score-adj` |
| `resources.limits.pids` | `--limit-pids` |
| `resources.reservations.genericResources` | `--generic-resource-add`, `--generic-resource-rm` |
| `privileges.*` | `--credential-spec`, and the API for the rest |
| `maxConcurrent`, `totalCompletions` | `--max-concurrent`, `--replicas` on a job |

A published port is reported as a whole entry being `set` or `absent` rather than
as a value that changed, because a port has no stable key: two publishes can share
a target, a protocol and a mode and differ only in the published port. Moving one
therefore reads as one entry gone and one arrived — which is what `--publish-rm`
plus `--publish-add` did. A port the manifest published without naming one reads
as `dynamic`.

Attached **networks** are the one field that needs a second read: a service's spec
names them by the id the daemon assigned, where the manifest named a network, so
comparing them means naming the ids first. That costs one network listing per
application per interval. If it fails, or the swarm's backend cannot answer it,
attachments are not compared and everything else still is.

A **mount** is compared by what it mounts and where — its type, source, target and
read-only flag — and never by the options inside it. `BindOptions`, `VolumeOptions`
and `TmpfsOptions` are not comparable: the daemon drops a bind's whole options
struct when its propagation is unset, and `consistency` has no field in Swarm at
all, so a comparison would report a difference on a stack nobody has touched. None
of them can be changed without replacing the mount, which *is* reported.

A **secret or config reference** is compared by name and by where it lands. The
ids are not compared even though both sides carry a real one: a config's content
cannot change under the same name — the applier refuses that, so new content
arrives under a new name and is already a manifest-level difference — and
comparing ids would report drift on a resource recreated with identical content. `uid`, `gid` and `mode` are not compared either, because
`docker service update` cannot change one without removing and re-adding the
reference.

At most 20 differences are listed per service; beyond that the report carries a
count of how many more there were. A service whose every environment variable was
replaced would otherwise put an unbounded list into a payload served on every poll.

Plus two findings about the service rather than a field: a service the manifest
declares that is **missing** from the swarm, and one running under the stack's
namespace that the manifest does not declare (**unexpected**). An unexpected
service is never *converged* — a redeploy would leave it exactly where it is,
since applying deletes nothing. Removing it is a different switch:
[`syncPolicy.pruneResources`](#what-a-chart-stops-declaring), which deletes
only what the controller can prove it installed.

Environment **values are never reported** — only whether a variable is `set`,
`absent` or `changed`. What is running is whatever was set out of band, this is
served to anyone with read access, and an environment variable is exactly where
a credential would be.

The **healthcheck**, **update** and **rollback config** and **restart policy** are
each a struct a manifest may declare or leave out entirely. One present on exactly
one side is reported once, as `healthcheck` or `updateConfig` rather than as every
field inside it. Where both sides have one, the fields the manifest left unstated
are compared against the daemon's default for them rather than against nothing —
an update config that names only a parallelism is running with a failure action of
`pause` and an order of `stop-first`, and neither is a change anybody made.

`command` is compose's `entrypoint` and `args` is its `command` — the naming Swarm
uses, which is the opposite of what those field names suggest. `hosts`, `groups`
and the two capability lists are compared as **sets**: their order carries no
meaning, `--host-add` appends wherever it likes, and a chart template that
reorders one has not changed what runs. `init` reports `(unset)` where a manifest
stated nothing, kept apart from `false` because an unstated value means the
daemon's own default, which is configurable.

Two of these can only ever drift in one direction, because the compose v3.9 schema
cannot express them: `groups` has no `group_add`, and `dns.options` is never
filled by the conversion. A `--group-add` or `--dns-option-add` therefore always
shows up against an empty desired side, which is exactly the point.

`containerLabels` are the container's own, which are not the service's: two
different sets, two different flags, and only the container's reach the running
process. A **replicated job** counts with `maxConcurrent` and `totalCompletions`
where a service counts with `replicas`, and the mode branch is exclusive, so a job
is never reported as a replica change. Most of `privileges` has no
`docker service update` flag and can only be set through the API — which is the
reason to report it rather than a reason not to, since a no-new-privileges flag
cleared behind the controller's back is a security change nothing else here shows.

**What is left, and why.** The list above is now the whole of a `ServiceSpec` that
an out-of-band change can reach. What remains uncompared is uncompared for a
reason rather than for want of attention:

| | |
|---|---|
| `ForceUpdate`, `Runtime`, `Placement.Platforms` | the daemon's own bookkeeping, not desired state |
| `PluginSpec`, `NetworkAttachmentSpec` | other task runtimes; a service using one has no container spec at all |
| mount options, network aliases and driver options, a reference's `uid`/`gid`/`mode` | not independently mutable — changing one means replacing the thing that holds it, which *is* reported |
| `Endpoint` (as distinct from `EndpointSpec`) | runtime state: virtual IPs and the ports Swarm actually allocated |
| the service's own name | the key the two sides are matched on |

Networks, configs
and secrets are not compared as *resources* either — Swarm cannot update a
network in place, and configs and secrets are immutable with their content
hashed into the name, so a change to either is already a manifest-level
difference. What *is* reported for those three is the one finding that is not a
comparison at all: one the repository has stopped declaring, which
[`syncPolicy.pruneResources`](#what-a-chart-stops-declaring) will delete.

## Where the app set lives

Three modes. The default is the file mounted at deploy time, so an existing
deployment keeps working untouched; the other two make the set itself
GitOps-managed.

| Mode | Selected by | The set changes when |
|---|---|---|
| **static** | nothing — the default | you create a new Docker config and redeploy |
| **git** | `--appset-repo` | you commit to the tracked branch |
| **path** | `--appset-dir` | something else writes the file on a volume |

Which selector you pass *is* the mode; there is no separate mode flag to keep in
agreement with it. Passing both selectors, or either one alongside an explicit
`--config`, is refused at startup rather than resolved by a precedence rule — a
controller silently reconciling a set nobody pointed it at is worse than one that
will not start.

### static — a file mounted at deploy time

```bash
swarmcli-cd controller --config /etc/swarmcli-cd/applications.yaml
```

Delivered as a **Docker config**, which is immutable: changing it means creating
a new config object and updating the stack, which replaces the container. There
is nothing to hot-reload into and nothing that can change under the process, and
for an air-gapped or tightly-controlled deployment that is the feature. This is
what `stack.yml` does out of the box.

### git — the controller pulls the set itself

```bash
swarmcli-cd controller \
  --appset-repo https://github.com/your-org/apps.git \
  --appset-revision main \
  --appset-path apps/applications.yaml \
  --appset-interval 1m
```

The controller clones the repository — with the same `SWARMCLI_CD_GIT_*`
credential it uses for the applications, into its own directory under `--data` —
and re-reads the file every `--appset-interval`. A commit that adds an
application starts reconciling it; one that removes it stops; one that retunes it
swaps the spec without restarting anything else.

A layout and a copy-pasteable file are in
[`../examples/appset-repo/`](../examples/appset-repo/).

### path — something else keeps the set current

```bash
swarmcli-cd controller --appset-dir /var/lib/swarmcli-cd/appset
```

For a git-sync sidecar, or the Flux source-controller pattern: the controller
reads a directory and something else is responsible for what is in it.
`--appset-path` names the file within that directory and defaults to
`applications.yaml`.

**The writer must publish atomically** — write a temporary file and `rename` it
over the target. Rename is atomic, so a reader sees one whole version or the
other. A writer that rewrites the file in place can be read half-written; that
read fails to parse, which is safe, but a truncation that happens to still be
valid YAML is indistinguishable from a set you meant to shrink.

### A directory of files

```bash
swarmcli-cd controller \
  --appset-repo https://github.com/your-org/apps.git \
  --appset-revision main \
  --appset-files apps \
  --appset-interval 1m
```

`--appset-files` takes the place of `--appset-path`, in git or path mode, and
names a directory rather than a file. Every `.yaml` or `.yml` file directly in it
is a whole applications file — an `applications:` list, and `apiVersion` if you
write one — declaring as many applications as you like, and the set is all of
them in filename order. One file per team or per application is a convention
this makes easy; nothing enforces it.

- **Only the top level is read.** Hidden files (a leading `.`), files with any
  other extension and subdirectories are ignored, so nothing below the directory
  itself is part of the set.
- **The rules that span a set span the files**: a name used twice, two
  applications both `self`, one chart release claimed twice. The error names
  both files:
  ```
  apps@d4e5f6: team-b.yaml: applications[0]: duplicate application name 'edge', also declared in team-a.yaml
  ```
- **One bad file fails the whole load**, and the last set that validated keeps
  running, as it does for one file. The good files are not applied without it:
  the set is never partially applied. So make
  [`validate --dir`](#catching-it-before-the-commit) a required check on the
  repository.
- **A directory with no such file is a failed load**, not an empty set: an
  emptied directory must not stop every application, and with prune delete them.
  To run none, commit a file that says `applications: []`.
- The 4 MiB bound on the set is over all its files together.

It is not offered with `--config`: a mounted set is one Docker config.

In path mode, publishing atomically covers the whole directory: a change to
several files has to land as one, which is what git-sync's symlink swap does.
Renaming each file into place is not enough. An application moving from one file
to another is then, between the two renames, in neither, and a load in that gap
reads it as having left the set — which, with [prune](#prune), deletes it.

A layout is in [`../examples/appset-dir-repo/`](../examples/appset-dir-repo/).

### What a bad commit does — nothing

In every mode the controller parses and **fully validates** before it swaps
anything in: apiVersion, unknown keys, duplicate names, every per-application
rule. On any failure — an unreachable repository, a missing or emptied file,
malformed YAML, a duplicate name — the last set that validated keeps running
and the reason is reported. The set is never partially applied.

`swarmcli-cd status` is where you see it:

```
Mode          git
Source        https://github.com/your-org/apps.git @ main (apps/applications.yaml)
Revision      a1b2c3d
Loaded        2026-07-27T09:12:04Z
Applications  4
Stale         yes — the running set is the last one that validated
Error         apps/applications.yaml@d4e5f6: applications[1]: duplicate application name 'edge'
```

`Stale` means exactly that: what is running is last-good and a newer version is
being refused. Fix the commit and the next poll clears it. An `Error` with no
`Stale` line and `Applications 0` is the louder problem — nothing has ever
loaded, so nothing is running; see [startup, below](#startup-when-the-set-is-not-there-yet).

**An application removed from the set stops being reconciled; its stack stays
deployed.** It is reported as orphaned rather than deleted — pruning a
deployment because somebody edited a file is not something this controller does
by accident. [Prune](#prune) turns that into a deletion, deliberately.

### Catching it before the commit

Refusing a bad set is a safety net, not a workflow. The controller only finds
out once the commit is on the branch, and until somebody fixes it what is
running is a stale set. `swarmcli-cd validate` is the same parse and the same
rules, run against a file on disk:

```bash
swarmcli-cd validate --file applications.yaml
# OK: applications.yaml (4 applications)
```

For a [directory of files](#a-directory-of-files), `--dir` reads it the way
`--appset-files` does — which files count, the rules across them and the size
bound are the controller's own:

```bash
swarmcli-cd validate --dir apps
# OK: apps (4 applications)
```

It exits 0 on a valid file, 1 on an invalid one with the reason on stderr, and
2 on a misuse — so it is a one-line CI job on the app-set repository, run before
the branch the controller tracks ever moves. The image is the same binary, if
you would rather not install one:

```bash
docker run --rm -v "$PWD:/w" eldaratech/swarmcli-cd:latest validate --file /w/applications.yaml
```

It reads the file or the directory and nothing else. A set that validates can
still fail to deploy: whether a `releaseFile`, chart or compose path exists in its
repository, whether a `destination` names a swarm this controller knows, and
whether a `registryAuth` secret is mounted are all answered at reconcile time,
against things this command cannot see.

### Prune

By default an application that leaves the app set leaves its stack behind,
running and unmanaged. Prune deletes it instead. It is off by default and turned
on controller-wide, because a departed application's spec is gone — there is
nothing left to carry a per-application setting:

```yaml
command: ["controller",
          "--appset-repo", "https://github.com/your-org/apps.git",
          "--appset-revision", "main",
          "--appset-path", "apps/applications.yaml",
          "--prune"]
```

| flag | effect |
|---|---|
| `--prune` | delete the services, networks, configs, secrets and release history of an application that has left the set |
| `--prune-volumes` | also delete its named volumes; requires `--prune` |
| `--controller-id` | this controller's identity, stamped on every release it installs (default `default`) |

#### Two controllers on one swarm

**If more than one swarmcli-cd runs against the same swarm, each must be given
its own `--controller-id`.** Every release carries the stamp
`cd/<controller>/<application>`, and the sweep only considers releases stamped
for itself. Two controllers sharing an id — including two both left on the
default — each see the other's applications as departed, and with `--prune` on
they delete each other's deployments. The controller cannot detect this from the
inside: it has no way to tell "my own releases from before a restart" from
"another controller using my id".

Changing the id later is safe but not free: releases stamped with the old one
stop being recognised, so they read as unmanaged and prune ignores them until
they are re-stamped. **Every release is redeployed once to correct its stamp**,
because the owner a release is planned under is part of what decides whether it
needs deploying — an automated application does that on its next pass, a manual
one when it is next asked. The redeploy hands Swarm the manifest it is already
running, so it writes a revision and moves the stamp without restarting tasks.
Until then the old stamps are stale but safe (see
[renaming an application](#renaming-an-application), below). A release belonging
to an application that was removed at the same time is never re-stamped, because
nothing plans it any more; that one has to be cleaned up by hand.

Volumes are a second opt-in because they are the one part nothing can restore.
Everything else prune deletes is recreated from git the moment the application
comes back; the data in a volume is not. `--prune-volumes` without `--prune` is
a startup error rather than a guess in either direction.

**`--prune-volumes` only reaches the node the controller talks to.** Docker's
`GET /volumes` answers from the *node-local* volume store — only CSI cluster
volumes come from swarm, and only on a manager — and an ordinary named volume is
created by whichever engine runs the task that mounts it. So on a swarm of more
than one node, this deletes the departed release's volumes on the controller's
node and cannot see, let alone remove, the ones its tasks left elsewhere. There
is no swarm-wide listing of named volumes to ask for instead.

A purge does not list a CSI cluster volume, labelled or not: a stack deploy
neither creates nor labels one, so it was provisioned outside the release, and
removing it would delete its storage. The daemon adds cluster volumes to a
listing without applying its label filter, so the controller checks every
volume it is handed. Docker removes a volume by name, and when the node-local
volume is gone it resolves that name to a cluster volume instead, so the
controller also leaves out a node-local volume whose name a listed cluster
volume answers to, and inspects each volume just before removing it. That
narrows the case rather than closing it: the inspect and the removal are two
calls, and nothing the daemon offers makes them one.

A purge also leaves out a volume labelled as the release's under a name outside
`<release>_`, and names it in the log. A declaration naming a volume outside the
release was accepted with an `allow.volumes` entry before such declarations were
refused, and the node labelled the volume for whichever stack created it first,
so another stack may be using it. Remove one by hand once nothing does.

The controller does not pretend otherwise. On a multi-node swarm every purge
logs what it actually removed and says the listing was node-local, with the
filter that finds the rest:

```
docker volume ls --filter label=com.docker.stack.namespace=<release> --filter 'name=^<release>_'
```

run on each node. It does **not** stop and it does not hold the release records
back: a later sweep on the same node would read the same node-local listing and
be no better off, so refusing would only leave an application that can never
finish being pruned — for the great majority of releases, which declare no named
volume at all. **On a multi-node swarm, treat `--prune-volumes` as a
best-effort convenience and the log line as the real inventory.**

**With prune on, removing an application from the app set is an outage, not a
pause.** Deleting the entry to "park" something deletes the deployment.

That includes the last one. Delete its entry and leave the list written down as
empty, so the file still says what it means:

```yaml
apiVersion: v1
applications: []
```

The controller loads it, stops reconciling the application, and with prune on
removes its stacks, as for any application that leaves the set — but on the
second pass that loads an empty set, not the first. The first holds the sweep
and names what it will remove:

```
Prune held    confirming removal of edge
```

A set that is empty for one pass only, such as a force-push that briefly showed
`[]`, therefore removes nothing, and an upgrade onto an `[]` committed while
older controllers still refused it removes nothing until the next pass reads it
again. The hold is kept in memory, so a restart holds once more. Emptying the
file instead, or leaving `applications:` with nothing after it, is refused and
the last set keeps running; see [what prune will not do](#what-prune-will-not-do).

#### Renaming an application

Renaming an application — changing its `name`, leaving its source and release
file alone — is a handover. The stack keeps running, keeps its volumes and keeps
its release history; the new name simply takes over reconciling it.

Two things make that work, and both are worth knowing about because they are
visible.

**The rename redeploys each of the application's releases once.** The stamp is
part of what a plan compares, so a release still carrying the old name's stamp
is not "unchanged" — it is deployed again under the new name, which writes one
revision and moves the stamp. Swarm is handed the manifest it is already
running, so no task is restarted. Between the rename and that first reconcile
the stamp is stale, and `swarmcli-cd status` may show a release owned by a name
that is no longer in the app set; a manual-policy application stays that way
until it is asked to sync. It is harmless either way, because prune does not go
by the stamp alone: it never deletes a release that an application still in the
set declares.

And the sweep waits. An application that has just joined the set has not fetched
its repository yet, so it has not yet said which releases it declares — and a
sweep that ran before it did would read the silence as a departure and delete
the stack the rename was handing over. Until every application has reconciled at
least once, nothing is pruned and `status` says what it is waiting for:

```
Prune held    waiting for edge-eu
```

That line is normal for a few seconds after a rename or a restart. If it
persists, an application cannot reconcile at all — a bad repository URL or an
unreadable chart — and prune stays held for the whole controller until it is
fixed or removed from the set. Waiting is deliberate: the alternative is
deleting a running stack on the strength of an application that has not managed
to speak yet.

A release an application stops declaring is a separate case, and is opted into
per application rather than controller-wide, because the spec is still there to
carry it:

```yaml
applications:
  - name: edge
    syncPolicy:
      automated: true
      prune: true           # delete releases this application no longer declares
      pruneVolumes: false   # and their volumes; requires prune
      pruneResources: true  # delete what its charts no longer declare
```

Not to be confused with `historyMax`, which trims a release's revision *history*
and never touches anything deployed.

#### What a chart stops declaring

`prune` above is about a whole release. A service, network, config or secret
**inside** a release that is still declared is a different case and has its own
switch, because applying deletes nothing: edit a chart to drop any of them and
the next sync deploys what is left and never mentions the one that went. It stays
on the swarm, and every later reconcile honestly reports the release unchanged,
because the rendered manifest really does match the last applied one.

`pruneResources` deletes it. It does **not** require `prune`: that decides what
happens to a release this application stopped declaring, this decides what
happens inside one it still declares, and wanting the second without the first
is a reasonable position rather than half a config.

One switch covers all four kinds because it is one statement — *this chart is
authoritative about what exists in its own release*. **Configs and secrets are
the ones that accumulate fastest.** They are immutable, so a content change has
to arrive as a new name; the applier refuses one and tells you to hash the
content into the name. A chart that does as it is told therefore strands its
previous copy on **every value change**, not only when you remove a declaration.

A config or secret that a running service's spec, or its **previous** spec,
still references is not a candidate at all. Swarm refuses to remove one the spec
references, but not one only the previous spec does — and the previous spec is
what a rollback deploys. So after a rotation the copy before last is what goes,
on the pass after the service's next update. A config or secret dropped together
with the service that mounts it goes one sweep after that service, because the
sweep reads the departing service's spec before it removes the service.

A resource is deleted only when the swarm, git and this controller's own records
all agree:

1. it carries the release's `com.docker.stack.namespace` label;
2. the freshly rendered manifest does not declare it;
3. a stored revision **stamped by this controller for this application**
   declared it;
4. for a config or a secret, **this controller created it**, rather than finding
   it already there.

The third clause is what makes the deletion safe, and note what it is not: the
namespace label. A stack is a name prefix plus that label and nothing more — no
`/stacks` endpoint, no owner references — and anything can carry it, so a sidecar
somebody attached by hand reads exactly like a service the controller installed.
A stored revision does not: this controller wrote it, it names the owner, and it
never changes afterwards. The label says where a resource lives; the record says
whose it is.

The fourth exists because a revision proves the repository asked for a *name*,
which is not the same as this controller having made the *object*. Applying a
chart that declares a config or secret which already exists **adopts** it — the
applier relabels it into the stack's namespace, exactly as `docker stack deploy`
does — and that label is what makes it sweepable. So the pre-seed pattern, an
operator running `docker secret create web_db_password` before a chart declares
`db_password`, would end with the controller deleting material it never held a
copy of. Configs and secrets it creates carry a `com.swarmcli.cd.created` label;
adopted ones never gain one, and it is carried across updates rather than
re-derived.

**It applies to those two kinds and not to networks, because only those two
adopt.** The applier leaves an existing network entirely alone rather than
relabelling it, so a network can only be a candidate if it already carried the
release's namespace label — which means either this controller created it or
somebody labelled it as that release's on purpose. There is no adoption to
catch, and requiring a marker there would instead stop the sweep touching every
network created before the label existed.

**For configs and secrets it is retroactive in the safe direction.** One created
before this controller learned to mark them has no marker and cannot gain one —
from here it is indistinguishable from one somebody else made — so it is
reported and never deleted, the same answer clause 3 gives a resource older than
the retained history. A chart owns a config when it ships the content
([#152](https://github.com/Eldara-Tech/swarmcli-cd/issues/152)), so for configs
clause 4 is what keeps an operator's pre-seeded copy off the sweep. A chart
cannot own a secret with content — a secret's `file:` is refused
([#99](https://github.com/Eldara-Tech/swarmcli-cd/issues/99)), and an `external:`
declaration is a reference this controller did not create — so for secrets it is
a guard against the day that changes rather than a narrowing of what is swept
today.

The four kinds are proved separately, so a config never inherits a same-named
service's evidence — Swarm scopes all four into one namespace of names, and
`web_app` can legitimately be both.

A resource failing the third clause is **reported and never deleted**. A service
shows as `unexpected` without the `(orphaned)` marker, which is also how one
older than the release's retained history reads — with the default `historyMax`
of 10 that means a resource declared only by a revision more than ten deploys
ago, and setting `historyMax: 0` removes even that case at the price of an
unbounded revision store.

It works in either drift mode. Removing something from a template is git moving,
not the swarm moving, so coupling it to `driftDetection: live` would make it a
no-op under the default. Enabling it costs four list calls per deployed release
per reconcile, and reads a release's history only when that release actually has
a candidate — one read answering all four kinds.

**A resource still in use is not deleted, and that is not an error.** Swarm
refuses to remove a config, secret or network that anything still references, and
one whose service was removed a moment ago is still referenced while its tasks
shut down. The refusal is logged and the next reconcile tries again; nothing is
lost by waiting, because the evidence is a stored revision that is still there.
A network with tasks still draining routinely takes a second pass.

**Some refusals never clear, and after three attempts an interval apart the
controller stops trying.** Refusals are counted at most once per the
application's reconcile interval, so a webhook refresh, a manual sync or an edit
in between retries the deletion without using up an attempt. A chart that drops
a network another stack is still attached to gets the same refusal on every
reconcile for ever, and it is indistinguishable from a slow drain except by how
long it has been going on. Retrying indefinitely is not free: it costs a history
walk, a deploy of an unchanged plan, an event and an application permanently
reporting out of sync, every interval, over something that will never happen. So
the resource is **left in place, warned about on every pass that still finds it,
and dropped from the sync axis** — the application goes back to `synced`,
because nothing it will do is outstanding. Removing the resource is then yours:

```
WARN resources the release no longer declares could not be removed and will not
     be tried again; remove them by hand once whatever still references them is
     gone  application=edge release=whoami resources="[network whoami_gone]"
```

The count is per resource, is cleared by a removal that works, and is held in
memory — so restarting the controller is also how you ask it to try again after
clearing whatever was holding it.

Volumes are **left in place** and reported, not deleted, even with `pruneVolumes`
on. That flag means "when a whole release goes, its data goes with it"; something
leaving a template is a far more frequent event, and nothing here can prove
another stack does not mount the same volume. The external networks swarmcli
auto-created for a release are treated the same way, and resources a chart
declares as `external:` are never candidates at all — they are not ours to
create, so they are not ours to delete.

`swarmcli-cd app get` marks what a sync will remove, so a manual-policy
application shows it before anything acts on it:

```
KIND     NAME             REASON                  FIELD  DESIRED  LIVE
service  web_sidecar      unexpected (orphaned)
service  web_stranger     unexpected
config   web_conf-a1b2c3  unexpected (orphaned)
network  web_internal     unexpected (orphaned)
```

#### Ordering, and workloads that must never run twice

Releases are applied first and pruned afterwards, so a failed apply leaves the
old release running rather than having already deleted it. The cost is that
**renaming a release makes it briefly coexist with its old name**: the new name
is an install and the old one becomes an orphan, and between the two steps both
are deployed. If they collide on an ingress port or a network name the new
release will not converge until the next reconcile prunes the old one — that
clears itself and is not a failure to investigate.

For most workloads a moment of overlap is harmless and an outage is not, which
is why that is the default. For some it is the other way round: a blockchain
validator that double-signs is slashed, a job runner that starts twice processes
its queue twice. `pruneFirst` inverts the order for those — the departing
release is deleted before its replacement is installed, and a failed apply
leaves a gap instead of an overlap.

```yaml
    syncPolicy:
      automated: true
      prune: true
      pruneFirst: true   # never overlap; prefer a gap
```

**This bounds the overlap the controller creates deliberately. It is not a
distributed lock.** Nothing here can prevent two instances during a network
partition, a node rejoining with stale state, or a manual `docker service`
command. A workload that cannot tolerate two instances *at all* needs a guard
outside the orchestrator — for a validator, a remote signer with an
anti-slashing record, or a hardware signer that refuses a conflicting height and
round. What this controller can promise is "never deliberately runs two", not
"never runs two".

#### What prune will not do

Prune only ever deletes what this controller installed, identified by the owner
stamp on the release rather than by name. A release deployed with
`swarmcli charts apply`, one belonging to another application, or one another
tool created is unmanaged here and is never a candidate — the same distinction
`swarmcli charts` draws between orphaned and unmanaged releases.

Three further guards exist because the alternative is a controller that empties
a swarm over a transient failure:

- a pass whose app set failed to load prunes nothing — the last-good set keeps
  running and no departure is inferred from a file nobody could read;
- a pass whose apply failed prunes nothing, because the running state is not yet
  the declared one;
- an app set that does not say what it declares prunes nothing: an empty file, a
  file without the `applications` key, a null or blank list are refused at load,
  because a truncated file looks exactly like them. To remove every
  application, write `applications: []` as the file's only document — that is
  not ambiguous, so it loads, and is swept once a second pass has loaded it too.

A controller that has never successfully loaded a set therefore prunes nothing,
indefinitely — which is the correct reading of "I have no idea what should be
running".

Networks that swarmcli auto-created for a release are **left in place** and
reported in the log, not deleted: they may be shared with another stack. The
same is true of anything prune could not remove — the failure is logged, the
release keeps its owner stamp, and the next sweep tries again.

One case `pruneResources` cannot defend against: a network a chart declares with
an explicit `name:`, which suppresses the namespace prefix but not the namespace
label. Two stacks can both declare the same name and both label it as theirs, so
dropping it from one chart makes it a candidate. Swarm refuses to remove a
network anything is attached to, which covers the case that would hurt; a shared
network with no live tasks on it is not covered.

### Startup, when the set is not there yet

A **static** set that cannot be read is fatal, as it always has been: the config
was not mounted, nothing will change under the controller's feet, and the restart
is your notification.

A **git** or **path** set that cannot be read at startup is not. Both are
produced by something else that may simply not be ready — a repository briefly
unreachable, a sidecar that has not finished its first sync — and exiting would
restart-loop the controller under Swarm and take down the API that could have
explained it. So the controller starts with **no applications**, logs the reason,
reports it on `swarmcli-cd status`, and retries every interval until the set
arrives.

The cost is worth stating plainly: a permanently wrong `--appset-repo` presents
as a healthy container reconciling nothing. `/healthz` stays a liveness probe —
tying it to the app set would have Swarm kill and restart the task, which is the
restart loop this avoids — so **`swarmcli-cd status` is the thing to alert on**,
not the healthcheck.

### The trust boundary

The app-set repository is **root-equivalent**. Whoever can commit to it defines
every application, destination and sync policy the controller applies with its
docker socket. Treat it exactly as you treat access to the swarm itself.

The bootstrap is the anchor that makes that boundary meaningful: it is the sole
authority on *which* repository, branch, path and credentials are authoritative,
and **nothing in the app set can repoint it**. There is no field in
`applications.yaml` that changes where `applications.yaml` comes from.

In the OSS build, protecting that repository is the deployment's responsibility:

- branch protection on the tracked branch, with review required;
- signed commits, if your forge can enforce them;
- a repository separate from the applications' own, so that being able to change
  an app's chart is not the same permission as being able to add an app.

Per-user identity and RBAC over who may change what are a licensed capability;
see [extensibility.md](extensibility.md).

The [webhook](#webhooks) secret is not on this tier, and is kept off it on
purpose. What it authenticates is a request to *refresh*: re-read the app set
from the repository the bootstrap already names, or reconcile applications the
set already declares. Nothing in a delivery says what is deployed, and a manual
policy is not applied. Somebody holding the secret can make the controller do
sooner what its next tick would have done, at most once every ten seconds for
each application and for the app set. For an application that is the whole
reconcile, its own `syncPolicy.prune` and `pruneResources` included; what keeps
the app-set interval is the app set's prune of departed applications and its
cache reclaim. And any configured secret can refresh any tracked repository: a
delivery is not bound to the hook whose secret signed it.

It is also where an application's permissions live. [`allow`](#allow-optional)
says what each application's charts may reach outside their own releases — host
paths on the nodes, and another stack's secrets, configs, volumes and networks —
and it is deliberately a field of the app set and of nowhere else. A chart author
who could widen their own permissions would collapse the two privileges above
into one, which is the whole of what this boundary is for.

A [directory of files](#a-directory-of-files) invites per-team ownership, with a
`CODEOWNERS` entry per file. Know what that hands a team: its approval alone then
covers everything an application entry can say, which includes `allow` (a host
path can grant the docker socket itself), `self` (which hands a chart the
controller's own secrets, admin token included), `adopt` (which writes over a
stack the controller did not install) and `registryAuth` (any registry
credential the controller mounts). On GitHub the last `CODEOWNERS` pattern that
matches a file is the one that counts, and an approval from any one of its owners
satisfies it, so an entry for a team's file takes the platform team out of that
file's required review rather than adding the team to it. If the platform team
must review every change to the set, keep the files owned by it: teams propose
changes to their own file, and the platform team approves them. Nothing in this
build limits what one team's file may say.

Any file can also hold up the whole set, by declaring a name, or a chart release,
that another file already declares — a refusal rather than a takeover, but every
team's change waits until it is fixed.

One thing a commit **cannot** do: deliver a new secret. An application that names
a `registryAuth:` needs that Docker secret mounted into the controller in
`stack.yml`, so introducing a new private-registry credential is still a
deploy-time act. Adding an application that uses an already-mounted one is just a
commit.

### Moving an existing deployment to git

Nothing forces this move, and the static mode is not deprecated. If you want it:

1. **Commit the file you already have.** Put today's `applications.yaml` into a
   repository — its own, not an application's — say at `apps/applications.yaml`.
   The format is identical; nothing in the file changes.
2. **Point the controller at it.** In `stack.yml`, replace the `--config`
   argument with the git selectors:

   ```yaml
   command: ["controller",
             "--appset-repo", "https://github.com/your-org/apps.git",
             "--appset-revision", "main",
             "--appset-path", "apps/applications.yaml",
             "--appset-interval", "1m"]
   ```
3. **Drop the `configs:` block** from the service and the top-level `configs:`
   entry. Leaving it mounted is harmless but leaves a stale copy on disk that
   nothing reads.
4. **Keep the secrets.** The admin token and every `registryAuth` secret stay
   exactly as they are — see the note above.
5. **Redeploy once**, and check `swarmcli-cd status`: `Mode` should read `git`
   and `Revision` the commit you pushed. That is the last redeploy the app set
   costs you.

To go back, restore the `--config` argument and the `configs:` block. The two
modes read the same file, so there is nothing to convert in either direction.

## The controller

The controller takes flags; credentials come from the environment, because they
arrive as Docker secrets and a flag would put them in `docker service inspect`
output and in `argv`. The app-set selectors are flags rather than environment
variables for the same reason inverted: they are not secrets, and a `command:`
line that shows exactly what the controller is following is worth having in
`docker service inspect`.

### Flags

| Flag | Default | |
|---|---|---|
| `--config` | `/etc/swarmcli-cd/applications.yaml` | the applications file, delivered as a Docker config. Static mode |
| `--listen` | `:8080` | API listen address |
| `--data` | `/var/lib/swarmcli-cd` | repository clones and the chart cache, on a volume so a restart does not re-clone everything. An application that leaves the set has both reclaimed at the second app-set tick that finds it gone, and never while a sync of it is still running |
| `--tls-cert`, `--tls-key` | — | serve the API over TLS. Both or neither; see [TLS](#tls) |
| `--ui` | on | serve the web UI at `/`. It is embedded in the binary, so nothing is fetched and no port is opened beyond `--listen`. `--ui=false` does not remove the routes; it answers them with `404` |
| `--webhook-listen` | off | receive forge push webhooks on this address — a listener of its own, never `--listen`'s. Needs a webhook secret; see [webhooks](#webhooks) |
| `--reconcile-interval` | `3m` | how often an application that sets no [`syncPolicy.interval`](#syncpolicy-optional) is reconciled. Every tick is a git fetch, a full render and a read of the swarm's release records, per application. Unlike the per-application field it has no floor: the app set is the untrusted tier, and this one is set by whoever runs the controller |
| `--appset-repo` | — | pull the app set from this repository. Selects **git** mode |
| `--appset-revision` | — | branch, tag or SHA to track. Required with `--appset-repo`; an unpinned app set would follow whatever the default branch happens to point at |
| `--appset-dir` | — | read the app set from a directory something else keeps current. Selects **path** mode |
| `--appset-path` | `applications.yaml` in path mode | the set's path within the repository or the directory. With `--appset-repo`, this or `--appset-files` is required |
| `--appset-files` | — | instead of `--appset-path`, a directory within the repository or the directory whose `.yaml` and `.yml` files together are the set. See [a directory of files](#a-directory-of-files) |
| `--appset-interval` | `3m` | how often the app set is re-read |
| `--prune` | off | delete the resources of an application that has left the app set instead of leaving its stack running and reporting it as orphaned. See [prune](#prune) |
| `--prune-volumes` | off | extend `--prune` to named volumes, the one part nothing can restore — and only on the controller's own node; see [prune](#prune). Requires `--prune` |
| `--controller-id` | `default` | this controller's identity, stamped on every release it installs. Two controllers on one swarm must be given different ones; see [two controllers on one swarm](#two-controllers-on-one-swarm) |
| `--log-level` | `info` | `debug`, `info`, `warn` or `error` |
| `--log-format` | `text` | `text` or `json` |

### TLS

`--tls-cert` and `--tls-key` serve the API over https. **Both or neither**: one
alone refuses to start, because what it would otherwise produce is a listener
serving plaintext while you believe it is encrypted. The pair is read once, at
startup, so a renewed certificate needs a controller restart.

Turning it on breaks two things that fail as something else entirely, and
`stack.yml`'s commented TLS block sets both remedies together.

**The container healthcheck.** `swarmcli-cd healthcheck` probes
`http://127.0.0.1:8080` unless told otherwise, a TLS listener refuses that, and
Swarm then restarts a task whose controller is working perfectly — with nothing
in the logs saying TLS. Set `SWARMCLI_CD_SERVER=https://127.0.0.1:8080` and it
stays healthy. The probe needs no certificate: given an https URL whose host is
a loopback **address**, it skips verification, because `/healthz` discloses
nothing, the connection never leaves the host, and the probe asserts liveness
rather than identity. A non-loopback `https://` verifies normally, and a
*hostname* that merely resolves to the loopback does not qualify — the rule is
decided from the URL's text and never from a resolver's answer. And because that
decision is taken once, against the URL you named, the probe also refuses to
follow a redirect while it is skipping verification: a client that will not check
a certificate must not be repointed by the thing it is not checking. A reverse
proxy in front that answers `/healthz` with a redirect will fail the probe rather
than be followed.

**Every CLI call inside the container.** `SWARMCLI_CD_SERVER` is read by `app`
and `status` too, and those do verify. A certificate from a real CA just works;
a self-signed one needs `--ca-cert`, or `SWARMCLI_CD_CA_CERT`, naming the
certificate itself — a self-signed leaf is its own authority. There is
deliberately no `--insecure`: a flag disabling verification on the client that
reads diffs and triggers syncs is a worse thing to have than one more argument.

```
swarmcli-cd app list --server https://controller.example.com:8080 \
                     --ca-cert /run/secrets/swarmcli-cd-tls-cert
```

### Webhooks

Without them a commit lands at the next interval: `--appset-interval` for the
app set, `syncPolicy.interval` or `--reconcile-interval` for an application.
`--webhook-listen` takes the forge's push notification instead and refreshes
what the push touched within seconds.

```yaml
command: ["controller", "--appset-repo", "https://github.com/your-org/apps.git",
          "--appset-revision", "main", "--appset-path", "apps/applications.yaml",
          "--webhook-listen", ":8081"]
environment:
  SWARMCLI_CD_WEBHOOK_SECRET_FILE: /run/secrets/swarmcli-cd-webhook-secret
```

It is a **listener of its own**, never the API's. The API stays unpublished, as
`stack.yml` explains, and only this port has to face the forge. It serves two
routes and nothing else:

| Route | Forges | Verified by |
|---|---|---|
| `POST /hooks/github` | GitHub, GitHub Enterprise, Gitea, Forgejo | the HMAC-SHA256 of the body: `X-Hub-Signature-256`, or failing that `X-Gitea-Signature` or `X-Forgejo-Signature` |
| `POST /hooks/gitlab` | GitLab | the signing token's `webhook-signature` (GitLab 19.0 and later), whose timestamp must be within five minutes of the controller's clock; otherwise the secret token in `X-Gitlab-Token` |

Point the hook at `https://<host>:8081/hooks/github` or `…/hooks/gitlab`, for
push events, with the content type set to `application/json`. GitHub defaults a
new hook to a form-encoded body, which is answered `415`.

**What a delivery does.** The signature is checked over the raw body before any
of it is parsed, and then only the pushed ref and the repository's URLs are
read. The **app set** is re-read if the controller is in git mode and the push
is to `--appset-repo` at `--appset-revision`; every **application** whose
`source.repoURL` is the pushed repository and whose `source.revision` is the
pushed branch or tag is reconciled now. Nothing else is touched.

The revision must match exactly: `refs/heads/main` and `refs/tags/main` both
match `revision: main`, and an application pinned to a SHA never matches, since
no push moves it. The repository is matched more forgivingly, because the
payload carries the forge's spelling and the spec carries yours: https only, the
host and the path compared case-insensitively, and `.git`, a trailing `/`,
userinfo and `:443` ignored. An `ssh://` or local-path source never matches.

**A refresh is not a sync.** It is the reconcile the next tick would have done,
early. An application with a manual policy plans and reports the drift and is
not deployed — that still takes `app sync` or the sync button. An application's
own `syncPolicy.prune` and `pruneResources` run on a refresh as at a tick, and a
refused deletion uses up an attempt at most once per interval. A refreshed app
set is loaded and applied, but neither [pruned](#prune) nor swept for caches,
and the next tick stays where it was: both of those count passes, and a burst of
pushes must not stand in for the second pass an empty set needs before `--prune`
deletes anything.

Deliveries arriving more often than every ten seconds for one application, or
for the app set, are folded into one refresh at the ten-second mark rather than
dropped — the floor under [`syncPolicy.interval`](#syncpolicy-optional), for the
same reason.

**What it answers.** `202 {"accepted": true}` for every delivery that
authenticates and parses — a push that woke something, a push nothing tracks, a
ping and any other event alike. Every configured secret is good for every
repository, so an answer that said what a push woke would let whoever holds any
one of them probe what this controller follows; the log says it instead. It is
2xx at all because GitLab disables a hook after four failed deliveries in a row.
`401` for a missing or wrong signature, with no detail; `400` for a signed body
that is not JSON; `413` above 4 MiB, checked before the signature; `415` as
above; `503` with sixteen deliveries already in flight, which is overload rather
than anything wrong with the delivery; `404` and `405` for anything else. Each
body has five seconds to arrive, so a connection that stalls gives its place
back quickly.

**The secret** comes from `SWARMCLI_CD_WEBHOOK_SECRET_FILE`, a Docker secret, or
`SWARMCLI_CD_WEBHOOK_SECRET`. The file may hold several, one per line: GitLab
mints a signing token per hook, and a rotation needs the old one and the new one
accepted together. For GitLab, paste the hook's `whsec_…` signing token as GitLab
shows it; a hook still on a secret token works too. The controller refuses to
start with `--webhook-listen` and no secret, with a secret and no
`--webhook-listen`, and with a secret that is the admin token: the webhook
secret is handled by whoever configures the forge's hooks, and GitLab's plain
secret-token mode sends it with every delivery — which is also why TLS matters
below.

**TLS.** With `--tls-cert` and `--tls-key` the webhook listener serves the same
pair. Without them it is plaintext, and the startup line says so (`tls=false`).
The secret can ask for no more than a refresh, so that is tolerable on a private
network, but a forge across the internet should reach this over TLS — here, or
at a reverse proxy in front. An internet-facing listener belongs behind a proxy
that rate-limits as well: the controller bounds what one delivery can cost, not
how many arrive.

**Logs.** One `INFO` line per accepted delivery, `webhook delivery accepted`,
naming the forge, the delivery id, the repository, the ref, whether the app set
was woken, the applications refreshed and how many of those were deferred by the
floor. A rejected or ignored delivery is `DEBUG`, so that nobody unauthenticated
can fill the log; turn on `--log-level debug` while setting a hook up. No line
carries a secret, a signature or a body.

### Logs

Everything the controller writes goes to **stderr**, through one handler, in one
format — the reconcile events, the applier's per-resource lines and the seam
report at startup alike. `docker service logs swarmcli-cd_controller` is the
whole of it — including what the CE libraries the controller is built on write,
which goes through the same handler rather than a log file of their own.

`text` is [logfmt](https://brandur.org/logfmt), which is what an operator
reading those logs wants. It quotes any value containing a space, and escapes
any quote inside it so that the value stays one field:

```
time=2026-08-02T08:46:57.840Z level=ERROR msg="reconcile failed" application=eldara-zammad failures=1 error="applying: release 'zammad': this stack joins network 'shared-services', which is not this release's own"
```

Messages the controller writes name things in single quotes for that reason —
`"` would arrive as `\"` in the middle of every line, which is the encoding
doing its job on a character we chose to put there.

Backslashes have not gone away entirely, because not every error in a line is
written here. Anything the controller *wraps* keeps whatever quoting its author
chose, and Go's own `net/http` renders a URL that way — so a repository the
controller cannot reach arrives escaped whatever this end does:

```
error="fetching source: cloning https://git.example.com/x.git: Get \"https://git.example.com/x.git/info/refs?service=git-upload-pack\": dial tcp: connect: connection refused"
```

The rule is about which half of the line is ours: `\"` around something the
controller is itself telling you about is a bug worth reporting, `\"` inside a
sentence another package wrote is the encoding working.

`--log-format json` is the option for anything that parses rather than reads — a
log shipper will unescape it back — but note it escapes `"` exactly as logfmt
does, so it does not make either kind of line easier to read.

### Environment

| Variable | |
|---|---|
| `SWARMCLI_CD_ADMIN_TOKEN_FILE` | API admin token, read from a file — the Docker-secret form |
| `SWARMCLI_CD_ADMIN_TOKEN` | API admin token, given directly |
| `SWARMCLI_CD_ADMIN_USERNAME` | the username the login screen asks for beside the token, and the name syncs are attributed to (default `admin`). Not a secret, so it has no file form |
| `SWARMCLI_CD_GIT_USERNAME` | git username; forges often ignore it, GitHub wants it non-empty (`x-access-token`) |
| `SWARMCLI_CD_GIT_TOKEN_FILE` | git password or token, read from a file — the Docker-secret form |
| `SWARMCLI_CD_GIT_TOKEN` | git password or token, given directly |
| `SWARMCLI_CD_WEBHOOK_SECRET_FILE` | webhook secrets, one per line, read from a file — the Docker-secret form. See [webhooks](#webhooks) |
| `SWARMCLI_CD_WEBHOOK_SECRET` | a webhook secret, given directly |
| `SWARMCLI_CD_SERVER` | *client only* — which controller the `app`, `status` and `healthcheck` commands talk to (default `http://127.0.0.1:8080`) |
| `SWARMCLI_CD_CA_CERT` | *client only* — PEM certificate to trust for an `https` server; `--ca-cert` wins over it. See [TLS](#tls) |

The controller **refuses to start** with no admin token configured: an authorizer
that merely rejected every request would be indistinguishable, from the outside,
from a wrong token. The admin token never comes from a flag — a token in `argv`
is a token in `ps` and in the shell history.

For a public repository, the git variables are unnecessary. For a private one,
set `SWARMCLI_CD_GIT_USERNAME` and a token via `SWARMCLI_CD_GIT_TOKEN_FILE`. The
same credential is used for the app-set repository in git mode — one credential
for the controller, not one per repository.

A licensed build reads eight more. Six are `SWARMCLI_CD_OIDC_*`, which
configure the identity provider browsers sign in against and name it on the
login button. All but the name are set together or not at all — a
half-configured provider refuses to start — and they are documented with the
rest of that feature in [single sign-on](sso.md).

The other two carry no `_CD_` in their names, because they are the licensed
module's rather than this controller's, and they are the only controls over the
one request a controller makes on its own initiative: a licensed build renews
its own licence over HTTPS, from the goroutine that re-reads it, carrying the
licence token in an `Authorization` header.

| Variable | |
|---|---|
| `SWARMCLI_LICENSE_API_URL` | *licensed build only* — the licence service to renew against (default `https://swarmcli.io/api/v1`). A staging deployment or a mirror; a value that is not a URL switches renewal off rather than falling back to the default, so a deployment pointed at its own service never silently talks to ours |
| `SWARMCLI_DISABLE_LICENSE_RENEWAL` | *licensed build only* — set truthy and the controller makes no outbound licensing call at all. The air-gapped answer, and the same shape as `SWARMCLI_DISABLE_VERSION_CHECK` |

Switching renewal off does not switch licensing off: the installed licence goes
on granting exactly as it did, and keeping it current becomes a cron job on a
manager. See [editions § a managed licence has to be kept
activated](editions.md#a-managed-licence-has-to-be-kept-activated).

## See also

- [Getting started](getting-started.md) — the end-to-end walkthrough
- [Concepts](concepts.md) — sync vs health, drift, ownership, chart compatibility
- [HTTP API](api.md#status--get-apiv1status) — the status endpoint behind `swarmcli-cd status`
- [Deploying](../README.md#deploying-it) and [`stack.yml`](../stack.yml)
