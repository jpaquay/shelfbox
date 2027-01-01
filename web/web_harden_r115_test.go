package web

import (
	"bytes"
	"os/exec"
	"testing"
)

func TestImportQueueConcurrentBatchOperationsRaceR115(t *testing.T) {
	nodeBin, err := exec.LookPath("node")
	if err != nil {
		t.Skip("node not available in PATH")
	}

	script := `
import assert from 'node:assert/strict';
import { createOfflineQueue } from './import_queue.js';

const storageMem = new Map();
const storage = {
  getItem: (k) => (storageMem.has(k) ? storageMem.get(k) : null),
  setItem: (k, v) => { storageMem.set(k, String(v)); },
  removeItem: (k) => { storageMem.delete(k); },
};

const q = createOfflineQueue({ indexedDB: null, storage });

await Promise.all([
  q.enqueue({ csv: 'Book R115 Alpha\n' }, 1, 'uid-r115'),
  q.enqueue({ csv: 'Book R115 Beta\n' }, 1, 'uid-r115'),
  q.enqueue({ csv: 'Book R115 Gamma\n' }, 1, 'uid-r115'),
]);

const listBefore = await q.list('uid-r115');
assert.equal(listBefore.length, 3);

await Promise.all(listBefore.map(item => q.remove(item.id)));

const listAfter = await q.list('uid-r115');
assert.equal(listAfter.length, 0);
`
	cmd := exec.Command(nodeBin, "--input-type=module", "-e", script)
	var out bytes.Buffer
	cmd.Stdout = &out
	cmd.Stderr = &out
	if err := cmd.Run(); err != nil {
		t.Fatalf("node import queue concurrent batch operations race test failed: %v\n%s", err, out.String())
	}
}
