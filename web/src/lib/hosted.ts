import { getContext, setContext } from 'svelte';

/** True inside a host app's tab, which already names this app. */
export function inHostTab(): boolean {
  const host = (globalThis as { __KIT_UI_HOST_THEME_CHOICE__?: { subscribe?: unknown } }).__KIT_UI_HOST_THEME_CHOICE__;
  return typeof host?.subscribe === 'function';
}

const SIDEBAR_ACCOUNT_PICKER = Symbol('sidebar-account-picker');

/** Tells filter panels when the sidebar holds the account picker, so only one is mounted. */
export function provideSidebarAccountPicker(shown: () => boolean): void {
  setContext(SIDEBAR_ACCOUNT_PICKER, shown);
}

export function useSidebarAccountPicker(): () => boolean {
  return getContext<(() => boolean) | undefined>(SIDEBAR_ACCOUNT_PICKER) ?? (() => false);
}
