import { describe, expect, it } from 'vitest';
import { createAPIClient } from '../api/client';
import { runOperationAction } from './actions';

describe('runOperationAction', () => {
  it('says the photo models are downloading when a build has to fetch them first', async () => {
    const message = 'Downloading photo models (about 650 MB). Photos are indexed once the download finishes.';
    const client = createAPIClient(async () => Response.json({ error: 'visual_models_downloading', message }, { status: 503 }));
    expect(await runOperationAction('visual_build', client)).toEqual({ outcome: 'pending', message: message.replace(' MB', '\u00a0MB') });
  });

  it.each(['partial', 'failed'])('reports contacts sync %s', async result => {
    const client = createAPIClient(async () => Response.json({ status: result, connections: [
      { connection: 'work', status: result, error_message: 'private arbitrary upstream detail' },
      ...(result === 'partial' ? [{ connection: 'personal', status: 'succeeded' }] : [])
    ] }));
    const action = await runOperationAction('carddav_sync', client);
    expect(action).toEqual({ outcome: 'failed', message: `CardDAV sync ${result}. Connections needing attention: work.` });
  });
});
