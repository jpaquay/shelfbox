package web

import (
	"bytes"
	"io/fs"
	"os"
	"os/exec"
	"sync"
	"testing"
)

func TestImportQueueClearSerializedBeforeSubsequentEnqueueR120(t *testing.T) {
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

let releaseClearTx;
let onClearStarted;
const clearTxStarted = new Promise((res) => { onClearStarted = res; });
const rows = new Map();

const fakeIDB = {
  open() {
    const req = { result: null, error: null, onupgradeneeded: null, onsuccess: null, onerror: null };
    const db = {
      objectStoreNames: { contains: () => true },
      createObjectStore() {},
      transaction() {
        const tx = { oncomplete: null, onerror: null, onabort: null, error: null };
        const makeReq = (run, delayPromise) => {
          const r = { result: undefined, error: null, onsuccess: null, onerror: null };
          (async () => {
            await Promise.resolve();
            if (delayPromise) await delayPromise;
            try {
              r.result = run();
              if (r.onsuccess) r.onsuccess({ target: r });
              queueMicrotask(() => { if (tx.oncomplete) tx.oncomplete(); });
            } catch (e) {
              r.error = e;
              if (r.onerror) r.onerror({ target: r });
              queueMicrotask(() => { if (tx.onerror) tx.onerror({ target: tx }); });
            }
          })();
          return r;
        };
        const store = {
          getAll: () => makeReq(() => Array.from(rows.values())),
          put: (val) => makeReq(() => { rows.set(val.id, val); return val.id; }),
          delete: (id) => makeReq(() => { rows.delete(id); }),
          clear: () => {
            const p = new Promise((res) => { releaseClearTx = res; });
            onClearStarted();
            return makeReq(() => { rows.clear(); }, p);
          },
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
};

const q = createOfflineQueue({ indexedDB: fakeIDB, storage });
await q.enqueue({ csv: 'User A R120\n' }, 1, 'uid-r120-a');

// Start clear() and wait until its IDB clear transaction is in flight.
const clearPromise = q.clear();
await clearTxStarted;

// Enqueue for User B strictly after clear() was invoked.
// Because clear() is serialized through withMutation, User B must survive.
const enqueuePromise = q.enqueue({ csv: 'User B R120\n' }, 1, 'uid-r120-b');
releaseClearTx();
await Promise.all([clearPromise, enqueuePromise]);

const after = await q.list();
assert.equal(after.length, 1, 'User B batch enqueued after clear() must survive');
assert.equal(after[0].ownerUid, 'uid-r120-b');
assert.equal(after[0].payload.csv, 'User B R120\n');
assert.equal(storage.getItem(QUEUE_PENDING_FLAG_KEY), '1', 'pending flag must remain set after surviving enqueue');
`
	cmd := exec.Command(nodeBin, "--input-type=module", "-e", script)
	var out bytes.Buffer
	cmd.Stdout = &out
	cmd.Stderr = &out
	if err := cmd.Run(); err != nil {
		t.Fatalf("node clear/enqueue serialization regression test R120 failed: %v\n%s", err, out.String())
	}
}

func TestImportQueueCrossOwnerFlushAndConcurrentMutationsRaceR120(t *testing.T) {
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
await q.enqueue({ csv: 'Foreign Batch R120\n' }, 1, 'uid-r120-old');
await q.enqueue({ csv: 'Owner Batch 1 R120\n' }, 1, 'uid-r120-cur');
await q.enqueue({ csv: 'Owner Batch 2 R120\n' }, 1, 'uid-r120-cur');

const seenBodies = [];
// Two concurrent flush() calls for the same owner should coalesce cleanly without double-sending.
const [f1, f2] = await Promise.all([
  q.flush({
    expectedOwnerUid: 'uid-r120-cur',
    isOnline: () => true,
    apiFn: async (_url, opts) => {
      seenBodies.push(JSON.parse(opts.body).csv);
      await new Promise((r) => setTimeout(r, 5));
      return { ok: true };
    },
  }),
  q.flush({
    expectedOwnerUid: 'uid-r120-cur',
    isOnline: () => true,
    apiFn: async (_url, opts) => {
      seenBodies.push(JSON.parse(opts.body).csv);
      return { ok: true };
    },
  }),
]);

assert.deepEqual(seenBodies.sort(), ['Owner Batch 1 R120\n', 'Owner Batch 2 R120\n']);
assert.equal(f1.flushed, 2);
assert.equal(f2.flushed, 2);
assert.equal(f1.remaining, 0);
assert.equal((await q.list()).length, 0, 'foreign batch must have been pruned during owner-scoped flush');
assert.equal(storage.getItem(QUEUE_PENDING_FLAG_KEY), null);
`
	cmd := exec.Command(nodeBin, "--input-type=module", "-e", script)
	var out bytes.Buffer
	cmd.Stdout = &out
	cmd.Stderr = &out
	if err := cmd.Run(); err != nil {
		t.Fatalf("node cross-owner flush race test R120 failed: %v\n%s", err, out.String())
	}
}

func TestWebAssetsConcurrentReadAndDiskParityR120(t *testing.T) {
	diskQueue, err := os.ReadFile("import_queue.js")
	if err != nil {
		t.Fatalf("read disk import_queue.js: %v", err)
	}
	embeddedQueue, err := fs.ReadFile(Assets, "import_queue.js")
	if err != nil {
		t.Fatalf("read embedded import_queue.js: %v", err)
	}
	if !bytes.Equal(diskQueue, embeddedQueue) {
		t.Fatalf("embedded import_queue.js differs from disk")
	}

	targets := []string{
		"index.html",
		"import_queue.js",
		"app.js",
		"auth.js",
		"i18n.js",
		"byok_wizard.js",
		"sw.js",
		"styles.css",
	}
	var wg sync.WaitGroup
	for i := 0; i < 24; i++ {
		wg.Add(1)
		go func(idx int) {
			defer wg.Done()
			name := targets[idx%len(targets)]
			data, rErr := fs.ReadFile(Assets, name)
			if rErr != nil {
				t.Errorf("concurrent read %s failed: %v", name, rErr)
				return
			}
			if len(data) == 0 {
				t.Errorf("embedded asset %s is empty", name)
			}
		}(i)
	}
	wg.Wait()
}
