import { openTypeahead } from '../../../test/kit-ui';
import { act, fireEvent, render, screen, waitFor, within } from '@testing-library/svelte';
import { describe, expect, it, vi } from 'vitest';

import { createAPIClient } from '../../api/client';
import { textDraft } from '../../drafts';
import PersonAgenda from './PersonAgenda.svelte';

const STATUS_PATH = '/api/v1/integrations/kata/status';

function isStatus(request: Request): boolean {
  return new URL(request.url).pathname === STATUS_PATH;
}

function readyStatus(): Response {
  return Response.json({ state: 'ready' });
}

/** Requires a closed form and opens it once the agenda can take a task. */
async function openForm(): Promise<void> {
  const add = await screen.findByRole('button', { name: 'Add task' });
  expect(screen.queryByLabelText('New task')).toBeNull();
  await fireEvent.click(add);
}

/** Requires an open form and types a task title. */
async function typeTask(value: string): Promise<void> {
  const input = screen.getByLabelText('New task');
  await waitFor(() => expect(input).toHaveProperty('disabled', false));
  await fireEvent.input(input, { target: { value } });
}

describe('PersonAgenda', () => {
  it.each([{ input: null, list: 'waiting' }, { input: 'Gift  Ideas', list: 'gift ideas' }])("shows each task's list and creates into $list", async ({ input, list }) => {
    const requests: Request[] = [];
    const createdItems: ReturnType<typeof item>[] = [];
    const client = createAPIClient(vi.fn<typeof fetch>(async (input) => {
      const request = input instanceof Request ? input : new Request(input);
      requests.push(request);
      if (isStatus(request)) return readyStatus();
      if (request.method === 'POST') {
        const { title, list } = await request.clone().json();
        const created = { ...item(`new-${createdItems.length}`, title), list };
        createdItems.push(created);
        return Response.json({ item: created }, { status: 201 });
      }
      return Response.json({ project: 'msgvault', items: [
        { ...item('one', 'Send the revised budget'), web_url: 'https://tasks.example.test/one' },
        { ...item('two', 'Renewal call'), list: 'waiting' },
        ...createdItems
      ] });
    }));

    render(PersonAgenda, { client, personID: 7 });

    expect(screen.getByRole('heading', { name: 'Tasks' })).toBeDefined();
    expect(await screen.findByText('waiting')).toBeDefined();
    expect(screen.getByRole('link', { name: 'Send the revised budget' }).getAttribute('href')).toBe('https://tasks.example.test/one');

    await openForm();
    await typeTask('Send notes');
    await openTypeahead('List');
    if (input) {
      await fireEvent.input(screen.getByRole('combobox', { name: 'List' }), { target: { value: input } });
      await fireEvent.keyDown(screen.getByRole('combobox', { name: 'List' }), { key: 'Enter' });
    } else await fireEvent.mouseDown(screen.getByRole('option', { name: 'waiting' }));
    await screen.findByRole('button', { name: `List: ${list}` });
    expect(requests.filter(request => request.method === 'POST')).toHaveLength(0);
    await fireEvent.click(screen.getByRole('button', { name: 'Add task' }));
    await waitFor(() => expect(screen.getByText('Send notes')).toBeDefined());

    const post = requests.find(request => request.method === 'POST');
    expect(post).toBeDefined();
    expect(await post!.clone().json()).toMatchObject({ title: 'Send notes', list });
    await openTypeahead('List');
    expect(screen.getAllByRole('option', { name: 'waiting' })).toHaveLength(1);
  });

  it.each([
    { outcome: 'pending', replayCount: 2, changedCount: 3 },
    { outcome: 'failed', replayCount: 3, changedCount: 4 }
  ] as const)('keeps a $outcome create retry key across profile revisions and rotates it when the payload changes', async ({ outcome, replayCount, changedCount }) => {
    const requests: Request[] = [];
    let attempts = 0;
    let releasePost: ((response: Response) => void) | undefined;
    const client = createAPIClient(vi.fn<typeof fetch>(async (input) => {
      const request = input instanceof Request ? input : new Request(input);
      requests.push(request);
      if (isStatus(request)) return readyStatus();
      if (request.method === 'POST') {
        attempts += 1;
        if (attempts === 1 && outcome === 'pending') {
          return new Promise<Response>(resolve => { releasePost = resolve; });
        }
        if (attempts < 3) {
          return Response.json({ error: 'task_unavailable', message: 'Unable to add agenda item' }, { status: 503 });
        }
        return Response.json({ item: item('new', 'Send notes') }, { status: 201 });
      }
      return Response.json({ project: 'msgvault', items: attempts >= 3 ? [item('new', 'Send notes')] : [] });
    }));

    const { rerender } = render(PersonAgenda, { client, personID: 7, refreshKey: '1' });
    await screen.findByText('No tasks yet');

    await openForm();
    await typeTask('Send notes');
    await fireEvent.click(screen.getByRole('button', { name: 'Add task' }));
    await waitFor(() => expect(requests.filter(request => request.method === 'POST')).toHaveLength(1));
    await expect(requests.find(request => request.method === 'POST')!.clone().json()).resolves.toMatchObject({ title: 'Send notes', list: 'agenda' });
    if (outcome === 'pending') {
      await waitFor(() => expect(releasePost).toBeDefined());
      await rerender({ client, personID: 7, refreshKey: '2' });
      releasePost!(Response.json({ error: 'task_unavailable', message: 'Unable to add agenda item' }, { status: 503 }));
    } else {
      expect(await screen.findByText("Couldn't add the task.")).toBeDefined();
      await fireEvent.click(screen.getByRole('button', { name: 'Retry' }));
      await waitFor(() => expect(requests.filter(request => request.method === 'POST')).toHaveLength(2));
      expect(await requests.filter(request => request.method === 'POST')[1]!.clone().json()).toMatchObject({ title: 'Send notes', list: 'agenda' });
      await rerender({ client, personID: 7, refreshKey: '2' });
    }
    await waitFor(() => expect(requests.filter(request => request.method === 'GET' && new URL(request.url).pathname === '/api/v1/people/7/agenda')).toHaveLength(2));
    await screen.findByText('No tasks yet');
    expect(screen.getByLabelText('New task')).toHaveProperty('value', 'Send notes');

    // The profile revision changed, but the submission stayed the same.
    await waitFor(() => expect((screen.getByRole('button', { name: 'Add task' }) as HTMLButtonElement).disabled).toBe(false));
    await fireEvent.click(screen.getByRole('button', { name: 'Add task' }));
    await waitFor(() => expect(requests.filter((request) => request.method === 'POST').length).toBe(replayCount));
    const keys = requests.filter((request) => request.method === 'POST').map((request) => request.headers.get('Idempotency-Key'));
    expect(keys.length).toBe(replayCount);
    expect(keys[0]).toBeTruthy();
    expect(keys.every(key => key === keys[0])).toBe(true);

    // Changing the title mints a fresh key instead of replaying the old one.
    await typeTask('Send notes tomorrow');
    await waitFor(() => expect((screen.getByRole('button', { name: 'Add task' }) as HTMLButtonElement).disabled).toBe(false));
    await fireEvent.click(screen.getByRole('button', { name: 'Add task' }));
    await waitFor(() => expect(requests.filter((request) => request.method === 'POST').length).toBe(changedCount));
    const rotated = requests.filter((request) => request.method === 'POST').map((request) => request.headers.get('Idempotency-Key'));
    expect(rotated.length).toBe(changedCount);
    expect(rotated.at(-1)).not.toBe(rotated[0]);
    await waitFor(() => expect(screen.getByText('Send notes')).toBeDefined());
  });

  it.each(['create', 'unlink'] as const)('defers profile refreshes during a pending %s and applies its completion', async operation => {
    const onAnnounce = vi.fn();
    const requests: Request[] = [];
    let releaseWrite!: (response: Response) => void;
    let settled = false;
    const client = createAPIClient(vi.fn<typeof fetch>(async input => {
      const request = input instanceof Request ? input : new Request(input);
      requests.push(request);
      if (isStatus(request)) return readyStatus();
      if (request.method === 'POST' || request.method === 'DELETE') {
        return new Promise<Response>(resolve => { releaseWrite = resolve; });
      }
      return Response.json({ project: 'msgvault', items: settled
        ? [item('merged', 'Merged task'), ...(operation === 'create' ? [item('new', 'Send notes')] : [])]
        : [item('one', 'Ask about launch')]
      });
    }));

    const { rerender } = render(PersonAgenda, { client, personID: 7, refreshKey: '1', onAnnounce });
    await screen.findByText('Ask about launch');
    await openForm();
    await typeTask('Send notes');
    await openTypeahead('List');
    await fireEvent.input(screen.getByRole('combobox', { name: 'List' }), { target: { value: 'Follow-up' } });
    await fireEvent.keyDown(screen.getByRole('combobox', { name: 'List' }), { key: 'Enter' });
    await fireEvent.click(screen.getByRole('button', { name: operation === 'create' ? 'Add task' : 'Unlink Ask about launch' }));
    await waitFor(() => expect(releaseWrite).toBeDefined());

    await rerender({ client, personID: 7, refreshKey: '2', onAnnounce });
    await rerender({ client, personID: 7, refreshKey: '3', onAnnounce });
    expect(requests.filter(isStatus)).toHaveLength(1);
    expect(screen.getByLabelText('New task')).toHaveProperty('disabled', true);
    expect(screen.getByRole('button', { name: 'List: follow-up' })).toHaveProperty('disabled', true);
    expect(screen.getByRole('button', { name: 'Add task' })).toHaveProperty('disabled', true);
    expect(screen.getByRole('button', { name: 'Unlink Ask about launch' })).toHaveProperty('disabled', true);
    expect(onAnnounce).not.toHaveBeenCalled();

    settled = true;
    releaseWrite(Response.json({ item: operation === 'create' ? item('new', 'Send notes') : item('one', 'Ask about launch') }));
    await screen.findByText('Merged task');
    await waitFor(() => expect(screen.getByLabelText('New task')).toHaveProperty('disabled', false));
    expect(screen.getByRole('button', { name: 'List: follow-up' })).toBeDefined();
    expect(onAnnounce).toHaveBeenCalledExactlyOnceWith(operation === 'create' ? 'Task added.' : 'Task unlinked.');
    expect(screen.getByLabelText('New task')).toHaveProperty('value', operation === 'create' ? '' : 'Send notes');
    if (operation === 'create') expect(screen.getByText('Send notes')).toBeDefined();
    expect(screen.queryByText('Ask about launch')).toBeNull();
  });

  it('resets the idempotency key when the selected person changes', async () => {
    const requests: Request[] = [];
    let failedOnce = false;
    const client = createAPIClient(vi.fn<typeof fetch>(async (input) => {
      const request = input instanceof Request ? input : new Request(input);
      requests.push(request);
      if (isStatus(request)) return readyStatus();
      if (request.method === 'POST') {
        if (!failedOnce) {
          failedOnce = true;
          return Response.json({ error: 'task_unavailable', message: 'Unable to add agenda item' }, { status: 503 });
        }
        return Response.json({ item: item('new', 'Send notes') }, { status: 201 });
      }
      return Response.json({ project: 'msgvault', items: [] });
    }));

    const { rerender } = render(PersonAgenda, { client, personID: 7 });
    await screen.findByText('No tasks yet');

    await openForm();
    await typeTask('Send notes');
    await fireEvent.click(screen.getByRole('button', { name: 'Add task' }));
    expect(await screen.findByText('Unable to add agenda item')).toBeDefined();

    await rerender({ client, personID: 8 });
    await waitFor(() => expect(requests.some((request) => new URL(request.url).pathname === '/api/v1/people/8/agenda')).toBe(true));
    await screen.findByText('No tasks yet');

    await openForm();
    await typeTask('Send notes');
    await waitFor(() => expect((screen.getByRole('button', { name: 'Add task' }) as HTMLButtonElement).disabled).toBe(false));
    await fireEvent.click(screen.getByRole('button', { name: 'Add task' }));
    await waitFor(() => expect(requests.filter((request) => request.method === 'POST').length).toBe(2));

    const posts = requests.filter((request) => request.method === 'POST');
    expect(new URL(posts[0].url).pathname).toBe('/api/v1/people/7/agenda');
    expect(new URL(posts[1].url).pathname).toBe('/api/v1/people/8/agenda');
    expect(posts[1].headers.get('Idempotency-Key')).not.toBe(posts[0].headers.get('Idempotency-Key'));
  });

  it.each([
    ['authentication_required', 'Reconnect Kata to manage agenda items'],
    ['incompatible', 'Kata API is incompatible.'],
    ['disabled', 'Kata is not configured.'],
  ] as const)('gates agenda mutations when the integration is %s', async (state, message) => {
    let ready = false;
    const requests: Request[] = [];
    const client = createAPIClient(vi.fn<typeof fetch>(async (input) => {
      const request = input instanceof Request ? input : new Request(input);
      requests.push(request);
      if (isStatus(request)) {
        return ready
          ? readyStatus()
          : Response.json({ state, message });
      }
      if (!ready) {
        if (state === 'disabled') throw new Error(`Unexpected ${request.method} ${request.url}`);
        return Response.json({ error: 'task_integration_unavailable', message: 'Task service is unavailable' }, { status: 503 });
      }
      return Response.json({ project: 'msgvault', items: [item('one', 'Ask')] });
    }));

    const { rerender } = render(PersonAgenda, { client, personID: 7 });
    const status = await screen.findByText(`Kata integration ${state}: ${message}`);
    expect(status.getAttribute('role')).toBe('status');
    expect(screen.queryByRole('alert')).toBeNull();
    // The gated agenda never requests the 503-prone list route, so no item
    // rows or Unlink controls render; the status message is the only notice.
    expect(screen.queryByRole('button', { name: 'Unlink Ask' })).toBeNull();
    expect(screen.queryByText('Task service is unavailable')).toBeNull();
    expect(screen.queryByRole('button', { name: 'Add task' })).toBeNull();
    expect(screen.queryByText('Loading…')).toBeNull();
    expect(screen.queryByText('No tasks yet')).toBeNull();
    expect(requests.some(request => new URL(request.url).pathname === '/api/v1/people/7/agenda')).toBe(false);

    ready = true;
    await rerender({ client, personID: 8 });
    await openForm();
    await waitFor(() => expect((screen.getByLabelText('New task') as HTMLInputElement).disabled).toBe(false));
    expect(screen.queryByText(`Kata integration ${state}: ${message}`)).toBeNull();
    // The switch cleared person A's rows; person 8's list serves the same
    // item, so wait for it to render before asserting the Unlink gate.
    await screen.findByRole('button', { name: 'Unlink Ask' });
    await typeTask('Send notes');
    expect(screen.getByRole('button', { name: 'List: agenda' })).toHaveProperty('disabled', false);
    expect((screen.getByRole('button', { name: 'Add task' }) as HTMLButtonElement).disabled).toBe(false);
    expect((screen.getByRole('button', { name: 'Unlink Ask' }) as HTMLButtonElement).disabled).toBe(false);
  });

  it('keeps the person page usable when Kata is unavailable', async () => {
    const client = createAPIClient(vi.fn<typeof fetch>(async (input) => {
      const request = input instanceof Request ? input : new Request(input);
      if (isStatus(request)) return readyStatus();
      return Response.json({ error: 'task_integration_unavailable', message: 'Task service is unavailable' }, { status: 503 });
    }));
    render(PersonAgenda, { client, personID: 7 });
    expect(await screen.findByText('Task service is unavailable')).toBeDefined();
    expect(screen.getByRole('heading', { name: 'Tasks' })).toBeDefined();
  });

  it('clears the prior person and disarms mutations before the next person resolves', async () => {
    let statusCalls = 0;
    let releaseStatus: ((response: Response) => void) | null = null;
    let releaseList: ((response: Response) => void) | null = null;
    const client = createAPIClient(vi.fn<typeof fetch>(async (input) => {
      const request = input instanceof Request ? input : new Request(input);
      if (isStatus(request)) {
        statusCalls += 1;
        if (statusCalls === 1) return readyStatus();
        return new Promise<Response>((resolve) => { releaseStatus = resolve; });
      }
      if (new URL(request.url).pathname === '/api/v1/people/8/agenda') {
        return new Promise<Response>((resolve) => { releaseList = resolve; });
      }
      return Response.json({ project: 'msgvault', items: [item('one', 'Ask about launch')] });
    }));

    const { rerender } = render(PersonAgenda, { client, personID: 7 });
    const staleUnlink = await screen.findByRole('button', { name: 'Unlink Ask about launch' });
    expect((staleUnlink as HTMLButtonElement).disabled).toBe(false);

    await rerender({ client, personID: 8 });

    // Person A's rows and readiness must not survive into the transition:
    // nothing from A stays clickable while B's status and list are pending.
    expect(screen.queryByText('Ask about launch')).toBeNull();
    expect(screen.queryByRole('button', { name: 'Unlink Ask about launch' })).toBeNull();
    expect(screen.queryByRole('button', { name: 'Add task' })).toBeNull();

    // Once B's status and list both resolve, the agenda recovers.
    releaseStatus!(readyStatus());
    await waitFor(() => expect(releaseList).not.toBeNull());
    releaseList!(Response.json({ project: 'msgvault', items: [] }));
    await screen.findByText('No tasks yet');
    await openForm();
    await waitFor(() => expect((screen.getByLabelText('New task') as HTMLInputElement).disabled).toBe(false));
  });

  it('discards a late response from the prior person after the selection changes', async () => {
    let releaseAList: ((response: Response) => void) | null = null;
    const client = createAPIClient(vi.fn<typeof fetch>(async (input) => {
      const request = input instanceof Request ? input : new Request(input);
      if (isStatus(request)) return readyStatus();
      if (new URL(request.url).pathname === '/api/v1/people/7/agenda') {
        return new Promise<Response>((resolve) => { releaseAList = resolve; });
      }
      return Response.json({ project: 'msgvault', items: [item('two', 'B item')] });
    }));

    const { rerender } = render(PersonAgenda, { client, personID: 7 });
    await waitFor(() => expect(releaseAList).not.toBeNull());

    await rerender({ client, personID: 8 });
    await screen.findByText('B item');

    // A's list finally answers after the switch: generation protection must
    // keep it from restoring A's items over B's.
    let consumed!: () => void;
    const consumedBody = new Promise<void>(resolve => { consumed = resolve; });
    const response = Response.json({ project: 'msgvault', items: [item('one', 'Late A item')] });
    const readText = response.text.bind(response);
    response.text = async () => { const text = await readText(); consumed(); return text; };
    await act(async () => { releaseAList!(response); await consumedBody; });
    expect(screen.getByText('B item')).toBeDefined();
    expect(screen.queryByText('Late A item')).toBeNull();
  });

  it.each([
    { operation: 'create', outcome: 'failure', method: 'POST', status: 503 },
    { operation: 'create', outcome: 'success', method: 'POST', status: 201 },
    { operation: 'unlink', outcome: 'failure', method: 'DELETE', status: 503 },
    { operation: 'unlink', outcome: 'success', method: 'DELETE', status: 200 }
  ])('keeps the next person draft or pending create, list, and notices after a prior $operation $outcome', async ({ operation, outcome, method, status }) => {
    const onAnnounce = vi.fn();
    const pendingNextCreate = operation === 'create' && outcome === 'failure';
    let releaseNextWrite!: (response: Response) => void;
    let releaseWrite!: (response: Response) => void;
    let personEightLists = 0;
    const client = createAPIClient(vi.fn<typeof fetch>(async input => {
      const request = input instanceof Request ? input : new Request(input);
      if (isStatus(request)) return readyStatus();
      if (request.method === 'POST' && new URL(request.url).pathname === '/api/v1/people/8/agenda') return new Promise<Response>(resolve => { releaseNextWrite = resolve; });
      if (request.method === method) return new Promise<Response>(resolve => { releaseWrite = resolve; });
      if (new URL(request.url).pathname === '/api/v1/people/8/agenda') {
        personEightLists += 1;
        return Response.json({ project: 'msgvault', items: [item('two', 'B item')] });
      }
      return Response.json({ project: 'msgvault', items: [item('one', 'Ask about launch')] });
    }));

    const { rerender } = render(PersonAgenda, { client, personID: 7, onAnnounce });
    await screen.findByText('Ask about launch');
    if (operation === 'create') {
      await openForm();
      await typeTask('A note');
      await fireEvent.click(screen.getByRole('button', { name: 'Add task' }));
    } else await fireEvent.click(screen.getByRole('button', { name: 'Unlink Ask about launch' }));
    await waitFor(() => expect(releaseWrite).toBeDefined());

    await rerender({ client, personID: 8, onAnnounce });
    await screen.findByText('B item');
    await openForm();
    await typeTask('B note');
    if (pendingNextCreate) {
      await fireEvent.click(screen.getByRole('button', { name: 'Add task' }));
      await waitFor(() => expect(releaseNextWrite).toBeDefined());
      expect(screen.getByLabelText('New task')).toHaveProperty('disabled', true);
    }
    await act(async () => { releaseWrite(outcome === 'failure'
      ? Response.json({ error: 'task_unavailable', message: `Unable to ${operation} agenda item` }, { status })
      : Response.json({ item: item('one', 'A note') }, { status })); });
    expect(screen.getByLabelText('New task')).toHaveProperty('disabled', pendingNextCreate);
    expect(screen.getByRole('button', { name: 'Add task' })).toHaveProperty('disabled', pendingNextCreate);
    expect(screen.getByLabelText('New task')).toHaveProperty('value', 'B note');
    expect(screen.getByText('B item')).toBeDefined();
    expect(screen.queryByRole('alert')).toBeNull();
    expect(onAnnounce).not.toHaveBeenCalled();
    expect(personEightLists).toBe(1);
    if (pendingNextCreate) {
      await act(async () => { releaseNextWrite(Response.json({ item: item('new', 'B note') }, { status: 201 })); });
      await waitFor(() => expect(screen.getByLabelText('New task')).toHaveProperty('disabled', false));
      expect(screen.getByLabelText('New task')).toHaveProperty('value', '');
    }
  });

  it('unlinks by Kata ref and then reloads the live agenda', async () => {
    const requests: Request[] = [];
    let unlinked = false;
    const client = createAPIClient(vi.fn<typeof fetch>(async (input) => {
      const request = input instanceof Request ? input : new Request(input);
      requests.push(request);
      if (isStatus(request)) return readyStatus();
      if (request.method === 'DELETE') {
        unlinked = true;
        return Response.json({ item: item('one', 'Ask') });
      }
      return Response.json({ project: 'msgvault', items: unlinked ? [] : [item('one', 'Ask')] });
    }));
    render(PersonAgenda, { client, personID: 7 });
    await fireEvent.click(await screen.findByRole('button', { name: 'Unlink Ask' }));
    await waitFor(() => expect(screen.getByText('No tasks yet')).toBeDefined());
    const request = requests.find((candidate) => candidate.method === 'DELETE');
    expect(new URL(request!.url).pathname).toBe('/api/v1/people/7/agenda/one');
  });

  it('reports that a bounded agenda has more open tasks', async () => {
    const client = createAPIClient(vi.fn<typeof fetch>(async (input) => {
      const request = input instanceof Request ? input : new Request(input);
      if (isStatus(request)) return readyStatus();
      return Response.json({ project: 'msgvault', items: [item('one', 'Ask')], truncated: true });
    }));
    render(PersonAgenda, { client, personID: 7 });
    expect(await screen.findByText('More tasks are linked to this person.')).toBeDefined();
  });
});

function item(ref: string, title: string) {
  return {
    uid: `01${ref.toUpperCase()}`,
    ref,
    qualified_ref: `msgvault#${ref}`,
    project: 'msgvault',
    title,
    revision: '1',
    list: 'agenda',
    status: 'open',
    state: 'open',
  };
}

it.each(['pending', 'failed'])('reuses an agenda retry key after visiting another person with a %s submission', async (outcome) => {
  const posts: Request[] = [];
  let finish!: (response: Response) => void;
  const client = createAPIClient(async (input, init) => {
    const request = input instanceof Request ? input : new Request(input, init);
    if (isStatus(request)) return readyStatus();
    if (request.method === 'POST') {
      posts.push(request);
      if (posts.length === 1) return new Promise<Response>(resolve => { finish = resolve; });
      return Response.json({ item: item('created', 'Follow up') }, { status: 201 });
    }
    return Response.json({ project: 'example', items: [] });
  });
  const view = render(PersonAgenda, { client, personID: 914 });
  await openForm();
  await typeTask('Follow up');
  await fireEvent.click(screen.getByRole('button', { name: 'Add task' }));
  await waitFor(() => expect(finish).toBeDefined());
  if (outcome === 'failed') {
    await act(async () => { finish(Response.json({ message: 'Response unavailable' }, { status: 503 })); });
    await screen.findByText('Response unavailable');
  }
  await view.rerender({ personID: 915 });
  await screen.findByText('No tasks yet');
  await view.rerender({ personID: 914 });
  await waitFor(() => expect(screen.getByRole('button', { name: 'Add task' })).toHaveProperty('disabled', false));
  await fireEvent.click(screen.getByRole('button', { name: 'Add task' }));
  await waitFor(() => expect(posts).toHaveLength(2));
  expect(posts[1].headers.get('Idempotency-Key')).toBe(posts[0].headers.get('Idempotency-Key'));
  if (outcome === 'pending') await act(async () => { finish(Response.json({ message: 'Response unavailable' }, { status: 503 })); });
});

it('keeps an uncertain retry for each person when another task is filed', async () => {
  const keys: string[] = [];
  const created = new Map<string, ReturnType<typeof item>>();
  const client = createAPIClient(async (input, init) => {
    const request = input instanceof Request ? input : new Request(input, init);
    if (isStatus(request)) return readyStatus();
    if (request.method === 'POST') {
      const key = request.headers.get('Idempotency-Key')!;
      const { title } = await request.clone().json();
      keys.push(key);
      if (!created.has(key)) created.set(key, item(`task${created.size}`, title));
      if (keys.length === 1) return Response.json({ message: 'Response lost' }, { status: 503 });
      return Response.json({ item: created.get(key) }, { status: 201 });
    }
    return Response.json({ project: 'example', items: [] });
  });
  const view = render(PersonAgenda, { client, personID: 914 });
  await openForm();
  await typeTask('First task');
  await fireEvent.click(screen.getByRole('button', { name: 'Add task' }));
  await screen.findByText('Response lost');
  await view.rerender({ personID: 915 });
  await openForm();
  await typeTask('Second task');
  await fireEvent.click(screen.getByRole('button', { name: 'Add task' }));
  await waitFor(() => expect(keys).toHaveLength(2));
  await waitFor(() => expect(screen.getByLabelText('New task')).toHaveProperty('value', ''));
  await view.rerender({ personID: 914 });
  await screen.findByLabelText('New task');
  await waitFor(() => expect(screen.getByRole('button', { name: 'Add task' })).toHaveProperty('disabled', false));
  await fireEvent.click(screen.getByRole('button', { name: 'Add task' }));
  await waitFor(() => expect(keys).toHaveLength(3));
  expect(keys[2]).toBe(keys[0]);
  expect(created.size).toBe(2);
});

it('preserves a newer retry and its failure when an older submission succeeds', async () => {
  const posts: Request[] = [];
  const releases: ((response: Response) => void)[] = [];
  const client = createAPIClient(async (input, init) => {
    const request = input instanceof Request ? input : new Request(input, init);
    if (isStatus(request)) return readyStatus();
    if (request.method === 'POST') {
      posts.push(request);
      if (posts.length <= 2) return new Promise<Response>(resolve => { releases.push(resolve); });
      return Response.json({ message: 'Still unavailable' }, { status: 503 });
    }
    return Response.json({ project: 'example', items: [] });
  });
  const view = render(PersonAgenda, { client, personID: 914 });
  await openForm();
  await typeTask('First task');
  await fireEvent.click(screen.getByRole('button', { name: 'Add task' }));
  await waitFor(() => expect(releases).toHaveLength(1));
  await view.rerender({ personID: 915 });
  await screen.findByText('No tasks yet');
  await view.rerender({ personID: 914 });
  await screen.findByLabelText('New task');
  await typeTask('Edited task');
  await fireEvent.click(screen.getByRole('button', { name: 'Add task' }));
  await waitFor(() => expect(releases).toHaveLength(2));
  await act(async () => { releases[0](Response.json({ item: item('first', 'First task') }, { status: 201 })); });
  await act(async () => { releases[1](Response.json({ message: 'Newer save failed' }, { status: 503 })); });
  await screen.findByText('Newer save failed');
  await fireEvent.click(screen.getByRole('button', { name: 'Retry' }));
  await waitFor(() => expect(posts).toHaveLength(3));
  expect(posts[1].headers.get('Idempotency-Key')).not.toBe(posts[0].headers.get('Idempotency-Key'));
  expect(posts[2].headers.get('Idempotency-Key')).toBe(posts[1].headers.get('Idempotency-Key'));
});

it('keeps separate agenda drafts when changing people and remounting', async () => {
  const client = createAPIClient(async (input) => {
    const request = input instanceof Request ? input : new Request(input);
    return isStatus(request) ? readyStatus() : Response.json({ project: 'example', items: [] });
  });
  const view = render(PersonAgenda, { client, personID: 901 });
  await openForm();
  await typeTask('First person');
  await view.rerender({ personID: 902 });
  await openForm();
  expect(screen.getByLabelText('New task')).toHaveProperty('value', '');
  await typeTask('Second person');
  await view.rerender({ personID: 901 });
  expect(await screen.findByLabelText('New task')).toHaveProperty('value', 'First person');
  view.unmount();
  render(PersonAgenda, { client, personID: 902 });
  await screen.findByLabelText('New task');
  expect(screen.getByLabelText('New task')).toHaveProperty('value', 'Second person');
});

it('restores each person’s selected list with the task and clears it after saving or cancelling', async () => {
  const posts: Request[] = [];
  const client = createAPIClient(async (input, init) => {
    const request = input instanceof Request ? input : new Request(input, init);
    if (isStatus(request)) return readyStatus();
    if (request.method === 'POST') {
      posts.push(request);
      return Response.json({ item: item('created', 'Follow up') }, { status: 201 });
    }
    return Response.json({ project: 'example', items: [{ ...item('existing', 'Existing'), list: 'waiting' }] });
  });
  const view = render(PersonAgenda, { client, personID: 910 });
  await openForm();
  await typeTask('Follow up');
  await openTypeahead('List');
  await fireEvent.mouseDown(screen.getByRole('option', { name: 'waiting' }));
  await view.rerender({ personID: 911 });
  await openForm();
  expect(screen.getByRole('button', { name: 'List: agenda' })).toBeDefined();
  await view.rerender({ personID: 910 });
  expect(await screen.findByRole('button', { name: 'List: waiting' })).toBeDefined();
  view.unmount();
  const reopened = render(PersonAgenda, { client, personID: 910 });
  expect(await screen.findByRole('button', { name: 'List: waiting' })).toBeDefined();
  await fireEvent.click(screen.getByRole('button', { name: 'Add task' }));
  await waitFor(() => expect(posts).toHaveLength(1));
  expect(await posts[0].clone().json()).toMatchObject({ title: 'Follow up', list: 'waiting' });
  await waitFor(() => expect(textDraft('agenda-list', '910').read()).toBe(''));
  await waitFor(() => expect(screen.getByLabelText('New task')).toHaveProperty('disabled', false));
  await typeTask('Another task');
  reopened.unmount();
  const again = render(PersonAgenda, { client, personID: 910 });
  expect(await screen.findByRole('button', { name: 'List: waiting' })).toBeDefined();
  await fireEvent.click(screen.getByRole('button', { name: 'Cancel' }));
  again.unmount();
  render(PersonAgenda, { client, personID: 910 });
  await openForm();
  expect(screen.getByRole('button', { name: 'List: agenda' })).toBeDefined();
});

it('refreshes the person returned to while their task is being saved', async () => {
  let finish!: (response: Response) => void;
  let created = false;
  const client = createAPIClient(async (input, init) => {
    const request = input instanceof Request ? input : new Request(input, init);
    if (isStatus(request)) return readyStatus();
    if (request.method === 'POST') return new Promise<Response>(resolve => { finish = resolve; });
    return Response.json({ project: 'example', items: created ? [item('created', 'Follow up')] : [] });
  });
  const view = render(PersonAgenda, { client, personID: 912 });
  await openForm();
  await typeTask('Follow up');
  await fireEvent.click(screen.getByRole('button', { name: 'Add task' }));
  await waitFor(() => expect(finish).toBeDefined());
  await view.rerender({ personID: 913 });
  await screen.findByText('No tasks yet');
  await view.rerender({ personID: 912 });
  await screen.findByText('No tasks yet');
  created = true;
  await act(async () => { finish(Response.json({ item: item('created', 'Follow up') }, { status: 201 })); });
  expect(await screen.findByText('Follow up')).toBeDefined();
});

it('keeps the title when the destination changes during a save', async () => {
  let finish!: (response: Response) => void;
  const client = createAPIClient(async (input, init) => {
    const request = input instanceof Request ? input : new Request(input, init);
    if (isStatus(request)) return readyStatus();
    if (request.method === 'POST') return new Promise<Response>(resolve => { finish = resolve; });
    return Response.json({ project: 'example', items: [{ ...item('existing', 'Existing'), list: 'waiting' }] });
  });
  const view = render(PersonAgenda, { client, personID: 912 });
  await openForm();
  await typeTask('Follow up');
  await fireEvent.click(screen.getByRole('button', { name: 'Add task' }));
  await waitFor(() => expect(finish).toBeDefined());
  await view.rerender({ personID: 913 });
  await screen.findByText('Existing');
  await view.rerender({ personID: 912 });
  await screen.findByLabelText('New task');
  await openTypeahead('List');
  await fireEvent.mouseDown(screen.getByRole('option', { name: 'waiting' }));
  await act(async () => { finish(Response.json({ item: item('created', 'Follow up') }, { status: 201 })); });
  await waitFor(() => expect(screen.getByLabelText('New task')).toHaveProperty('value', 'Follow up'));
  expect(screen.getByRole('button', { name: 'List: waiting' })).toBeDefined();
  view.unmount();
  render(PersonAgenda, { client, personID: 912 });
  expect(await screen.findByLabelText('New task')).toHaveProperty('value', 'Follow up');
  expect(screen.getByRole('button', { name: 'List: waiting' })).toBeDefined();
});

it.each([null, 'Newer task', 'return'])('clears a submitted agenda draft after switching people, preserving newer text=%s', async (edit) => {
  let finish!: (response: Response) => void;
  const client = createAPIClient(async (input, init) => {
    const request = input instanceof Request ? input : new Request(input, init);
    if (isStatus(request)) return readyStatus();
    if (request.method === 'POST') return new Promise<Response>(resolve => { finish = resolve; });
    return Response.json({ project: 'example', items: [] });
  });
  const view = render(PersonAgenda, { client, personID: 901 });
  await openForm();
  await typeTask('Call Ann');
  await fireEvent.click(screen.getByRole('button', { name: 'Add task' }));
  await waitFor(() => expect(finish).toBeDefined());
  await view.rerender({ personID: 902 });
  if (edit === 'return') {
    await view.rerender({ personID: 901 });
    await screen.findByLabelText('New task');
  } else if (edit) {
    await view.rerender({ personID: 901 });
    await fireEvent.input(await screen.findByLabelText('New task'), { target: { value: edit } });
    await view.rerender({ personID: 902 });
  }
  await act(async () => { finish(Response.json({ item: item('created', 'Call Ann') }, { status: 201 })); });
  await waitFor(() => expect(textDraft('agenda', '901').read()).toBe(edit === 'return' ? '' : edit ?? ''));
  if (edit === 'return') {
    await waitFor(() => expect(screen.getByLabelText('New task')).toHaveProperty('value', ''));
    return;
  }
  await view.rerender({ personID: 901 });
  if (edit) expect(await screen.findByLabelText('New task')).toHaveProperty('value', edit);
  else {
    await openForm();
    expect(screen.getByLabelText('New task')).toHaveProperty('value', '');
  }
});

it('removes a draft entry when its agenda text is erased', async () => {
  const client = createAPIClient(async input => {
    const request = input instanceof Request ? input : new Request(input);
    return isStatus(request) ? readyStatus() : Response.json({ project: 'example', items: [] });
  });
  render(PersonAgenda, { client, personID: 905 });
  await openForm();
  await typeTask('Temporary task');
  expect(Object.keys(localStorage).some(key => key.includes('agenda%3A905'))).toBe(true);
  await typeTask('');
  expect(Object.keys(localStorage).some(key => key.includes('agenda%3A905'))).toBe(false);
});



it('keeps a newer agenda draft from another view when an older view adds a task', async () => {
  const onAnnounce = vi.fn();
  let finish!: (response: Response) => void;
  const client = createAPIClient(async (input, init) => {
    const request = input instanceof Request ? input : new Request(input, init);
    if (isStatus(request)) return readyStatus();
    if (request.method === 'POST') return new Promise<Response>(resolve => { finish = resolve; });
    return Response.json({ project: 'example', items: [] });
  });
  const first = render(PersonAgenda, { client, personID: 909, onAnnounce });
  await openForm();
  await typeTask('Older task');
  await fireEvent.click(within(first.container).getByRole('button', { name: 'Add task' }));
  await waitFor(() => expect(finish).toBeDefined());
  const second = render(PersonAgenda, { client, personID: 909 });
  const newer = await within(second.container).findByLabelText('New task');
  await fireEvent.input(newer, { target: { value: 'Newer task' } });
  await act(async () => { finish(Response.json({ item: item('one', 'Older task') }, { status: 201 })); });
  await waitFor(() => expect(onAnnounce).toHaveBeenCalledWith('Task added.'));
  first.unmount(); second.unmount();
  const reopened = render(PersonAgenda, { client, personID: 909 });
  expect(await within(reopened.container).findByLabelText('New task')).toHaveProperty('value', 'Newer task');
});

it('reuses the request after a lost response and a remount', async () => {
  const keys: (string | null)[] = [];
  const tasks = new Map<string | null, ReturnType<typeof item>>();
  const client = createAPIClient(async (input, init) => {
    const request = input instanceof Request ? input : new Request(input, init);
    if (isStatus(request)) return readyStatus();
    if (request.method === 'POST') {
      const key = request.headers.get('Idempotency-Key');
      keys.push(key);
      if (!tasks.has(key)) tasks.set(key, item(`task-${tasks.size}`, 'Follow up'));
      if (keys.length === 1) throw new TypeError('Lost response');
      return Response.json({ item: tasks.get(key) }, { status: 201 });
    }
    return Response.json({ project: 'example', items: [...tasks.values()] });
  });
  const first = render(PersonAgenda, { client, personID: 981 });
  await openForm();
  await typeTask('Follow up');
  await fireEvent.click(screen.getByRole('button', { name: 'Add task' }));
  await waitFor(() => expect(keys).toHaveLength(1));
  await screen.findByRole('button', { name: 'Retry' });
  first.unmount();
  const other = render(PersonAgenda, { client, personID: 982 });
  await screen.findByText('Follow up');
  other.unmount();
  render(PersonAgenda, { client, personID: 981 });
  await waitFor(() => expect(screen.getByRole('button', { name: 'Add task' })).toHaveProperty('disabled', false));
  await fireEvent.click(screen.getByRole('button', { name: 'Add task' }));
  await waitFor(() => expect(keys).toHaveLength(2));
  expect(tasks.size).toBe(1);
});

it('updates the replacement agenda after an earlier view completes', async () => {
  let finish!: (response: Response) => void;
  let created = false;
  const client = createAPIClient(async (input, init) => {
    const request = input instanceof Request ? input : new Request(input, init);
    if (isStatus(request)) return readyStatus();
    if (request.method === 'POST') return new Promise<Response>(resolve => { finish = resolve; });
    return Response.json({ project: 'example', items: created ? [item('created', 'Call Ann')] : [] });
  });
  const first = render(PersonAgenda, { client, personID: 983 });
  await openForm();
  await typeTask('Call Ann');
  await fireEvent.click(screen.getByRole('button', { name: 'Add task' }));
  await waitFor(() => expect(finish).toBeDefined());
  first.unmount();
  const other = render(PersonAgenda, { client, personID: 984 });
  await screen.findByText('No tasks yet');
  other.unmount();
  render(PersonAgenda, { client, personID: 983 });
  expect(await screen.findByLabelText('New task')).toHaveProperty('value', 'Call Ann');
  created = true;
  await act(async () => { finish(Response.json({ item: item('created', 'Call Ann') }, { status: 201 })); });
  await waitFor(() => expect(textDraft('agenda', '983').read()).toBe(''));
  await waitFor(() => expect(screen.queryByDisplayValue('Call Ann')).toBeNull());
  expect(await screen.findByText('Call Ann')).toBeDefined();
});

it('creates a deliberate new task with the same title after a confirmed submission', async () => {
  const keys: (string | null)[] = [];
  const tasks = new Map<string | null, ReturnType<typeof item>>();
  const client = createAPIClient(async (input, init) => {
    const request = input instanceof Request ? input : new Request(input, init);
    if (isStatus(request)) return readyStatus();
    if (request.method === 'POST') {
      const key = request.headers.get('Idempotency-Key');
      keys.push(key);
      if (!tasks.has(key)) tasks.set(key, item(`task-${tasks.size}`, 'Follow up'));
      return Response.json({ item: tasks.get(key) }, { status: 201 });
    }
    return Response.json({ project: 'example', items: [...tasks.values()] });
  });
  const first = render(PersonAgenda, { client, personID: 987 });
  await openForm();
  await typeTask('Follow up');
  await fireEvent.click(screen.getByRole('button', { name: 'Add task' }));
  await screen.findByText('Follow up');
  first.unmount();
  render(PersonAgenda, { client, personID: 987 });
  await screen.findByText('Follow up');
  await openForm();
  await typeTask('Follow up');
  await fireEvent.click(screen.getByRole('button', { name: 'Add task' }));
  await waitFor(() => expect(keys).toHaveLength(2));
  expect(keys[0]).toBeTruthy();
  expect(tasks.size).toBe(2);
});
