import { expect, it } from 'vitest';
import { messageLink } from './message-link';

const location = { origin: 'http://127.0.0.1:8080' } as Location;

it('uses the prefix a host app supplies', () => {
  expect(messageLink(42, { location, __EMBEDDED_APP_LINK_BASE__: 'app://archive/' })).toBe('app://archive/messages/42');
});

it.each([undefined, '', 7])('uses the page address when the prefix is %s', (base) => {
  expect(messageLink(42, { location, __EMBEDDED_APP_LINK_BASE__: base })).toBe('http://127.0.0.1:8080/messages/42');
});
