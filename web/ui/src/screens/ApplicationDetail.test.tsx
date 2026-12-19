// SPDX-License-Identifier: Apache-2.0
// Copyright © 2026 Eldara Tech

// The application detail, rendered against the faked controller.
//
// The fixture's placeholder strings are all the word "name", which would make
// half the assertions below match something they did not mean. Every helper
// therefore renames — and renames only: the shape stays the one
// application/fixtures_test.go marshalled from the Go View, because the shape is
// what drifts.

import { act, cleanup, fireEvent, render, screen, waitFor, within } from '@testing-library/react'
import { afterEach, beforeEach, describe, expect, it, vi } from 'vitest'

import { App, queryClient } from '../App'
import type { ControllerEvent } from '../api/events'
import type { FieldDrift, ReleaseStatus, ResourceDrift, ServiceDrift, View } from '../api/types'
import { setToken } from '../auth/session'
import { clone, controller, json, openStream, pushStream } from '../test/fakeApi'
import viewFull from '../test/fixtures/view-full.json'

function detail(): View {
  const view = clone(viewFull) as unknown as View
  view.spec.name = 'edge'
  // The fixture populates every field, including a reconcile error, which no
  // real document combines with a fresh plan. Cleared here so that a test
  // asserting on one banner is not reading another one's.
  delete view.status.error
  const release = firstRelease(view)
  release.name = 'traefik'
  release.chart = 'charts/traefik'
  release.version = '1.2.3'
  const services = release.services
  if (services !== undefined) services[0].name = 'traefik_web'
  const drift = release.drift
  if (drift?.services !== undefined) drift.services[0].name = 'traefik_web'
  if (drift?.resources !== undefined) drift.resources[0].name = 'traefik_default'
  return view
}

/** Throws rather than defaulting: a fixture with no releases would silently
 *  turn most of this suite into assertions about an empty screen. */
function firstRelease(view: View): ReleaseStatus {
  const releases = view.status.releases
  if (releases === undefined || releases.length === 0) throw new Error('the fixture declares no releases')
  return releases[0]
}

function serviceDrift(view: View): ServiceDrift[] {
  const services = firstRelease(view).drift?.services
  if (services === undefined) throw new Error('the fixture declares no service drift')
  return services
}

function fieldDrift(view: View): FieldDrift[] {
  const fields = serviceDrift(view)[0].fields
  if (fields === undefined) throw new Error('the fixture declares no field drift')
  return fields
}

function resourceDrift(view: View): ResourceDrift[] {
  const resources = firstRelease(view).drift?.resources
  if (resources === undefined) throw new Error('the fixture declares no resource drift')
  return resources
}

function ancestor(node: HTMLElement, selector: string): HTMLElement {
  const found = node.closest(selector)
  if (found === null) throw new Error(`no ${selector} above ${node.tagName}`)
  return found as HTMLElement
}

/** Queries scoped to the drift panel. Unscoped, "live" also matches the shell's
 *  own live indicator, and a release name matches both its tree node and its
 *  drift section. */
async function driftPanel() {
  return within(ancestor(await screen.findByRole('heading', { name: 'Drift' }), 'section'))
}

/** What the detail endpoint serves for view: the view, and whether the caller
 *  may sync it. */
function served(view: View, sync = true) {
  return { ...view, permissions: { sync } }
}

function serve(view: View): void {
  controller({
    '/api/v1/applications/edge': () => json(200, served(view)),
    '/api/v1/events': openStream,
  })
}

/**
 * deliver runs work and lets React settle, inside one act.
 *
 * The *async* form of act is what flushes the microtasks a pushed frame, the
 * invalidation it triggers and the refetch that follows all settle in. The
 * synchronous form returns before any of them have run, which is a test that
 * asserts against the screen as it was.
 */
async function deliver(work: () => void): Promise<void> {
  await act(async () => {
    work()
    await Promise.resolve()
  })
}

beforeEach(() => {
  sessionStorage.clear()
  queryClient.clear()
  window.history.pushState({}, '', '/applications/edge')
  setToken('good')
})

afterEach(() => {
  cleanup()
  vi.unstubAllGlobals()
})

describe('the header', () => {
  it('carries sync, health, services and the last sync', async () => {
    serve(detail())
    render(<App />)

    const title = await screen.findByRole('heading', { name: 'edge', level: 1 })
    expect(document.title).toBe('edge · SwarmCLI CD')
    const header = within(ancestor(title, 'header'))
    expect(header.getByText('out-of-sync')).toBeDefined()
    expect(header.getByText('degraded')).toBeDefined()
    expect(screen.getAllByText('1/1').length).toBeGreaterThan(0)
    expect(screen.getByText(/succeeded at/)).toBeDefined()
  })

  // #329: what a short SHA cannot say. The deployed commit is named only when it
  // is another commit than the assessed one, which the Revision row has named.
  it.each([
    ['behind', '0f26181bbbbb', 1],
    ['up to date', '0435e70aaaaa', 0],
  ])('names each commit by its subject when %s', async (_, deployed, shown) => {
    const view = detail()
    view.status.sync.revision = '0435e70aaaaa'
    view.status.sync.subject = 'Bump academy to 2.1'
    view.status.sync.lastSync = { ...view.status.sync.lastSync!, revision: deployed, subject: 'Fix the scheduler' }
    serve(view)
    render(<App />)

    await screen.findByRole('heading', { name: 'edge', level: 1 })
    expect(screen.getAllByText('Bump academy to 2.1')).toHaveLength(1)
    expect(screen.queryAllByText('Fix the scheduler')).toHaveLength(shown)
  })

  // #357: a failed result from days ago, shown while the next sync was rolling
  // out, read as the current state.
  it('says a sync is running, above the result it will replace', async () => {
    const view = detail()
    view.status.sync.inProgress = { revision: '2c620cf4aaaa', startedAt: '2026-11-16T15:24:52Z' }
    serve(view)
    render(<App />)

    const title = await screen.findByRole('heading', { name: 'edge', level: 1 })
    expect(within(ancestor(title, 'header')).getByTestId('syncing-chip').textContent).toBe('syncing')
    const running = screen.getByTestId('sync-in-progress')
    expect(running.textContent).toMatch(/in progress since .* 2c620cf/)
    // The row's own text, since the result is bare text in the same <dd>.
    const row = ancestor(running, 'dd').textContent ?? ''
    expect(row.indexOf('in progress since')).toBeLessThan(row.indexOf('succeeded at'))
  })

  it('says nothing is running when no sync is', async () => {
    const view = detail()
    delete view.status.sync.inProgress
    serve(view)
    render(<App />)

    await screen.findByRole('heading', { name: 'edge', level: 1 })
    expect(screen.queryByTestId('syncing-chip')).toBeNull()
    expect(screen.queryByTestId('sync-in-progress')).toBeNull()
  })

  it.each([
    ['for an earlier commit', 'e2bafe8aaaaa', true],
    ['for the assessed commit', '2c620cf4aaaa', false],
  ])('gives the last result its age, and marks it %s', async (_, deployed, earlier) => {
    const view = detail()
    view.status.sync.revision = '2c620cf4aaaa'
    view.status.sync.lastSync = {
      ...view.status.sync.lastSync!,
      revision: deployed,
      finishedAt: new Date(Date.now() - (5 * 24 + 3) * 3_600_000).toISOString(),
    }
    serve(view)
    render(<App />)

    expect((await screen.findByTestId('last-sync-age')).textContent).toBe('(5 days ago)')
    expect(screen.queryByTestId('last-sync-earlier') !== null).toBe(earlier)
  })

  // driftDetection: manifest never compares the running services, so claiming
  // they match was a verdict on a question nobody asked.
  it('says live drift was not checked rather than that it was maintained', async () => {
    const view = detail()
    delete view.status.drift
    serve(view)
    render(<App />)

    expect((await screen.findByTestId('drift-not-checked')).textContent).toMatch(/Not checked/)
    expect(screen.queryByText('Invariance Maintained')).toBeNull()
  })

  it('says invariance is maintained when live drift was checked and found none', async () => {
    const view = detail()
    view.status.drift = { ...view.status.drift!, state: 'none' }
    serve(view)
    render(<App />)

    expect(await screen.findByText('Invariance Maintained')).toBeDefined()
    expect(screen.queryByTestId('drift-not-checked')).toBeNull()
  })

  it('says the whole document is stale when the last reconcile failed', async () => {
    const view = detail()
    view.status.error = 'clone https://git.example/apps: connection refused'
    serve(view)
    render(<App />)

    expect(await screen.findByText('The last reconcile failed')).toBeDefined()
    expect(screen.getByText(/last successful observation/)).toBeDefined()
    expect(screen.getByText(/connection refused/)).toBeDefined()
  })
})

describe('the release tree', () => {
  // Absent is "not requested", never "none": the engine rejects a release file
  // declaring no releases, so on this endpoint the only thing absence can mean
  // is that the controller has not got there yet.
  it('reads absent releases as not reconciled, not as no releases', async () => {
    const view = detail()
    delete view.status.releases
    serve(view)
    render(<App />)

    expect(await screen.findByText(/Not reconciled yet/)).toBeDefined()
    expect(screen.queryByText(/no releases/i)).toBeNull()
  })

  it('renders a release with no services as a release with no services', async () => {
    const view = detail()
    delete firstRelease(view).services
    serve(view)
    render(<App />)

    const node = within(ancestor(await screen.findByText('No services.'), 'li'))
    expect(node.getByRole('heading', { name: 'traefik', level: 3 })).toBeDefined()
  })

  it('stops at services, which is where the API stops', async () => {
    serve(detail())
    render(<App />)

    expect(await screen.findByRole('rowheader', { name: 'traefik_web' })).toBeDefined()
    expect(screen.getByRole('columnheader', { name: 'Replicas' })).toBeDefined()
  })

  // A migration that exited 0 leaves nothing running, so a ratio built from
  // `running` alone read 0/1 on a release that had finished — which beside a
  // health chip saying healthy is the pair an operator reads as a failure
  // (#290). The count the controller already sends is what says otherwise.
  it('counts a finished one-shot toward its target rather than showing 0/1', async () => {
    const view = detail()
    const services = firstRelease(view).services
    if (services === undefined || services === null) throw new Error('the fixture declares no services')
    services[0] = { ...services[0], name: 'traefik_migrate', running: 0, completed: 1, desired: 1, health: 'healthy' }
    serve(view)
    render(<App />)

    const row = within(ancestor(await screen.findByRole('rowheader', { name: 'traefik_migrate' }), 'tr'))
    expect(row.getByText('1/1')).toBeDefined()
    expect(row.queryByText('0/1')).toBeNull()
  })
})

describe('an interrupted rollout', () => {
  // #357: the chips say out of sync and unchanged at once, so the release has to
  // say why — and that a sync finishes it.
  it('says the last sync stopped part-way through the release', async () => {
    const view = detail()
    const release = firstRelease(view)
    release.action = 'unchanged'
    release.sync = 'out-of-sync'
    release.interrupted = {
      revision: 'e2bafe8aaaaa',
      error: "timed out waiting for service 'db_db-2' to roll out",
      pending: ['db_db-3', 'db_etcd-1'],
    }
    serve(view)
    render(<App />)

    const note = await screen.findByTestId('release-interrupted')
    expect(note.textContent).toMatch(/The sync of e2bafe8 stopped before it finished/)
    expect(note.textContent).toMatch(/The next sync redeploys it/)
    expect(note.textContent).toMatch(/timed out waiting/)
    expect(note.textContent).toMatch(/Not updated: db_db-3, db_etcd-1\./)
  })

  // #361: the automated resume waits while a service is down, and says so.
  it('says an automated resume is waiting for every service to run', async () => {
    const view = detail()
    firstRelease(view).resumeWaiting = true
    serve(view)
    render(<App />)

    expect((await screen.findByTestId('release-waiting')).textContent).toMatch(
      /resumes automatically once every service in it is running/,
    )
  })

  it('says nothing for a release no sync stopped in', async () => {
    const view = detail()
    delete firstRelease(view).interrupted
    delete firstRelease(view).resumeWaiting
    serve(view)
    render(<App />)

    await screen.findByRole('heading', { name: 'edge', level: 1 })
    expect(screen.queryByTestId('release-interrupted')).toBeNull()
  })
})

describe('the source', () => {
  it('names a compose file and the release it installs', async () => {
    const view = detail()
    delete view.spec.source.chart
    delete view.spec.source.releaseFile
    view.spec.source.compose = { release: 'keycloak', path: 'devops/keycloak.yaml' }
    serve(view)
    render(<App />)

    const value = (await screen.findByText('devops/keycloak.yaml')).closest('dd')
    expect(value?.textContent).toBe('devops/keycloak.yaml as keycloak')
    expect(value?.previousElementSibling?.textContent).toBe('Compose')
    expect(screen.queryByText('Release file')).toBeNull()
  })
})

// #367: every commit the overview names opens on the forge that holds it.
describe('a commit', () => {
  const commits = ['0435e70aaaaa', '2c620cf4aaaa', 'e2bafe8aaaaa', '9f3c1abaaaaa']

  /** Assessed, in progress, last synced and interrupted: one commit each. */
  function naming(repoURL: string): View {
    const view = detail()
    view.spec.source.repoURL = repoURL
    view.status.sync.revision = commits[0]
    view.status.sync.inProgress = { revision: commits[1], startedAt: '2026-11-16T15:24:52Z' }
    view.status.sync.lastSync = { ...view.status.sync.lastSync!, revision: commits[2] }
    firstRelease(view).interrupted = { revision: commits[3], error: 'timed out' }
    return view
  }

  it('links each one to its page in the repository, in a new tab', async () => {
    serve(naming('https://gitlab.esix.hu/best-validator/polkadot.git'))
    render(<App />)

    await screen.findByRole('heading', { name: 'edge', level: 1 })
    for (const commit of commits) {
      const link = screen.getByRole('link', { name: commit.slice(0, 7) })
      expect(link.getAttribute('href')).toBe(`https://gitlab.esix.hu/best-validator/polkadot/commit/${commit}`)
      expect(link.getAttribute('target')).toBe('_blank')
      expect(link.getAttribute('rel')).toBe('noreferrer')
    }
  })

  it('names each one without a link when the repository is a local path', async () => {
    serve(naming('/srv/git/edge'))
    render(<App />)

    await screen.findByRole('heading', { name: 'edge', level: 1 })
    for (const commit of commits) {
      expect(screen.getByTitle(commit).textContent).toBe(commit.slice(0, 7))
      expect(screen.queryByRole('link', { name: commit.slice(0, 7) })).toBeNull()
    }
  })
})

describe('the compatibility gate', () => {
  // Blocking, and above everything: reconcile.checkCompat refuses the whole
  // plan rather than the incompatible part of it, so nothing below is going to
  // be deployed until the engine moves.
  it('puts an incompatible release at the top of the screen with the two versions', async () => {
    serve(detail())
    render(<App />)

    expect(await screen.findByText('This plan will not be applied')).toBeDefined()
    const notice = within(screen.getByRole('alert'))
    expect(notice.getByText('required')).toBeDefined()
    expect(notice.getByText('engine')).toBeDefined()
  })

  // checkCompat exempts a release the plan would leave alone: it is already
  // deployed and applying will not touch it. Claiming the plan is refused would
  // be a wrong answer to the only question the banner exists to answer.
  it('does not claim the plan is refused when the incompatible release is unchanged', async () => {
    const view = detail()
    firstRelease(view).action = 'unchanged'
    serve(view)
    render(<App />)

    // Still reported, because it is still a finding — just not a blocking one.
    expect(await screen.findByText('incompatible')).toBeDefined()
    expect(screen.queryByText('This plan will not be applied')).toBeNull()
    expect(screen.queryByRole('alert')).toBeNull()
  })
})

describe('the drift panel', () => {
  it('goes down to field, desired and live, and counts what it could not list', async () => {
    serve(detail())
    render(<App />)

    const panel = await driftPanel()
    expect(panel.getByText('field')).toBeDefined()
    expect(panel.getByText('desired')).toBeDefined()
    expect(panel.getByText('live')).toBeDefined()
    expect(panel.getByText('(and 1 more)')).toBeDefined()
  })

  it('marks an orphaned service apart from a bare unexpected one', async () => {
    serve(detail())
    render(<App />)

    await screen.findByRole('heading', { name: 'Drift' })
    expect(screen.getAllByText('modified (orphaned)').length).toBeGreaterThan(0)
    expect(screen.getByText(/go on the next sync/)).toBeDefined()
  })

  // No fields is not "nothing differs": the service itself is the finding.
  it('renders a service with no fields as the finding', async () => {
    const view = detail()
    const services = serviceDrift(view)
    delete services[0].fields
    delete services[0].truncated
    services[0].reason = 'missing'
    services[0].orphaned = false
    serve(view)
    render(<App />)

    await screen.findByRole('heading', { name: 'Drift' })
    const finding = within(ancestor(screen.getByRole('cell', { name: 'traefik_web' }), 'tr'))
    expect(finding.getByText('missing')).toBeDefined()
    expect(screen.queryByText('(and 1 more)')).toBeNull()
  })

  // The one reason a sync will not put it right: Swarm reverted the spec the
  // repository asks for, so the remedy is a commit and not a button.
  it('says a rolled-back service will not be re-applied by a sync', async () => {
    const view = detail()
    const services = serviceDrift(view)
    services[0].reason = 'rolled-back'
    services[0].message = 'update paused due to failure or early termination of task abc123'
    serve(view)
    render(<App />)

    await screen.findByRole('heading', { name: 'Drift' })
    expect(screen.getByText(/a sync will not re-apply it/)).toBeDefined()
    expect(screen.getByText(/the remedy is a commit/)).toBeDefined()
    expect(screen.getByText(/early termination of task abc123/)).toBeDefined()
  })

  // The API reduces an environment difference to set/absent/changed before it
  // is served, because this view is readable by anyone holding read scope. The
  // screen's job is to render what arrived and add nothing back.
  it('shows an environment difference without its value, and says why', async () => {
    const view = detail()
    fieldDrift(view)[0] = { field: 'env[DATABASE_URL]', desired: 'set', live: 'changed' }
    serve(view)
    render(<App />)

    await screen.findByRole('heading', { name: 'Drift' })
    expect(screen.getByText('env[DATABASE_URL]')).toBeDefined()
    expect(screen.getByText('changed')).toBeDefined()
    expect(screen.getByText(/value is never sent/)).toBeDefined()
  })

  it('renders a resource kind verbatim, because ResourceKind has no unknown fallback', async () => {
    const view = detail()
    resourceDrift(view)[0].kind = 'volume-claim'
    serve(view)
    render(<App />)

    await screen.findByRole('heading', { name: 'Drift' })
    expect(screen.getByText('volume-claim')).toBeDefined()
  })

  it('renders nothing at all for a release with nothing to report', async () => {
    const view = detail()
    delete firstRelease(view).drift
    serve(view)
    render(<App />)

    expect(await screen.findByRole('heading', { name: 'traefik', level: 3 })).toBeDefined()
    expect(screen.queryByRole('heading', { name: 'Drift' })).toBeNull()
  })
})

/**
 * The one control in this UI that writes.
 *
 * Every case here is about the gap between the request and the work: the handler
 * answers 202 as soon as the sync is accepted and the sync itself runs detached
 * for as long as the rollout takes, so nothing the button can say is ever about
 * the outcome.
 */
describe('the sync button', () => {
  /** The detail document, plus whatever the sync endpoint should answer. */
  function servingSync(sync: () => Response | Promise<Response>): void {
    controller({
      '/api/v1/applications/edge': () => json(200, served(detail())),
      '/api/v1/applications/edge/sync': sync,
      '/api/v1/events': openStream,
    })
  }

  function press(): Promise<HTMLElement> {
    return screen.findByRole('button', { name: 'Sync' })
  }

  it('says the sync was accepted, not that it succeeded', async () => {
    servingSync(() => json(202, { application: 'edge', accepted: true }))
    render(<App />)

    fireEvent.click(await press())

    const outcome = await screen.findByTestId('sync-outcome')
    expect(outcome.textContent).toMatch(/accepted/)
    // The half that matters: a message claiming an outcome here would be
    // claiming to know one that is still minutes away.
    expect(outcome.textContent).toMatch(/not its outcome/)
  })

  // api.go answers this when a sync is already running and another is queued
  // behind it. The queued one has not read the repository yet, so it will
  // reconcile what this operator asked for — which is why it is neither an
  // error nor a press that did nothing.
  it('reads a coalesced sync as covered rather than as a failure', async () => {
    servingSync(() => json(202, { application: 'edge', accepted: true, coalesced: true }))
    render(<App />)

    fireEvent.click(await press())

    const outcome = await screen.findByTestId('sync-outcome')
    expect(outcome.textContent).toMatch(/already queued/)
    expect(outcome.textContent).toMatch(/will reconcile what you asked for/)
    // Announced as a status and not as an alert — the same distinction the
    // sentence makes, for a reader who is hearing it rather than seeing it.
    expect(outcome.getAttribute('role')).toBe('status')
  })

  // The case no OSS deployment can produce — the admin token holds every action
  // — and the first thing a licensed authorizer will. A red error here would
  // send an operator to the controller's logs looking for a reconcile that was
  // never started.
  it('reads a 403 as not permitted rather than as a failed sync', async () => {
    servingSync(() => json(403, { error: 'the token may not sync applications' }))
    render(<App />)

    fireEvent.click(await press())

    const forbidden = await screen.findByTestId('forbidden')
    expect(forbidden.textContent).toMatch(/do not have permission/)
    expect(forbidden.textContent).toMatch(/granted separately/)
    expect(screen.queryByTestId('sync-outcome')).toBeNull()
  })

  it('is disabled for a caller the controller says may not sync', async () => {
    let syncs = 0
    controller({
      '/api/v1/applications/edge': () => json(200, served(detail(), false)),
      '/api/v1/applications/edge/sync': () => {
        syncs++
        return json(202, { application: 'edge', accepted: true })
      },
      '/api/v1/events': openStream,
    })
    render(<App />)

    const button = (await press()) as HTMLButtonElement
    expect(button.disabled).toBe(true)
    expect(button.title).toMatch(/do not have permission/)
    fireEvent.click(button)
    await deliver(() => {})
    expect(syncs).toBe(0)
  })

  it('cannot be pressed twice into two syncs', async () => {
    let accept: (response: Response) => void = () => {}
    const held = new Promise<Response>((resolve) => {
      accept = resolve
    })
    let syncs = 0
    servingSync(() => {
      syncs++
      return held
    })
    render(<App />)

    const button = (await press()) as HTMLButtonElement
    fireEvent.click(button)
    await waitFor(() => {
      expect(button.disabled).toBe(true)
    })

    // React delivers no click to a disabled button, and that is the whole
    // mechanism: the second press of a double-click lands on nothing.
    fireEvent.click(button)
    await deliver(() => {
      accept(json(202, { application: 'edge', accepted: true }))
    })

    expect(await screen.findByTestId('sync-outcome')).toBeDefined()
    expect(syncs).toBe(1)
    // Enabled again once the request is over: a press after the 202 is coalesced
    // by the controller onto the sync already queued, so there is nothing left
    // for this button to defend against.
    expect(button.disabled).toBe(false)
  })
})

/**
 * The invalidation map, wired.
 *
 * queries.test.ts proves the table; these two prove that a frame off a real
 * parse reaches it and that the keys it names are the keys the screens
 * registered — the half that cannot be checked by reading either file alone.
 */
describe('live updates', () => {
  function event(overrides: Partial<ControllerEvent>): ControllerEvent {
    return {
      application: 'edge',
      swarm: '',
      type: 'sync-succeeded',
      at: '2026-07-22T09:41:10Z',
      ...overrides,
    }
  }

  it('re-reads the document when an event names this application', async () => {
    const stream = pushStream()
    const failed = detail()
    failed.status.error = 'clone https://git.example/apps: connection refused'
    let reads = 0
    controller({
      '/api/v1/applications/edge': () => json(200, served(reads++ === 0 ? detail() : failed)),
      '/api/v1/events': stream.open,
    })
    render(<App />)

    await screen.findByRole('heading', { name: 'edge', level: 1 })
    expect(screen.queryByText('The last reconcile failed')).toBeNull()

    await deliver(() => {
      stream.push(event({}))
    })

    // The banner came from the second read of the endpoint, not from anything
    // carried on the frame: the event says a document moved and never what it
    // moved to.
    expect(await screen.findByText('The last reconcile failed')).toBeDefined()
  })

  it('leaves this application alone when the event names another', async () => {
    const stream = pushStream()
    let reads = 0
    controller({
      '/api/v1/applications/edge': () => {
        reads++
        return json(200, served(detail()))
      },
      '/api/v1/events': stream.open,
    })
    render(<App />)

    await screen.findByRole('heading', { name: 'edge', level: 1 })
    expect(reads).toBe(1)

    await deliver(() => {
      stream.push(event({ application: 'ingress' }))
    })

    // Waited for through the indicator, so the count below is read after the
    // frame was handled rather than before it arrived.
    await waitFor(() => {
      expect(screen.getByTestId('live-last').textContent).toMatch(/ingress/)
    })
    // ['applications'] is a prefix of ['applications', 'edge'], so a list
    // invalidation that was not exact would have refetched the document on
    // screen over an event that said nothing about it.
    expect(reads).toBe(1)
  })
})
