package web

import (
	"bytes"
	"os/exec"
	"testing"
)

func TestImportQueueConcurrentEnqueueAndFlushRaceR110(t *testing.T) {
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
  q.enqueue({ csv: 'Book One\n' }, 1, 'uid-r110'),
  q.enqueue({ csv: 'Book Two\n' }, 1, 'uid-r110'),
  q.enqueue({ csv: 'Book Three\n' }, 1, 'uid-r110'),
]);

const list = await q.list('uid-r110');
assert.equal(list.length, 3);
`
	cmd := exec.Command(nodeBin, "--input-type=module", "-e", script)
	var out bytes.Buffer
	cmd.Stdout = &out
	cmd.Stderr = &out
	if err := cmd.Run(); err != nil {
		t.Fatalf("node import queue concurrent enqueue test failed: %v\n%s", err, out.String())
	}
}
