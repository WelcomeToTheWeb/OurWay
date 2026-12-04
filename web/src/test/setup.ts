import '@testing-library/jest-dom/vitest';
import { afterEach } from 'vitest';
import { cleanup } from '@testing-library/react';
import '../i18n';

// jsdom ships no matchMedia; the theme store reads prefers-color-scheme.
window.matchMedia =
  window.matchMedia ||
  ((query: string) =>
    ({
      matches: false,
      media: query,
      addEventListener: () => {},
      removeEventListener: () => {},
      addListener: () => {},
      removeListener: () => {},
      dispatchEvent: () => false,
    }) as unknown as MediaQueryList);

// jsdom ships no ResizeObserver. react-window measures its viewport with one,
// and the card grid (2.3-5's 10k-unit budget) is the component that needs it:
// without a shim the grid throws on mount and every fleet page that renders it
// fails its own test. A no-op observer is the honest stub — the window's size
// comes from the box the page sets, not from a layout pass jsdom cannot do.
if (!globalThis.ResizeObserver) {
  globalThis.ResizeObserver = class {
    observe() {}
    unobserve() {}
    disconnect() {}
  } as unknown as typeof globalThis.ResizeObserver;
}

// Node 26 added an experimental Web Storage global that is *defined* on both
// `globalThis` and `window` while its getter answers undefined unless
// `--localstorage-file` names a file to persist to. Because the property exists,
// it wins over the store jsdom builds for the window and there is nothing left
// underneath to fall back to: `localStorage` reads as undefined, `src/test/setup`'s
// own afterEach dies on `.clear()` before any assertion is read, and every suite
// fails at once — 198 of them, pointing at nothing in the diff. `fleet.ts`'s
// persist middleware then gets the same undefined.
//
// Detected by asking, not by version: a runtime that answers with a working
// store keeps its own, so this stops running on its own the day the global
// ships turned on. A Map is the honest substitute — the console stores strings
// under a key (`ourway_access_token`, `devices.view`) and nothing in the product
// asks a store to outlive the page that wrote it. Browsers are untouched: this
// file is a test setup file and never reaches the bundle.
const memoryStore = (): Storage => {
  const items = new Map<string, string>();
  return {
    get length() {
      return items.size;
    },
    key: (index: number) => [...items.keys()][index] ?? null,
    getItem: (key: string) => items.get(key) ?? null,
    setItem: (key: string, value: string) => {
      items.set(key, String(value));
    },
    removeItem: (key: string) => {
      items.delete(key);
    },
    clear: () => items.clear(),
  } as unknown as Storage;
};

const storeWorks = (target: object, kind: string): boolean => {
  try {
    const store = (target as Record<string, Storage | undefined>)[kind];
    if (!store) return false;
    store.setItem('__probe__', '1');
    store.removeItem('__probe__');
    return true;
  } catch {
    return false;
  }
};

for (const kind of ['localStorage', 'sessionStorage'] as const) {
  if (storeWorks(globalThis, kind)) continue;
  // One store shared by both names, because a test that writes through the
  // global and reads through `window` must land on the same keys.
  const store = memoryStore();
  for (const target of [globalThis, typeof window === 'undefined' ? undefined : window]) {
    if (!target || storeWorks(target, kind)) continue;
    Object.defineProperty(target, kind, { value: store, writable: true, configurable: true });
  }
}

afterEach(() => {
  cleanup();
  localStorage.clear();
});
