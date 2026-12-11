// A host app that embeds this page can supply a link prefix that opens the
// archive from outside the page; otherwise links use the page's own address.
export function messageLink(id: number): string {
  const base = (window as Window & { __KIT_UI_HOST_APP_LINK_BASE__?: string }).__KIT_UI_HOST_APP_LINK_BASE__;
  return `${base || `${location.origin}/`}messages/${id}`;
}
