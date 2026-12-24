import { emptyProfile } from '../../directory/profile-fixtures.test-support';
import { act, fireEvent, render, screen } from '@testing-library/svelte';
import { afterEach, expect, it, vi } from 'vitest';
import { MEDIA } from '@kenn-io/kit-ui';
import { DirectoryController } from '../../directory/controller.svelte';
import { createAPIClient } from '../../api/client';
import { RelationshipsController } from '../../relationships/controller.svelte';
import PersonPage from './PersonPage.svelte';
import PersonAddresses from './PersonAddresses.svelte';
import PersonQuickActions from './PersonQuickActions.svelte';

vi.mock('./PersonAddresses.svelte', { spy: true });
vi.mock('./PersonQuickActions.svelte', { spy: true });

const when = '2026-07-19T10:00:00Z';
afterEach(() => { vi.unstubAllEnvs(); vi.restoreAllMocks(); });

const addressPerson = { id: 7, revision: 1, display_name: 'Alice Example', participant_ids: [1], vcard_uid: 'example-7', created_at: when, updated_at: when };
const contactPoints = [{ person_id: 7, address_kind: 'email', original_value: 'alice@example.com', normalized_value: 'alice@example.com', normalization: 'email', normalization_version: 1, envelope: { id: 1, ordinal: 0, sensitive: false, source: 'user', created_at: when, updated_at: when, vcard: {} } }];

async function renderAddressPage(profileResponse: Response | Promise<Response>, waitForProfile = true,
  personResponse = Response.json(addressPerson, { headers: { ETag: '"person-7-r1"' } }), linked: Record<string, unknown> = {}) {
  const person = addressPerson;
  vi.stubEnv('TZ', 'UTC');
  const summary = { profile: person, id: 1, display_label: 'Alice Example', identifiers: [
    { type: 'email', value: 'alice@example.com', participant_id: 1, is_primary: true, provenance: 'participant_identifiers' },
    { type: 'email', value: 'alice@example.org', participant_id: 1, is_primary: false, provenance: 'participant_identifiers' },
  ], activity_count: 9, file_count: 2, first_at: '2026-06-01T12:00:00Z', last_at: when, source_counts: [], cache_revision: 'cache-detail', ...linked };
  const target = 'cluster:1';
  const client = createAPIClient(async input => {
    const request = input instanceof Request ? input : new Request(input);
    const path = new URL(request.url).pathname;
    if (path === '/api/v1/people/7') return personResponse;
    if (path === '/api/v1/people/7/profile') return profileResponse;
    if (path === '/api/v1/people/7/attributes') return Response.json({ person_id: 7, attributes: [] });
    if (path === '/api/v1/people/7/contact-state') return Response.json({ person_id: 7, cadence_status: 'unknown', interaction_count: 0, computed_at: when, stale: false });
    if (path === '/api/v1/participants/1') return Response.json(summary);
    if (path.endsWith('/files/search')) return Response.json({ files: [], total_count: 0, cache_revision: 'cache-detail', search_provenance: {} });
    return Response.json({ rows: [], total_count: 0, cache_revision: 'cache-detail', search_provenance: {} });
  });
  const controller = new RelationshipsController(client, () => 'UTC');
  const directory = new DirectoryController(client);
  await controller.openTarget(target, {});
  const opening = directory.loadSelection(7);
  if (waitForProfile) await opening;
  const view = render(PersonPage, { props: { client, directory, controller, target, filesOpen: false, predicate: {}, onFilesToggle: vi.fn(), onFiltersChange: vi.fn(), onReconcilePersonMerge: context => controller.reconcilePersonMerge(context) } });
  return { view, controller, directory, opening };
}

it.each(['loaded', 'empty', 'failed', 'no touch'])('gates linked addresses and quick actions until the profile read settles (%s)', async outcome => {
  const original = window.matchMedia;
  vi.spyOn(window, 'matchMedia').mockImplementation(query => ({ ...original(query), matches: query === MEDIA.touch && outcome !== 'no touch' }));
  let releaseProfile!: (response: Response) => void;
  const pendingProfile = new Promise<Response>(resolve => { releaseProfile = resolve; });
  const { view, controller, directory, opening } = await renderAddressPage(pendingProfile, false);
  try {
    await fireEvent.click(screen.getByRole('radio', { name: 'Details' }));
    expect(screen.queryByRole('heading', { name: 'Linked addresses' })).toBeNull();
    expect(screen.queryByRole('group', { name: 'Quick actions' })).toBeNull();
    await act(async () => { releaseProfile(outcome === 'failed' ? Response.json({ message: 'Profile unavailable' }, { status: 503 }) : Response.json({ ...emptyProfile(addressPerson), contact_points: outcome === 'empty' ? [] : contactPoints }, { headers: { ETag: '"person-7-r1"' } })); await opening; });
    if (outcome === 'loaded' || outcome === 'no touch') expect(vi.mocked(PersonAddresses).mock.calls.at(-1)![1].listedInDetails).toEqual(contactPoints);
    else expect(screen.getByLabelText('Identity alice@example.com')).toBeDefined();
    if (outcome === 'loaded' || outcome === 'empty') {
      expect(screen.getByRole('group', { name: 'Quick actions' })).toBeDefined();
      expect(vi.mocked(PersonQuickActions).mock.calls.at(-1)![1].routes.email.map(route => route.href)).toEqual(outcome === 'loaded' ? ['mailto:alice@example.com'] : ['mailto:alice@example.com', 'mailto:alice@example.org']);
    } else expect(screen.queryByRole('group', { name: 'Quick actions' })).toBeNull();
    expect(screen.getByRole('heading', { name: 'Linked addresses' }).closest('.details')).toHaveProperty('hidden', false);
    await fireEvent.click(screen.getByRole('radio', { name: 'Files' }));
    await view.rerender({ filesOpen: true });
    expect(screen.getByRole('heading', { name: 'Linked addresses', hidden: true }).closest('.details')).toHaveProperty('hidden', true);
    await fireEvent.click(screen.getByRole('radio', { name: 'Messages' }));
    await view.rerender({ filesOpen: false });
    expect(screen.getByRole('heading', { name: 'Linked addresses', hidden: true }).closest('.details')).toHaveProperty('hidden', true);
  } finally { view.unmount(); controller.destroy(); directory.destroy(); }
});

it('says both contacts may still share a saved profile when the profile read fails', async () => {
  const { view, controller, directory } = await renderAddressPage(Response.json({ ...emptyProfile(addressPerson) }), true,
    Response.json({ message: 'Profile unavailable' }, { status: 503 }), {
      identifiers: [{ type: 'email', value: 'alex@example.org', participant_id: 2, is_primary: true, provenance: 'participant_identifiers' }],
      cluster: { canonical_id: 1, member_ids: [1, 2], edges: [{ participant_a: 1, participant_b: 2 }] },
    });
  try {
    await fireEvent.click(screen.getByRole('radio', { name: 'Details' }));
    expect(screen.getByText("Couldn't load these details.")).toBeDefined();
    await fireEvent.click(screen.getByRole('button', { name: 'Unlink alex@example.org' }));
    expect(screen.getByRole('group', { name: 'Confirm unlinking alex@example.org' }).querySelector('span')?.textContent)
      .toBe('Unlink this address? Both contacts may still share one saved profile.');
  } finally { view.unmount(); controller.destroy(); directory.destroy(); }
});
