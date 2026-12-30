import { dismissFlash, getFlashes } from '@kenn-io/kit-ui';
import { directoryPerson, mergeResult, person as profile } from '../../directory/entity-fixtures.test-support';
import { DirectoryReviewController } from '../../directory/review-controller.svelte';
import { emptyProfile } from '../../directory/profile-fixtures.test-support';
import { openTypeahead } from '../../../test/kit-ui';
import { act, fireEvent, render, screen, waitFor, within } from '@testing-library/svelte';
import { expect, it, vi, onTestFinished } from 'vitest';
import { createAPIClient } from '../../api/client';
import { RelationshipsController } from '../../relationships/controller.svelte';
import { DirectoryController } from '../../directory/controller.svelte';
import { ExploreState } from '../../explore/state.svelte';
import { meetingAction, meetingActions, meetingFixtureResponse } from '../../meetings/fixtures.test-support';
import PeopleWorkspace from './PeopleWorkspace.svelte';
import { employment, organizationProfile } from '../../directory/entity-fixtures.test-support';
import { emptyCalendar } from './fixtures.test-support';

const personPageCallbacks = vi.hoisted(() => ({
  split: undefined as ((context: { sourcePersonID: number; newPersonID: number }) => void | Promise<void>) | undefined,
  open: undefined as ((id: number) => void) | undefined,
}));
vi.mock('./PersonPage.svelte', async importOriginal => {
  const actual = await importOriginal<typeof import('./PersonPage.svelte')>();
  return { default: (anchor: Parameters<typeof actual.default>[0], props: Parameters<typeof actual.default>[1]) => {
    personPageCallbacks.split = props.onSplitCommitted;
    personPageCallbacks.open = props.onOpenDirectoryPerson;
    return actual.default(anchor, props);
  } };
});

const when = '2026-07-19T10:00:00Z';
function clientFor(routes: Record<string, (request: Request) => Promise<Response> | Response>) {
  return createAPIClient(async input => {
    const request = input instanceof Request ? input : new Request(input);
    const path = new URL(request.url).pathname;
    const personID = Number(path.match(/\/people\/(\d+)\//)?.[1]);
    return routes[path]?.(request) ?? (path.endsWith('/profile') ? Response.json(emptyProfile(profile(personID, 1, []))) : undefined) ?? (path.endsWith('/attributes') ? Response.json({ person_id: personID, attributes: [] }) : undefined) ?? (path.endsWith('/attribute-definitions') ? Response.json({ definitions: [] }) : undefined) ?? (path.endsWith('/contact-state') ? Response.json({ person_id: personID, cadence_status: 'unknown', interaction_count: 0, computed_at: when, stale: false }) : undefined) ?? (path.endsWith('/network') ? Response.json({ root_person_id: personID, depth: 1, nodes: [], edges: [], truncated: false }) : undefined) ?? meetingFixtureResponse(path) ?? Response.json({ rows: [] });
  });
}

it('shows Saved badges only when the Saved filter is off', async () => {
  const client = clientFor({
    '/api/v1/people/directory': () => Response.json({ people: [{ ...profile(7, 1, []), organizations: [], categories: [], contact_state: 'active' }] }),
  });
  const controller = new RelationshipsController(client, () => 'UTC'); const directory = new DirectoryController(client); const state = new ExploreState(null);
  const urlState = { ...state.current, directoryContactState: 'active' };
  const view = render(PeopleWorkspace, { props: { client, controller, directory, reviews: new DirectoryReviewController(client), onDuplicatesChanged: vi.fn(), urlState, target: null, filesOpen: false, predicate: {}, onNavigate: vi.fn(), onReplaceNavigation: vi.fn(), onDraftNavigation: vi.fn(), onShowAllChange: vi.fn(), onFilesToggle: vi.fn(), onFiltersChange: vi.fn() } });
  try {
    const list = within(screen.getByRole('complementary', { name: 'People' }));
    await list.findByText('Synthetic One');
    expect(list.getByRole('img', { name: 'Saved' })).toBeDefined();
    expect(list.getByText('1 person')).toBeDefined();
    await view.rerender({ urlState: { ...urlState, relationshipSaved: true } });
    await list.findByText('Synthetic One');
    expect(list.getByRole('button', { name: 'Remove Saved' })).toBeDefined();
    expect(list.queryByRole('img', { name: 'Saved' })).toBeNull();
    await view.rerender({ urlState });
    expect(await list.findByRole('img', { name: 'Saved' })).toBeDefined();
  } finally { view.unmount(); controller.destroy(); directory.destroy(); state.destroy(); }
});

it('marks each row whose saved profile covers another row', async () => {
  const row = (id: number, shared: boolean) => ({ canonical_id: id, display_label: `Alex ${id}`, member_ids: [id], score: 1, signals: { sent_count: 3, last_interaction_at: when }, last_at: when, person_id: 7, shared_profile: shared });
  const client = clientFor({ '/api/v1/relationships': () => Response.json({ rows: [row(1, true), row(2, true), row(3, false)], total_count: 3, cache_revision: 'cache-1', identity_revision: 1 }) });
  const controller = new RelationshipsController(client, () => 'UTC'); const directory = new DirectoryController(client); const state = new ExploreState(null);
  const view = render(PeopleWorkspace, { props: { client, controller, directory, reviews: new DirectoryReviewController(client), onDuplicatesChanged: vi.fn(), urlState: state.current, target: null, filesOpen: false, predicate: {}, onNavigate: vi.fn(), onReplaceNavigation: vi.fn(), onDraftNavigation: vi.fn(), onShowAllChange: vi.fn(), onFilesToggle: vi.fn(), onFiltersChange: vi.fn() } });
  try {
    const list = within(screen.getByRole('complementary', { name: 'People' }));
    await list.findByText('Alex 1');
    expect(list.getAllByText('3 from you · Shared profile')).toHaveLength(2);
    expect(list.getByText('3 from you')).toBeDefined();
  } finally { view.unmount(); controller.destroy(); directory.destroy(); state.destroy(); }
});

it.each([
  { relationshipFacet: 'people', identityQuery: '', relationshipCadence: '', empty: 'No people yet', count: '0 people' },
  { relationshipFacet: 'people', identityQuery: 'missing', relationshipCadence: '', empty: 'No matches', count: '0 people' },
  { relationshipFacet: 'domains', identityQuery: '', relationshipCadence: '', empty: 'No domains yet', count: '0 domains' },
  { relationshipFacet: 'people', identityQuery: '', relationshipCadence: 'no_list', empty: 'No matches', count: '0 people' },
] as const)('hides the count alongside $empty', async ({ relationshipFacet, identityQuery, relationshipCadence, empty, count }) => {
  const client = clientFor({});
  const controller = new RelationshipsController(client, () => 'UTC'); const directory = new DirectoryController(client); const state = new ExploreState(null);
  const view = render(PeopleWorkspace, { props: { client, controller, directory, reviews: new DirectoryReviewController(client), onDuplicatesChanged: vi.fn(), urlState: { ...state.current, relationshipFacet, identityQuery, relationshipCadence }, target: null, filesOpen: false, predicate: {}, onNavigate: vi.fn(), onReplaceNavigation: vi.fn(), onDraftNavigation: vi.fn(), onShowAllChange: vi.fn(), onFilesToggle: vi.fn(), onFiltersChange: vi.fn() } });
  try {
    const list = within(screen.getByRole('complementary', { name: 'People' }));
    await list.findByText(empty);
    expect(list.queryByText(count)).toBeNull();
  } finally { view.unmount(); controller.destroy(); directory.destroy(); state.destroy(); }
});

it('keeps the day across Details and the file filter across Files', async () => {
  const observers = new Map<Element, ResizeObserverCallback>();
  vi.stubGlobal('ResizeObserver', class {
    constructor(private callback: ResizeObserverCallback) {}
    observe(target: Element) { observers.set(target, this.callback); }
    unobserve(target: Element) { observers.delete(target); }
    disconnect() {}
  });
  onTestFinished(() => { vi.unstubAllGlobals(); });
  const client = clientFor({
    '/api/v1/participants/1': () => Response.json({ id: 1, display_label: 'Alice Example', identifiers: [], first_at: when, last_at: when, activity_count: 1, file_count: 0, source_counts: [], cache_revision: 'cache-1' }),
    '/api/v1/relationships/1/calendar': async request => Response.json({ participant_id: 1, canonical_id: 1, year: (await request.json()).year, timezone: 'UTC', current: { temperature: 50, rank: 1, population: 1, raw_score: 1, signals: { sent_signal: 1, received_volume: 0, meeting_signal: 0, modalities: 1 } }, peak_temperature: 50, peak_year: 2026, scoring_timezone: 'UTC', score_version: 1, effective_date: '2026-07-19', annual: [], identity_revision: 1, cache_revision: 'cache-1', days: [{ date: '2026-07-19', total: 1, email: 1, chat: 0, meetings: 0, sent: 1, received: 0, modality_mask: 1, level: 'FIRST_QUARTILE' }] }),
    '/api/v1/participants/1/files/search': () => Response.json({ files: [], total_count: 0, cache_revision: 'cache-1', search_provenance: {} }),
  });
  const controller = new RelationshipsController(client, () => 'UTC'); const directory = new DirectoryController(client); const state = new ExploreState(null);
  state.commitNavigation({ workspace: 'relationships', relationshipTarget: 'cluster:1' });
  await controller.openTarget('cluster:1', {});
  const props = { client, controller, directory, reviews: new DirectoryReviewController(client), onDuplicatesChanged: vi.fn(), urlState: state.current, target: 'cluster:1', filesOpen: true, predicate: {}, onNavigate: vi.fn(), onReplaceNavigation: vi.fn(), onDraftNavigation: vi.fn(), onShowAllChange: vi.fn(), onFilesToggle: vi.fn(), onFiltersChange: vi.fn() };
  const view = render(PeopleWorkspace, { props });
  try {
    await fireEvent.input(await screen.findByRole('searchbox', { name: 'Filter filename' }), { target: { value: 'report' } });
    await fireEvent.click(screen.getByRole('radio', { name: 'Messages' }));
    await view.rerender({ filesOpen: false });
    await fireEvent.click((await screen.findAllByRole('button', { name: '1 message on Jul 19, 2026' }))[0]);
    await screen.findByRole('button', { name: 'Clear date' });
    await fireEvent.click(screen.getByRole('radio', { name: 'Details' }));
    const root = screen.getByRole('main', { name: 'People' });
    for (const width of [640, 1200]) {
      await act(() => observers.get(root)?.([{ target: root, contentRect: { width } } as unknown as ResizeObserverEntry], {} as ResizeObserver));
      expect(screen.getByRole('radio', { name: 'Details' }).getAttribute('aria-checked')).toBe('true');
    }
    await fireEvent.click(screen.getByRole('radio', { name: 'Messages' }));
    expect(screen.queryByRole('button', { name: 'Clear date' })).not.toBeNull();
    await fireEvent.click(screen.getByRole('radio', { name: 'Files' }));
    await view.rerender({ filesOpen: true });
    expect((await screen.findByRole('searchbox', { name: 'Filter filename' }) as HTMLInputElement).value).toBe('report');
  } finally { view.unmount(); controller.destroy(); directory.destroy(); state.destroy(); }
});

it('Escape from People results closes the reader before leaving the person', async () => {
  const client = clientFor({
    '/api/v1/relationships': () => Response.json({ rows: [] }),
    '/api/v1/participants/1': () => Response.json({ id: 1, display_label: 'Alice Example', identifiers: [], first_at: when, last_at: when, activity_count: 1, file_count: 0, source_counts: [] }),
    '/api/v1/relationships/1/calendar': async request => Response.json(emptyCalendar((await request.json()).year)),
    '/api/v1/participants/1/timeline': () => Response.json({ rows: [{ key: 'message:2', kind: 'email', title: 'Saved message', occurred_at: when, first_at: when, message_type: 'email', conversation_type: 'email', source_id: 1, source_type: 'gmail', source_identifier: 'owner@example.com', participant_labels: [], participant_ids: [], attachment_count: 0, attachment_size: 0, message_count: 1, deleted_from_source: false, conversation_id: 2, anchor_message_id: 2, match: {} }], total_count: 1, cache_revision: 'cache-1', search_provenance: {} }),
    '/api/v1/conversations/2': () => Response.json({ id: 2, messages: [{ id: 2, conversation_id: 2, subject: 'Saved message', sent_at: when, message_type: 'email', from: 'Alice Example', to: [], body: 'Reader body', snippet: 'Reader body', attachments: [] }], anchor_id: 2, total: 1, has_before: false, has_after: false }),
    '/api/v1/cli/accounts': () => Response.json({ accounts: [] }),
  });
  const controller = new RelationshipsController(client, () => 'UTC'); const directory = new DirectoryController(client); const state = new ExploreState(null);
  state.commitNavigation({ workspace: 'relationships', relationshipTarget: 'cluster:1' });
  await controller.openTarget('cluster:1', {});
  const onNavigate = vi.fn(patch => state.commitNavigation(patch));
  const view = render(PeopleWorkspace, { props: { client, controller, directory, reviews: new DirectoryReviewController(client), onDuplicatesChanged: vi.fn(), urlState: state.current, target: 'cluster:1', filesOpen: false, predicate: {}, onNavigate, onReplaceNavigation: vi.fn(), onDraftNavigation: vi.fn(), onShowAllChange: vi.fn(), onFilesToggle: vi.fn(), onFiltersChange: vi.fn() } });
  try {
    const messages = await screen.findByRole('grid', { name: 'Messages results' });
    await fireEvent.click(await within(messages).findByText('Saved message'));
    await screen.findByText('Reader body');
    const people = screen.getByRole('grid', { name: 'People results' });
    people.focus();
    await fireEvent.keyDown(people, { key: 'Escape' });
    expect(state.current.relationshipTarget).toBe('cluster:1');
    await waitFor(() => expect(screen.queryByText('Reader body')).toBeNull());
    expect(onNavigate).not.toHaveBeenCalled();
    people.focus();
    await fireEvent.keyDown(people, { key: 'Escape' });
    expect(state.current.relationshipTarget).toBeNull();
  } finally { view.unmount(); controller.destroy(); directory.destroy(); state.destroy(); window.history.replaceState(null, '', '/'); }
});

it.each([{ width: 1200, covers: false }, { width: 600, covers: true }])('Escape closes one layer at a time with people selected at $width px', async ({ width, covers }) => {
  const observers = new Map<Element, ResizeObserverCallback>();
  vi.stubGlobal('ResizeObserver', class {
    constructor(private callback: ResizeObserverCallback) {}
    observe(element: Element) { observers.set(element, this.callback); }
    unobserve() {}
    disconnect() {}
  });
  onTestFinished(() => { vi.unstubAllGlobals(); });
  const client = clientFor({
    '/api/v1/people/directory': () => Response.json({ people: [directoryPerson(7)] }),
    '/api/v1/people/7': () => Response.json(profile(7, 4, []), { headers: { ETag: '"person-7-r4"' } }),
  });
  const controller = new RelationshipsController(client, () => 'UTC'), directory = new DirectoryController(client), state = new ExploreState(null);
  state.commitNavigation({ workspace: 'relationships', relationshipSaved: true });
  const navigate = (patch: Parameters<typeof state.commitNavigation>[0]) => { state.commitNavigation(patch); void view.rerender({ urlState: state.current }); };
  const view = render(PeopleWorkspace, { props: { client, controller, directory, reviews: new DirectoryReviewController(client), onDuplicatesChanged: vi.fn(), urlState: state.current, target: null, filesOpen: false, predicate: {}, onNavigate: navigate, onReplaceNavigation: navigate, onDraftNavigation: vi.fn(), onShowAllChange: vi.fn(), onFilesToggle: vi.fn(), onFiltersChange: vi.fn() } });
  try {
    const root = screen.getByRole('main', { name: 'People' });
    await act(() => observers.get(root)?.([{ target: root, contentRect: { width } } as unknown as ResizeObserverEntry], {} as ResizeObserver));
    await fireEvent.click(await screen.findByRole('checkbox', { name: 'Select Synthetic One' }));
    await fireEvent.click(within(screen.getByRole('grid', { name: 'People results' })).getByText('Synthetic One'));
    await screen.findByRole('heading', { name: 'Synthetic One' });
    const selected = () => screen.queryByRole('button', { name: 'Clear selection' }) !== null;
    const personOpen = () => state.current.directoryPersonID !== null;

    await fireEvent.keyDown(screen.getByRole('heading', { name: 'Synthetic One' }), { key: 'Escape' });
    await waitFor(() => expect([selected(), personOpen()]).toEqual(covers ? [true, false] : [false, true]));

    await fireEvent.keyDown(screen.getByRole('grid', { name: 'People results' }), { key: 'Escape' });
    await waitFor(() => expect([selected(), personOpen()]).toEqual([false, false]));
  } finally { view.unmount(); controller.destroy(); directory.destroy(); state.destroy(); }
});

it('Escape in Possible duplicates preserves the selected person on returning to People', async () => {
  const client = clientFor({
    '/api/v1/people/directory': () => Response.json({ people: [directoryPerson(7)] }),
    '/api/v1/people/7': () => Response.json(profile(7, 4, []), { headers: { ETag: '"person-7-r4"' } }),
  });
  const controller = new RelationshipsController(client, () => 'UTC'), directory = new DirectoryController(client), state = new ExploreState(null);
  state.commitNavigation({ workspace: 'relationships', relationshipSaved: true, directoryPersonID: 7 });
  const view = render(PeopleWorkspace, { props: { client, controller, directory, reviews: new DirectoryReviewController(client), onDuplicatesChanged: vi.fn(), urlState: state.current, target: null, filesOpen: false, predicate: {}, onNavigate: patch => { state.commitNavigation(patch); void view.rerender({ urlState: state.current }); }, onReplaceNavigation: vi.fn(), onDraftNavigation: vi.fn(), onShowAllChange: vi.fn(), onFilesToggle: vi.fn(), onFiltersChange: vi.fn() } });
  try {
    await screen.findByRole('heading', { name: 'Synthetic One' });
    await fireEvent.click(within(screen.getByRole('complementary', { name: 'People' })).getByRole('button', { name: 'Filter' }));
    await fireEvent.click(await screen.findByText('Possible duplicates', { exact: true }));
    await screen.findByRole('heading', { name: 'Possible duplicates' });
    const back = screen.getByRole('button', { name: 'Back to People' });
    back.focus();
    await fireEvent.keyDown(back, { key: 'Escape' });
    await fireEvent.click(back);
    await screen.findByRole('heading', { name: 'Synthetic One' });
    expect(state.current.directoryPersonID).toBe(7);
  } finally { view.unmount(); controller.destroy(); directory.destroy(); state.destroy(); }
});

it.each(['sort', 'filter'])('Escape dismisses the People %s before leaving the open person', async (control) => {
  const client = clientFor({
    '/api/v1/relationships': () => Response.json({ rows: [] }),
    '/api/v1/participants/1': () => Response.json({ id: 1, display_label: 'Alice Example', identifiers: [], first_at: when, last_at: when, activity_count: 1, file_count: 0, source_counts: [] }),
    '/api/v1/relationships/1/calendar': async request => Response.json(emptyCalendar((await request.json()).year)),
  });
  const controller = new RelationshipsController(client, () => 'UTC'); const directory = new DirectoryController(client); const state = new ExploreState(null);
  state.commitNavigation({ workspace: 'relationships', relationshipTarget: 'cluster:1' });
  await controller.openTarget('cluster:1', {});
  const onNavigate = vi.fn();
  const view = render(PeopleWorkspace, { props: { client, controller, directory, reviews: new DirectoryReviewController(client), onDuplicatesChanged: vi.fn(), urlState: state.current, target: 'cluster:1', filesOpen: false, predicate: {}, onNavigate, onReplaceNavigation: vi.fn(), onDraftNavigation: vi.fn(), onShowAllChange: vi.fn(), onFilesToggle: vi.fn(), onFiltersChange: vi.fn() } });
  try {
    const trigger = control === 'sort' ? await screen.findByRole('combobox', { name: 'Sort: Closest' }) : within(screen.getByRole('complementary', { name: 'People' })).getByRole('button', { name: 'Filter' });
    await fireEvent.click(trigger);
    if (control === 'sort') await screen.findByRole('listbox');
    else await screen.findByPlaceholderText('Find a filter');
    await fireEvent.keyDown(trigger, { key: 'Escape' });
    expect(onNavigate).not.toHaveBeenCalled();
    await waitFor(() => expect(screen.queryByRole('listbox')).toBeNull());
    await waitFor(() => expect(screen.queryByPlaceholderText('Find a filter')).toBeNull());
  } finally { view.unmount(); controller.destroy(); directory.destroy(); state.destroy(); }
});

it.each([
  { outcome: 'is cancelled', selectedID: null },
  { outcome: 'merges', selectedID: null },
  { outcome: 'merges', selectedID: 7 },
  { outcome: 'merges', selectedID: 42 },
])('reports the result when the next pair $outcome (selected=$selectedID)', async ({ outcome, selectedID }) => {
  let calls = 0; let listRequests = 0; let releaseReconcile: (() => void) | undefined;
  let merged = false;
  const one = profile(7, 4, [1]), two = profile(9, 2, [2]);
  const unrelated = { ...profile(42, 1, []), display_name: 'Unrelated person' };
  const survivor = { ...two, revision: 3, participant_ids: [1, 2] };
  const structured = (person: ReturnType<typeof profile>, alias: string) => ({ ...emptyProfile(person), names: [{ person_id: person.id, name_kind: 'nickname', formatted: alias, original_value: alias, is_derived: false, envelope: { id: person.id, ordinal: 0, source: 'user', created_at: when, updated_at: when, vcard: {} } }] });
  const missing = () => Response.json({ error: 'person_not_found', message: 'Person not found.' }, { status: 404 });
  const links: Array<{ participant_a: number; participant_b: number }> = [];
  const client = clientFor({
    '/api/v1/relationships': async () => {
      if (++listRequests === 2 && outcome === 'merges') await new Promise<void>(resolve => { releaseReconcile = resolve; });
      return Response.json({ rows: ['Alice Example', 'Bob Example', 'Cara Example'].map((display_label, index) => ({ canonical_id: index + 1, display_label, last_at: when, member_ids: [index + 1], score: 2, signals: { last_interaction_at: when, meeting_count: 0, meetings_together: 0, modalities: 2, received_from_them: 1, sent_count: 3, sent_to_them: 1 } })) });
    },
    '/api/v1/people/directory': () => Response.json({ people: merged ? [directoryPerson(9, { revision: 3 }), directoryPerson(42, { display_name: 'Unrelated person' })] : [directoryPerson(7), directoryPerson(9), directoryPerson(42, { display_name: 'Unrelated person' })] }),
    '/api/v1/people/7': () => merged ? missing() : Response.json(one, { headers: { ETag: '"person-7-r4"' } }),
    '/api/v1/people/7/profile': () => merged ? missing() : Response.json(structured(one, 'Absorbed alias'), { headers: { ETag: '"person-7-r4"' } }),
    '/api/v1/people/9': () => Response.json(merged ? survivor : two, { headers: { ETag: merged ? '"person-9-r3"' : '"person-9-r2"' } }),
    '/api/v1/people/9/profile': () => Response.json(structured(merged ? survivor : two, 'Survivor alias'), { headers: { ETag: merged ? '"person-9-r3"' : '"person-9-r2"' } }),
    '/api/v1/people/42': () => Response.json(unrelated, { headers: { ETag: '"person-42-r1"' } }),
    '/api/v1/people/42/profile': () => Response.json(structured(unrelated, 'Unrelated alias'), { headers: { ETag: '"person-42-r1"' } }),
    '/api/v1/participants/1': () => Response.json({ id: 1, profile: merged ? survivor : one, display_label: merged ? 'Synthetic Two' : 'Synthetic One', identifiers: [], first_at: when, last_at: when, activity_count: 1, file_count: 0, source_counts: [] }),
    '/api/v1/relationships/1/calendar': () => Response.json(emptyCalendar(2026)),
    '/api/v1/identity/links': async request => {
      links.push(await request.json()); calls += 1;
      if (outcome === 'merges') return calls === 1 ? Response.json({ error: 'person_merge_required', message: 'Choose a survivor', profiles: [{ etag: '"person-7-r4"', person: profile(7, 4, [1]) }, { etag: '"person-9-r2"', person: profile(9, 2, [2]) }] }, { status: 409 }) : Response.json({ identity_revision: 5, cache_state: 'ready' });
      return calls === 1 ? Response.json({ identity_revision: 5, cache_state: 'ready' }) : Response.json({ error: 'person_merge_required', message: 'Choose a survivor', profiles: [{ etag: '"person-7-r4"', person: profile(7, 4, [1, 2]) }, { etag: '"person-9-r2"', person: profile(9, 2, [3]) }] }, { status: 409 });
    },
    '/api/v1/people/9/merge': () => { merged = true; return Response.json(mergeResult(survivor, 'stale'), { headers: { ETag: '"person-9-r3"' } }); },
  });
  const controller = new RelationshipsController(client, () => 'UTC'); const directory = new DirectoryController(client); const state = new ExploreState(null);
  if (selectedID !== null) state.commitNavigation({ workspace: 'relationships', directoryPersonID: selectedID });
  const sync = () => view.rerender({ urlState: state.current, target: state.current.relationshipTarget });
  const view = render(PeopleWorkspace, { props: { client, controller, directory, reviews: new DirectoryReviewController(client), onDuplicatesChanged: vi.fn(), urlState: state.current, target: null, filesOpen: false, predicate: { filters: [], presentation: 'table' }, onNavigate: vi.fn(), onReplaceNavigation: patch => { state.replaceCommittedNavigation(patch); void sync(); if (patch.relationshipTarget) void controller.openTarget(patch.relationshipTarget, {}); }, onDraftNavigation: vi.fn(), onShowAllChange: vi.fn(), onFilesToggle: vi.fn(), onFiltersChange: vi.fn() } });
  try {
    if (selectedID !== null) {
      await fireEvent.click(await screen.findByRole('radio', { name: 'Details' }));
      expect(await screen.findByText(selectedID === 7 ? 'Absorbed alias' : 'Unrelated alias')).toBeDefined();
    }
    for (const name of ['Alice Example', 'Bob Example', 'Cara Example']) await fireEvent.click(await screen.findByRole('checkbox', { name: `Select ${name}` }));
    await fireEvent.click(screen.getByRole('button', { name: 'Merge' }));
    if (outcome === 'merges') {
      await screen.findByRole('dialog', { name: 'Resolve person merge' });
      await fireEvent.click(screen.getByRole('radio', { name: 'Synthetic Two (Person 9)' }));
      await fireEvent.click(screen.getByRole('checkbox', { name: /I understand this consolidates both profiles/i }));
      await fireEvent.click(screen.getByRole('button', { name: 'Merge into selected survivor' }));
      await waitFor(() => expect(releaseReconcile).toBeDefined());
      await waitFor(() => expect(screen.queryByRole('dialog', { name: 'Resolve person merge' })).toBeNull());
      expect(controller.pendingIdentityCacheRevision).toBe(8);
      if (selectedID === null) {
        expect(screen.getByRole('checkbox', { name: 'Unselect Bob Example' }).closest('.list-content')).toHaveProperty('inert', true);
        await fireEvent.click(screen.getByRole('button', { name: 'Merge' }));
        expect(links).toHaveLength(1);
      }
      releaseReconcile?.();
      expect(await screen.findByText('People are now treated as the same person.')).toBeDefined();
      expect(links).toEqual([{ participant_a: 1, participant_b: 2 }, { participant_a: 1, participant_b: 2 }, { participant_a: 1, participant_b: 3 }]);
      if (selectedID !== null) {
        const expectedID = selectedID === 7 ? 9 : 42;
        await waitFor(() => expect(directory.selectedPersonID).toBe(expectedID));
        expect(state.current.directoryPersonID).toBe(expectedID);
        await fireEvent.click(screen.getByRole('radio', { name: 'Details' }));
        expect(await screen.findByText(selectedID === 7 ? 'Survivor alias' : 'Unrelated alias')).toBeDefined();
        expect(screen.queryByText('Absorbed alias')).toBeNull();
      }
    } else if (outcome === 'is cancelled') {
      await screen.findByRole('dialog', { name: 'Resolve person merge' });
      await fireEvent.click(screen.getByRole('button', { name: 'Cancel' }));
    }
    if (outcome === 'is cancelled') expect(screen.getByText(/^1 of 2/).getAttribute('role')).toBe('status');
    expect(calls).toBe(outcome === 'merges' ? 3 : 2);
  } finally { view.unmount(); controller.destroy(); directory.destroy(); state.destroy(); }
});

it.each(['Category', 'Organization'])('forwards typed %s profile filters as drafts', async (field) => {
  const client = clientFor({});
  const controller = new RelationshipsController(client, () => 'UTC'); const directory = new DirectoryController(client); const state = new ExploreState(null);
  const onNavigate = vi.fn(); const onDraftNavigation = vi.fn();
  const view = render(PeopleWorkspace, { props: { client, controller, directory, reviews: new DirectoryReviewController(client), onDuplicatesChanged: vi.fn(), urlState: { ...state.current, directoryContactState: 'active' }, target: null, filesOpen: false, predicate: {}, onNavigate, onReplaceNavigation: vi.fn(), onDraftNavigation, onShowAllChange: vi.fn(), onFilesToggle: vi.fn(), onFiltersChange: vi.fn() } });
  try {
    await fireEvent.click(await screen.findByRole('button', { name: /Filter/ }));
    await fireEvent.click(await screen.findByText('Profile filters'));
    const input = await screen.findByLabelText(`${field} filter`);
    for (const value of ['a', 'ac', 'acme']) await fireEvent.input(input, { target: { value } });
    expect(onNavigate).not.toHaveBeenCalled();
    expect(onDraftNavigation).toHaveBeenLastCalledWith({ [field === 'Category' ? 'directoryCategory' : 'directoryOrganization']: 'acme' });
  } finally { view.unmount(); controller.destroy(); directory.destroy(); state.destroy(); }
});

it('resetting People filters commits one complete navigation', async () => {
  const client = clientFor({});
  const controller = new RelationshipsController(client, () => 'UTC'); const directory = new DirectoryController(client); const state = new ExploreState(null);
  const onNavigate = vi.fn(); const onShowAllChange = vi.fn();
  const view = render(PeopleWorkspace, { props: { client, controller, directory, reviews: new DirectoryReviewController(client), onDuplicatesChanged: vi.fn(), urlState: { ...state.current, relationshipSaved: true, relationshipShowAll: true, directoryCategory: 'acme' }, target: null, filesOpen: false, predicate: {}, onNavigate, onReplaceNavigation: vi.fn(), onDraftNavigation: vi.fn(), onShowAllChange, onFilesToggle: vi.fn(), onFiltersChange: vi.fn() } });
  try {
    await fireEvent.click(await screen.findByRole('button', { name: /Filter/ }));
    await fireEvent.click(await screen.findByRole('button', { name: 'Clear filters' }));
    expect(onNavigate.mock.calls.length + onShowAllChange.mock.calls.length).toBe(1);
    expect(onNavigate).toHaveBeenCalledExactlyOnceWith({ relationshipSaved: false, relationshipShowAll: false, relationshipCadence: '', relationshipDueWithinDays: null, directoryContactState: '', directoryCategory: '', directoryOrganization: '', directoryPrimaryChannel: '', directoryLastContactAfter: '', directoryLastContactBefore: '' });
  } finally { view.unmount(); controller.destroy(); directory.destroy(); state.destroy(); }
});

it.each(['list', 'deep link'])('opens a saved person from %s in its person page', async entry => {
  let release!: (response: Response) => void;
  const pending = new Promise<Response>(resolve => release = resolve);
  const saved = { ...profile(7, 1, [1]), display_name: 'Saved Person' };
  const client = clientFor({
    '/api/v1/people/directory': () => Response.json({ people: [directoryPerson(saved.id, { revision: saved.revision, display_name: saved.display_name })] }),
    '/api/v1/people/7': () => entry === 'deep link' ? pending : Response.json(saved, { headers: { ETag: '"person-7-r1"' } }),
    '/api/v1/people/7/profile': () => Response.json(emptyProfile(saved), { headers: { ETag: '"person-7-r1"' } }),
    '/api/v1/participants/1': () => Response.json({ id: 1, profile: saved, display_label: 'Saved Person', identifiers: [], first_at: when, last_at: when, activity_count: 50, file_count: 0, source_counts: [] }),
    '/api/v1/people/7/contact-state': () => Response.json({ person_id: 7, cadence_status: 'unknown', interaction_count: 50, computed_at: when, stale: false }),
    '/api/v1/people/7/employments': () => Response.json({ employments: [employment()] }),
    '/api/v1/organizations/21': () => Response.json(organizationProfile(), { headers: { ETag: '"organization-21-r1"' } }),
    '/api/v1/relationships/1/calendar': () => Response.json(emptyCalendar(2026)),
  });
  const requests = vi.spyOn(client, 'fetch');
  const controller = new RelationshipsController(client, () => 'UTC'), directory = new DirectoryController(client), state = new ExploreState(null);
  state.commitNavigation({ workspace: 'relationships', relationshipSaved: true, directoryPersonID: entry === 'deep link' ? 7 : null });
  const navigate = (patch: Parameters<typeof state.commitNavigation>[0]) => {
    state.commitNavigation(patch);
    void view.rerender({ urlState: state.current, target: state.current.relationshipTarget });
    if (patch.relationshipTarget) void controller.openTarget(patch.relationshipTarget, {});
  };
  const view = render(PeopleWorkspace, { props: { client, controller, directory, reviews: new DirectoryReviewController(client), onDuplicatesChanged: vi.fn(), urlState: state.current, target: null, filesOpen: false, predicate: {}, onNavigate: patch => void navigate(patch), onReplaceNavigation: patch => void navigate(patch), onDraftNavigation: vi.fn(), onShowAllChange: vi.fn(), onFilesToggle: vi.fn(), onFiltersChange: vi.fn() } });
  try {
    if (entry === 'list') await fireEvent.click(await within(screen.getByRole('grid', { name: 'People results' })).findByText('Saved Person'));
    else {
      await screen.findByText('Loading details…');
      expect(screen.getByRole('group', { name: 'Person page' })).toBeDefined();
      release(Response.json(saved, { headers: { ETag: '"person-7-r1"' } }));
    }
    await screen.findByRole('heading', { name: 'Saved Person' });
    expect(screen.getByRole('group', { name: 'Person page' })).toBeDefined();
    if (entry === 'list') {
      await waitFor(() => expect(directory.detailLoading).toBe(false));
      const paths = requests.mock.calls.map(([input]) => new URL(input instanceof Request ? input.url : String(input), document.baseURI).pathname);
      expect(paths.filter(path => /attribute-definitions|agenda|brief|\/people\/7\/(employments|relationships)|relationship-types|\/organizations\//.test(path))).toEqual([]);
      await fireEvent.click(screen.getByRole('radio', { name: 'Details' }));
      expect(await screen.findByRole('button', { name: 'Synthetic Org' })).toBeDefined();
    }
  } finally { release(Response.json(saved)); view.unmount(); controller.destroy(); directory.destroy(); state.destroy(); }
});

it('keeps checked People on history restoration but clears them for a different filter', async () => {
  const client = clientFor({
    '/api/v1/people/directory': () => Response.json({ people: [directoryPerson(7, { display_name: 'Bob Example' })] }),
  });
  const controller = new RelationshipsController(client, () => 'UTC');
  const directory = new DirectoryController(client);
  const state = new ExploreState(null);
  const urlState = { ...state.current, relationshipSaved: true, directoryCategory: 'friends' };
  const view = render(PeopleWorkspace, { props: {
    client, controller, directory, reviews: new DirectoryReviewController(client), onDuplicatesChanged: vi.fn(),
    urlState, target: null, filesOpen: false, predicate: {}, onNavigate: vi.fn(), onReplaceNavigation: vi.fn(),
    onDraftNavigation: vi.fn(), onShowAllChange: vi.fn(), onFilesToggle: vi.fn(), onFiltersChange: vi.fn(),
  } });
  try {
    const checkbox = await screen.findByRole('checkbox', { name: 'Select Bob Example' });
    await fireEvent.pointerDown(checkbox);
    await fireEvent.click(checkbox);
    expect(screen.getByRole('checkbox', { name: 'Unselect Bob Example' })).toBeDefined();

    // Back and Forward replace the URL state and advance the restoration epoch.
    await view.rerender({ urlState: { ...urlState }, restorationEpoch: 1, predicate: {} });
    expect(await screen.findByRole('checkbox', { name: 'Unselect Bob Example' })).toBeDefined();
    await view.rerender({ urlState: { ...urlState, directoryCategory: 'team' }, restorationEpoch: 2 });
    expect(await screen.findByRole('checkbox', { name: 'Select Bob Example' })).toBeDefined();
  } finally { view.unmount(); controller.destroy(); directory.destroy(); state.destroy(); }
});

it('opens the checkbox-clicked person when Enter follows the selection', async () => {
  const client = clientFor({ '/api/v1/relationships': () => Response.json({ rows: ['Alice Example', 'Bob Example'].map((display_label, index) => ({ canonical_id: index + 1, display_label, last_at: when, member_ids: [index + 1], score: 2, signals: { last_interaction_at: when, meeting_count: 0, meetings_together: 0, modalities: 2, received_from_them: 1, sent_count: 3, sent_to_them: 1 } })) }) });
  const controller = new RelationshipsController(client, () => 'UTC'); const directory = new DirectoryController(client); const state = new ExploreState(null);
  const onNavigate = vi.fn();
  const view = render(PeopleWorkspace, { props: { client, controller, directory, reviews: new DirectoryReviewController(client), onDuplicatesChanged: vi.fn(), urlState: state.current, target: null, filesOpen: false, predicate: {}, onNavigate, onReplaceNavigation: vi.fn(), onDraftNavigation: vi.fn(), onShowAllChange: vi.fn(), onFilesToggle: vi.fn(), onFiltersChange: vi.fn() } });
  try {
    const checkbox = await screen.findByRole('checkbox', { name: 'Select Bob Example' });
    await fireEvent.pointerDown(checkbox);
    await fireEvent.click(checkbox);
    await fireEvent.keyDown(screen.getByRole('grid', { name: 'People results' }), { key: 'Enter' });
    expect(onNavigate).toHaveBeenCalledWith({ directoryPersonID: null, relationshipTarget: 'cluster:2', relationshipFiles: false });
  } finally { view.unmount(); controller.destroy(); directory.destroy(); state.destroy(); }
});

it("passes the saved person's durable ID to Files when the first binding is draft-only", async () => {
  const at = '2026-07-19T10:00:00Z';
  const saved = { ...profile(91, 1, [1, 2]), display_name: 'Saved Example', vcard_uid: 'example-91', created_at: at, updated_at: at };
  const file = (id: number, filename: string) => ({ id, key: `file:${id}`, entry_key: `message:${id}`, message_id: id, conversation_id: id, occurred_at: at, source_id: 1, source_type: 'gmail', source_identifier: 'owner@example.com', containing_title: 'Archived message', filename, mime_type: 'application/pdf', mime_family: 'pdf', size_bytes: 123, participant_labels: ['Saved Example'], participant_domains: ['example.com'], content_state: 'metadata_only', content_available: false, person_provenance: { participant_ids: [id], roles: ['from'], directions: ['from_person'] } });
  const first = file(1, 'first-address.pdf');
  const second = file(2, 'second-address.pdf');
  const requests: string[] = [];
  const client = createAPIClient(async input => {
    const request = input instanceof Request ? input : new Request(input);
    const path = new URL(request.url).pathname;
    requests.push(path);
    if (path === '/api/v1/people/directory') return Response.json({ people: [directoryPerson(saved.id, { revision: saved.revision, display_name: saved.display_name })] });
    if (path === '/api/v1/people/91') return Response.json(saved);
    if (path === '/api/v1/participants/1') return Response.json({ error: 'not_found' }, { status: 404 });
    if (path === '/api/v1/relationships/1/calendar') return Response.json(emptyCalendar(2026));
    if (path === '/api/v1/participants/1/files/search') return Response.json({ files: [first], total_count: 1, cache_revision: 'cache-1', search_provenance: {} });
    if (path === '/api/v1/people/91/files/search') return Response.json({ files: [second], total_count: 1, cache_revision: 'cache-1', search_provenance: {} });
    if (path.endsWith('/network')) return Response.json({ root_person_id: 91, depth: 1, nodes: [], edges: [], truncated: false });
    return meetingFixtureResponse(path) ?? Response.json({ rows: [] });
  });
  const state = new ExploreState(null);
  state.commitNavigation({ workspace: 'relationships', relationshipSaved: true, directoryPersonID: 91, relationshipTarget: 'cluster:1', relationshipFiles: true });
  const directory = new DirectoryController(client);
  const controller = new RelationshipsController(client, () => 'UTC');
  await controller.openTarget('cluster:1', {});
  const view = render(PeopleWorkspace, { props: { client, controller, directory, reviews: new DirectoryReviewController(client), onDuplicatesChanged: vi.fn(), urlState: state.current, target: 'cluster:1', filesOpen: true, predicate: {}, onNavigate: vi.fn(), onReplaceNavigation: vi.fn(), onDraftNavigation: vi.fn(), onShowAllChange: vi.fn(), onFilesToggle: vi.fn(), onFiltersChange: vi.fn() } });
  try {
    await waitFor(() => expect(screen.queryByText('second-address.pdf'), requests.join(', ')).not.toBeNull());
    expect(requests).toContain('/api/v1/people/91/files/search');
  } finally { view.unmount(); controller.destroy(); directory.destroy(); state.destroy(); }
});

it('keeps Files on the survivor when a bulk link absorbs the open saved profile', async () => {
  let merged = false;
  const state = new ExploreState(null);
  state.commitNavigation({ workspace: 'relationships', directoryPersonID: 9, relationshipTarget: 'cluster:2' });
  const fileReads: number[] = [];
  const continuingPersonIDs: Array<number | null> = [];
  const survivor = profile(7, 5, [1, 2]);
  const client = clientFor({
    '/api/v1/relationships': () => Response.json({ rows: ['Alice Example', 'Bob Example', 'Cara Example'].map((display_label, index) => ({ canonical_id: index + 1, display_label, member_ids: [index + 1], score: 2, last_at: when, signals: { last_interaction_at: when, meeting_count: 0, meetings_together: 0, modalities: 2, received_from_them: 1, sent_count: 3, sent_to_them: 1 } })) }),
    '/api/v1/people/9/profile': () => merged ? Response.json({ error: 'not_found' }, { status: 404 }) : Response.json(emptyProfile(profile(9, 2, [2]))),
    '/api/v1/people/7/profile': () => Response.json(emptyProfile(survivor)),
    '/api/v1/people/9': () => merged ? Response.json({ error: 'not_found' }, { status: 404 }) : Response.json(profile(9, 2, [2])),
    '/api/v1/people/7': () => Response.json(survivor),
    '/api/v1/participants/2': () => Response.json({ id: 2, display_label: merged ? 'Synthetic One' : 'Synthetic Two', identifiers: [], first_at: when, last_at: when, activity_count: 1, file_count: 0, source_counts: [], cache_revision: 'cache-1' }),
    '/api/v1/relationships/2/calendar': async request => Response.json(emptyCalendar((await request.json()).year)),
    '/api/v1/identity/links': () => {
      if (!merged) return Response.json({ error: 'person_merge_required', message: 'Choose a survivor', profiles: [{ etag: '"person-7-r4"', person: profile(7, 4, [1]) }, { etag: '"person-9-r2"', person: profile(9, 2, [2]) }] }, { status: 409 });
      continuingPersonIDs.push(state.current.directoryPersonID);
      return Response.json({ identity_revision: 8, cache_state: 'ready' });
    },
    '/api/v1/people/7/merge': () => {
      merged = true;
      return Response.json({ cache_state: 'ready', identity_revision: 8, review_candidates: [], person: survivor, merge: { id: 41, survivor_person_id: 7, absorbed_person_id: 9, current_person_id: 7, survivor_vcard_uid: 'synthetic-7', absorbed_vcard_uid: 'synthetic-9', survivor_revision_before: 4, absorbed_revision_before: 2, survivor_revision_after: 5, actor: 'user', snapshot_version: 1, snapshot_sha256: 'synthetic-digest', created_at: when } }, { headers: { ETag: '"person-7-r5"' } });
    },
    '/api/v1/people/7/files/search': () => { fileReads.push(7); return Response.json({ files: [], total_count: 0, cache_revision: 'cache-1', search_provenance: {} }); },
    '/api/v1/people/9/files/search': () => { fileReads.push(9); return Response.json({ error: 'not_found' }, { status: 404 }); },
  });
  const directory = new DirectoryController(client);
  const controller = new RelationshipsController(client, () => 'UTC');
  await controller.openTarget('cluster:2', {});
  const props = { client, controller, directory, reviews: new DirectoryReviewController(client), onDuplicatesChanged: vi.fn(), urlState: state.current, target: 'cluster:2', filesOpen: false, predicate: {},
    onNavigate: (patch: Parameters<ExploreState['commitNavigation']>[0]) => state.commitNavigation(patch),
    onReplaceNavigation: (patch: Parameters<ExploreState['replaceCommittedNavigation']>[0]) => { state.replaceCommittedNavigation(patch); void Promise.resolve().then(() => view.rerender({ urlState: state.current })); },
    onDraftNavigation: vi.fn(), onShowAllChange: vi.fn(), onFilesToggle: vi.fn(), onFiltersChange: vi.fn() };
  const view = render(PeopleWorkspace, { props });
  try {
    await screen.findByRole('heading', { name: 'Synthetic Two' });
    for (const name of ['Alice Example', 'Bob Example', 'Cara Example']) await fireEvent.click(await screen.findByRole('checkbox', { name: `Select ${name}` }));
    await fireEvent.click(screen.getByRole('button', { name: 'Merge' }));
    await screen.findByRole('dialog', { name: 'Resolve person merge' });
    await fireEvent.click(screen.getByRole('radio', { name: 'Synthetic One (Person 7)' }));
    await fireEvent.click(screen.getByRole('checkbox', { name: /I understand this consolidates both profiles/ }));
    await fireEvent.click(screen.getByRole('button', { name: 'Merge into selected survivor' }));
    await screen.findByText('People are now treated as the same person.');
    expect(continuingPersonIDs).toEqual([7, 7]);
    expect(state.current.directoryPersonID).toBe(7);
    await view.rerender({ urlState: state.current });
    await fireEvent.click(await screen.findByRole('radio', { name: 'Files' }));
    await view.rerender({ filesOpen: true });
    await waitFor(() => expect(fileReads).toEqual([7]));
    expect(directory.selectedPersonID).toBe(7);
    expect(directory.detail?.person?.id).toBe(7);
  } finally { view.unmount(); controller.destroy(); directory.destroy(); state.destroy(); }
});

it.each([
  ['complete', false], ['partial', false], ['complete', true], ['partial', true],
] as const)('refreshes cached Saved dates and Most recent order after a %s bulk link, navigating away: %s', async (batch, navigateAway) => {
  let linked = false;
  let releaseLink: (() => void) | undefined;
  const pendingLink = new Promise<void>(resolve => { releaseLink = resolve; });
  const sorts: (string | null)[] = [];
  const pairs: unknown[] = [];
  const one = directoryPerson(7, { revision: 1, last_contact_at: '2019-07-18T10:00:00Z' });
  const two = directoryPerson(9, { revision: 1, last_contact_at: '2020-07-18T10:00:00Z' });
  const client = clientFor({
    '/api/v1/people/directory': request => {
      sorts.push(new URL(request.url).searchParams.get('sort'));
      return Response.json({ people: linked ? [{ ...one, last_contact_at: '2021-07-18T10:00:00Z' }, two] : [two, one] });
    },
    '/api/v1/participants/search': () => Response.json({ rows: ['Synthetic One', 'Bob Example', 'Cara Example'].map((display_label, index) => ({ id: index + 1, display_label, identifiers: [], first_at: when, last_at: when, activity_count: 1, file_count: 0, source_counts: [], ...(index === 0 ? { profile: { id: 7 } } : {}) })), total_count: 3, cache_revision: 'cache-1', search_provenance: {} }),
    '/api/v1/identity/links': async request => {
      pairs.push(await request.json());
      if (linked) return Response.json({ error: 'internal_error', message: 'Synthetic link failed' }, { status: 500 });
      await pendingLink;
      linked = true;
      return Response.json({ identity_revision: 2, cache_state: 'ready' });
    },
  });
  const state = new ExploreState(null);
  state.commitNavigation({ workspace: 'relationships', relationshipSaved: true, relationshipSort: 'recent' });
  const directory = new DirectoryController(client);
  const controller = new RelationshipsController(client, () => 'UTC');
  const props = { client, controller, directory, reviews: new DirectoryReviewController(client), onDuplicatesChanged: vi.fn(), urlState: state.current, target: null, filesOpen: false, predicate: {}, onNavigate: (patch: Parameters<ExploreState['commitNavigation']>[0]) => state.commitNavigation(patch), onReplaceNavigation: vi.fn(), onDraftNavigation: vi.fn(), onShowAllChange: vi.fn(), onFilesToggle: vi.fn(), onFiltersChange: vi.fn() };
  let view = render(PeopleWorkspace, { props });
  try {
    const list = within(await screen.findByRole('grid', { name: 'People results' }));
    await list.findByText('2019');
    expect(list.getAllByRole('row').map(row => row.textContent)).toEqual([expect.stringMatching(/Synthetic Two.*2020/), expect.stringMatching(/Synthetic One.*2019/)]);
    await fireEvent.click(screen.getByRole('button', { name: 'Remove Saved' }));
    await view.rerender({ urlState: state.current });
    for (const name of batch === 'partial' ? ['Synthetic One', 'Bob Example', 'Cara Example'] : ['Synthetic One', 'Bob Example']) await fireEvent.click(await screen.findByRole('checkbox', { name: `Select ${name}` }));
    await fireEvent.click(screen.getByRole('button', { name: 'Merge' }));
    await waitFor(() => expect(pairs).toHaveLength(1));
    if (navigateAway) {
      state.commitNavigation({ workspace: 'sources' });
      view.unmount();
    }
    releaseLink!();
    if (navigateAway) {
      await waitFor(() => expect(directory.rows.map(person => [person.id, person.last_contact_at])).toEqual([[7, '2021-07-18T10:00:00Z'], [9, '2020-07-18T10:00:00Z']]));
      state.commitNavigation({ workspace: 'relationships', relationshipSaved: true });
      view = render(PeopleWorkspace, { props: { ...props, urlState: state.current } });
    } else {
      await waitFor(() => expect(sorts).toHaveLength(2));
      await fireEvent.click(screen.getByRole('button', { name: /Filter/ }));
      await fireEvent.click(await screen.findByText('Saved', { exact: true }));
      await view.rerender({ urlState: state.current });
    }
    expect(linked).toBe(true);
    await waitFor(() => expect(within(screen.getByRole('grid', { name: 'People results' })).getAllByRole('row').map(row => row.textContent)).toEqual([expect.stringMatching(/Synthetic One.*2021/), expect.stringMatching(/Synthetic Two.*2020/)]));
    expect(sorts).toEqual(Array(navigateAway ? 3 : 2).fill('last_contact_desc'));
  } finally { releaseLink?.(); view.unmount(); controller.destroy(); directory.destroy(); state.destroy(); }
});

it.each(['link', 'merge'])('keeps Details current and its draft mounted after a %s', async operation => {
  let changed = false;
  let merged = false;
  const one = { ...profile(7, 4, [1]), last_contact_at: '2020-07-18T10:00:00Z' };
  const two = profile(9, 2, [2]);
  const survivor = { ...one, revision: 5, participant_ids: [1, 2] };
  const client = clientFor({
    '/api/v1/people/directory': () => Response.json({ people: [directoryPerson(7, { revision: changed ? 5 : 4, last_contact_at: changed ? '2021-07-18T10:00:00Z' : one.last_contact_at }), ...(!merged && operation === 'merge' ? [directoryPerson(9)] : [])] }),
    '/api/v1/people/7': () => Response.json(changed ? survivor : one, { headers: { ETag: changed ? '"person-7-r5"' : '"person-7-r4"' } }),
    '/api/v1/people/7/profile': () => Response.json({ person: changed ? survivor : one, names: [], addresses: [], dates: [], categories: [], media: [], contact_points: merged ? [{ person_id: 7, address_kind: 'email', original_value: 'absorbed@example.com', normalized_value: 'absorbed@example.com', envelope: { id: 11, ordinal: 0, source: 'user', vcard: {}, created_at: when, updated_at: when } }] : [] }, { headers: { ETag: changed ? '"person-7-r5"' : '"person-7-r4"' } }),
    '/api/v1/participants/1': () => Response.json({ id: 1, profile: changed ? survivor : one, display_label: 'Synthetic One', identifiers: [], first_at: when, last_at: when, activity_count: 1, file_count: 0, source_counts: [] }),
    '/api/v1/participants/search': () => Response.json({ rows: [{ id: 2, display_label: 'Bob Example', identifiers: [], first_at: when, last_at: when, activity_count: 1, file_count: 0, source_counts: [] }], total_count: 1, cache_revision: 'cache-1', search_provenance: {} }),
    '/api/v1/relationships/1/calendar': async request => Response.json({ ...emptyCalendar((await request.json()).year), identity_revision: changed ? 8 : 1 }),
    '/api/v1/identity/links': () => {
      if (operation === 'link' || merged) { changed = true; return Response.json({ identity_revision: 8, cache_state: 'ready' }); }
      return Response.json({ error: 'person_merge_required', message: 'Choose a survivor', profiles: [{ etag: '"person-7-r4"', person: one }, { etag: '"person-9-r2"', person: two }] }, { status: 409 });
    },
    '/api/v1/people/7/brief-enrollment': () => Response.json({ person_id: 7, enrolled: merged, enabled_at: merged ? when : null, actor: 'api' }),
    '/api/v1/people/7/brief': () => Response.json({ error: 'person_brief_not_found', message: 'Person brief not found' }, { status: 404 }),
    '/api/v1/people/7/merge': () => { merged = true; changed = true; return Response.json({ ...mergeResult(survivor), carddav_publish_opt_out: true }, { headers: { ETag: '"person-7-r5"' } }); },
  });
  const state = new ExploreState(null);
  state.commitNavigation({ workspace: 'relationships', relationshipSaved: true, relationshipTarget: 'cluster:1' });
  const directory = new DirectoryController(client);
  const controller = new RelationshipsController(client, () => 'UTC');
  await controller.openTarget('cluster:1', {});
  const sync = () => Promise.resolve().then(() => view.rerender({ urlState: state.current, target: state.current.relationshipTarget }));
  const onOpenDirectoryPerson = vi.fn((id: number) => { state.commitNavigation({ workspace: 'relationships', directoryPersonID: id, relationshipTarget: null, relationshipFiles: false }); void sync(); });
  const props = { client, controller, directory, reviews: new DirectoryReviewController(client), onDuplicatesChanged: vi.fn(), urlState: state.current, target: 'cluster:1', filesOpen: false, predicate: {}, onNavigate: vi.fn(), onReplaceNavigation: (patch: Parameters<typeof state.replaceCommittedNavigation>[0]) => { state.replaceCommittedNavigation(patch); void sync(); if (patch.relationshipTarget) void controller.openTarget(patch.relationshipTarget, {}); }, onDraftNavigation: vi.fn(), onShowAllChange: vi.fn(), onFilesToggle: vi.fn(), onFiltersChange: vi.fn(), onOpenDirectoryPerson };
  let view = render(PeopleWorkspace, { props });
  let sawLoadingPerson = false;
  const observer = new MutationObserver(records => {
    if (records.some(record => [...record.addedNodes].some(node => node.textContent?.includes('Loading person…')))) sawLoadingPerson = true;
  });
  try {
    await waitFor(() => expect(directory.detailLoading).toBe(false));
    await fireEvent.click(await screen.findByRole('radio', { name: 'Details' }));
    await waitFor(() => expect((screen.getByRole('switch', { name: 'Write briefs for this person' }) as HTMLInputElement).checked).toBe(false));
    await fireEvent.click(screen.getByRole('button', { name: 'Add phone' }));
    const draft = screen.getByRole('textbox', { name: 'Contact value' });
    await fireEvent.input(draft, { target: { value: '+12025550123' } });
    observer.observe(view.container, { childList: true, subtree: true });
    await fireEvent.click(screen.getByRole('button', { name: 'Merge with…' }));
    const input = await openTypeahead('Search people');
    await fireEvent.input(input, { target: { value: 'Bob' } });
    await fireEvent.mouseDown(await screen.findByRole('option', { name: /Bob Example/ }));
    await fireEvent.click(screen.getByRole('button', { name: 'Merge' }));
    if (operation === 'merge') {
      onTestFinished(() => dismissFlash());
      await screen.findByRole('dialog', { name: 'Resolve person merge' });
      await fireEvent.click(screen.getByRole('radio', { name: 'Synthetic One (Person 7)' }));
      await fireEvent.click(screen.getByRole('checkbox', { name: /I understand this consolidates both profiles/ }));
      await fireEvent.click(screen.getByRole('button', { name: 'Merge into selected survivor' }));
      await waitFor(() => expect(screen.queryByRole('dialog', { name: 'Resolve person merge' })).toBeNull());
      expect(onOpenDirectoryPerson).toHaveBeenCalledWith(7);
      expect(getFlashes()).toMatchObject([{ message: expect.stringContaining("CardDAV sync will skip Synthetic One until you publish them") }]);
    }
    await waitFor(() => expect(screen.queryByRole('dialog', { name: 'Merge Synthetic One' })).toBeNull());
    expect(changed).toBe(true);
    expect(screen.getByRole('radio', { name: 'Details' }).getAttribute('aria-checked')).toBe('true');
    expect(screen.getByRole('textbox', { name: 'Contact value' })).toBe(draft);
    expect(draft).toHaveProperty('value', '+12025550123');
    if (operation === 'merge') await waitFor(() => expect((screen.getByRole('switch', { name: 'Write briefs for this person' }) as HTMLInputElement).checked).toBe(true));
    expect(sawLoadingPerson).toBe(false);
  } finally { observer.disconnect(); view.unmount(); controller.destroy(); directory.destroy(); state.destroy(); }
});

it('clears the saved selection when opening an observed person', async () => {
  const saved = { ...profile(92, 1, []), display_name: 'Saved Contact' };
  let release!: (response: Response) => void;
  const pending = new Promise<Response>(resolve => release = resolve);
  const client = clientFor({
    '/api/v1/people/directory': () => Response.json({ people: [directoryPerson(saved.id, { revision: saved.revision, display_name: saved.display_name })] }),
    '/api/v1/people/92': () => pending,
    '/api/v1/relationships': () => Response.json({ rows: [{ canonical_id: 1, display_label: 'Alice Example', last_at: when, member_ids: [1], score: 2, signals: { last_interaction_at: when, meeting_count: 0, meetings_together: 0, modalities: 2, received_from_them: 1, sent_count: 3, sent_to_them: 1 } }] }),
  });
  const controller = new RelationshipsController(client, () => 'UTC'); const directory = new DirectoryController(client); const state = new ExploreState(null);
  state.commitNavigation({ workspace: 'relationships', relationshipSaved: true });
  const onNavigate = vi.fn((patch) => state.commitNavigation(patch));
  const onReplaceNavigation = vi.fn();
  const props = () => ({ client, controller, directory, reviews: new DirectoryReviewController(client), onDuplicatesChanged: vi.fn(), urlState: state.current, target: state.current.relationshipTarget, filesOpen: false, predicate: {}, onNavigate, onReplaceNavigation, onDraftNavigation: vi.fn(), onShowAllChange: vi.fn(), onFilesToggle: vi.fn(), onFiltersChange: vi.fn() });
  const view = render(PeopleWorkspace, { props: props() });
  try {
    await fireEvent.click(await screen.findByText('Saved Contact'));
    await fireEvent.click(screen.getByRole('button', { name: 'Remove Saved' }));
    await view.rerender(props());
    await fireEvent.click(await screen.findByText('Alice Example'));
    await view.rerender(props());
    await act(async () => { release(Response.json(saved)); await pending; await new Promise(resolve => setTimeout(resolve, 0)); });
    expect(onReplaceNavigation).not.toHaveBeenCalled();
    expect(directory.selectedPersonID).toBeNull();
  } finally { view.unmount(); controller.destroy(); directory.destroy(); state.destroy(); }
});

it.each([
  [{ identityQuery: 'after' }, 'q', 'after'],
  [{ relationshipSort: 'recent' as const }, 'sort', 'last_contact_desc'],
] as const)('maps Saved query and sort inputs to directory requests: %s', async (patch, parameter, value) => {
  const reads: URL[] = [];
  const client = clientFor({ '/api/v1/people/directory': request => {
    const url = new URL(request.url); reads.push(url);
    return Response.json({ people: [] });
  } });
  const state = new ExploreState(null); state.commitNavigation({ workspace: 'relationships', relationshipSaved: true });
  const directory = new DirectoryController(client); const controller = new RelationshipsController(client, () => 'UTC');
  const props = { client, controller, directory, reviews: new DirectoryReviewController(client), onDuplicatesChanged: vi.fn(), urlState: state.current, target: null, filesOpen: false, predicate: {}, onNavigate: vi.fn(), onReplaceNavigation: vi.fn(), onDraftNavigation: vi.fn(), onShowAllChange: vi.fn(), onFilesToggle: vi.fn(), onFiltersChange: vi.fn() };
  const view = render(PeopleWorkspace, { props });
  try {
    await waitFor(() => expect(reads).toHaveLength(1));
    await view.rerender({ ...props, urlState: { ...state.current, ...patch } });
    await waitFor(() => expect(reads.at(-1)?.searchParams.get(parameter)).toBe(value));
  } finally { view.unmount(); directory.destroy(); controller.destroy(); state.destroy(); }
});



it('keeps Files and its filename filter when a saved person finishes initial hydration', async () => {
  let releaseProfile!: (response: Response) => void;
  const pendingProfile = new Promise<Response>(resolve => releaseProfile = resolve);
  const saved = profile(7, 1, [1]);
  const client = clientFor({
    '/api/v1/people/7': () => pendingProfile,
    '/api/v1/people/7/profile': () => Response.json(emptyProfile(saved)),
    '/api/v1/people/7/attributes': () => Response.json({ person_id: 7, attributes: [] }),
    '/api/v1/people/7/files/search': () => Response.json({ files: [], total_count: 0, cache_revision: 'cache-1', search_provenance: {} }),
    '/api/v1/participants/1': () => Response.json({ id: 1, display_label: 'Synthetic One', identifiers: [], first_at: when, last_at: when, activity_count: 1, file_count: 0, source_counts: [], profile: saved }),
    '/api/v1/relationships/1/calendar': () => Response.json(emptyCalendar(2026)),
  });
  const directory = new DirectoryController(client); const controller = new RelationshipsController(client, () => 'UTC'); const state = new ExploreState(null);
  state.commitNavigation({ workspace: 'relationships', directoryPersonID: 7 });
  const sync = () => view.rerender({ urlState: state.current, target: state.current.relationshipTarget, filesOpen: state.current.relationshipFiles });
  const view = render(PeopleWorkspace, { props: { client, controller, directory, reviews: new DirectoryReviewController(client), onDuplicatesChanged: vi.fn(), urlState: state.current, target: null, filesOpen: false, predicate: {}, onNavigate: vi.fn(),
    onReplaceNavigation: patch => { state.replaceCommittedNavigation(patch); void sync(); if (patch.relationshipTarget) void controller.openTarget(patch.relationshipTarget, {}); },
    onFilesToggle: value => { state.commitNavigation({ relationshipFiles: value }); void sync(); }, onDraftNavigation: vi.fn(), onShowAllChange: vi.fn(), onFiltersChange: vi.fn() } });
  try {
    await fireEvent.click(await screen.findByRole('radio', { name: /^Files$/ }));
    await fireEvent.input(await screen.findByRole('searchbox', { name: 'Filter filename' }), { target: { value: 'report' } });
    await act(() => releaseProfile(Response.json(saved)));
    await waitFor(() => expect(state.current.relationshipTarget).toBe('cluster:1'));
    expect(state.current.relationshipFiles).toBe(true);
    await waitFor(() => expect(within(screen.getByRole('radiogroup', { name: 'Person tabs' })).getByRole('radio', { name: /^Files$/ }).getAttribute('aria-checked')).toBe('true'));
    expect(screen.getByRole('searchbox', { name: 'Filter filename' })).toHaveProperty('value', 'report');
  } finally { releaseProfile(Response.json(saved)); view.unmount(); controller.destroy(); directory.destroy(); state.destroy(); }
});

it.each([
  { binding: 'replaced', participantIDs: [2], expectedTarget: 'cluster:2' },
  { binding: 'retained', participantIDs: [2, 1], expectedTarget: 'cluster:1' },
  { binding: 'removed', participantIDs: [], expectedTarget: null },
])('reconciles a missing bookmarked participant after its saved profile loads with the binding $binding', async ({ participantIDs, expectedTarget }) => {
  let releaseProfile!: (response: Response) => void;
  const pendingProfile = new Promise<Response>(resolve => releaseProfile = resolve);
  const saved = profile(7, 1, participantIDs);
  const client = clientFor({
    '/api/v1/people/7': () => pendingProfile,
    '/api/v1/people/7/profile': () => Response.json(emptyProfile(saved)),
    '/api/v1/people/7/attributes': () => Response.json({ person_id: 7, attributes: [] }),
    '/api/v1/participants/1': () => Response.json({ error: 'participant_not_found' }, { status: 404 }),
    '/api/v1/participants/2': () => Response.json({ id: 2, display_label: 'Synthetic One', identifiers: [], first_at: when, last_at: when, activity_count: 1, file_count: 0, source_counts: [], profile: saved }),
    '/api/v1/participants/2/timeline': () => Response.json({ rows: [{ key: 'message:2', kind: 'email', title: 'Recovered message', occurred_at: when, first_at: when, message_type: 'email', conversation_type: 'email', source_id: 1, source_type: 'gmail', source_identifier: 'owner@example.com', participant_labels: [], participant_ids: [2], attachment_count: 0, attachment_size: 0, message_count: 1, deleted_from_source: false, conversation_id: 2, anchor_message_id: 2, match: {} }], total_count: 1, cache_revision: 'cache-1', search_provenance: {} }),
    '/api/v1/relationships/2/calendar': () => Response.json({ ...emptyCalendar(2026), participant_id: 2, canonical_id: 2 }),
  });
  const directory = new DirectoryController(client), controller = new RelationshipsController(client, () => 'UTC'), state = new ExploreState(null);
  state.commitNavigation({ workspace: 'relationships', directoryPersonID: 7, relationshipTarget: 'cluster:1' });
  await controller.openTarget('cluster:1', {});
  expect(controller.detailMissing).toBe(true);
  const onReplaceNavigation = vi.fn((patch: Parameters<typeof state.replaceCommittedNavigation>[0]) => {
    state.replaceCommittedNavigation(patch);
    void Promise.resolve().then(async () => {
      await view.rerender({ urlState: state.current, target: state.current.relationshipTarget });
      if (patch.relationshipTarget) await controller.openTarget(patch.relationshipTarget, {});
    });
  });
  const view = render(PeopleWorkspace, { props: { client, controller, directory, reviews: new DirectoryReviewController(client), onDuplicatesChanged: vi.fn(), urlState: state.current, target: 'cluster:1', filesOpen: false, predicate: {},
    onNavigate: vi.fn(), onReplaceNavigation, onDraftNavigation: vi.fn(), onShowAllChange: vi.fn(), onFilesToggle: vi.fn(), onFiltersChange: vi.fn() } });
  try {
    await waitFor(() => expect(directory.detailLoading).toBe(true));
    await act(() => releaseProfile(Response.json(saved)));
    await waitFor(() => expect(directory.detailLoading).toBe(false));
    await waitFor(() => expect(state.current.relationshipTarget).toBe(expectedTarget));
    expect(state.current.directoryPersonID).toBe(7);
    expect(await screen.findByRole('heading', { name: 'Synthetic One' })).toBeDefined();
    if (expectedTarget === 'cluster:2') {
      await waitFor(() => expect(controller.detail).toMatchObject({ id: 2 }));
      await fireEvent.click(screen.getByRole('radio', { name: 'Messages' }));
      expect(await within(await screen.findByRole('grid', { name: 'Messages results' })).findByText('Recovered message')).toBeDefined();
      expect(controller.detailMissing).toBe(false);
    } else if (expectedTarget === 'cluster:1') {
      expect(onReplaceNavigation).not.toHaveBeenCalled();
      expect(controller.detailMissing).toBe(true);
    }
  } finally { releaseProfile(Response.json(saved)); view.unmount(); controller.destroy(); directory.destroy(); state.destroy(); }
});

it('routes reconciliation Reload to the directory controller', async () => {
  const client = clientFor({ '/api/v1/people/directory': () => Response.json({ people: [directoryPerson(7, { revision: 2 })] }) });
  const controller = new DirectoryController(client);
  const state = new ExploreState(null);
  state.commitNavigation({ workspace: 'relationships', relationshipSaved: true });
  const relationships = new RelationshipsController(client, () => 'UTC');
  const view = render(PeopleWorkspace, { props: { client, reviews: new DirectoryReviewController(client), onDuplicatesChanged: vi.fn(), directory: controller, controller: relationships, urlState: state.current, target: null, filesOpen: false, predicate: {}, onNavigate: vi.fn(), onReplaceNavigation: vi.fn(), onDraftNavigation: vi.fn(), onShowAllChange: vi.fn(), onFilesToggle: vi.fn(), onFiltersChange: vi.fn() } });
  try {
    await act(async () => {
      await controller.loadFirstPage();
      controller.pageError = 'Directory reconciliation unavailable.';
      controller.pageRecovery = 'reload';
    });
    const reload = vi.spyOn(controller, 'reloadFirstPage');
    await fireEvent.click(await screen.findByRole('button', { name: 'Reload' }));
    await waitFor(() => expect(reload).toHaveBeenCalledOnce());
  } finally { view.unmount(); relationships.destroy(); controller.destroy(); state.destroy(); }
});

it.each([['participant', false], ['second person', false], ['second person', true]] as const)('retains a saved person and its recovery when the %s lookup fails (remount=%s)', async (failure, remount) => {
  let failed = true;
  const saved = profile(failure === 'second person' ? 9 : 7, 1, failure === 'second person' ? [2] : [1]);
  const client = clientFor({
    '/api/v1/people/7': () => failure === 'second person' ? Response.json(profile(7, 1, [1])) : Response.json(saved, { headers: { ETag: `"person-${saved.id}-r1"` } }),
    ...Object.fromEntries([7, 9].flatMap(id => [
      [`/api/v1/people/${id}/profile`, () => Response.json(emptyProfile(profile(id, 1, [id === 9 ? 2 : 1])))],
      [`/api/v1/people/${id}/attributes`, () => Response.json({ person_id: id, attributes: [] })]
    ])),
    '/api/v1/attribute-definitions': () => Response.json({ definitions: [] }),
    '/api/v1/people/9': () => { if (failed) throw new Error('Could not load selected person.'); return Response.json(saved, { headers: { ETag: `"person-${saved.id}-r1"` } }); },
    '/api/v1/participants/1': () => failure === 'participant' && failed ? Response.json({ message: 'Participant unavailable' }, { status: 503 }) : Response.json({ id: 1, display_label: 'Synthetic One', profile: failure === 'second person' ? profile(7, 1, [1]) : saved, identifiers: [], first_at: when, last_at: when, activity_count: 1, file_count: 0, source_counts: [] }),
    '/api/v1/participants/2': () => Response.json({ id: 2, display_label: 'Synthetic Two', profile: saved, identifiers: [], first_at: when, last_at: when, activity_count: 1, file_count: 0, source_counts: [] }),
    '/api/v1/relationships/1/calendar': () => Response.json(emptyCalendar(2026)),
  });
  const directory = new DirectoryController(client); const controller = new RelationshipsController(client, () => 'UTC'); const state = new ExploreState(null);
  state.commitNavigation({ workspace: 'relationships', relationshipTarget: 'cluster:1', directoryPersonID: 7 });
  await controller.openTarget('cluster:1', {});
  const props = { client, reviews: new DirectoryReviewController(client), onDuplicatesChanged: vi.fn(), directory, controller, urlState: state.current, target: 'cluster:1', filesOpen: false, predicate: {}, onNavigate: vi.fn(), onReplaceNavigation: vi.fn(), onDraftNavigation: vi.fn(), onShowAllChange: vi.fn(), onFilesToggle: vi.fn(), onFiltersChange: vi.fn() };
  let view = render(PeopleWorkspace, { props });
  try {
    if (failure === 'second person') {
      await screen.findByRole('heading', { name: 'Synthetic One' });
      if (remount) { state.commitNavigation({ workspace: 'everything' }); view.unmount(); }
      state.commitNavigation({ workspace: 'relationships', directoryPersonID: 9, relationshipTarget: null });
      if (remount) view = render(PeopleWorkspace, { props: { ...props, urlState: state.current, target: null } });
      else await view.rerender({ urlState: state.current, target: null });
    }
    await waitFor(() => expect(directory.detailLoading).toBe(false));
    expect(await screen.findByText(new RegExp(failure === 'second person' ? 'Could not load selected person' : 'Participant unavailable'))).toBeDefined();
    expect(screen.queryByText('Loading person…')).toBeNull();
    if (failure === 'second person') expect(screen.queryByRole('heading', { name: 'Synthetic One' })).toBeNull();
    failed = false;
    await fireEvent.click(screen.getByRole('button', { name: 'Retry' }));
    await waitFor(() => expect(screen.queryByText(/Participant unavailable|Could not load selected person/)).toBeNull());
    if (failure === 'second person') expect(await screen.findByRole('heading', { name: 'Synthetic Two' })).toBeDefined();
    else expect(await screen.findByRole('radio', { name: 'Messages' })).toBeDefined();
  } finally { view.unmount(); controller.destroy(); directory.destroy(); state.destroy(); }
});


it('keeps person B selected when an earlier deletion of person A completes', async () => {
  let finish!: (response: Response) => void;
  const pending = new Promise<Response>(resolve => { finish = resolve; });
  const routes: Record<string, (request: Request) => Response | Promise<Response>> = {};
  for (const id of [7, 9]) {
    routes[`/api/v1/people/${id}`] = request => request.method === 'DELETE' ? pending : Response.json(profile(id, 1, []), { headers: { ETag: `"person-${id}-r1"` } });
    routes[`/api/v1/people/${id}/profile`] = () => Response.json({ person: profile(id, 1, []), names: [], addresses: [], dates: [], categories: [], media: [], contact_points: [] }, { headers: { ETag: `"person-${id}-r1"` } });
  }
  const client = clientFor(routes); const controller = new RelationshipsController(client, () => 'UTC'); const directory = new DirectoryController(client, undefined, () => void controller.loadList({})); const state = new ExploreState(null);
  state.commitNavigation({ workspace: 'relationships', directoryPersonID: 7 });
  const onNavigate = vi.fn(), onDuplicatesChanged = vi.fn();
  const view = render(PeopleWorkspace, { props: { client, reviews: new DirectoryReviewController(client), onDuplicatesChanged, directory, controller, urlState: state.current, target: null, filesOpen: false, predicate: {}, onNavigate, onReplaceNavigation: vi.fn(), onDraftNavigation: vi.fn(), onShowAllChange: vi.fn(), onFilesToggle: vi.fn(), onFiltersChange: vi.fn() } });
  try {
    await fireEvent.click(await screen.findByRole('button', { name: 'More actions' }));
    await fireEvent.click(screen.getByRole('menuitem', { name: 'Delete…' }));
    const deletion = vi.spyOn(directory.profile!, 'deletePerson');
    await fireEvent.click(screen.getByRole('button', { name: 'Delete' }));
    await waitFor(() => expect(directory.profile?.mutationPending).toBe(true));
    state.commitNavigation({ directoryPersonID: 9 });
    await view.rerender({ urlState: state.current });
    await screen.findByRole('heading', { name: 'Synthetic Two' });
    await act(async () => { finish(new Response(null, { status: 204 })); await deletion.mock.results[0]!.value; });
    expect(onNavigate).not.toHaveBeenCalled();
  } finally { view.unmount(); controller.destroy(); directory.destroy(); state.destroy(); }
});

it.each([false, true])('refreshes duplicates and navigation after source binding changes: saved=%s', async savedEntry => {
  let split = false;
  const saved = () => profile(7, split ? 5 : 4, savedEntry ? (split ? [2] : [1, 2]) : (split ? [] : [1]));
  const client = clientFor({
    '/api/v1/people/9': () => Response.json(profile(9, 1, [1]), { headers: { ETag: '"person-9-r1"' } }),
    '/api/v1/people/9/profile/history': () => Response.json({ ...emptyProfile(profile(9, 1, [1])), observations: [] }),
    '/api/v1/people/7': () => Response.json(saved(), { headers: { ETag: `"person-7-r${saved().revision}"` } }),
    '/api/v1/people/7/profile': () => Response.json(emptyProfile(saved()), { headers: { ETag: `"person-7-r${saved().revision}"` } }),
    '/api/v1/people/7/profile/history': () => Response.json({ ...emptyProfile(saved()), observations: [] }),
    '/api/v1/people/7/brief-enrollment': () => Response.json({ person_id: 7, enrolled: !split, enabled_at: split ? null : when, actor: 'api' }),
    '/api/v1/people/7/brief': () => Response.json({ error: 'person_brief_not_found', message: 'Person brief not found' }, { status: 404 }),
    '/api/v1/participants/1': () => Response.json({ id: 1, display_label: 'Synthetic One', profile: split ? profile(9, 1, [1]) : saved(), identifiers: [], first_at: when, last_at: when, activity_count: 1, file_count: 0, source_counts: [] }),
    '/api/v1/relationships/1/calendar': () => Response.json(emptyCalendar(2026)),
  });
  const directory = new DirectoryController(client); const controller = new RelationshipsController(client, () => 'UTC'); const state = new ExploreState(null);
  state.commitNavigation({ workspace: 'relationships', directoryPersonID: savedEntry ? 7 : null, relationshipTarget: 'cluster:1' });
  await controller.openTarget('cluster:1', {});
  const onDuplicatesChanged = vi.fn();
  const view = render(PeopleWorkspace, { props: { client, reviews: new DirectoryReviewController(client), onDuplicatesChanged, directory, controller, urlState: state.current, target: 'cluster:1', filesOpen: false, predicate: {}, onNavigate: vi.fn(), onOpenDirectoryPerson: id => { state.commitNavigation({ directoryPersonID: id, relationshipTarget: null }); void view.rerender({ urlState: state.current, target: null }); }, onReplaceNavigation: patch => { state.replaceCommittedNavigation(patch); void Promise.resolve().then(() => view.rerender({ urlState: state.current, target: state.current.relationshipTarget })); }, onDraftNavigation: vi.fn(), onShowAllChange: vi.fn(), onFilesToggle: vi.fn(), onFiltersChange: vi.fn() } });
  try {
    await fireEvent.click(await screen.findByRole('radio', { name: 'Details' }));
    const enrollment = await screen.findByRole('switch', { name: 'Write briefs for this person' }) as HTMLInputElement;
    await waitFor(() => expect(enrollment.checked).toBe(true));
    await act(async () => { split = true; await personPageCallbacks.split!({ sourcePersonID: 7, newPersonID: 9 }); });
    await waitFor(() => expect(onDuplicatesChanged).toHaveBeenCalled());
    await waitFor(() => expect(state.current.relationshipTarget).toBe(savedEntry ? 'cluster:2' : null));
    await waitFor(() => expect((screen.getByLabelText('Write briefs for this person') as HTMLInputElement).checked).toBe(false));
    if (savedEntry) {
      await act(() => personPageCallbacks.open!(9));
      expect(state.current.directoryPersonID).toBe(9);
    }
  } finally { view.unmount(); controller.destroy(); directory.destroy(); state.destroy(); }
});

it('leaving People aborts its pending Save', async () => {
  let pending: Request | undefined;
  const client = createAPIClient(async input => {
    const request = input instanceof Request ? input : new Request(input); const path = new URL(request.url).pathname;
    if (path === '/api/v1/people' && request.method === 'POST') { pending = request; return new Promise<Response>(resolve => request.signal.addEventListener('abort', () => resolve(Response.json({ id: 42, revision: 1 }, { status: 201 })), { once: true })); }
    if (path === '/api/v1/participants/11') return Response.json({ id: 11, display_label: 'Synthetic Candidate', identifiers: [], activity_count: 1, file_count: 0, source_counts: [], first_at: '2026-07-19T10:00:00Z', last_at: '2026-07-19T10:00:00Z' });
    return meetingFixtureResponse(path) ?? Response.json({ rows: [] });
  });
  const state = new ExploreState(null); const controller = new RelationshipsController(client, () => 'UTC'); const directory = new DirectoryController(client);
  onTestFinished(() => { controller.destroy(); directory.destroy(); state.destroy(); });
  state.commitNavigation({ workspace: 'relationships', relationshipTarget: 'cluster:11' });
  await controller.openTarget('cluster:11', {});
  const view = render(PeopleWorkspace, { props: { client, controller, directory, reviews: new DirectoryReviewController(client), onDuplicatesChanged: vi.fn(), urlState: state.current, target: 'cluster:11', filesOpen: false, predicate: {}, onNavigate: vi.fn(), onReplaceNavigation: vi.fn(), onDraftNavigation: vi.fn(), onShowAllChange: vi.fn(), onFilesToggle: vi.fn(), onFiltersChange: vi.fn() } });
  try {
    await fireEvent.click(await screen.findByRole('button', { name: 'Save' }));
    await waitFor(() => expect(pending).toBeDefined());
  } finally { view.unmount(); }
  expect(pending!.signal.aborted).toBe(true);
});

it('keeps bulk progress when a later link fails', async () => {
  let writes = 0;
  const client = clientFor({
    '/api/v1/relationships': () => Response.json({ rows: ['Alice Example', 'Bob Example', 'Cara Example'].map((display_label, index) => ({ canonical_id: index + 1, display_label, last_at: when, member_ids: [index + 1], score: 2, signals: { sent_count: 3, received_from_them: 1, modalities: 2, sent_to_them: 1, meetings_together: 0, meeting_count: 0, last_interaction_at: when } })) }),
    '/api/v1/identity/links': () => ++writes === 1 ? Response.json({ identity_revision: 2, cache_state: 'ready' }) : Response.json({ error: 'internal_error', message: 'Cara link failed' }, { status: 500 }),
  });
  const controller = new RelationshipsController(client, () => 'UTC'), directory = new DirectoryController(client), state = new ExploreState(null);
  const view = render(PeopleWorkspace, { props: { client, controller, directory, reviews: new DirectoryReviewController(client), onDuplicatesChanged: vi.fn(), urlState: state.current, target: null, filesOpen: false, predicate: {}, onNavigate: vi.fn(), onReplaceNavigation: vi.fn(), onDraftNavigation: vi.fn(), onShowAllChange: vi.fn(), onFilesToggle: vi.fn(), onFiltersChange: vi.fn() } });
  try {
    for (const name of ['Alice Example', 'Bob Example', 'Cara Example']) await fireEvent.click(await screen.findByRole('checkbox', { name: `Select ${name}` }));
    await fireEvent.click(screen.getByRole('button', { name: 'Merge' }));
    await waitFor(() => expect(screen.getByRole('status').textContent).toContain('1 of 2 linked.'));
    expect(screen.getByRole('status').textContent).toContain('Cara link failed');
    expect(writes).toBe(2);
  } finally { view.unmount(); controller.destroy(); directory.destroy(); state.destroy(); }
});

it.each(['remount', 'restoration epoch'])('refreshes retained Saved rows after %s', async entry => {
  let synced = false;
  const client = clientFor({ '/api/v1/people/directory': () => Response.json({ people: [directoryPerson(7, { display_name: synced ? 'After sync' : 'Before sync' })] }) });
  const state = new ExploreState(null);
  state.commitNavigation({ workspace: 'relationships', relationshipSaved: true });
  const directory = new DirectoryController(client), controller = new RelationshipsController(client, () => 'UTC');
  const props = { client, controller, directory, reviews: new DirectoryReviewController(client), onDuplicatesChanged: vi.fn(), urlState: state.current, target: null, filesOpen: false, predicate: {}, onNavigate: vi.fn(), onReplaceNavigation: vi.fn(), onDraftNavigation: vi.fn(), onShowAllChange: vi.fn(), onFilesToggle: vi.fn(), onFiltersChange: vi.fn() };
  let view = render(PeopleWorkspace, { props });
  try {
    await within(await screen.findByRole('grid', { name: 'People results' })).findByText('Before sync');
    if (entry === 'remount') view.unmount();
    synced = true;
    if (entry === 'remount') view = render(PeopleWorkspace, { props });
    else await view.rerender({ ...props, urlState: { ...state.current }, restorationEpoch: 1 });
    const grid = await screen.findByRole('grid', { name: 'People results' });
    await within(grid).findByText('After sync');
    expect(within(grid).queryByText('Before sync')).toBeNull();
  } finally { view.unmount(); directory.destroy(); controller.destroy(); state.destroy(); }
});

it('keeps the survivor choice open after promoting the observed person during Merge', async () => {
  let promoted = false;
  let finishHydration!: () => void;
  const hydration = new Promise<void>(resolve => { finishHydration = resolve; });
  let createdReads = 0;
  const hydrationStarted = vi.fn();
  const saved = profile(7, 4, []), created = profile(9, 1, [1]);
  const client = clientFor({
    '/api/v1/participants/1': () => Response.json({ id: 1, display_label: 'Observed One', identifiers: [], activity_count: 1, file_count: 0, first_at: when, last_at: when, source_counts: [], ...(promoted ? { profile: created } : {}) }),
    '/api/v1/people/directory': () => Response.json({ people: [directoryPerson(7)] }),
    '/api/v1/participants/search': () => Response.json({ rows: [] }),
    '/api/v1/people': async request => { expect(await request.json()).toEqual({ participant_id: 1 }); promoted = true; return Response.json(created); },
    '/api/v1/people/7': () => Response.json(saved, { headers: { ETag: '"person-7-r4"' } }),
    '/api/v1/people/9': async () => {
      if (++createdReads === 1) return Response.json(created, { headers: { ETag: '"person-9-r1"' } });
      hydrationStarted();
      await hydration;
      return Response.json(created, { headers: { ETag: '"person-9-r1"' } });
    },
  });
  const controller = new RelationshipsController(client, () => 'UTC'), directory = new DirectoryController(client), state = new ExploreState(null);
  state.commitNavigation({ workspace: 'relationships', relationshipTarget: 'cluster:1' });
  await controller.openTarget('cluster:1', {});
  const view = render(PeopleWorkspace, { props: { client, controller, directory, reviews: new DirectoryReviewController(client), onDuplicatesChanged: vi.fn(), urlState: state.current, target: 'cluster:1', filesOpen: false, predicate: {}, onNavigate: vi.fn(), onReplaceNavigation: vi.fn(), onDraftNavigation: vi.fn(), onShowAllChange: vi.fn(), onFilesToggle: vi.fn(), onFiltersChange: vi.fn() } });
  try {
    await fireEvent.click(await screen.findByRole('button', { name: 'Merge with…' }));
    await fireEvent.input(await openTypeahead('Search people'), { target: { value: 'Synthetic' } });
    await fireEvent.mouseDown(await screen.findByRole('option', { name: /Synthetic One/ }));
    await fireEvent.click(screen.getByRole('button', { name: 'Merge' }));
    await waitFor(() => expect(hydrationStarted).toHaveBeenCalled());
    await act(async () => finishHydration());
    await waitFor(() => expect(directory.detailLoading).toBe(false));
    expect(await screen.findByRole('dialog', { name: 'Resolve person merge' })).toBeDefined();
  } finally { view.unmount(); controller.destroy(); directory.destroy(); state.destroy(); }
});

it('Escape dismisses bulk Delete while retaining the selected saved person', async () => {
  const client = clientFor({
    '/api/v1/people/directory': () => Response.json({ people: [directoryPerson(7)] }),
    '/api/v1/people/7': () => Response.json(profile(7, 4, []), { headers: { ETag: '"person-7-r4"' } }),
  });
  const controller = new RelationshipsController(client, () => 'UTC'), directory = new DirectoryController(client), state = new ExploreState(null);
  state.commitNavigation({ workspace: 'relationships', relationshipSaved: true, directoryPersonID: 7 });
  const view = render(PeopleWorkspace, { props: { client, controller, directory, reviews: new DirectoryReviewController(client), onDuplicatesChanged: vi.fn(), urlState: state.current, target: null, filesOpen: false, predicate: {}, onNavigate: patch => { state.commitNavigation(patch); void view.rerender({ urlState: state.current }); }, onReplaceNavigation: vi.fn(), onDraftNavigation: vi.fn(), onShowAllChange: vi.fn(), onFilesToggle: vi.fn(), onFiltersChange: vi.fn() } });
  try {
    await screen.findByRole('heading', { name: 'Synthetic One' });
    await fireEvent.click(await screen.findByRole('checkbox', { name: 'Select Synthetic One' }));
    await fireEvent.click(screen.getByRole('button', { name: 'Delete' }));
    const confirm = await screen.findByRole('button', { name: 'Confirm delete' });
    confirm.focus();
    await fireEvent.keyDown(document.activeElement!, { key: 'Escape' });
    expect.soft(state.current.directoryPersonID).toBe(7);
    expect.soft(screen.queryByRole('heading', { name: 'Synthetic One' })).not.toBeNull();
    await waitFor(() => expect(screen.queryByRole('dialog', { name: 'Delete people' })).toBeNull());
  } finally { view.unmount(); controller.destroy(); directory.destroy(); state.destroy(); }
});

it.each(['Synthetic One', ''])('identifies a failed bulk deletion with display name %j', async displayName => {
  const deletes: Request[] = [];
  const client = clientFor({
    '/api/v1/people/directory': () => Response.json({ people: [directoryPerson(7, { display_name: displayName })] }),
    '/api/v1/people/7': request => { deletes.push(request); throw new Error('Connection lost'); },
  });
  const controller = new RelationshipsController(client, () => 'UTC'), directory = new DirectoryController(client), state = new ExploreState(null);
  const reviews = new DirectoryReviewController(client);
  state.commitNavigation({ workspace: 'relationships', relationshipSaved: true });
  const view = render(PeopleWorkspace, { props: { client, controller, directory, reviews, onDuplicatesChanged: vi.fn(), urlState: state.current, target: null, filesOpen: false, predicate: {}, onNavigate: vi.fn(), onReplaceNavigation: vi.fn(), onDraftNavigation: vi.fn(), onShowAllChange: vi.fn(), onFilesToggle: vi.fn(), onFiltersChange: vi.fn() } });
  try {
    await fireEvent.click(await screen.findByRole('checkbox', { name: `Select ${displayName || 'Person 7'}` }));
    await fireEvent.click(screen.getByRole('button', { name: 'Delete' }));
    const dialog = await screen.findByRole('dialog', { name: 'Delete people' });
    await fireEvent.click(within(dialog).getByRole('button', { name: 'Confirm delete' }));
    expect(await screen.findByText(`0 deleted. ${displayName || 'Person 7'}: Connection lost`)).toBeDefined();
    expect(deletes).toHaveLength(1);
    expect(deletes[0]!.method).toBe('DELETE');
    expect(deletes[0]!.headers.get('If-Match')).toBe('"person-7-r4"');
  } finally { view.unmount(); reviews.destroy(); controller.destroy(); directory.destroy(); state.destroy(); }
});

it('refreshes duplicates after Details unlink and deletion of only loaded saved profiles', async () => {
  const saved = profile(9, 2, [1, 2]);
  let unlinked = false;
  const deletes: number[] = [];
  const onDuplicatesChanged = vi.fn();
  const client = clientFor({
    '/api/v1/people/directory': request => Response.json({ people: [directoryPerson(new URL(request.url).searchParams.has('cursor') ? 9 : 7)], ...(new URL(request.url).searchParams.has('cursor') ? {} : { next_cursor: 'second' }) }),
    '/api/v1/people/7': request => { expect(request.method).toBe('DELETE'); deletes.push(7); return new Response(null, { status: 204 }); },
    '/api/v1/people/9': request => { if (request.method === 'DELETE') { deletes.push(9); return new Response(null, { status: 204 }); } return Response.json(saved, { headers: { ETag: '"person-9-r2"' } }); },
    '/api/v1/people/9/profile': () => Response.json(emptyProfile(saved), { headers: { ETag: '"person-9-r2"' } }),
    '/api/v1/participants/1': () => Response.json({ id: 1, display_label: 'Synthetic Two', profile: saved, identifiers: [{ participant_id: 2, type: 'email', value: 'other@example.com', is_primary: false, provenance: 'participant_identifiers' }], cluster: { member_ids: [1, 2], members: [], edges: unlinked ? [] : [{ participant_a: 1, participant_b: 2 }] }, first_at: when, last_at: when, activity_count: 1, file_count: 0, source_counts: [] }),
    '/api/v1/relationships/1/calendar': async request => Response.json(emptyCalendar((await request.json()).year)),
    '/api/v1/identity/unlinks': async request => { expect(await request.json()).toEqual({ participant_a: 1, participant_b: 2 }); unlinked = true; return Response.json({ identity_revision: 2, cache_state: 'ready' }); },
  });
  const directory = new DirectoryController(client), controller = new RelationshipsController(client, () => 'UTC'), state = new ExploreState(null);
  state.commitNavigation({ workspace: 'relationships', relationshipSaved: true });
  const navigate = (patch: Parameters<typeof state.commitNavigation>[0]) => { state.commitNavigation(patch); void view.rerender({ urlState: state.current, target: state.current.relationshipTarget }); if (patch.relationshipTarget) void controller.openTarget(patch.relationshipTarget, {}); };
  const view = render(PeopleWorkspace, { props: { client, controller, directory, reviews: new DirectoryReviewController(client), onDuplicatesChanged, urlState: state.current, target: null, filesOpen: false, predicate: {}, onNavigate: navigate, onReplaceNavigation: navigate, onDraftNavigation: vi.fn(), onShowAllChange: vi.fn(), onFilesToggle: vi.fn(), onFiltersChange: vi.fn() } });
  try {
    await screen.findByRole('checkbox', { name: 'Select Synthetic One' });
    await directory.loadNextPage();
    await fireEvent.click(within(screen.getByRole('grid', { name: 'People results' })).getByText('Synthetic Two'));
    await fireEvent.click(await screen.findByRole('radio', { name: 'Details' }));
    await fireEvent.click(await screen.findByRole('checkbox', { name: 'Select Synthetic Two' }));
    expect(screen.getByRole('button', { name: 'Delete' })).toBeDefined();
    await fireEvent.click(await screen.findByRole('button', { name: 'Unlink other@example.com' }));
    await fireEvent.click(within(screen.getByRole('group', { name: 'Confirm unlinking other@example.com' })).getByRole('button', { name: 'Unlink' }));
    await waitFor(() => expect(unlinked).toBe(true));
    await waitFor(() => expect(directory.rows.map(row => row.id)).toEqual([7]));
    expect(onDuplicatesChanged).toHaveBeenCalledOnce();
    expect(screen.queryByRole('button', { name: 'Delete' })).toBeNull();
    expect(deletes).toEqual([]);
    expect(screen.getByRole('button', { name: 'Clear selection' })).toBeDefined();
    await fireEvent.click(screen.getByRole('checkbox', { name: 'Select Synthetic One' }));
    await fireEvent.click(screen.getByRole('button', { name: 'Delete' }));
    const dialog = await screen.findByRole('dialog', { name: 'Delete people' });
    expect(dialog.textContent).toContain('This permanently deletes 1 saved profiles');
    await fireEvent.click(within(dialog).getByRole('button', { name: 'Confirm delete' }));
    await waitFor(() => expect(deletes).toEqual([7]));
    await waitFor(() => expect(onDuplicatesChanged).toHaveBeenCalledTimes(2));
  } finally { view.unmount(); directory.destroy(); controller.destroy(); state.destroy(); }
});

it.each([true, false])('keeps the reopened People selection when an earlier merge refresh finishes, Saved=%s', async saved => {
  let merged = false, refreshStarted = false;
  let finishRefresh!: () => void;
  const pending = new Promise<void>(resolve => { finishRefresh = resolve; });
  const one = profile(7, 4, []), two = profile(9, 2, []), unrelated = profile(42, 1, [], 'Unrelated person');
  const survivor = profile(7, 5, []);
  const client = clientFor({
    '/api/v1/people/directory': async request => {
      if (merged && !refreshStarted) {
        refreshStarted = true;
        await new Promise<void>((resolve, reject) => {
          request.signal.addEventListener('abort', () => reject(new DOMException('Aborted', 'AbortError')), { once: true });
          void pending.then(resolve);
        });
      }
      return Response.json({ people: [directoryPerson(7, { revision: merged ? 5 : 4 }), ...(!merged ? [directoryPerson(9)] : []), directoryPerson(42, { display_name: unrelated.display_name })] });
    },
    '/api/v1/people/7': () => Response.json(merged ? survivor : one, { headers: { ETag: merged ? '"person-7-r5"' : '"person-7-r4"' } }),
    '/api/v1/people/9': () => Response.json(two, { headers: { ETag: '"person-9-r2"' } }),
    '/api/v1/people/42': () => Response.json(unrelated, { headers: { ETag: '"person-42-r1"' } }),
    '/api/v1/people/7/merge': () => { merged = true; return Response.json(mergeResult(survivor), { headers: { ETag: '"person-7-r5"' } }); },
  });
  const controller = new RelationshipsController(client, () => 'UTC'), directory = new DirectoryController(client), state = new ExploreState(null);
  state.commitNavigation({ workspace: 'relationships', relationshipSaved: saved, directoryPersonID: 7 });
  const refresh = vi.spyOn(directory, 'reloadFirstPage');
  const props = () => ({ client, controller, directory, reviews: new DirectoryReviewController(client), onDuplicatesChanged: vi.fn(), urlState: state.current, target: null, filesOpen: false, predicate: {}, onNavigate: vi.fn(), onReplaceNavigation: vi.fn(), onDraftNavigation: vi.fn(), onShowAllChange: vi.fn(), onFilesToggle: vi.fn(), onFiltersChange: vi.fn(), onOpenDirectoryPerson: vi.fn() });
  let view = render(PeopleWorkspace, { props: props() });
  try {
    await fireEvent.click(await screen.findByRole('button', { name: 'Merge with…' }));
    await fireEvent.input(await openTypeahead('Search people'), { target: { value: 'Synthetic' } });
    await fireEvent.mouseDown(await screen.findByRole('option', { name: /Synthetic Two/ }));
    await fireEvent.click(screen.getByRole('button', { name: 'Merge' }));
    await fireEvent.click(await screen.findByRole('radio', { name: 'Synthetic One (Person 7)' }));
    await fireEvent.click(screen.getByRole('checkbox', { name: /I understand this consolidates both profiles/ }));
    await fireEvent.click(screen.getByRole('button', { name: 'Merge into selected survivor' }));
    await waitFor(() => expect(refreshStarted).toBe(true));
    const oldRefresh = refresh.mock.results.at(-1)!.value;
    view.unmount();
    state.commitNavigation({ workspace: 'sources' });
    state.commitNavigation({ workspace: 'relationships', relationshipSaved: saved, directoryPersonID: 7 });
    view = render(PeopleWorkspace, { props: props() });
    await screen.findByRole('heading', { name: 'Synthetic One' });
    state.commitNavigation({ directoryPersonID: 42 });
    await view.rerender({ urlState: state.current });
    await screen.findByRole('heading', { name: 'Unrelated person' });
    await act(async () => { finishRefresh(); await oldRefresh; });
    expect(directory.selectedPersonID).toBe(42);
    expect(state.current.directoryPersonID).toBe(42);
    expect(screen.getByRole('heading', { name: 'Unrelated person' })).toBeDefined();
    expect(screen.queryByText('Loading person…')).toBeNull();
    expect(directory.rows.find(person => person.id === 7)?.revision).toBe(5);
  } finally { finishRefresh(); view.unmount(); controller.destroy(); directory.destroy(); state.destroy(); }
});

it('refreshes linked identities after a pending attribute save fails and keeps its draft and conflict', async () => {
  let linked = false;
  let attributeRequest: Request | undefined;
  let releaseSave!: (response: Response) => void;
  const saving = new Promise<Response>(resolve => { releaseSave = resolve; });
  const links: unknown[] = [];
  const person = () => ({ id: 7, revision: linked ? 2 : 1, display_name: 'Saved Person', participant_ids: linked ? [1, 2] : [1], vcard_uid: 'saved-7', created_at: when, updated_at: when });
  const definition = { id: 8, universal_id: '00000000-0000-4000-8000-000000000008', slug: 'location', label: 'Location', value_type: 'text', field_type: 'text', cardinality: 'single', object_type: 'person', ownership: 'user', display_order: 1, is_active: true, api_mutable: true, ui_editable: true, ui_creatable: true, is_sensitive: false, revision: 1 };
  const client = createAPIClient(async input => {
    const request = input as Request;
    const path = new URL(request.url).pathname;
    if (path === '/api/v1/identity/links') { links.push(await request.json()); linked = true; return Response.json({ identity_revision: 2, cache_state: 'ready' }); }
    if (path === '/api/v1/people/directory') return Response.json({ people: [] });
    if (path === '/api/v1/participants/search') return Response.json({ rows: [{ id: 2, display_label: 'Bob Example', identifiers: [], activity_count: 1, file_count: 0, source_counts: [], first_at: when, last_at: when }], total_count: 1, cache_revision: 'cache-1', search_provenance: {} });
    if (path === '/api/v1/participants/1') return Response.json({ id: 1, display_label: 'Saved Person', identifiers: [], profile: person(), first_at: when, last_at: when, activity_count: 1, file_count: 0, source_counts: [] });
    if (path === '/api/v1/people/7') return Response.json(person(), { headers: { ETag: `"person-7-r${person().revision}"` } });
    if (path.endsWith('/profile')) return Response.json(emptyProfile(person()), { headers: { ETag: `"person-7-r${person().revision}"` } });
    if (path.endsWith('/attributes/location') && request.method === 'PUT') { attributeRequest = request; return saving; }
    if (path.endsWith('/attributes')) return Response.json({ person_id: 7, attributes: [] });
    if (path.endsWith('/attribute-definitions')) return Response.json({ definitions: [definition] });
    if (path.endsWith('/contact-state')) return Response.json({ person_id: 7, cadence_status: 'unknown', interaction_count: linked ? 2 : 1, computed_at: when, stale: false });
    if (path.endsWith('/employments')) return Response.json({ employments: [] });
    if (path.endsWith('/relationships')) return Response.json({ relationships: [] });
    if (path.endsWith('/network')) return Response.json({ root_person_id: 7, depth: 1, nodes: [], edges: [], truncated: false });
    if (path.endsWith('/calendar')) return Response.json(emptyCalendar(2026));
    if (path === '/api/v1/meetings/actions') return Response.json(meetingActions({ rows: [meetingAction({ action: { ordinal: 0, locator: 'action:0', origin: 'source', title: linked ? 'Linked follow-up' : 'Original follow-up', status: 'pending' } })] }));
    return meetingFixtureResponse(path) ?? Response.json({ rows: [], total_count: 0, cache_revision: 'cache-1', search_provenance: {} });
  });
  const directory = new DirectoryController(client), controller = new RelationshipsController(client, () => 'UTC');
  await directory.loadSelection(7);
  await controller.openTarget('cluster:1', {});
  const refresh = vi.spyOn(directory, 'refreshSelectedPerson');
  const state = new ExploreState(null);
  state.commitNavigation({ workspace: 'relationships', relationshipTarget: 'cluster:1', directoryPersonID: 7 });
  const view = render(PeopleWorkspace, { props: { client, directory, controller, reviews: new DirectoryReviewController(client), onDuplicatesChanged: vi.fn(), urlState: state.current, target: 'cluster:1', filesOpen: false, predicate: {}, onNavigate: vi.fn(), onReplaceNavigation: vi.fn(), onDraftNavigation: vi.fn(), onShowAllChange: vi.fn(), onFilesToggle: vi.fn(), onFiltersChange: vi.fn() } });
  try {
    await fireEvent.click(screen.getByRole('radio', { name: 'Details' }));
    await screen.findByText('Original follow-up');
    await screen.findByText('1 interaction');
    await fireEvent.click(screen.getByRole('button', { name: 'More fields' }));
    await fireEvent.click(await screen.findByRole('menuitem', { name: 'Location' }));
    await fireEvent.input(screen.getByRole('textbox', { name: 'Location' }), { target: { value: 'Example City' } });
    await fireEvent.click(screen.getByRole('button', { name: 'Save' }));
    await waitFor(() => expect(attributeRequest).toBeDefined());
    await fireEvent.click(screen.getByRole('button', { name: 'Merge with…' }));
    await fireEvent.input(await openTypeahead('Search people'), { target: { value: 'Bob' } });
    await fireEvent.mouseDown(await screen.findByRole('option', { name: /Bob Example/ }));
    await fireEvent.click(screen.getByRole('button', { name: 'Merge' }));
    await waitFor(() => expect(links).toEqual([{ participant_a: 1, participant_b: 2 }]));
    await waitFor(() => expect(refresh).toHaveBeenCalledOnce());
    expect(directory.profile!.mutationPending).toBe(true);
    releaseSave(Response.json({ error: 'attribute_value_conflict', message: 'Location changed elsewhere', current_value_id: 99 }, { status: 409 }));
    await refresh.mock.results[0]!.value;
    expect(await screen.findByText('Linked follow-up')).toBeDefined();
    expect(await screen.findByText('2 interactions')).toBeDefined();
    expect(directory.profile!.person!.participant_ids).toEqual([1, 2]);
    expect(screen.getByRole('textbox', { name: 'Location' })).toHaveProperty('value', 'Example City');
    expect(directory.profile!.draft).toMatchObject({ kind: 'setAttribute', slug: 'location', body: { value: { type: 'text', text: 'Example City' } } });
    expect(directory.profile!.conflict).toMatchObject({ code: 'attribute_conflict', message: 'Location changed elsewhere', currentValueID: 99 });
    expect(screen.getByRole('button', { name: 'Reload' })).toBeDefined();
  } finally {
    releaseSave(Response.json({ error: 'unavailable' }, { status: 503 }));
    view.unmount(); controller.destroy(); directory.destroy(); state.destroy();
  }
});

it('offers to retry a failed people cache build', async () => {
  let builds = 0;
  const client = clientFor({
    '/api/v1/relationships': () => Response.json({ error: 'analytical_cache_unavailable', readiness: 'absent', recovery_action: 'Run msgvault build-cache --full-rebuild and retry', message: 'The committed analytical cache is unavailable' }, { status: 503 }),
    '/api/v1/cli/build-cache': request => {
      builds++;
      expect(new URL(request.url).searchParams.get('full_rebuild')).toBe('true');
      return new Response('');
    },
  });
  const controller = new RelationshipsController(client, () => 'UTC'); const directory = new DirectoryController(client); const state = new ExploreState(null);
  const view = render(PeopleWorkspace, { props: { client, controller, directory, reviews: new DirectoryReviewController(client), onDuplicatesChanged: vi.fn(), urlState: state.current, target: null, filesOpen: false, predicate: {}, onNavigate: vi.fn(), onReplaceNavigation: vi.fn(), onDraftNavigation: vi.fn(), onShowAllChange: vi.fn(), onFilesToggle: vi.fn(), onFiltersChange: vi.fn() } });
  try {
    await fireEvent.click(await screen.findByRole('button', { name: 'Build the people list' }));
    await screen.findByText('The operation did not complete.');
    await fireEvent.click(screen.getByRole('button', { name: 'Retry' }));
    await waitFor(() => expect(builds).toBe(2));
  } finally { view.unmount(); controller.destroy(); directory.destroy(); state.destroy(); }
});

it('keeps an in-flight cache build across People remounts', async () => {
  let release!: (response: Response) => void;
  const client = clientFor({
    '/api/v1/relationships': () => Response.json({ error: 'analytical_cache_unavailable', readiness: 'absent', recovery_action: 'Run msgvault build-cache --full-rebuild and retry', message: 'The committed analytical cache is unavailable' }, { status: 503 }),
    '/api/v1/cli/build-cache': () => new Promise(resolve => { release = resolve; }),
  });
  const controller = new RelationshipsController(client, () => 'UTC'); const directory = new DirectoryController(client); const state = new ExploreState(null);
  const props = { client, controller, directory, reviews: new DirectoryReviewController(client), onDuplicatesChanged: vi.fn(), urlState: state.current, target: null, filesOpen: false, predicate: {}, onNavigate: vi.fn(), onReplaceNavigation: vi.fn(), onDraftNavigation: vi.fn(), onShowAllChange: vi.fn(), onFilesToggle: vi.fn(), onFiltersChange: vi.fn() };
  let view = render(PeopleWorkspace, { props });
  try {
    await fireEvent.click(await screen.findByRole('button', { name: 'Build the people list' }));
    view.unmount();
    view = render(PeopleWorkspace, { props });
    await screen.findByText('Preparing the people list…');
    expect(screen.queryByRole('button', { name: 'Build the people list' })).toBeNull();
    release(new Response('{"type":"complete"}\n'));
    await waitFor(() => expect(controller.buildingCache).toBe(false));
  } finally { view.unmount(); controller.destroy(); directory.destroy(); state.destroy(); }
});

it('renders only real saved cadence and clears selection when its filter changes', async () => {
  const client = clientFor({ '/api/v1/relationships': () => Response.json({ rows: [
    { canonical_id: 1, display_label: 'Saved Example', person_id: 91, signals: { sent_count: 3 }, cadence: { frequency_days: 17, status: 'unknown', stale: true } },
    { canonical_id: 2, display_label: 'Unsaved Example', signals: { sent_count: 1 } },
  ] }) });
  const controller = new RelationshipsController(client, () => 'UTC'), directory = new DirectoryController(client), state = new ExploreState(null);
  const view = render(PeopleWorkspace, { props: { client, controller, directory, reviews: new DirectoryReviewController(client), onDuplicatesChanged: vi.fn(), urlState: state.current, target: null, filesOpen: false, predicate: {}, onNavigate: vi.fn(), onReplaceNavigation: vi.fn(), onDraftNavigation: vi.fn(), onShowAllChange: vi.fn(), onFilesToggle: vi.fn(), onFiltersChange: vi.fn() } });
  try {
    expect(await screen.findByText('Every 17 days · Due date updating')).toBeDefined();
    const savedRow = screen.getByRole('row', { name: /Saved Example/ });
    expect(within(savedRow).getByRole('img', { name: 'Saved' })).toBeDefined();
    expect(within(screen.getByRole('row', { name: /Unsaved Example/ })).queryByText('No list')).toBeNull();
    await fireEvent.click(within(savedRow).getByRole('checkbox', { name: 'Select Saved Example' }));
    expect(screen.getByText('1 selected')).toBeDefined();
    await view.rerender({ urlState: { ...state.current, relationshipCadence: 'overdue' } });
    await waitFor(() => expect(screen.queryByText('1 selected')).toBeNull());
    await view.rerender({ urlState: { ...state.current, relationshipCadence: 'due', relationshipDueWithinDays: 0 } });
    expect((screen.getByRole('spinbutton', { name: 'Due within days' }) as HTMLInputElement).value).toBe('0');
  } finally { view.unmount(); controller.destroy(); directory.destroy(); state.destroy(); }
});

it.each([
  { identityQuery: 'Example' }, { relationshipSort: 'name' as const },
  { relationshipSaved: true }, { directoryCategory: 'work' }, { relationshipFacet: 'domains' as const },
])('keeps cadence clearable and suppresses incompatible loads: %j', async patch => {
  const client = clientFor({});
  const controller = new RelationshipsController(client, () => 'UTC'), directory = new DirectoryController(client), state = new ExploreState(null);
  const load = vi.spyOn(controller, 'loadList'), directoryLoad = vi.spyOn(directory, 'applyURLState'), onNavigate = vi.fn();
  const view = render(PeopleWorkspace, { props: { client, controller, directory, reviews: new DirectoryReviewController(client), onDuplicatesChanged: vi.fn(), urlState: { ...state.current, ...patch, relationshipCadence: 'overdue' }, target: null, filesOpen: false, predicate: {}, onNavigate, onReplaceNavigation: vi.fn(), onDraftNavigation: vi.fn(), onShowAllChange: vi.fn(), onFilesToggle: vi.fn(), onFiltersChange: vi.fn() } });
  try {
    expect(await screen.findByText(/Keep-in-touch filters require People/)).toBeDefined();
    expect(load).not.toHaveBeenCalled(); expect(directoryLoad).not.toHaveBeenCalled();
    expect(screen.queryByRole('grid', { name: 'People results' })).toBeNull();
    expect(screen.getByRole('button', { name: 'Remove Keep in touch: Overdue' })).toBeDefined();
    expect(screen.queryByRole('button', { name: 'Clear cadence' })).toBeNull();
    await fireEvent.click(screen.getByRole('button', { name: 'Remove Keep in touch: Overdue' }));
    expect(onNavigate).toHaveBeenCalledExactlyOnceWith({ relationshipCadence: '', relationshipDueWithinDays: null });
    await view.rerender({ urlState: { ...state.current, ...patch } });
    await waitFor(() => expect(load.mock.calls.length + directoryLoad.mock.calls.length).toBe(1));
  } finally { view.unmount(); controller.destroy(); directory.destroy(); state.destroy(); }
});

it('shows invalid due drafts without issuing another ranked request', async () => {
  const client = clientFor({});
  const controller = new RelationshipsController(client, () => 'UTC'), directory = new DirectoryController(client), state = new ExploreState(null);
  const load = vi.spyOn(controller, 'loadList'), onNavigate = vi.fn(), onDraftNavigation = vi.fn();
  const view = render(PeopleWorkspace, { props: { client, controller, directory, reviews: new DirectoryReviewController(client), onDuplicatesChanged: vi.fn(), urlState: { ...state.current, relationshipCadence: 'due' }, target: null, filesOpen: false, predicate: {}, onNavigate, onReplaceNavigation: vi.fn(), onDraftNavigation, onShowAllChange: vi.fn(), onFilesToggle: vi.fn(), onFiltersChange: vi.fn() } });
  try {
    const input = await screen.findByRole('spinbutton', { name: 'Due within days' });
    await fireEvent.input(input, { target: { value: '3661' } });
    expect((await screen.findByRole('alert')).textContent).toBe('Enter a whole number from 0 to 3660 to show results.');
    expect(load).toHaveBeenCalledTimes(1);
    expect(onDraftNavigation).not.toHaveBeenCalled();
    await fireEvent.input(input, { target: { value: '0' } });
    expect(onDraftNavigation).toHaveBeenCalledExactlyOnceWith({ relationshipDueWithinDays: 0 });
    expect(onNavigate).not.toHaveBeenCalled();
  } finally { view.unmount(); controller.destroy(); directory.destroy(); state.destroy(); }
});

it('resets an invalid due draft when switching cadence filters and returning to Due', async () => {
  const client = clientFor({});
  const controller = new RelationshipsController(client, () => 'UTC'), directory = new DirectoryController(client), state = new ExploreState(null);
  const load = vi.spyOn(controller, 'loadList');
  const view = render(PeopleWorkspace, { props: { client, controller, directory, reviews: new DirectoryReviewController(client), onDuplicatesChanged: vi.fn(), urlState: { ...state.current, relationshipCadence: 'due' }, target: null, filesOpen: false, predicate: {}, onNavigate: vi.fn(), onReplaceNavigation: vi.fn(), onDraftNavigation: vi.fn(), onShowAllChange: vi.fn(), onFilesToggle: vi.fn(), onFiltersChange: vi.fn() } });
  try {
    const input = await screen.findByRole('spinbutton', { name: 'Due within days' });
    await fireEvent.input(input, { target: { value: '4000' } });
    expect(await screen.findByRole('alert')).toBeDefined();
    expect(load).toHaveBeenCalledTimes(1);
    await view.rerender({ urlState: { ...state.current, relationshipCadence: 'overdue', relationshipDueWithinDays: null } });
    await waitFor(() => expect(load).toHaveBeenCalledTimes(2));
    await view.rerender({ urlState: { ...state.current, relationshipCadence: 'due', relationshipDueWithinDays: null } });
    await waitFor(() => expect(load).toHaveBeenCalledTimes(3));
    expect((screen.getByRole('spinbutton', { name: 'Due within days' }) as HTMLInputElement).value).toBe('');
    expect(screen.queryByRole('alert')).toBeNull();
  } finally { view.unmount(); controller.destroy(); directory.destroy(); state.destroy(); }
});

it('reloads cadence page one after a revision conflict without reusing its cursor', async () => {
  const bodies: Record<string, unknown>[] = [];
  const client = clientFor({ '/api/v1/relationships': async request => {
    const body = await request.json(); bodies.push(body);
    return body.cursor ? Response.json({ error: 'cadence_revision_changed', message: 'Cadence changed; reload the list.' }, { status: 409 })
      : Response.json({ rows: [{ canonical_id: 1, display_label: 'Saved Example', person_id: 91, signals: { sent_count: 3 }, cadence: { list: 'A', frequency_days: 21, status: 'overdue', due_at: '2026-07-18T00:00:00Z', stale: false } }], next_cursor: 'next' });
  } });
  const controller = new RelationshipsController(client, () => 'UTC'), directory = new DirectoryController(client), state = new ExploreState(null);
  const view = render(PeopleWorkspace, { props: { client, controller, directory, reviews: new DirectoryReviewController(client), onDuplicatesChanged: vi.fn(), urlState: { ...state.current, relationshipCadence: 'due', relationshipDueWithinDays: 7 }, target: null, filesOpen: false, predicate: {}, onNavigate: vi.fn(), onReplaceNavigation: vi.fn(), onDraftNavigation: vi.fn(), onShowAllChange: vi.fn(), onFilesToggle: vi.fn(), onFiltersChange: vi.fn() } });
  try {
    await screen.findByText('Saved Example');
    await controller.loadMoreList();
    await fireEvent.click(await screen.findByRole('button', { name: 'Reload' }));
    await waitFor(() => expect(bodies).toHaveLength(3));
    expect(bodies[2]).toMatchObject({ cadence: 'due', due_within_days: 7 });
    expect(bodies[2]).not.toHaveProperty('cursor');
  } finally { view.unmount(); controller.destroy(); directory.destroy(); state.destroy(); }
});
