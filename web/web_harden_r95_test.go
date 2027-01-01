package web

import (
	"bytes"
	"os/exec"
	"testing"
)

func TestImportQueueConcurrentEnqueueEnforcesDedupAndCapR95(t *testing.T) {
	nodeBin, err := exec.LookPath("node")
	if err != nil {
		t.Skip("node not available in PATH")
	}

	script := `
import assert from 'node:assert/strict';
import { createOfflineQueue, MAX_QUEUED_BATCHES } from './import_queue.js';

function createAsyncMemoryStorage() {
  const mem = new Map();
  return {
    getItem: (k) => (mem.has(k) ? mem.get(k) : null),
    setItem: (k, v) => { mem.set(k, String(v)); },
    removeItem: (k) => { mem.delete(k); },
  };
}

// 1. Concurrent identical enqueue calls must deduplicate to exactly one entry.
const q1 = createOfflineQueue({ indexedDB: null, storage: createAsyncMemoryStorage() });
const payload = { csv: '9780140449136\n' };
const results = await Promise.all([
  q1.enqueue(payload, 1, 'uid-r95'),
  q1.enqueue(payload, 1, 'uid-r95'),
  q1.enqueue(payload, 1, 'uid-r95'),
  q1.enqueue(payload, 1, 'uid-r95'),
]);
const nonDup = results.filter((r) => !r.duplicate);
assert.equal(nonDup.length, 1, 'exactly one concurrent identical enqueue should insert');
const list1 = await q1.list('uid-r95');
assert.equal(list1.length, 1, 'queue must contain only one entry after concurrent identical enqueues');

// 2. Concurrent distinct enqueue calls near MAX_QUEUED_BATCHES must never exceed the cap.
const q2 = createOfflineQueue({ indexedDB: null, storage: createAsyncMemoryStorage() });
for (let i = 0; i < MAX_QUEUED_BATCHES - 1; i += 1) {
  await q2.enqueue({ csv: 'Book ' + i + '\n' }, 1, 'uid-r95');
}
const settled = await Promise.allSettled([
  q2.enqueue({ csv: 'Overflow A\n' }, 1, 'uid-r95'),
  q2.enqueue({ csv: 'Overflow B\n' }, 1, 'uid-r95'),
  q2.enqueue({ csv: 'Overflow C\n' }, 1, 'uid-r95'),
]);
const fulfilled = settled.filter((s) => s.status === 'fulfilled');
const rejected = settled.filter((s) => s.status === 'rejected' && s.reason?.code === 'QUEUE_FULL');
assert.equal(fulfilled.length, 1, 'only one concurrent enqueue should fit in the last slot');
assert.equal(rejected.length, 2, 'remaining concurrent enqueues must reject with QUEUE_FULL');
const list2 = await q2.list('uid-r95');
assert.equal(list2.length, MAX_QUEUED_BATCHES, 'queue length must never exceed MAX_QUEUED_BATCHES');

// 3. Pre-clear queued enqueue must reject with QUEUE_CLEARED and not resurrect entries.
const q3 = createOfflineQueue({ indexedDB: null, storage: createAsyncMemoryStorage() });
const pA = q3.enqueue({ csv: 'Batch A\n' }, 1, 'uid-r95');
const pB = q3.enqueue({ csv: 'Batch B\n' }, 1, 'uid-r95');
await q3.clear();
const settledClear = await Promise.allSettled([pA, pB]);
assert.equal(settledClear[0].status, 'rejected');
assert.equal(settledClear[0].reason?.code, 'QUEUE_CLEARED');
assert.equal(settledClear[1].status, 'rejected');
assert.equal(settledClear[1].reason?.code, 'QUEUE_CLEARED');
assert.equal((await q3.list('uid-r95')).length, 0, 'cleared queue must remain empty');
`
	cmd := exec.Command(nodeBin, "--input-type=module", "-e", script)
	var out bytes.Buffer
	cmd.Stdout = &out
	cmd.Stderr = &out
	if err := cmd.Run(); err != nil {
		t.Fatalf("node import_queue concurrent enqueue test failed: %v\n%s", err, out.String())
	}
}

func TestImportQueueFlushUserSwitchAfterClearR95(t *testing.T) {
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

await q.enqueue({ csv: 'User A Book\n' }, 1, 'uid-a');

let releaseUserA;
let userACalled;
const userAStarted = new Promise((resolve) => { userACalled = resolve; });
const userAGate = new Promise((resolve) => { releaseUserA = resolve; });

const sentBodies = [];
const apiFn = async (_url, init) => {
  const body = JSON.parse(init.body);
  sentBodies.push(body.csv);
  if (body.csv.includes('User A')) {
    userACalled();
    await userAGate;
  }
  return { summary: { created: 1, duplicate_skipped: 0, invalid: 0 }, results: [] };
};

const flushA = q.flush({ expectedOwnerUid: 'uid-a', isOnline: () => true, apiFn });
await userAStarted;

// Same user / same generation concurrent flush must coalesce and avoid duplicate API calls.
const flushA2 = q.flush({ expectedOwnerUid: 'uid-a', isOnline: () => true, apiFn });

// Sign out user A, sign in user B, enqueue user B batch, and flush while A request is still in flight.
await q.clear();
await q.enqueue({ csv: 'User B Book\n' }, 1, 'uid-b');
const flushB = q.flush({ expectedOwnerUid: 'uid-b', isOnline: () => true, apiFn });

releaseUserA();
const [resA, resA2, resB] = await Promise.all([flushA, flushA2, flushB]);
assert.equal(resA.flushed, 0, 'stale user A flush must abort after clear()');
assert.equal(resA2.flushed, 0, 'coalesced user A flush must observe aborted result');
assert.equal(resB.flushed, 1, 'user B flush must not be swallowed by stale user A flush');
assert.equal(resB.remaining, 0);
assert.equal((await q.list('uid-b')).length, 0);
assert.deepEqual(sentBodies, ['User A Book\n', 'User B Book\n']);
`
	cmd := exec.Command(nodeBin, "--input-type=module", "-e", script)
	var out bytes.Buffer
	cmd.Stdout = &out
	cmd.Stderr = &out
	if err := cmd.Run(); err != nil {
		t.Fatalf("node import_queue flush user switch test failed: %v\n%s", err, out.String())
	}
}
