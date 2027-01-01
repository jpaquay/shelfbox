package web

import (
	"bytes"
	"os/exec"
	"testing"
)

func TestImportQueueRemoveDuringFlushErrorNoResurrectionR100(t *testing.T) {
	nodeBin, err := exec.LookPath("node")
	if err != nil {
		t.Skip("node not available in PATH")
	}

	script := `
import assert from 'node:assert/strict';
import { createOfflineQueue, QUEUE_PENDING_FLAG_KEY } from './import_queue.js';

function createMemoryStorage() {
  const mem = new Map();
  return {
    getItem: (k) => (mem.has(k) ? mem.get(k) : null),
    setItem: (k, v) => { mem.set(k, String(v)); },
    removeItem: (k) => { mem.delete(k); },
  };
}

function createFakeIDB({ onGetAll } = {}) {
  const rows = new Map();
  return {
    rows,
    factory: {
      open() {
        const req = { result: null, error: null, onupgradeneeded: null, onsuccess: null, onerror: null };
        const db = {
          objectStoreNames: { contains: () => true },
          createObjectStore() {},
          transaction() {
            const tx = { oncomplete: null, onerror: null, onabort: null, error: null };
            const makeReq = (run) => {
              const r = { result: undefined, error: null, onsuccess: null, onerror: null };
              queueMicrotask(() => {
                try {
                  r.result = run();
                  if (r.onsuccess) r.onsuccess({ target: r });
                  queueMicrotask(() => { if (tx.oncomplete) tx.oncomplete(); });
                } catch (e) {
                  r.error = e;
                  if (r.onerror) r.onerror({ target: r });
                  queueMicrotask(() => { if (tx.onerror) tx.onerror({ target: tx }); });
                }
              });
              return r;
            };
            const store = {
              getAll: () => makeReq(() => {
                const snap = Array.from(rows.values());
                if (onGetAll) onGetAll();
                return snap;
              }),
              put: (val) => makeReq(() => {
                rows.set(val.id, val);
                return val.id;
              }),
              delete: (id) => makeReq(() => {
                rows.delete(id);
              }),
              clear: () => makeReq(() => {
                rows.clear();
              }),
            };
            tx.objectStore = () => store;
            return tx;
          },
        };
        queueMicrotask(() => {
          req.result = db;
          if (req.onsuccess) req.onsuccess({ target: req });
        });
        return req;
      },
    },
  };
}

// Simulate user clicking Remove in the UI right after flush()'s error handler snapshots getAll()
// and before it writes back the retried/failed entry.
for (const status of [500, 400]) {
  const storage = createMemoryStorage();
  let triggerRemove = null;
  let removePromise = null;
  const fake = createFakeIDB({
    onGetAll: () => {
      if (triggerRemove) {
        const fn = triggerRemove;
        triggerRemove = null;
        removePromise = fn();
      }
    },
  });
  const q = createOfflineQueue({ indexedDB: fake.factory, storage });
  const { entry } = await q.enqueue({ csv: '9780140449136\n' }, 1, 'uid-r100');

  const flushRes = await q.flush({
    expectedOwnerUid: 'uid-r100',
    isOnline: () => true,
    apiFn: async () => {
      // Arm hook for the next getAll() (the error-handler stillPresent check).
      triggerRemove = () => q.remove(entry.id);
      const err = new Error('upstream failure ' + status);
      err.status = status;
      throw err;
    },
  });
  assert.ok(removePromise, 'concurrent remove must have been triggered during flush error check on status=' + status);
  await removePromise;
  await new Promise((r) => setTimeout(r, 10));

  const remaining = await q.list('uid-r100');
  assert.equal(remaining.length, 0, 'removed batch must NOT be resurrected on status=' + status);
  assert.equal(fake.rows.size, 0, 'IDB store must stay empty after concurrent remove on status=' + status);
  assert.equal(storage.getItem(QUEUE_PENDING_FLAG_KEY), null, 'pending flag must stay cleared on status=' + status);
  assert.equal(flushRes.flushed, 0);
}
`
	cmd := exec.Command(nodeBin, "--input-type=module", "-e", script)
	var out bytes.Buffer
	cmd.Stdout = &out
	cmd.Stderr = &out
	if err := cmd.Run(); err != nil {
		t.Fatalf("node import_queue remove-during-flush test failed: %v\n%s", err, out.String())
	}
}

func TestImportQueueOlderClearDoesNotWipeNewerGenerationR100(t *testing.T) {
	nodeBin, err := exec.LookPath("node")
	if err != nil {
		t.Skip("node not available in PATH")
	}

	script := `
import assert from 'node:assert/strict';
import { createOfflineQueue } from './import_queue.js';

const mem = new Map();
const storage = {
  getItem: (k) => (mem.has(k) ? mem.get(k) : null),
  setItem: (k, v) => { mem.set(k, String(v)); },
  removeItem: (k) => { mem.delete(k); },
};

const q = createOfflineQueue({ indexedDB: null, storage });
await q.enqueue({ csv: 'User A Entry\n' }, 1, 'uid-a');

// Rapidly clear (user A sign-out), clear again (second boundary), and enqueue user B entry.
const c1 = q.clear();
const c2 = q.clear();
const eB = q.enqueue({ csv: 'User B Entry\n' }, 1, 'uid-b');

await Promise.all([c1, c2, eB]);

const listAll = await q.list();
assert.equal(listAll.length, 1, 'only newer generation entry should remain');
assert.equal(listAll[0].ownerUid, 'uid-b');
assert.equal(listAll[0].payload.csv, 'User B Entry\n');
`
	cmd := exec.Command(nodeBin, "--input-type=module", "-e", script)
	var out bytes.Buffer
	cmd.Stdout = &out
	cmd.Stderr = &out
	if err := cmd.Run(); err != nil {
		t.Fatalf("node import_queue clear generation test failed: %v\n%s", err, out.String())
	}
}

func TestImportQueueConcurrentRemoveAndEnqueueLSFallbackR100(t *testing.T) {
	nodeBin, err := exec.LookPath("node")
	if err != nil {
		t.Skip("node not available in PATH")
	}

	script := `
import assert from 'node:assert/strict';
import { createOfflineQueue, QUEUE_PENDING_FLAG_KEY } from './import_queue.js';

const mem = new Map();
const storage = {
  getItem: (k) => (mem.has(k) ? mem.get(k) : null),
  setItem: (k, v) => { mem.set(k, String(v)); },
  removeItem: (k) => { mem.delete(k); },
};

const q = createOfflineQueue({ indexedDB: null, storage });
const first = await q.enqueue({ csv: 'First Batch\n' }, 1, 'uid-r100');
const second = await q.enqueue({ csv: 'Second Batch\n' }, 1, 'uid-r100');

// Remove first while enqueuing third and fourth concurrently.
await Promise.all([
  q.remove(first.entry.id),
  q.enqueue({ csv: 'Third Batch\n' }, 1, 'uid-r100'),
  q.enqueue({ csv: 'Fourth Batch\n' }, 1, 'uid-r100'),
]);

const list = await q.list('uid-r100');
const csvs = list.map((it) => it.payload.csv).sort();
assert.deepEqual(csvs, ['Fourth Batch\n', 'Second Batch\n', 'Third Batch\n']);
assert.equal(list.some((it) => it.id === first.entry.id), false);
assert.equal(list.some((it) => it.id === second.entry.id), true);
assert.equal(storage.getItem(QUEUE_PENDING_FLAG_KEY), '1');
`
	cmd := exec.Command(nodeBin, "--input-type=module", "-e", script)
	var out bytes.Buffer
	cmd.Stdout = &out
	cmd.Stderr = &out
	if err := cmd.Run(); err != nil {
		t.Fatalf("node import_queue concurrent remove/enqueue test failed: %v\n%s", err, out.String())
	}
}
