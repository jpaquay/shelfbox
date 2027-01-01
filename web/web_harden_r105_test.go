package web

import (
	"bytes"
	"os/exec"
	"testing"
)

func TestImportQueueListFilterByOwnerUidR105(t *testing.T) {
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

await q.enqueue({ csv: 'User Alpha Book\n' }, 1, 'uid-alpha');
await q.enqueue({ csv: 'User Beta Book\n' }, 1, 'uid-beta');

const listAlpha = await q.list('uid-alpha');
assert.equal(listAlpha.length, 1);
assert.equal(listAlpha[0].ownerUid, 'uid-alpha');

const listBeta = await q.list('uid-beta');
assert.equal(listBeta.length, 1);
assert.equal(listBeta[0].ownerUid, 'uid-beta');

const listAll = await q.list();
assert.equal(listAll.length, 2);
`
	cmd := exec.Command(nodeBin, "--input-type=module", "-e", script)
	var out bytes.Buffer
	cmd.Stdout = &out
	cmd.Stderr = &out
	if err := cmd.Run(); err != nil {
		t.Fatalf("node import_queue list filter test failed: %v\n%s", err, out.String())
	}
}
