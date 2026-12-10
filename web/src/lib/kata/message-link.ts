// A host app that embeds this page can supply a link prefix that opens the
// archive from outside the page; otherwise links use the page's own address.
export function messageLink(id: number, win: Pick<Window, 'location'> & { __EMBEDDED_APP_LINK_BASE__?: unknown } = window): string {
  const base = win.__EMBEDDED_APP_LINK_BASE__;
  return typeof base === 'string' && base !== '' ? `${base}messages/${id}` : `${win.location.origin}/messages/${id}`;
}
