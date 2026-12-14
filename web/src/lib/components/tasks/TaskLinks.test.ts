import { taskCreationClient, taskLookup, taskOutboundMetadata } from './fixtures.test-support';
import { tick } from 'svelte';
import { SvelteMap } from 'svelte/reactivity';
import { getTaskIntegrationStatus } from '../../api/generated/api/api';
import { conversationTaskStatusKey, type ConversationTaskStatus } from './task-status';
import { fireEvent, render, screen, waitFor, within } from '@testing-library/svelte';
import { afterEach, describe, expect, it, vi } from 'vitest';

import { createAPIClient } from '../../api/client';
import { chooseSelectOption } from '../../../test/kit-ui';
import TaskLinks from './TaskLinks.svelte';
import { KataReadiness, kataReadinessKey } from '../../kata/kata-ready.svelte';

function expectOneInitialTaskRead(requests: Request[]): void {
  expect(requests.filter(request => request.url.endsWith('/integrations/tasks/status'))).toHaveLength(1);
  expect(requests.filter(request => request.method === 'GET' && request.url.endsWith('/messages/42/tasks'))).toHaveLength(1);
}

describe('TaskLinks', () => {
  afterEach(() => {
    localStorage.setItem('msgvault.tasks.setup-notice-hidden', 'false');
    window.dispatchEvent(Object.assign(new Event('storage'), {
      key: 'msgvault.tasks.setup-notice-hidden', newValue: 'false', storageArea: localStorage
    }));
  });

  it('unlinks two tasks from the same message in sequence', async () => {
    let tasks = [{ id: 'one', title: 'First task' }, { id: 'two', title: 'Second task' }];
    const client = createAPIClient(async input => {
      const request = input as Request;
      if (request.url.endsWith('/status')) return Response.json({ state: 'ready', project: 'example' });
      if (request.method === 'DELETE') {
        tasks = tasks.filter(task => !request.url.endsWith(`/${task.id}`));
        return Response.json({ task: { id: 'removed', title: 'Removed' } });
      }
      return Response.json(taskLookup({ tasks }));
    });
    render(TaskLinks, { client, messageId: 42, title: 'Synthetic' });
    await fireEvent.click(await screen.findByRole('button', { name: 'Unlink First task' }));
    await waitFor(() => expect(screen.queryByText('First task')).toBeNull());
    const second = screen.getByRole('button', { name: 'Unlink Second task' });
    expect(second).toHaveProperty('disabled', false);
    await fireEvent.click(second);
    await waitFor(() => expect(screen.queryByText('Second task')).toBeNull());
  });

  it('clears lookup errors after refresh', async () => {
    let lookups = 0;
    const client = createAPIClient(async input => {
      if ((input as Request).url.endsWith('/status')) return Response.json({ state: 'ready', project: 'example' });
      if (++lookups === 1) return Response.json({ message: 'Lookup failed' }, { status: 503 });
      return Response.json(taskLookup({ tasks: [{ id: 'one', title: 'Review notes' }] }));
    });
    const view = render(TaskLinks, { client, messageId: 42, title: 'Synthetic', refresh: 0 });
    await screen.findByText('Lookup failed');
    await view.rerender({ refresh: 1 });
    await screen.findByText('Review notes');
    expect(screen.queryByText('Lookup failed')).toBeNull();
  });

  it('keeps linked rows while refresh is pending', async () => {
    let respond: ((response: Response) => void) | undefined;
    let hold = false;
    const client = createAPIClient(async input => {
      if ((input as Request).url.endsWith('/status')) return Response.json({ state: 'ready', project: 'example' });
      if (hold) return new Promise<Response>(resolve => { respond = resolve; });
      return Response.json(taskLookup({ tasks: [{ id: 'one', title: 'Review notes' }] }));
    });
    const view = render(TaskLinks, { client, messageId: 42, title: 'Synthetic', refresh: 0 });
    await screen.findByText('Review notes');
    hold = true;
    await view.rerender({ refresh: 1 });
    await waitFor(() => expect(respond).toBeDefined());
    expect(screen.getByText('Review notes')).toBeDefined();
  });

  it("preserves an open creation draft and retry identity across another message's failed status refresh", async () => {
    const requests: Request[] = [];
    let statusCalls = 0;
    const client = createAPIClient(async (input) => {
      const request = input as Request;
      const path = new URL(request.url).pathname;
      if (path.endsWith('/tasks/status')) return ++statusCalls === 2
        ? Response.json({ message: 'Status unavailable' }, { status: 503 })
        : Response.json({ state: 'ready', project: 'example' });
      if (request.method === 'POST') {
        requests.push(request);
        return requests.length === 1
          ? Response.json({ message: 'Create response unavailable' }, { status: 503 })
          : Response.json({ task: { id: 'task-1', title: 'Draft title' } }, { status: 201 });
      }
      return Response.json(taskLookup());
    });
    const statuses = new SvelteMap<string, ConversationTaskStatus['latest']>();
    const shared: ConversationTaskStatus = {
      load: async () => {
        const response = await getTaskIntegrationStatus(client);
        statuses.set('latest', response.data ?? { state: 'unreachable', message: 'Status unavailable' });
        return response;
      },
      get latest() { return statuses.get('latest'); },
    };
    const context = new Map([[conversationTaskStatusKey, shared]]);
    const oncomplete = vi.fn();
    render(TaskLinks, { props: { client, mode: 'add', messageId: 42, title: 'Follow up', oncomplete }, context });
    const title = await screen.findByLabelText('Task title');
    await fireEvent.input(title, { target: { value: 'Draft title' } });
    await fireEvent.input(screen.getByLabelText('Description'), { target: { value: 'Draft notes' } });
    await chooseSelectOption(screen.getByLabelText('Priority'), 'High');
    await fireEvent.input(screen.getByLabelText('Labels'), { target: { value: 'mail, follow-up' } });
    await fireEvent.click(screen.getByRole('button', { name: 'Create task' }));
    await screen.findByText('Create response unavailable');

    render(TaskLinks, { props: { client, messageId: 43, title: 'Another message', showSetup: false }, context });
    await screen.findByText('Task integration unreachable: Status unavailable');
    expect(screen.getByLabelText('Task title')).toBe(title);
    expect(title).toHaveProperty('value', 'Draft title');
    expect(screen.getByLabelText('Description')).toHaveProperty('value', 'Draft notes');
    expect(screen.getByLabelText('Priority').textContent).toContain('High');
    expect(screen.getByLabelText('Labels')).toHaveProperty('value', 'mail, follow-up');
    expect(screen.getByRole('button', { name: 'Create task' })).toHaveProperty('disabled', true);
    await fireEvent.submit(title.closest('form')!);
    expect(requests).toHaveLength(1);

    await shared.load();
    await waitFor(() => expect(screen.getByRole('button', { name: 'Create task' })).toHaveProperty('disabled', false));
    await fireEvent.click(screen.getByRole('button', { name: 'Create task' }));
    await waitFor(() => expect(oncomplete).toHaveBeenCalledOnce());
    expect(requests).toHaveLength(2);
    expect(requests[1]!.headers.get('X-Request-Id')).toBe(requests[0]!.headers.get('X-Request-Id'));
    await expect(requests[1]!.clone().text()).resolves.toBe(await requests[0]!.clone().text());
  });

  it('keeps the create form mounted while action is not create', async () => {
    const props = { client: taskCreationClient(), mode: 'add' as const, messageId: 42, title: 'Follow up' };
    const view = render(TaskLinks, { ...props, action: 'create' });
    await fireEvent.input(await screen.findByLabelText('Task title'), { target: { value: 'Revised follow up' } });
    await fireEvent.input(screen.getByLabelText('Description'), { target: { value: 'Draft notes' } });
    await view.rerender({ ...props, action: 'existing' });
    await view.rerender({ ...props, action: 'create' });
    expect(screen.getByLabelText('Task title')).toHaveProperty('value', 'Revised follow up');
    expect(screen.getByLabelText('Description')).toHaveProperty('value', 'Draft notes');
  });

  it('completes creation without refreshing the closing add surface', async () => {
    const reads: Request[] = [];
    const oncomplete = vi.fn();
    render(TaskLinks, { client: taskCreationClient(reads), mode: 'add', messageId: 42, title: 'Follow up', oncomplete });
    await fireEvent.click(await screen.findByRole('button', { name: 'Create task' }));
    await waitFor(() => expect(oncomplete).toHaveBeenCalledOnce());
    await tick();
    expectOneInitialTaskRead(reads);
  });
  it('hides earlier cached titles when another card reports authentication required', async () => {
    let probes = 0;
    const client = createAPIClient(async (input) => {
      const path = new URL((input as Request).url).pathname;
      if (path.endsWith('/tasks/status')) return Response.json(++probes === 1
        ? { state: 'ready', project: 'example' }
        : { state: 'authentication_required', message: 'Task service authentication is required.' });
      return Response.json(path.endsWith('/messages/42/tasks')
        ? taskLookup({ tasks: [{ id: 'task-1', title: 'Earlier cached task' }] })
        : taskLookup({ state: 'authentication_required', complete: false }, 43));
    });
    const statuses = new SvelteMap<string, ConversationTaskStatus['latest']>();
    const shared: ConversationTaskStatus = {
      load: async () => {
        const response = await getTaskIntegrationStatus(client);
        statuses.set('latest', response.data);
        return response;
      },
      get latest() { return statuses.get('latest'); },
    };
    const context = new Map([[conversationTaskStatusKey, shared]]);
    const owner = render(TaskLinks, { props: { client, messageId: 42, title: 'First email' }, context });
    expect(await screen.findByText('Earlier cached task')).toBeDefined();
    expect(screen.getByRole('button', { name: 'Unlink Earlier cached task' })).toHaveProperty('disabled', false);
    const later = render(TaskLinks, { props: { client, messageId: 43, title: 'Second email', showSetup: false }, context });
    await waitFor(() => expect(later.container.querySelector('[role="status"]')).toBeNull());
    await screen.findByText('Task integration authentication_required: Task service authentication is required.');
    expect(screen.queryByText('Earlier cached task')).toBeNull();
    expect(screen.queryByRole('button', { name: /^Unlink/ })).toBeNull();
    expect(owner.container.querySelector('[role="alert"]')).toBeTruthy();
    expect(screen.getAllByRole('button', { name: 'Open Settings' })).toHaveLength(1);
  });

  it('keeps a later empty card hidden while its lookup waits after shared status is unreachable', async () => {
    let finish!: (response: Response) => void;
    const lookup = new Promise<Response>(resolve => { finish = resolve; });
    const fetchFn = vi.fn<typeof fetch>(async () => lookup);
    const status = { state: 'unreachable' as const, message: 'Task service is unreachable.' };
    const shared: ConversationTaskStatus = { latest: status, load: async () => ({ data: status, response: Response.json(status) }) };
    render(TaskLinks, {
      props: { client: createAPIClient(fetchFn), messageId: 43, title: 'Later email', showSetup: false },
      context: new Map([[conversationTaskStatusKey, shared]]),
    });
    await waitFor(() => expect(fetchFn).toHaveBeenCalledOnce());
    expect(screen.queryByRole('region', { name: 'Linked tasks' })).toBeNull();
    finish(Response.json(taskLookup({ state: 'unavailable', complete: false }, 43)));
    await waitFor(() => expect(fetchFn.mock.settledResults[0]?.type).toBe('fulfilled'));
    await tick();
    expect(screen.queryByRole('region', { name: 'Linked tasks' })).toBeNull();
  });

  it('shows the project once above distinct linked tasks', async () => {
    const client = createAPIClient(async input => Response.json((input as Request).url.endsWith('/status')
      ? { state: 'ready', project: 'garden' }
      : taskLookup({ tasks: [{ id: 'one', title: 'Plant seeds' }, { id: 'two', title: 'Water plants' }] })));
    render(TaskLinks, { client, messageId: 42, title: 'Synthetic' });
    const first = await screen.findByText('Plant seeds');
    expect(screen.getByText('Water plants')).toBeDefined();
    const projects = screen.getAllByText('Tasks · garden');
    expect(projects).toHaveLength(1);
    expect(projects[0].compareDocumentPosition(first) & Node.DOCUMENT_POSITION_FOLLOWING).toBeTruthy();
  });

  it('shows loading and permits create and unlink on a partial index', async () => {
    let resolve!: (response: Response) => void;
    const fetchFn = vi.fn<typeof fetch>((input) => {
      const request = input instanceof Request ? input : new Request(input);
      if (request.url.endsWith('/integrations/tasks/status')) return Promise.resolve(Response.json({ state: 'ready', project: 'project', message: 'Ready' }));
      return new Promise((done) => { resolve = done; });
    });
    const view = render(TaskLinks, { client: createAPIClient(fetchFn), messageId: 42, title: 'Synthetic' });
    expect(screen.getByRole('status').textContent).toContain('Loading linked tasks');
    await waitFor(() => expect(resolve).toBeTypeOf('function'));
    resolve(Response.json(taskLookup({ state: 'partial', complete: false, last_scan: '2026-07-19T01:00:00Z', remote_revision: 'remote-1', reason: 'safety_limit', tasks: [{ id: 'task-1', title: 'Follow up', revision: 'r1' }] })));
    expect(await screen.findByText('Follow up')).toBeDefined();
    expect(screen.getByRole('alert').textContent).toContain('Some linked tasks may be missing');
    expect(screen.getByRole('alert').textContent).toContain('2026');
    expect(screen.getByRole('button', { name: 'Unlink Follow up' })).toHaveProperty('disabled', false);
    view.unmount();
    const addClient = createAPIClient(async input => Response.json((input as Request).url.endsWith('/status')
      ? { state: 'ready', project: 'project', message: 'Ready' }
      : taskLookup({ state: 'partial', complete: false, last_scan: '2026-07-19T01:00:00Z', remote_revision: 'remote-1', reason: 'safety_limit', tasks: [{ id: 'task-1', title: 'Follow up', revision: 'r1' }] })));
    render(TaskLinks, { client: addClient, mode: 'add', messageId: 42, title: 'Synthetic' });
    expect(await screen.findByRole('button', { name: 'Create task' })).toBeDefined();
  });

  it('requests linked tasks without waiting for integration status', async () => {
    let resolveStatus!: (response: Response) => void;
    const requested: string[] = [];
    const fetchFn = vi.fn<typeof fetch>((input) => {
      const request = input instanceof Request ? input : new Request(input);
      if (request.url.endsWith('/integrations/tasks/status')) {
        requested.push('status');
        return new Promise((done) => { resolveStatus = done; });
      }
      requested.push('tasks');
      return Promise.resolve(Response.json({ state: 'ready', complete: true, tasks: [{ id: 'task-1', title: 'Parallel task' }] }));
    });
    render(TaskLinks, { client: createAPIClient(fetchFn), messageId: 42, title: 'Synthetic' });
    await waitFor(() => expect(requested).toEqual(['status', 'tasks']));
    expect(screen.queryByText('Parallel task')).toBeNull();
    resolveStatus(Response.json({ state: 'ready', project: 'project', message: 'Ready' }));
    expect(await screen.findByText('Parallel task')).toBeDefined();
  });

  it('loads last-good cached links even when the integration status request fails', async () => {
    render(TaskLinks, { client: createAPIClient(vi.fn(async (input) => {
      const request = input instanceof Request ? input : new Request(input);
      return request.url.endsWith('/integrations/tasks/status')
        ? Response.json({ message: 'Status temporarily unavailable' }, { status: 503 })
        : Response.json(taskLookup({ state: 'unavailable', complete: false, reason: 'daemon_unavailable', tasks: [{ id: 'task-1', title: 'Cached task' }] }));
    })), messageId: 42, title: 'Synthetic' });
    expect(await screen.findByText('Cached task')).toBeDefined();
    expect(screen.getByRole('alert').textContent).toContain('unavailable');
    expect(screen.getByRole('button', { name: 'Unlink Cached task' })).toHaveProperty('disabled', true);
  });

  it.each(['disabled', 'not_found', 'unreachable', 'incompatible', 'wrong_project'])(
    'keeps cached tasks visible but disables mutations when integration status is %s',
    async (integrationState) => {
      const requests: Request[] = [];
      const onsettings = vi.fn();
      render(TaskLinks, { client: createAPIClient(vi.fn(async (input) => {
        const request = input instanceof Request ? input : new Request(input);
        requests.push(request);
        return request.url.endsWith('/integrations/tasks/status')
          ? Response.json({ state: integrationState, project: 'project', message: `Integration reason: ${integrationState}` })
          : Response.json(taskLookup({ tasks: [{ id: 'task-1', title: 'Cached task' }] }));
      })), messageId: 42, title: 'Synthetic', onsettings });

      expect(await screen.findByText('Cached task')).toBeDefined();
      const unlink = screen.getByRole('button', { name: 'Unlink Cached task' });
      expect((unlink as HTMLButtonElement).disabled).toBe(true);
      expect(screen.getByRole(integrationState === 'disabled' ? 'status' : 'alert').textContent).toContain(`Integration reason: ${integrationState}`);
      await fireEvent.click(unlink);
      expect(requests.some((request) => request.method === 'DELETE')).toBe(false);
      await fireEvent.click(screen.getByRole('button', { name: integrationState === 'disabled' ? 'Set up' : 'Open Settings' }));
      expect(onsettings).toHaveBeenCalledOnce();
    }
  );

  it('drops the disabled notice from the list while Kata is ready, keeping linked tasks and the add dialog notice', async () => {
    const client = createAPIClient(async input => {
      const url = (input as Request).url;
      if (url.endsWith('/integrations/kata/status')) return Response.json({ state: 'ready', project: 'example' });
      if (url.endsWith('/status')) return Response.json({ state: 'disabled', message: 'Task integration is disabled.' });
      return Response.json(taskLookup({ tasks: [{ id: 'cached', title: 'Cached task' }] }));
    });
    const readiness = new KataReadiness(client);
    const context = new Map([[kataReadinessKey, readiness]]);
    try {
      await waitFor(() => expect(readiness.ready).toBe(true));
      const reader = render(TaskLinks, { props: { client, messageId: 42, title: 'Synthetic' }, context });
      await screen.findByText('Cached task');
      expect(screen.queryByText('Task integration is disabled.')).toBeNull();
      reader.unmount();
      const dialog = render(TaskLinks, { props: { client, messageId: 42, title: 'Synthetic', mode: 'add' }, context });
      expect(await screen.findByText('Task integration is disabled.')).toBeDefined();
      dialog.unmount();
    } finally { readiness.dispose(); }
  });

  it.each([
    ['unreachable', false],
    ['disabled', true],
  ])('shows the disabled notice in the list only when Kata is known to be off (%s)', async (kataState, shown) => {
    const client = createAPIClient(async input => {
      const url = (input as Request).url;
      if (url.endsWith('/integrations/kata/status')) return Response.json({ state: kataState });
      if (url.endsWith('/status')) return Response.json({ state: 'disabled', message: 'Task integration is disabled.' });
      return Response.json(taskLookup({ tasks: [{ id: 'cached', title: 'Cached task' }] }));
    });
    const readiness = new KataReadiness(client);
    try {
      render(TaskLinks, { props: { client, messageId: 42, title: 'Synthetic' }, context: new Map([[kataReadinessKey, readiness]]) });
      await screen.findByText('Cached task');
      await waitFor(() => expect(readiness.absent).toBe(shown));
      expect(readiness.ready).toBe(false);
      expect(screen.queryByText('Task integration is disabled.') !== null).toBe(shown);
    } finally { readiness.dispose(); }
  });

  it('keeps the setup notice hidden after remount when storage rejects writes', async () => {
    const setItem = vi.spyOn(localStorage, 'setItem').mockImplementation(() => { throw new DOMException('full', 'QuotaExceededError'); });
    try {
      const client = createAPIClient(vi.fn(async (input) => {
        const request = input instanceof Request ? input : new Request(input);
        return request.url.endsWith('/integrations/tasks/status')
          ? Response.json({ state: 'disabled', project: 'project', message: 'Task integration is disabled.' })
          : Response.json(taskLookup({ tasks: [{ id: 'task-1', title: 'Cached task' }] }));
      }));
      const first = render(TaskLinks, { client, messageId: 42, title: 'Synthetic' });
      await fireEvent.click(await screen.findByRole('button', { name: "Don't show again" }));
      first.unmount();

      render(TaskLinks, { client, messageId: 42, title: 'Synthetic' });
      expect(await screen.findByText('Cached task')).toBeDefined();
      expect(screen.queryByRole('button', { name: "Don't show again" })).toBeNull();
    } finally {
      setItem.mockRestore();
    }
  });

  it('hides the disabled setup notice in the reader once asked, and keeps failures and the add dialog', async () => {
    let integrationState = 'disabled';
    const client = createAPIClient(vi.fn(async (input) => {
      const request = input instanceof Request ? input : new Request(input);
      return request.url.endsWith('/integrations/tasks/status')
        ? Response.json({ state: integrationState, project: 'project', message: 'Task integration is disabled.' })
        : Response.json(taskLookup({ tasks: [{ id: 'task-1', title: 'Cached task' }] }));
    }));
    const first = render(TaskLinks, { client, messageId: 42, title: 'Synthetic' });
    await fireEvent.click(await screen.findByRole('button', { name: "Don't show again" }));
    expect(screen.queryByRole('status')).toBeNull();
    expect(screen.queryByRole('button', { name: 'Set up' })).toBeNull();
    expect(screen.getByText('Cached task')).toBeDefined();
    first.unmount();

    const reopened = render(TaskLinks, { client, messageId: 42, title: 'Synthetic' });
    expect(await screen.findByText('Cached task')).toBeDefined();
    expect(screen.queryByRole('status')).toBeNull();
    expect(screen.queryByRole('button', { name: 'Set up' })).toBeNull();
    reopened.unmount();

    const dialog = render(TaskLinks, { client, mode: 'add', messageId: 42, title: 'Synthetic' });
    expect(await screen.findByRole('button', { name: 'Set up' })).toBeDefined();
    expect(screen.queryByRole('button', { name: "Don't show again" })).toBeNull();
    dialog.unmount();

    integrationState = 'unreachable';
    render(TaskLinks, { client, messageId: 42, title: 'Synthetic' });
    expect((await screen.findByRole('alert')).textContent).toContain('unreachable');
    expect(screen.getByRole('button', { name: 'Open Settings' })).toBeDefined();
  });

  it.each([
    ['authentication_required', 'Authentication is required'],
    ['incompatible', 'incompatible'],
    ['unavailable', 'The task service is unavailable; safe cached links may be shown.'],
    ['stale', 'stale'],
    ['disabled', 'disabled'],
    ['not_found', 'not found'],
    ['wrong_project', 'wrong project']
  ])(
    'keeps cached tasks visible but disables mutations when the index state is %s even with a ready integration',
    async (state, copy) => {
      const client = createAPIClient(vi.fn(async (input) => {
        const request = input instanceof Request ? input : new Request(input);
        return request.url.endsWith('/integrations/tasks/status')
          ? Response.json({ state: 'ready', project: 'project', message: 'Ready' })
          : Response.json(taskLookup({ state, complete: false, tasks: state === 'authentication_required' ? [] : [{ id: 'task-1', title: 'Cached task' }] }));
      }));
      const view = render(TaskLinks, { client, mode: 'list', messageId: 42, title: 'Synthetic' });

      const alert = await screen.findByRole('alert');
      expect(alert.textContent?.toLowerCase()).toContain(copy.toLowerCase());
      expect(screen.queryByText('Cached task') !== null).toBe(state !== 'authentication_required');
      if (state !== 'authentication_required') expect(screen.getByRole('button', { name: 'Unlink Cached task' })).toHaveProperty('disabled', true);
      view.unmount();
      render(TaskLinks, { client, mode: 'add', messageId: 42, title: 'Synthetic' });
      await screen.findByRole('alert');
      expect(screen.queryByRole('button', { name: 'Create task' })).toBeNull();
    }
  );

  it('explains unsupported disk persistence while keeping safe current-session mutations ready', async () => {
    render(TaskLinks, { client: createAPIClient(vi.fn(async (input) => {
      const request = input instanceof Request ? input : new Request(input);
      return request.url.endsWith('/integrations/tasks/status')
        ? Response.json({ state: 'ready', project: 'project', message: 'Ready' })
        : Response.json(taskLookup({ reason: 'cache_persistence_unsupported', tasks: [{ id: 'task-1', title: 'Current-session task' }] }));
    })), messageId: 42, title: 'Synthetic' });

    expect(await screen.findByText('Current-session task')).toBeDefined();
    expect(screen.getByRole('status').textContent).toContain('not persisted to disk');
    expect((screen.getByRole('button', { name: 'Unlink Current-session task' }) as HTMLButtonElement).disabled).toBe(false);
  });

  it('ignores a late response for the previously selected message', async () => {
    const responses = new Map<number, (response: Response) => void>();
    const fetchFn = vi.fn<typeof fetch>((input) => {
      const request = input instanceof Request ? input : new Request(input);
      if (request.url.endsWith('/integrations/tasks/status')) return Promise.resolve(Response.json({ state: 'ready', project: 'project', message: 'Ready' }));
      const id = Number(request.url.match(/messages\/(\d+)\/tasks/)?.[1]);
      return new Promise((resolve) => responses.set(id, resolve));
    });
    const view = render(TaskLinks, { client: createAPIClient(fetchFn), messageId: 42, title: 'Message A' });
    await waitFor(() => expect(responses.has(42)).toBe(true));
    await view.rerender({ client: createAPIClient(fetchFn), messageId: 43, title: 'Message B' });
    expect(screen.queryByText('Task A')).toBeNull();
    await waitFor(() => expect(responses.has(43)).toBe(true));
    responses.get(43)!(Response.json(taskLookup({ tasks: [{ id: 'task-b', title: 'Task B' }] }, 43)));
    expect(await screen.findByText('Task B')).toBeDefined();
    responses.get(42)!(Response.json(taskLookup({ tasks: [{ id: 'task-a', title: 'Task A' }] })));
    await Promise.resolve();
    expect(screen.queryByText('Task A')).toBeNull();
    expect(screen.getByText('Task B')).toBeDefined();
  });

  it('does not let an unlink settlement mutate a newly selected message', async () => {
    let resolveDelete!: (response: Response) => void;
    const requests: Request[] = [];
    const fetchFn = vi.fn<typeof fetch>((input) => {
      const request = input instanceof Request ? input : new Request(input);
      requests.push(request);
      if (request.url.endsWith('/integrations/tasks/status')) return Promise.resolve(Response.json({ state: 'ready', project: 'project', message: 'Ready' }));
      if (request.method === 'DELETE') return new Promise((resolve) => { resolveDelete = resolve; });
      const id = Number(request.url.match(/messages\/(\d+)\/tasks/)?.[1]);
      return Promise.resolve(Response.json(taskLookup({ tasks: [{ id: `task-${id}`, title: `Task ${id}` }] }, id)));
    });
    const client = createAPIClient(fetchFn);
    const view = render(TaskLinks, { client, messageId: 42, title: 'Message A' });
    await fireEvent.click(await screen.findByRole('button', { name: 'Unlink Task 42' }));
    await waitFor(() => expect(resolveDelete).toBeTypeOf('function'));
    await view.rerender({ client, messageId: 43, title: 'Message B' });
    expect(screen.queryByText('Task 42')).toBeNull();
    expect(await screen.findByText('Task 43')).toBeDefined();
    resolveDelete(Response.json({ task: { id: 'task-42', project: 'project', title: 'Task 42', revision: 'r2' } }));
    await Promise.resolve();
    expect(screen.getByText('Task 43')).toBeDefined();
    expect(screen.queryByText('Task 42')).toBeNull();
    expect(requests.filter((request) => request.method === 'GET' && request.url.includes('/messages/42/tasks'))).toHaveLength(1);
  });

  it('provides existing-task metadata and links a selected task', async () => {
    const requests: Request[] = [];
    const oncomplete = vi.fn();
    const fetchFn = vi.fn<typeof fetch>(async (input) => {
      const request = input instanceof Request ? input : new Request(input); requests.push(request);
      if (request.url.endsWith('/integrations/tasks/status')) return Response.json({ state: 'ready', project: 'project', message: 'Ready' });
      if (request.url.includes('/integrations/tasks/search')) return Response.json({ tasks: [{ id: 'task-1', title: 'Synthetic result', revision: 'r1' }, { id: 'task-2', title: 'Synthetic result', revision: 'r2' }], truncated: false });
      if (request.method === 'POST') return Response.json({ task: { id: 'task-1', project: 'project', title: 'Linked', revision: 'r1' } }, { status: 201 });
      return Response.json(taskLookup({ last_scan: '2026-07-19T01:00:00Z', outbound_metadata: { ...taskOutboundMetadata, sent_at: '2026-07-18T12:00:37Z' } }));
    });
    render(TaskLinks, { client: createAPIClient(fetchFn), mode: 'add', action: 'existing', messageId: 42, title: 'Synthetic', oncomplete });
    expect(await screen.findByRole('radio', { name: 'Synthetic result · task-1' })).toBeDefined();
    const existing = within(screen.getByRole('region', { name: 'Linked tasks' }));
    expect(existing.getByText('archive-a')).toBeTruthy();
    expect(existing.getByText('Sent at').nextElementSibling?.textContent).toBe('2026-07-18T12:00:37Z');
    expect(existing.getByText('When linked')).toBeTruthy();
    await fireEvent.click(screen.getByRole('radio', { name: 'Synthetic result · task-2' }));
    const search = requests.find(request => new URL(request.url).pathname.endsWith('/integrations/tasks/search'))!;
    expect(new URL(search.url).searchParams.has('q')).toBe(false);
    await fireEvent.click(screen.getByRole('button', { name: 'Link task' }));
    await waitFor(() => expect(requests.some((request) => request.method === 'POST')).toBe(true));
    const post = requests.find((request) => request.method === 'POST')!;
    await expect(post.clone().json()).resolves.toMatchObject({ task_id: 'task-2' });
    expect(post.headers.get('X-Request-Id')).toBeTruthy();
    const body = await post.clone().json() as { added_at?: string };
    expect(body.added_at).toMatch(/^\d{4}-\d{2}-\d{2}T/);
    await waitFor(() => expect(oncomplete).toHaveBeenCalledOnce());
    expectOneInitialTaskRead(requests);
  });

  it('reuses one request identity and timestamp when retrying the same existing-task link', async () => {
    const posts: Request[] = [];
    const fetchFn = vi.fn<typeof fetch>(async (input) => {
      const request = input instanceof Request ? input : new Request(input);
      if (request.url.endsWith('/integrations/tasks/status')) return Response.json({ state: 'ready', project: 'project', message: 'Ready' });
      if (request.url.includes('/integrations/tasks/search')) return Response.json({ tasks: [{ id: 'task-1', title: 'Synthetic result', revision: 'r1' }], truncated: false });
      if (request.method === 'POST') {
        posts.push(request);
        if (posts.length === 1) return Response.json({ message: 'Unavailable' }, { status: 503 });
        return Response.json({ task: { id: 'task-1', project: 'project', title: 'Linked', revision: 'r2' } }, { status: 201 });
      }
      return Response.json(taskLookup());
    });
    render(TaskLinks, {
      client: createAPIClient(fetchFn), mode: 'add', action: 'existing', messageId: 42, title: 'Synthetic',
    });
    await fireEvent.click(await screen.findByRole('radio', { name: 'Synthetic result · task-1' }));
    const link = screen.getByRole('button', { name: 'Link task' });
    await fireEvent.click(link);
    await screen.findByRole('alert');
    await fireEvent.click(link);
    await waitFor(() => expect(posts).toHaveLength(2));

    expect(posts[0]!.headers.get('X-Request-Id')).toBe(posts[1]!.headers.get('X-Request-Id'));
    await expect(posts[0]!.clone().text()).resolves.toBe(await posts[1]!.clone().text());
  });
});
