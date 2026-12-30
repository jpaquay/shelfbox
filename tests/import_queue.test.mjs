import test from 'node:test';
import assert from 'node:assert/strict';

import {
  MAX_BULK_IMPORT_ROWS,
  MAX_IMPORT_BYTES,
  MAX_QUEUED_BATCHES,
  normalizeIsbn,
  validateIsbn10,
  validateIsbn13,
  isbn10ToIsbn13,
  parseImportInput,
  createOfflineQueue,
} from '../web/import_queue.js';

function makeMemoryStorage() {
  const map = new Map();
  return {
    getItem: (k) => (map.has(k) ? map.get(k) : null),
    setItem: (k, v) => map.set(k, String(v)),
    removeItem: (k) => map.delete(k),
  };
}

test('ISBN normalization, validation, and conversion', () => {
  assert.equal(normalizeIsbn(' 978-0-306\u201340615 7 '), '9780306406157');
  assert.equal(validateIsbn13('9780306406157'), true);
  assert.equal(validateIsbn13('9780306406158'), false);
  assert.equal(validateIsbn13('4006381333931'), false);

  assert.equal(validateIsbn10('0306406152'), true);
  assert.equal(validateIsbn10('080442957X'), true);
  assert.equal(validateIsbn10('0306406153'), false);

  assert.equal(isbn10ToIsbn13('0-306-40615-2'), '9780306406157');
  assert.equal(isbn10ToIsbn13('invalid'), '');
});

test('parseImportInput handles headered CSV, duplicates, invalid rows, and row cap', () => {
  const csv = [
    'title,isbn13,isbn10,published_year',
    'Valid Book,978-0-306-40615-7,,2020',
    'Cross Dup,,0-306-40615-2,2020',
    'Bad Year,978-0-201-63361-0,,nope',
    'Bad ISBN,978-0-306-40615-9,,2021',
    '',
    'ISBN Only,978-0-13-419044-0,,2015',
  ].join('\n');

  const parsed = parseImportInput(csv);
  assert.equal(parsed.totalCount, 5);
  assert.equal(parsed.validCount, 2);
  assert.equal(parsed.duplicateCount, 1);
  assert.equal(parsed.invalidCount, 2);
  assert.equal(parsed.overLimit, false);
  assert.equal(parsed.rows[2].line, 4);
  assert.equal(parsed.rows[2].reason, 'invalid published_year');
  assert.equal(parsed.rows[3].line, 5);
  assert.equal(parsed.rows[3].reason, 'invalid ISBN-13');

  const headerless = parseImportInput('0-306-40615-2\n978-0-201-63361-0,Design Patterns');
  assert.equal(headerless.validCount, 2);
  assert.equal(headerless.rows[0].isbn, '9780306406157');
  assert.equal(headerless.rows[1].title, 'Design Patterns');

  const over = Array.from({ length: MAX_BULK_IMPORT_ROWS + 1 }, (_, i) => `Book ${i}`).join('\n');
  const overRes = parseImportInput(over);
  assert.equal(overRes.overLimit, true);
  assert.equal(overRes.totalCount, MAX_BULK_IMPORT_ROWS + 1);
});

test('offline queue deduplicates, persists, and flushes safely without losing entries', async () => {
  const storage = makeMemoryStorage();
  const q = createOfflineQueue({ indexedDB: null, storage });

  const first = await q.enqueue({ csv: '9780306406157' }, 1);
  assert.equal(first.duplicate, false);

  const dup = await q.enqueue({ csv: '9780306406157' }, 1);
  assert.equal(dup.duplicate, true);
  assert.equal((await q.list()).length, 1);

  await q.enqueue({ csv: '9780201633610' }, 1);
  assert.equal((await q.list()).length, 2);

  // Offline flush keeps all queued entries
  const offRes = await q.flush({
    isOnline: () => false,
    apiFn: async () => { throw new Error('must not call'); },
  });
  assert.equal(offRes.flushed, 0);
  assert.equal(offRes.remaining, 2);

  // Transient 503 preserves entry and stops further calls
  let calls = 0;
  const errRes = await q.flush({
    isOnline: () => true,
    apiFn: async () => {
      calls += 1;
      const err = new Error('service unavailable');
      err.status = 503;
      throw err;
    },
  });
  assert.equal(calls, 1);
  assert.equal(errRes.flushed, 0);
  assert.equal(errRes.remaining, 2);

  // Permanent 400 marks first failed, second succeeds; single-flight avoids double submit
  let seq = 0;
  const mixedApi = async () => {
    seq += 1;
    if (seq === 1) {
      const err = new Error('bad batch');
      err.status = 400;
      throw err;
    }
    return { summary: { created: 1, duplicate_skipped: 0, invalid: 0 }, results: [] };
  };
  const [rA, rB] = await Promise.all([
    q.flush({ isOnline: () => true, apiFn: mixedApi }),
    q.flush({ isOnline: () => true, apiFn: mixedApi }),
  ]);
  assert.equal(seq, 2);
  assert.equal(rA.flushed, 1);
  assert.equal(rB.flushed, 1);
  assert.equal(rA.failed, 1);
  assert.equal(rA.remaining, 1);

  // Re-persisted queue reflects failed entry in storage
  const qReloaded = createOfflineQueue({ indexedDB: null, storage });
  const reloaded = await qReloaded.list();
  assert.equal(reloaded.length, 1);
  assert.equal(reloaded[0].status, 'failed');

  await q.clear();
  assert.equal((await q.list()).length, 0);
});

test('offline queue enforces ownerUid isolation, 401/clear race guard, 403 stop, size/batch caps, and storage errors', async () => {
  const storage = makeMemoryStorage();
  const q = createOfflineQueue({ indexedDB: null, storage });

  // Owner isolation: User B flush purges User A entry without POSTing it
  await q.enqueue({ csv: '9780306406157' }, 1, 'user-a');
  await q.enqueue({ csv: '9780201633610' }, 1, 'user-b');
  assert.equal((await q.list('user-a')).length, 1);
  assert.equal((await q.list('user-b')).length, 1);

  const posted = [];
  const resB = await q.flush({
    expectedOwnerUid: 'user-b',
    isOnline: () => true,
    apiFn: async (_path, opts) => {
      posted.push(JSON.parse(opts.body).csv);
      return { summary: { created: 1, duplicate_skipped: 0, invalid: 0 }, results: [] };
    },
  });
  assert.deepEqual(posted, ['9780201633610']);
  assert.equal(resB.flushed, 1);
  assert.equal((await q.list()).length, 0);

  // 401 sign-out race guard: clear() during 401 must NOT resurrect entry
  await q.enqueue({ csv: '9780134190440' }, 1, 'user-a');
  await q.flush({
    expectedOwnerUid: 'user-a',
    isOnline: () => true,
    apiFn: async () => {
      await q.clear();
      const err = new Error('unauthorized');
      err.status = 401;
      throw err;
    },
  });
  assert.equal((await q.list()).length, 0);

  // 403 stops flush loop without hammering subsequent batches
  await q.enqueue({ csv: '9780306406157' }, 1, 'user-a');
  await q.enqueue({ csv: '9780201633610' }, 1, 'user-a');
  let calls403 = 0;
  await q.flush({
    expectedOwnerUid: 'user-a',
    isOnline: () => true,
    apiFn: async () => {
      calls403 += 1;
      const err = new Error('forbidden');
      err.status = 403;
      throw err;
    },
  });
  assert.equal(calls403, 1);
  assert.equal((await q.list('user-a')).length, 2);

  // Paste byte limit enforced
  await assert.rejects(
    () => q.enqueue({ csv: 'A'.repeat(MAX_IMPORT_BYTES + 10) }, 1, 'user-a'),
    (err) => err.code === 'IMPORT_TOO_LARGE',
  );

  // Queue batch cap enforced
  await q.clear();
  for (let i = 0; i < MAX_QUEUED_BATCHES; i += 1) {
    await q.enqueue({ csv: `Book ${i}` }, 1, 'user-a');
  }
  await assert.rejects(
    () => q.enqueue({ csv: 'Book overflow' }, 1, 'user-a'),
    (err) => err.code === 'QUEUE_FULL',
  );

  // Storage quota error propagates instead of silently dropping data
  const fullStorage = {
    getItem: () => null,
    setItem: (k) => {
      if (k === 'shelfbox-import-queue-v1') throw new Error('QuotaExceededError');
    },
    removeItem: () => {},
  };
  const qFull = createOfflineQueue({ indexedDB: null, storage: fullStorage });
  await assert.rejects(
    () => qFull.enqueue({ csv: '9780306406157' }, 1, 'user-a'),
    (err) => err.code === 'QUEUE_STORAGE_FULL',
  );

  // Malformed localStorage entries are filtered safely
  const badStorage = makeMemoryStorage();
  badStorage.setItem('shelfbox-import-queue-v1', JSON.stringify([null, 42, { id: 'bad' }, { id: 'ok', ownerUid: 'u1', payload: { csv: '9780306406157' }, createdAt: 'not-a-date' }]));
  const qBad = createOfflineQueue({ indexedDB: null, storage: badStorage });
  const parsed = await qBad.list();
  assert.equal(parsed.length, 1);
  assert.equal(parsed[0].id, 'ok');
});
