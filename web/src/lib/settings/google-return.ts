export const channelName = 'msgvault-oauth';

/** Calls `onanswer` when Google returns this browser to msgvault for `state`; the code is empty if the user declined. */
export function onGoogleReturn(state: string, onanswer: (code: string) => void): () => void {
  const channel = new BroadcastChannel(channelName);
  channel.onmessage = (event: MessageEvent<{ state?: unknown; code?: unknown } | null>) => {
    if (event.data?.state === state) onanswer(typeof event.data.code === 'string' ? event.data.code : '');
  };
  return () => channel.close();
}

// Run before application bootstrap so the callback page neither loads archive
// data nor leaves an authorization code in browser history.
export function receiveGoogleCallback(): boolean {
  const params = new URLSearchParams(window.location.search);
  const state = params.get('state');
  if (!state?.startsWith('msgvault-oauth-')) return false;
  window.history.replaceState(null, '', window.location.pathname);
  const channel = new BroadcastChannel(channelName);
  channel.postMessage({ state, code: params.get('code'), error: params.get('error') });
  channel.close();
  window.close();
  return true;
}
