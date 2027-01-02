import { fireEvent, render, screen, waitFor } from '@testing-library/svelte';
import { describe, expect, it, vi } from 'vitest';

import { createAPIClient } from '../../api/client';
import CardDAVPublicationControl from './CardDAVPublicationControl.svelte';

const unsafe = {
  raw_vcard: 'BEGIN:VCARD\nFN:FORBIDDEN\nEND:VCARD',
  url: 'https://forbidden.example.test/dav',
  href: '/forbidden/contact.vcf',
  private_marker: 'forbidden-private-marker'
};

function state(kind: 'unpublished' | 'published' | 'pending' | 'conflict', overrides: Record<string, unknown> = {}) {
  return {
    person_id: 7,
    state: kind,
    desired: kind === 'published',
    address_book: { id: 5, name: 'Synthetic contacts', ...unsafe },
    ...unsafe,
    ...overrides
  };
}

describe('CardDAVPublicationControl', () => {
  it.each([
    {
      name: 'unpublished',
      response: state('unpublished', { desired: true }),
      label: 'Publish person to CardDAV',
      checked: false,
      disabled: false,
      copy: ['Not published', 'Desired publication: Published', 'Publication address book: Synthetic contacts.']
    },
    {
      name: 'published',
      response: state('published', { desired: false }),
      label: 'Remove person from CardDAV',
      checked: true,
      disabled: false,
      copy: ['Published', 'Desired publication: Unpublished', 'Publication address book: Synthetic contacts.']
    },
    {
      name: 'pending',
      response: state('pending', { desired: true, pending_operation: 'create' }),
      label: 'Publish person to CardDAV',
      checked: true,
      disabled: true,
      copy: ['Publication pending', 'Desired publication: Published', 'CardDAV publication is waiting to create this contact.']
    },
    {
      name: 'conflict',
      response: state('conflict', { desired: false, conflict_id: 41 }),
      label: 'Remove person from CardDAV',
      checked: false,
      disabled: true,
      copy: ['Publication conflict', 'Desired publication: Unpublished']
    }
  ])('renders the generated $name state without unsafe response fields', async ({ response, label, checked, disabled, copy }) => {
    render(CardDAVPublicationControl, {
      client: createAPIClient(vi.fn<typeof fetch>(async () => Response.json(response))),
      personID: 7
    });

    expect(await screen.findByRole('heading', { name: 'CardDAV publication' })).toBeDefined();
    expect(await screen.findByText(copy[0]!)).toBeDefined();
    for (const text of copy.slice(1)) expect(screen.getByText(text)).toBeDefined();
    const toggle = screen.getByRole('switch', { name: label }) as HTMLInputElement;
    expect(toggle.checked).toBe(checked);
    expect(toggle.disabled).toBe(disabled);
    expect(document.body.textContent).not.toMatch(/FORBIDDEN|forbidden/i);
    expect(document.body.innerHTML).not.toMatch(/forbidden\.example|forbidden\/contact/i);
  });

  it('offers only positive conflict and missing-book handoffs without inventing a target', async () => {
    const onOpenConflict = vi.fn();
    const conflictRender = render(CardDAVPublicationControl, {
      client: createAPIClient(vi.fn<typeof fetch>(async () => Response.json(state('conflict', {
        conflict_id: 41
      })))),
      personID: 7,
      onOpenConflict
    });
    await fireEvent.click(await screen.findByRole('button', { name: 'Review CardDAV conflict 41' }));
    expect(onOpenConflict).toHaveBeenCalledOnce();
    expect(onOpenConflict).toHaveBeenCalledWith(41);
    conflictRender.unmount();

    const onOpenSettings = vi.fn();
    render(CardDAVPublicationControl, {
      client: createAPIClient(vi.fn<typeof fetch>(async () => Response.json(state('unpublished', {
        address_book: undefined
      })))),
      personID: 7,
      onOpenSettings
    });
    expect(await screen.findByText('No publish address book is selected.')).toBeDefined();
    expect(screen.queryByRole('switch')).toBeNull();
    await fireEvent.click(screen.getByRole('button', { name: 'Open CardDAV settings' }));
    expect(onOpenSettings).toHaveBeenCalledOnce();
  });

  it('keeps a read failure actionable with the existing retry', async () => {
    const cases: Array<{ serverError: boolean; firstCall: () => Promise<Response> }> = [
      {
        serverError: true,
        firstCall: async () => Response.json(
          { error: 'carddav_runtime_failed', message: unsafe.private_marker },
          { status: 503 }
        )
      },
      {
        serverError: false,
        firstCall: async () => { throw new TypeError('synthetic connection reset'); }
      }
    ];
    for (const { serverError, firstCall } of cases) {
      let reads = 0;
      const fetchFn = vi.fn<typeof fetch>(async () => {
        reads += 1;
        if (reads === 1) return firstCall();
        return Response.json(state('unpublished'));
      });
      const { unmount } = render(CardDAVPublicationControl, { client: createAPIClient(fetchFn), personID: 7 });

      expect((await screen.findByRole('alert')).textContent).toContain('Unable to load CardDAV publication state.');
      if (serverError) expect(document.body.textContent).not.toContain(unsafe.private_marker);
      await fireEvent.click(screen.getByRole('button', { name: 'Retry CardDAV publication state' }));
      expect(await screen.findByRole('switch', { name: 'Publish person to CardDAV' })).toBeDefined();
      expect(reads).toBe(2);
      unmount();
    }
  });

  it('announces a clean mutation once and preserves focus on its connected intent control', async () => {
    let reads = 0;
    const onAnnounce = vi.fn();
    const fetchFn = vi.fn<typeof fetch>(async (input) => {
      const request = input instanceof Request ? input : new Request(input);
      if (request.method === 'POST') return Response.json(state('published'));
      reads += 1;
      return Response.json(state('unpublished'));
    });
    render(CardDAVPublicationControl, {
      client: createAPIClient(fetchFn), personID: 7, onAnnounce
    });

    const toggle = await screen.findByRole('switch', { name: 'Publish person to CardDAV' });
    toggle.focus();
    await fireEvent.click(toggle);

    const updated = await screen.findByRole('switch', { name: 'Remove person from CardDAV' });
    await waitFor(() => expect(document.activeElement).toBe(updated));
    expect(onAnnounce).toHaveBeenCalledOnce();
    expect(onAnnounce).toHaveBeenCalledWith('Published this person to CardDAV in Synthetic contacts.');
    expect(reads).toBe(1);
  });

  function reviewFetch(approve: (body: { approval_token: string }) => Response, previews: Response[] = []) {
    const approvals: string[] = [];
    let previewCount = 0;
    const fetchFn = vi.fn<typeof fetch>(async (input) => {
      const request = input instanceof Request ? input : new Request(input);
      const path = new URL(request.url).pathname;
      if (path.endsWith('/preview')) {
        previewCount += 1;
        return previews.shift() ?? Response.json(preview(previewCount));
      }
      if (path.endsWith('/approve')) {
        const body = await request.json() as { approval_token: string };
        approvals.push(body.approval_token);
        return approve(body);
      }
      if (request.method === 'POST') return Response.json({
        error: 'carddav_inference_review_required', message: unsafe.private_marker
      }, { status: 409 });
      return Response.json(state('unpublished'));
    });
    return { fetchFn, approvals };
  }

  function preview(n: number) {
    return {
      person_id: 7, kind: 'current', review_required: true, approval_token: `token-${n}`,
      address_book: { id: 5, name: 'Synthetic contacts' },
      vcard: `BEGIN:VCARD\nFN:Ada Example\nTITLE:Engineer ${n}\nEND:VCARD`
    };
  }

  it('opens Review changes when inferred changes block publication and publishes the approved card', async () => {
    const onAnnounce = vi.fn();
    const { fetchFn, approvals } = reviewFetch(() => Response.json(state('published')));
    render(CardDAVPublicationControl, { client: createAPIClient(fetchFn), personID: 7, onAnnounce });

    await fireEvent.click(await screen.findByRole('switch', { name: 'Publish person to CardDAV' }));

    const review = await screen.findByRole('dialog', { name: 'Review changes' });
    expect(review.textContent).toContain('TITLE:Engineer 1');
    expect(review.textContent).toContain('Some details were added automatically.');
    await waitFor(() => expect(document.activeElement).toBe(screen.getByRole('heading', { name: 'Review changes' })));
    expect(document.body.textContent).not.toContain(unsafe.private_marker);
    await fireEvent.click(screen.getByRole('button', { name: 'Approve and publish' }));

    expect(await screen.findByRole('switch', { name: 'Remove person from CardDAV' })).toBeDefined();
    expect(screen.queryByRole('dialog', { name: 'Review changes' })).toBeNull();
    expect(approvals).toEqual(['token-1']);
    await waitFor(() => expect(onAnnounce).toHaveBeenCalledWith('Published this person to CardDAV in Synthetic contacts.'));
    await waitFor(() => expect(document.activeElement).toBe(screen.getByRole('switch', { name: 'Remove person from CardDAV' })));
  });

  it('shows the new card when it changed before approval and approves that one', async () => {
    const { fetchFn, approvals } = reviewFetch(({ approval_token }) => approval_token === 'token-1'
      ? Response.json({ error: 'carddav_review_stale', message: 'stale' }, { status: 409 })
      : Response.json(state('published')));
    render(CardDAVPublicationControl, { client: createAPIClient(fetchFn), personID: 7 });

    await fireEvent.click(await screen.findByRole('switch', { name: 'Publish person to CardDAV' }));
    await screen.findByText(/TITLE:Engineer 1/);
    await fireEvent.click(screen.getByRole('button', { name: 'Approve and publish' }));

    await screen.findByText(/TITLE:Engineer 2/);
    expect(screen.getByText('The contact card changed. Check it again before publishing.')).toBeDefined();
    await fireEvent.click(screen.getByRole('button', { name: 'Approve and publish' }));

    expect(await screen.findByRole('switch', { name: 'Remove person from CardDAV' })).toBeDefined();
    expect(approvals).toEqual(['token-1', 'token-2']);
  });

  it('announces when the contact card changes after a stale approval', async () => {
    const onAnnounce = vi.fn();
    const { fetchFn } = reviewFetch(({ approval_token }) => approval_token === 'token-1'
      ? Response.json({ error: 'carddav_review_stale', message: 'stale' }, { status: 409 })
      : Response.json(state('published')));
    render(CardDAVPublicationControl, { client: createAPIClient(fetchFn), personID: 7, onAnnounce });

    await fireEvent.click(await screen.findByRole('switch', { name: 'Publish person to CardDAV' }));
    await screen.findByText(/TITLE:Engineer 1/);
    await fireEvent.click(screen.getByRole('button', { name: 'Approve and publish' }));
    await screen.findByText(/TITLE:Engineer 2/);
    await waitFor(() => expect(onAnnounce).toHaveBeenCalledWith('The contact card changed. Check it again before publishing.'));
  });

  it('re-announces when the card changes on a second stale approval', async () => {
    const onAnnounce = vi.fn();
    let approvalCount = 0;
    const { fetchFn } = reviewFetch(() => {
      approvalCount++;
      return approvalCount < 3
        ? Response.json({ error: 'carddav_review_stale', message: 'stale' }, { status: 409 })
        : Response.json(state('published'));
    });
    render(CardDAVPublicationControl, { client: createAPIClient(fetchFn), personID: 7, onAnnounce });

    await fireEvent.click(await screen.findByRole('switch', { name: 'Publish person to CardDAV' }));
    await screen.findByText(/TITLE:Engineer 1/);
    await fireEvent.click(screen.getByRole('button', { name: 'Approve and publish' }));
    await screen.findByText(/TITLE:Engineer 2/);
    const countAfterFirstStale = await waitFor(() => {
      expect(onAnnounce).toHaveBeenCalledWith('The contact card changed. Check it again before publishing.');
      return onAnnounce.mock.calls.length;
    });
    await fireEvent.click(screen.getByRole('button', { name: 'Approve and publish' }));
    await screen.findByText(/TITLE:Engineer 3/);
    await waitFor(() => expect(onAnnounce.mock.calls.length).toBeGreaterThan(countAfterFirstStale));
    expect(onAnnounce).toHaveBeenLastCalledWith('The contact card changed. Check it again before publishing.');
  });

  it("shows the server's reason in place of the review when the card can't be previewed", async () => {
    const { fetchFn, approvals } = reviewFetch(() => Response.json(state('published')), [
      Response.json({ error: 'carddav_publication_pending', message: 'A CardDAV write for this person is still pending.' }, { status: 409 })
    ]);
    render(CardDAVPublicationControl, { client: createAPIClient(fetchFn), personID: 7 });

    await fireEvent.click(await screen.findByRole('switch', { name: 'Publish person to CardDAV' }));

    const alert = await screen.findByRole('alert');
    expect(alert.textContent).toContain('A CardDAV write for this person is still pending.');
    expect(screen.queryByRole('dialog', { name: 'Review changes' })).toBeNull();
    expect((screen.getByRole('switch') as HTMLInputElement).checked).toBe(false);
    expect(approvals).toEqual([]);
  });

  it('refuses to review a card whose preview kind it does not know', async () => {
    const { fetchFn, approvals } = reviewFetch(() => Response.json(state('published')), [
      Response.json({ ...preview(1), kind: 'superseded' })
    ]);
    render(CardDAVPublicationControl, { client: createAPIClient(fetchFn), personID: 7 });

    await fireEvent.click(await screen.findByRole('switch', { name: 'Publish person to CardDAV' }));

    expect((await screen.findByRole('alert')).textContent).toContain('Unable to load the contact card for review.');
    expect(screen.queryByRole('dialog', { name: 'Review changes' })).toBeNull();
    expect(approvals).toEqual([]);
  });

  it('closes Review changes on Cancel or Escape without approving', async () => {
    const dismissals: Array<{ cancel: boolean; dismiss: () => Promise<void> }> = [
      {
        cancel: true,
        dismiss: async () => { await fireEvent.click(screen.getByRole('button', { name: 'Cancel' })); }
      },
      {
        cancel: false,
        dismiss: async () => { await fireEvent.keyDown(document.activeElement ?? document.body, { key: 'Escape' }); }
      }
    ];
    for (const { cancel, dismiss } of dismissals) {
      const { fetchFn, approvals } = reviewFetch(() => Response.json(state('published')));
      const { unmount } = render(CardDAVPublicationControl, { client: createAPIClient(fetchFn), personID: 7 });

      const toggle = await screen.findByRole('switch', { name: 'Publish person to CardDAV' }) as HTMLInputElement;
      toggle.focus();
      await fireEvent.click(toggle);
      await screen.findByRole('dialog', { name: 'Review changes' });
      await dismiss();

      await waitFor(() => expect(screen.queryByRole('dialog', { name: 'Review changes' })).toBeNull());
      if (cancel) expect(toggle.checked).toBe(false);
      await waitFor(() => expect(document.activeElement).toBe(screen.getByRole('switch', { name: 'Publish person to CardDAV' })));
      expect(approvals).toEqual([]);
      unmount();
    }
  });

  it('retries the failed preview when asked to retry publication and approves it', async () => {
    const { fetchFn, approvals } = reviewFetch(() => Response.json(state('published')), [
      Response.json({ error: 'internal', message: 'Synthetic preview failure.' }, { status: 503 })
    ]);
    render(CardDAVPublicationControl, { client: createAPIClient(fetchFn), personID: 7 });

    await fireEvent.click(await screen.findByRole('switch', { name: 'Publish person to CardDAV' }));
    expect((await screen.findByRole('alert')).textContent).toContain('Synthetic preview failure.');
    await fireEvent.click(screen.getByRole('button', { name: 'Retry CardDAV publication' }));

    const review = await screen.findByRole('dialog', { name: 'Review changes' });
    expect(review.textContent).toContain('TITLE:Engineer 2');
    await fireEvent.click(screen.getByRole('button', { name: 'Approve and publish' }));
    expect(await screen.findByRole('switch', { name: 'Remove person from CardDAV' })).toBeDefined();
    expect(approvals).toEqual(['token-2']);
  });

  it('names the address book from the preview, which approval publishes to', async () => {
    const { fetchFn } = reviewFetch(() => Response.json(state('published')), [
      Response.json({ ...preview(1), address_book: { id: 6, name: 'Work' } })
    ]);
    render(CardDAVPublicationControl, { client: createAPIClient(fetchFn), personID: 7 });

    await fireEvent.click(await screen.findByRole('switch', { name: 'Publish person to CardDAV' }));

    const review = await screen.findByRole('dialog', { name: 'Review changes' });
    expect(review.textContent).toContain('Publishes to Work.');
    expect(review.textContent).not.toContain('Synthetic contacts');
  });

  it('offers the conflict a preview finds in place of a review the approval would not publish', async () => {
    let reads = 0;
    const fetchFn = vi.fn<typeof fetch>(async (input) => {
      const request = input instanceof Request ? input : new Request(input);
      const path = new URL(request.url).pathname;
      if (path.endsWith('/preview')) return Response.json({ ...preview(1), kind: 'conflict', conflict_id: 3 });
      if (request.method === 'POST') return Response.json({ error: 'carddav_inference_review_required' }, { status: 409 });
      reads += 1;
      return Response.json(reads === 1 ? state('unpublished') : state('conflict', { conflict_id: 3 }));
    });
    render(CardDAVPublicationControl, { client: createAPIClient(fetchFn), personID: 7 });

    await fireEvent.click(await screen.findByRole('switch', { name: 'Publish person to CardDAV' }));

    expect(await screen.findByRole('button', { name: 'Review CardDAV conflict 3' })).toBeDefined();
    expect(screen.queryByRole('dialog', { name: 'Review changes' })).toBeNull();
  });

  it('retries a failed preview of a changed card by showing that card, never publishing it unseen', async () => {
    const posts: string[] = [];
    let previews = 0;
    const fetchFn = vi.fn<typeof fetch>(async (input) => {
      const request = input instanceof Request ? input : new Request(input);
      const path = new URL(request.url).pathname;
      if (path.endsWith('/preview')) {
        previews += 1;
        return previews === 2
          ? Response.json({ error: 'internal', message: 'Synthetic preview failure.' }, { status: 503 })
          : Response.json(preview(previews));
      }
      if (request.method !== 'POST') return Response.json(state('unpublished'));
      posts.push(path);
      if (path.endsWith('/approve')) return Response.json({ error: 'carddav_review_stale' }, { status: 409 });
      return posts.length === 1
        ? Response.json({ error: 'carddav_inference_review_required' }, { status: 409 })
        : Response.json(state('published'));
    });
    render(CardDAVPublicationControl, { client: createAPIClient(fetchFn), personID: 7 });

    await fireEvent.click(await screen.findByRole('switch', { name: 'Publish person to CardDAV' }));
    await screen.findByText(/TITLE:Engineer 1/);
    await fireEvent.click(screen.getByRole('button', { name: 'Approve and publish' }));
    expect((await screen.findByRole('alert')).textContent).toContain('Synthetic preview failure.');
    await fireEvent.click(screen.getByRole('button', { name: 'Retry CardDAV publication' }));

    const review = await screen.findByRole('dialog', { name: 'Review changes' });
    expect(review.textContent).toContain('TITLE:Engineer 3');
    expect(review.textContent).toContain('The contact card changed. Check it again before publishing.');
    expect(posts.filter((path) => !path.endsWith('/approve'))).toHaveLength(1);
  });

  it('uses a connected heading fallback and truthful status when clean success returns pending', async () => {
    const onAnnounce = vi.fn();
    const fetchFn = vi.fn<typeof fetch>(async (input) => {
      const request = input instanceof Request ? input : new Request(input);
      if (request.method === 'POST') return Response.json(state('pending', {
        desired: true,
        pending_operation: 'create'
      }));
      return Response.json(state('unpublished'));
    });
    render(CardDAVPublicationControl, {
      client: createAPIClient(fetchFn), personID: 7, onAnnounce
    });

    const toggle = await screen.findByRole('switch', { name: 'Publish person to CardDAV' });
    toggle.focus();
    await fireEvent.click(toggle);

    const heading = await screen.findByRole('heading', { name: 'CardDAV publication' });
    await waitFor(() => expect(document.activeElement).toBe(heading));
    expect(onAnnounce).toHaveBeenCalledOnce();
    expect(onAnnounce).toHaveBeenCalledWith('CardDAV publication change is pending.');
    const pendingToggle = screen.getByRole('switch', { name: 'Publish person to CardDAV' }) as HTMLInputElement;
    expect(pendingToggle.checked).toBe(true);
    expect(pendingToggle.disabled).toBe(true);
  });

  it('warns with unsaved card details before unpublishing and keeps the card on cancel or Escape', async () => {
    const dismissals: Array<() => Promise<void>> = [
      async () => { await fireEvent.click(screen.getByRole('button', { name: 'Cancel' })); },
      async () => { await fireEvent.keyDown(document.activeElement ?? document.body, { key: 'Escape' }); }
    ];
    for (const dismiss of dismissals) {
      const deletes: string[] = [];
      const fetchFn = vi.fn<typeof fetch>(async (input) => {
        const request = input instanceof Request ? input : new Request(input);
        if (request.method === 'DELETE') {
          deletes.push(request.url);
          return Response.json(state('unpublished'));
        }
        return Response.json(state('published', {
          unsaved_card_details: ['birthday', 'address', 'photo', 'note']
        }));
      });
      const { unmount } = render(CardDAVPublicationControl, {
        client: createAPIClient(fetchFn), personID: 7
      });

      const toggle = await screen.findByRole('switch', { name: 'Remove person from CardDAV' }) as HTMLInputElement;
      toggle.focus();
      await fireEvent.click(toggle);

      const dialog = await screen.findByRole('dialog', { name: 'Unpublish contact' });
      expect(dialog.textContent).toContain('birthday, address, photo, and note');
      expect(dialog.textContent).toContain('Publishing again will not restore them.');
      expect(deletes).toEqual([]);

      await dismiss();
      await waitFor(() => expect(screen.queryByRole('dialog', { name: 'Unpublish contact' })).toBeNull());
      expect(toggle.checked).toBe(true);
      await waitFor(() => expect(document.activeElement).toBe(toggle));
      expect(deletes).toEqual([]);
      unmount();
    }
  });

  it('unpublishes with discard_unsaved_details=true and expected_card_etag only after confirmation', async () => {
    const deletes: string[] = [];
    const onAnnounce = vi.fn();
    const fetchFn = vi.fn<typeof fetch>(async (input) => {
      const request = input instanceof Request ? input : new Request(input);
      if (request.method === 'DELETE') {
        deletes.push(new URL(request.url).search);
        return Response.json(state('unpublished'));
      }
      return Response.json(state('published', {
        unsaved_card_details: ['birthday', 'note'],
        unsaved_card_details_etag: '"etag-1"'
      }));
    });
    render(CardDAVPublicationControl, {
      client: createAPIClient(fetchFn), personID: 7, onAnnounce
    });

    await fireEvent.click(await screen.findByRole('switch', { name: 'Remove person from CardDAV' }));
    const dialog = await screen.findByRole('dialog', { name: 'Unpublish contact' });
    expect(dialog.textContent).toContain('birthday and note');
    expect(deletes).toEqual([]);

    await fireEvent.click(screen.getByRole('button', { name: 'Remove card' }));

    const updated = await screen.findByRole('switch', { name: 'Publish person to CardDAV' });
    expect(screen.queryByRole('dialog', { name: 'Unpublish contact' })).toBeNull();
    expect(deletes).toHaveLength(1);
    const params = new URLSearchParams(deletes[0]!);
    expect(params.get('discard_unsaved_details')).toBe('true');
    expect(params.get('expected_card_etag')).toBe('"etag-1"');
    await waitFor(() => expect(document.activeElement).toBe(updated));
    expect(onAnnounce).toHaveBeenCalledWith('Removed this person from CardDAV in Synthetic contacts.');
  });

  it('re-prompts with updated details when a concurrent sync changes the card before confirmation', async () => {
    let reads = 0;
    const deletes: URLSearchParams[] = [];
    const fetchFn = vi.fn<typeof fetch>(async (input) => {
      const request = input instanceof Request ? input : new Request(input);
      if (request.method === 'DELETE') {
        const params = new URL(request.url).searchParams;
        deletes.push(params);
        if (params.get('expected_card_etag') === '"etag-1"') {
          return Response.json({
            error: 'carddav_unsaved_card_details',
            message: 'The synced card changed while unpublishing.'
          }, { status: 409 });
        }
        return Response.json(state('unpublished'));
      }
      reads += 1;
      return Response.json(state('published', reads === 1
        ? { unsaved_card_details: ['note'], unsaved_card_details_etag: '"etag-1"' }
        : { unsaved_card_details: ['note', 'birthday'], unsaved_card_details_etag: '"etag-2"' }
      ));
    });
    render(CardDAVPublicationControl, {
      client: createAPIClient(fetchFn), personID: 7
    });

    await fireEvent.click(await screen.findByRole('switch', { name: 'Remove person from CardDAV' }));
    const dialog1 = await screen.findByRole('dialog', { name: 'Unpublish contact' });
    expect(dialog1.textContent).toContain('note');
    expect(dialog1.textContent).not.toContain('The synced card changed.');

    await fireEvent.click(screen.getByRole('button', { name: 'Remove card' }));

    await waitFor(() => {
      const dialog2 = screen.getByRole('dialog', { name: 'Unpublish contact' });
      expect(dialog2.textContent).toContain('The synced card changed.');
      expect(dialog2.textContent).toContain('note and birthday');
    });

    await fireEvent.click(screen.getByRole('button', { name: 'Remove card' }));
    expect(await screen.findByRole('switch', { name: 'Publish person to CardDAV' })).toBeDefined();
    expect(deletes.map((p) => [p.get('discard_unsaved_details'), p.get('expected_card_etag')])).toEqual([
      ['true', '"etag-1"'],
      ['true', '"etag-2"']
    ]);
  });

  it('opens the unpublish confirmation dialog when a background sync added unsaved details after load', async () => {
    let reads = 0;
    const deletes: string[] = [];
    const fetchFn = vi.fn<typeof fetch>(async (input) => {
      const request = input instanceof Request ? input : new Request(input);
      if (request.method === 'DELETE') {
        const search = new URL(request.url).search;
        deletes.push(search);
        if (search !== '?discard_unsaved_details=true') {
          return Response.json({
            error: 'carddav_unsaved_card_details',
            message: 'Unpublishing deletes card details that msgvault does not keep in this profile: photo, note.'
          }, { status: 409 });
        }
        return Response.json(state('unpublished'));
      }
      reads += 1;
      return Response.json(state('published', reads === 1 ? {} : { unsaved_card_details: ['photo', 'note'] }));
    });
    render(CardDAVPublicationControl, {
      client: createAPIClient(fetchFn), personID: 7
    });

    await fireEvent.click(await screen.findByRole('switch', { name: 'Remove person from CardDAV' }));
    const dialog = await screen.findByRole('dialog', { name: 'Unpublish contact' });
    expect(dialog.textContent).toContain('photo and note');
    expect(deletes).toEqual(['']);

    await fireEvent.click(screen.getByRole('button', { name: 'Remove card' }));
    expect(await screen.findByRole('switch', { name: 'Publish person to CardDAV' })).toBeDefined();
    expect(deletes).toEqual(['', '?discard_unsaved_details=true']);
  });

  it('closes the unpublish dialog and reconciles state after a network error on confirmation', async () => {
    for (const refreshSucceeds of [true, false]) {
      let reads = 0;
      const fetchFn = vi.fn<typeof fetch>(async (input) => {
        const request = input instanceof Request ? input : new Request(input);
        if (request.method === 'DELETE') {
          throw new TypeError('synthetic connection reset');
        }
        reads += 1;
        if (reads === 1) {
          return Response.json(state('published', {
            unsaved_card_details: ['note'],
            unsaved_card_details_etag: '"etag-1"'
          }));
        }
        if (refreshSucceeds) {
          return Response.json(state('unpublished'));
        }
        throw new TypeError('synthetic refresh failure');
      });
      const { unmount } = render(CardDAVPublicationControl, {
        client: createAPIClient(fetchFn), personID: 7
      });

      await fireEvent.click(await screen.findByRole('switch', { name: 'Remove person from CardDAV' }));
      await screen.findByRole('dialog', { name: 'Unpublish contact' });
      await fireEvent.click(screen.getByRole('button', { name: 'Remove card' }));

      await waitFor(() => expect(screen.queryByRole('dialog', { name: 'Unpublish contact' })).toBeNull());
      if (refreshSucceeds) {
        expect(await screen.findByRole('switch', { name: 'Publish person to CardDAV' })).toBeDefined();
      } else {
        await waitFor(() => {
          expect(screen.getByRole('alert').textContent).toContain('Current CardDAV publication state is unknown.');
        });
        expect(screen.getByRole('button', { name: 'Retry CardDAV publication state' })).toBeDefined();
      }
      unmount();
    }
  });
});
