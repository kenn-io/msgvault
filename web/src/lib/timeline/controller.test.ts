import { describe, expect, it, vi } from 'vitest';
import { createAPIClient } from '../api/client';
import { TimelineController, type TimelineURLState } from './controller.svelte';
import { golden } from './fixtures.test-support';

function deferred<T>() {
  let resolve!: (value: T) => void;
  const promise = new Promise<T>((done) => { resolve = done; });
  return { promise, resolve };
}

function recording(respond: (query: URLSearchParams, index: number) => Response | Promise<Response>) {
  const requests: Request[] = [];
  const fetchFn = vi.fn<typeof fetch>(async (input) => {
    const request = input as Request;
    requests.push(request);
    return respond(new URL(request.url).searchParams, requests.length - 1);
  });
  return { requests, controller: new TimelineController(createAPIClient(fetchFn)) };
}

const query = (request: Request) => Object.fromEntries(new URL(request.url).searchParams);
const settled = (controller: TimelineController) => vi.waitFor(() => expect(controller.loading).toBe(false));
const day: TimelineURLState = { timelineTab: 'day', timelineDate: '', timelineWith: '', timelineAround: '' };

describe('TimelineController', () => {
  it('loads the view the URL describes and skips a view already on screen', async () => {
    const { controller, requests } = recording(() => Response.json(golden()));
    try {
      controller.applyURLState(day);
      await settled(controller);
      controller.applyURLState(day);
      expect(requests).toHaveLength(1);
      expect(query(requests[0]!)).toEqual({ mode: 'day', format: 'json' });

      controller.applyURLState({ ...day, timelineDate: '2026-10-20' });
      await settled(controller);
      expect(query(requests[1]!)).toEqual({ mode: 'day', date: '2026-10-20', format: 'json' });

      controller.applyURLState({ ...day, timelineTab: 'person', timelineWith: 'person:7' });
      await settled(controller);
      expect(query(requests[2]!)).toEqual({ mode: 'relationship', with: 'person:7', format: 'json' });

      controller.applyURLState({ ...day, timelineTab: 'around', timelineAround: 'msg:14' });
      await settled(controller);
      expect(query(requests[3]!)).toEqual({ mode: 'anchor', around: 'msg:14', before: '5', after: '5', format: 'json' });
    } finally {
      controller.destroy();
    }
  });

  it('asks nothing of the daemon until a person or anchor is chosen', () => {
    const { controller, requests } = recording(() => Response.json(golden()));
    try {
      controller.applyURLState({ ...day, timelineTab: 'person' });
      controller.applyURLState({ ...day, timelineTab: 'around' });
      expect(requests).toHaveLength(0);
      expect(controller.loading).toBe(false);
      expect(controller.result).toBeNull();
    } finally {
      controller.destroy();
    }
  });

  it('cancels the previous request and discards its late completion', async () => {
    const first = deferred<Response>();
    const { controller, requests } = recording((_, index) =>
      index === 0 ? first.promise : Response.json({ ...golden(), mode: 'anchor' }));
    try {
      const superseded = controller.applyURLState(day);
      controller.showAround('msg:14');
      await settled(controller);
      expect(requests[0]!.signal.aborted).toBe(true);
      expect(query(requests[1]!).around).toBe('msg:14');
      const shown = controller.result;
      expect(shown?.mode).toBe('anchor');

      // The Day response arrives after the Around view it lost to.
      first.resolve(Response.json(golden()));
      await superseded;
      expect(controller.result).toBe(shown);
      expect(controller.tab).toBe('around');
      expect(controller.loading).toBe(false);
    } finally {
      controller.destroy();
    }
  });

  it('keeps the result on screen while the same kind of view loads and clears it for another kind', async () => {
    const next = deferred<Response>();
    const { controller } = recording((_, index) => index === 1 ? next.promise : Response.json(golden()));
    try {
      controller.applyURLState(day);
      await settled(controller);
      const shown = controller.result;

      controller.showDate('2026-10-20');
      expect(controller.loading).toBe(true);
      expect(controller.result).toBe(shown);
      next.resolve(Response.json({ ...golden(), window: { from: '2026-10-20', to: '2026-10-20' } }));
      await settled(controller);
      expect(controller.result?.window.from).toBe('2026-10-20');

      controller.showPerson('person:7');
      expect(controller.result).toBeNull();
    } finally {
      controller.destroy();
    }
  });

  it('drops rows from another request when a load fails, and keeps them when their own reload fails', async () => {
    const failure = () => Response.json({ error: 'internal_error', message: 'Failed to build timeline' }, { status: 500 });
    const { controller } = recording((_, index) => index === 0 ? Response.json(golden()) : failure());
    try {
      controller.applyURLState(day);
      await settled(controller);
      await controller.reload();
      expect(controller.error).toBe('Failed to build timeline');
      expect(controller.result).not.toBeNull();

      controller.showDate('2026-10-20');
      await settled(controller);
      expect(controller.error).toBe('Failed to build timeline');
      expect(controller.result).toBeNull();
    } finally {
      controller.destroy();
    }
  });

  it('keeps the candidates of an ambiguous name and loads the one chosen', async () => {
    const { controller, requests } = recording((search) => search.get('with') === 'Alex'
      ? Response.json({
          error: 'ambiguous_reference',
          message: 'Choose a person from candidates',
          candidates: [
            { person_id: 7, participant_id: 17, display_name: 'Alex Example', address: 'alex@example.test' },
            { participant_id: 23, display_name: 'Sam Example', address: 'sam@example.test' },
            { display_name: 'No reference', address: 'none@example.test' },
          ],
        }, { status: 409 })
      : Response.json({ ...golden(), mode: 'relationship' }));
    try {
      controller.showPerson('Alex');
      await settled(controller);
      expect(controller.candidates.map((candidate) => candidate.display_name)).toEqual(['Alex Example', 'Sam Example']);
      expect(controller.error).toBeNull();
      expect(controller.result).toBeNull();

      controller.chooseCandidate(controller.candidates[1]!);
      await settled(controller);
      expect(query(requests.at(-1)!).with).toBe('participant:23');
      expect(controller.candidates).toEqual([]);
      expect(controller.result?.mode).toBe('relationship');
    } finally {
      controller.destroy();
    }
  });

  it('steps past the days on screen and reruns Around when a neighbor count changes', async () => {
    const { controller, requests } = recording((search) => search.get('mode') === 'anchor'
      ? Response.json({ ...golden(), mode: 'anchor' })
      : Response.json({ ...golden(), window: search.get('date')
        ? { from: search.get('date'), to: search.get('date') }
        : { from: '2026-10-21', to: '2026-10-22' } }));
    try {
      controller.applyURLState(day);
      await settled(controller);
      controller.stepDay(1);
      await settled(controller);
      expect(controller.date).toBe('2026-10-23');
      controller.showToday();
      await settled(controller);
      controller.stepDay(-1);
      await settled(controller);
      expect(controller.date).toBe('2026-10-20');
      controller.stepDay(-1);
      await settled(controller);
      expect(controller.date).toBe('2026-10-19');

      controller.showAround('msg:14');
      await settled(controller);
      controller.setNeighbors(0, 3);
      await settled(controller);
      expect(query(requests.at(-1)!)).toMatchObject({ around: 'msg:14', before: '0', after: '3' });
    } finally {
      controller.destroy();
    }
  });

  it('hands navigation to its URL owner and reads again when the view is unchanged', async () => {
    const requests: Request[] = [];
    const commits: Partial<TimelineURLState>[] = [];
    const fetchFn = vi.fn<typeof fetch>(async (input) => {
      requests.push(input as Request);
      return Response.json(golden());
    });
    const controller = new TimelineController(createAPIClient(fetchFn), (patch) => commits.push(patch));
    try {
      controller.applyURLState(day);
      await settled(controller);
      controller.showPerson(' person:7 ');
      // The owner has not applied the new URL yet, so nothing loads.
      expect(commits).toEqual([{ timelineTab: 'person', timelineWith: 'person:7' }]);
      expect(requests).toHaveLength(1);

      controller.showToday();
      await settled(controller);
      expect(commits).toHaveLength(1);
      expect(requests).toHaveLength(2);
    } finally {
      controller.destroy();
    }
  });

  it('cancels an in-flight request when its view goes away and loads again on return', async () => {
    const pending = deferred<Response>();
    const { controller, requests } = recording((search, index) => index === 0
      ? pending.promise
      : Response.json({ ...golden(), window: { from: search.get('date'), to: search.get('date') } }));
    const dated = { ...day, timelineDate: '2026-10-20' };
    const cancelled = controller.applyURLState(dated);
    controller.cancel();
    expect(requests[0]!.signal.aborted).toBe(true);
    pending.resolve(Response.json(golden()));
    await cancelled;
    expect(controller.result).toBeNull();
    expect(controller.loading).toBe(false);

    await controller.applyURLState(dated);
    expect(requests).toHaveLength(2);
    expect(controller.result?.window.from).toBe('2026-10-20');
    controller.destroy();
  });

  it('reads the days up to today again on return, and keeps a chosen date as loaded', async () => {
    let today = '2026-10-22';
    const { controller, requests } = recording((search) => {
      const date = search.get('date') ?? today;
      return Response.json({ ...golden(), window: { from: date, to: date } });
    });
    await controller.applyURLState(day);
    expect(controller.result?.window.to).toBe('2026-10-22');

    // The workspace closes overnight; the archive's day moves on.
    controller.cancel();
    today = '2026-10-23';
    const reopened = controller.applyURLState(day);
    expect(controller.result?.window.to).toBe('2026-10-22');
    await reopened;
    expect(requests).toHaveLength(2);
    expect(controller.result?.window.to).toBe('2026-10-23');

    await controller.applyURLState({ ...day, timelineDate: '2026-10-20' });
    controller.cancel();
    await controller.applyURLState({ ...day, timelineDate: '2026-10-20' });
    expect(requests).toHaveLength(3);
    expect(controller.result?.window.to).toBe('2026-10-20');
    controller.destroy();
  });
});
