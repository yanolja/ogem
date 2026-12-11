import type { ViewId } from '../types';

export const VIEW_IDS: readonly ViewId[] = [
  'chat',
  'models',
  'providers',
  'activity',
  'admin',
  'docs',
];

const isView = (v: string): v is ViewId => (VIEW_IDS as readonly string[]).includes(v);

// The view a URL opens: the hash (#/models, #models), then the path for a link that
// reached the page through the gateway's HTML fallback (/activity). Chat otherwise.
export function viewFromLocation(loc: { hash: string; pathname: string }): ViewId {
  const fromHash = loc.hash.replace(/^#\/?/, '').split(/[/?&]/)[0] ?? '';
  if (isView(fromHash)) return fromHash;
  const fromPath = loc.pathname.replace(/^\/+|\/+$/g, '');
  if (isView(fromPath)) return fromPath;
  return 'chat';
}

// The hash of a view. Chat, the home view, has none.
export const hashOfView = (view: ViewId): string => (view === 'chat' ? '' : `#/${view}`);
