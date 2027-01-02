// ShelfBox Bulk CSV/ISBN Import parser, offline sync queue (IndexedDB with localStorage fallback),
// and WCAG 2.2 AA accessible import dialog controller.
// Note: Core parser and queue exports are DOM-free so they can be unit tested directly in Node.

export const MAX_BULK_IMPORT_ROWS = 200;
export const MAX_IMPORT_BYTES = 512 * 1024;
export const MAX_QUEUED_BATCHES = 10;
export const QUEUE_PENDING_FLAG_KEY = 'shelfbox-import-queue-has-pending';
const IDB_NAME = 'shelfbox-offline-queue';
const IDB_VERSION = 1;
const IDB_STORE = 'batches';
const LS_FALLBACK_KEY = 'shelfbox-import-queue-v1';
const VALID_ROW_STATUSES = new Set(['ready', 'created', 'duplicate_skipped', 'invalid']);

function utf8ByteLength(str) {
  if (typeof TextEncoder !== 'undefined') {
    return new TextEncoder().encode(String(str || '')).byteLength;
  }
  return String(str || '').length;
}

function isValidQueueEntry(it) {
  return Boolean(
    it
    && typeof it === 'object'
    && typeof it.id === 'string'
    && it.id.length > 0
    && it.payload
    && typeof it.payload === 'object'
    && typeof it.payload.csv === 'string'
  );
}

function formatQueueTimestamp(raw) {
  if (!raw) return '';
  const d = new Date(raw);
  return Number.isNaN(d.getTime()) ? '' : d.toLocaleString();
}

const HEADER_ALIASES = new Map([
  ['id', 'id'],
  ['isbn', 'isbn'],
  ['isbn10', 'isbn10'],
  ['isbn_10', 'isbn10'],
  ['isbn-10', 'isbn10'],
  ['isbn13', 'isbn13'],
  ['isbn_13', 'isbn13'],
  ['isbn-13', 'isbn13'],
  ['title', 'title'],
  ['subtitle', 'subtitle'],
  ['item_type', 'item_type'],
  ['type', 'item_type'],
  ['series_name', 'series_name'],
  ['series', 'series_name'],
  ['volume_number', 'volume_number'],
  ['volume', 'volume_number'],
  ['vol', 'volume_number'],
  ['authors', 'authors'],
  ['author', 'authors'],
  ['illustrators', 'illustrators'],
  ['illustrator', 'illustrators'],
  ['publisher', 'publisher'],
  ['published_year', 'published_year'],
  ['year', 'published_year'],
  ['language', 'language'],
  ['lang', 'language'],
  ['page_count', 'page_count'],
  ['pages', 'page_count'],
  ['summary', 'summary'],
  ['notes', 'notes'],
  ['location_id', 'location_id'],
  ['location', 'location'],
  ['reading_status', 'reading_status'],
  ['status', 'reading_status'],
  ['rating', 'rating'],
]);

export function normalizeIsbn(raw) {
  if (raw === null || raw === undefined) return '';
  return String(raw)
    .trim()
    .toUpperCase()
    .replace(/[-\s\u00a0\u2010-\u2015]/g, '');
}

export function validateIsbn10(isbn) {
  if (!/^[0-9]{9}[0-9X]$/.test(isbn)) return false;
  let sum = 0;
  for (let i = 0; i < 10; i += 1) {
    const val = i === 9 && isbn[i] === 'X' ? 10 : isbn.charCodeAt(i) - 48;
    sum += (10 - i) * val;
  }
  return sum % 11 === 0;
}

export function validateIsbn13(isbn) {
  if (!/^(978|979)[0-9]{10}$/.test(isbn)) return false;
  let sum = 0;
  for (let i = 0; i < 13; i += 1) {
    const d = isbn.charCodeAt(i) - 48;
    sum += i % 2 === 0 ? d : 3 * d;
  }
  return sum % 10 === 0;
}

export function isbn10ToIsbn13(isbn10) {
  const norm = normalizeIsbn(isbn10);
  if (!validateIsbn10(norm)) return '';
  const prefix = `978${norm.slice(0, 9)}`;
  let sum = 0;
  for (let i = 0; i < 12; i += 1) {
    const d = prefix.charCodeAt(i) - 48;
    sum += i % 2 === 0 ? d : 3 * d;
  }
  const check = (10 - (sum % 10)) % 10;
  return `${prefix}${check}`;
}

export function validateIsbnPair(raw10, raw13) {
  let n10 = normalizeIsbn(raw10);
  let n13 = normalizeIsbn(raw13);

  if (n10.length === 13 && !n13) {
    n13 = n10;
    n10 = '';
  } else if (n13.length === 10 && !n10) {
    n10 = n13;
    n13 = '';
  }

  if (n10 && !validateIsbn10(n10)) {
    return { isbn10: n10, isbn13: n13, error: 'invalid ISBN-10' };
  }
  if (n13 && !validateIsbn13(n13)) {
    return { isbn10: n10, isbn13: n13, error: 'invalid ISBN-13' };
  }
  if (n10) {
    const derived = isbn10ToIsbn13(n10);
    if (!n13) {
      n13 = derived;
    } else if (n13 !== derived) {
      return { isbn10: n10, isbn13: n13, error: 'isbn10 and isbn13 do not match' };
    }
  }
  return { isbn10: n10, isbn13: n13, error: '' };
}

function looksLikeIsbnToken(raw) {
  const s = String(raw || '').trim();
  if (!s) return false;
  let digits = 0;
  for (let i = 0; i < s.length; i += 1) {
    const ch = s[i];
    if (ch >= '0' && ch <= '9') {
      digits += 1;
    } else if (ch === '-' || ch === ' ') {
      // separator
    } else if ((ch === 'X' || ch === 'x') && i === s.length - 1) {
      digits += 1;
    } else {
      return false;
    }
  }
  return digits >= 7;
}

function splitCsvLines(raw) {
  const src = String(raw || '').replace(/^\uFEFF/, '');
  const records = [];
  let fields = [];
  let field = '';
  let inQuotes = false;
  let line = 1;
  let startLine = 1;
  let unclosedQuote = false;

  const pushRecord = () => {
    fields.push(field);
    field = '';
    const allEmpty = fields.every((c) => !c.trim());
    if (!allEmpty) {
      records.push({ line: startLine, fields, malformed: false });
    }
    fields = [];
  };

  for (let i = 0; i < src.length; i += 1) {
    const ch = src[i];
    if (inQuotes) {
      if (ch === '"') {
        if (src[i + 1] === '"') {
          field += '"';
          i += 1;
        } else {
          inQuotes = false;
        }
      } else {
        field += ch;
        if (ch === '\n') line += 1;
      }
      continue;
    }

    if (ch === '"' && field.trim() === '') {
      if (!fields.length && field === '') startLine = line;
      field = '';
      inQuotes = true;
      continue;
    }
    if (ch === ',') {
      if (!fields.length) startLine = line;
      fields.push(field);
      field = '';
      continue;
    }
    if (ch === '\r') {
      if (src[i + 1] === '\n') i += 1;
      if (!fields.length) startLine = line;
      pushRecord();
      line += 1;
      startLine = line;
      continue;
    }
    if (ch === '\n') {
      if (!fields.length) startLine = line;
      pushRecord();
      line += 1;
      startLine = line;
      continue;
    }
    if (!fields.length && !field) startLine = line;
    field += ch;
  }

  if (inQuotes) {
    unclosedQuote = true;
    records.push({ line: startLine, fields: [], malformed: true });
  } else if (field.length > 0 || fields.length > 0) {
    pushRecord();
  }

  return { records, unclosedQuote };
}

function isHeaderRow(fields) {
  let matched = 0;
  for (const raw of fields) {
    const key = String(raw || '').trim().toLowerCase();
    if (!key) continue;
    if (looksLikeIsbnToken(key)) return false;
    if (HEADER_ALIASES.has(key)) matched += 1;
  }
  return matched > 0;
}

export function parseImportInput(rawText, { maxRows = MAX_BULK_IMPORT_ROWS } = {}) {
  const { records } = splitCsvLines(rawText);
  if (records.length === 0) {
    return {
      rows: [],
      totalCount: 0,
      validCount: 0,
      invalidCount: 0,
      duplicateCount: 0,
      overLimit: false,
      maxRows,
    };
  }

  let headers = null;
  let dataStart = 0;
  if (!records[0].malformed && isHeaderRow(records[0].fields)) {
    headers = records[0].fields.map((c) => HEADER_ALIASES.get(String(c || '').trim().toLowerCase()) || '');
    dataStart = 1;
  }

  const dataRecords = records.slice(dataStart);
  const overLimit = dataRecords.length > maxRows;
  const bounded = dataRecords.slice(0, maxRows);

  const seen13 = new Set();
  const seen10 = new Set();
  const rows = [];
  let validCount = 0;
  let invalidCount = 0;
  let duplicateCount = 0;

  for (const rec of bounded) {
    if (rec.malformed) {
      invalidCount += 1;
      rows.push({
        line: rec.line,
        status: 'invalid',
        isbn: '',
        title: '',
        reason: 'malformed CSV row',
      });
      continue;
    }

    let isbn10 = '';
    let isbn13 = '';
    let title = '';
    let authors = '';
    let seriesName = '';
    let rowErr = '';

    if (headers) {
      for (let i = 0; i < rec.fields.length && i < headers.length; i += 1) {
        const col = headers[i];
        const v = String(rec.fields[i] || '').trim();
        if (!v || !col || col === 'id' || col === 'location') continue;
        if (col === 'isbn') {
          const norm = normalizeIsbn(v);
          if (norm.length === 10 && !isbn10) isbn10 = v;
          else if (!isbn13) isbn13 = v;
          else if (!isbn10) isbn10 = v;
        } else if (col === 'isbn10') {
          isbn10 = v;
        } else if (col === 'isbn13') {
          isbn13 = v;
        } else if (col === 'title') {
          title = v;
        } else if (col === 'authors') {
          authors = v;
        } else if (col === 'series_name') {
          seriesName = v;
        } else if (col === 'published_year') {
          const yr = Number(v);
          if (!Number.isInteger(yr) || yr < 0 || yr > 9999) {
            rowErr = 'invalid published_year';
          }
        } else if (col === 'page_count') {
          const pg = Number(v);
          if (!Number.isInteger(pg) || pg < 0 || pg > 100000) {
            rowErr = 'invalid page_count';
          }
        } else if (col === 'rating') {
          const rt = Number(v);
          if (!Number.isInteger(rt) || rt < 0 || rt > 5) {
            rowErr = 'invalid rating';
          }
        }
      }
    } else {
      const c0 = String(rec.fields[0] || '').trim();
      if (rec.fields.length === 1) {
        if (looksLikeIsbnToken(c0)) {
          if (normalizeIsbn(c0).length === 10) isbn10 = c0;
          else isbn13 = c0;
        } else {
          title = c0;
        }
      } else {
        const c1 = String(rec.fields[1] || '').trim();
        if (looksLikeIsbnToken(c0)) {
          if (normalizeIsbn(c0).length === 10) isbn10 = c0;
          else isbn13 = c0;
          title = c1;
        } else {
          title = c0;
          if (normalizeIsbn(c1).length === 10) isbn10 = c1;
          else isbn13 = c1;
        }
        authors = String(rec.fields[2] || '').trim();
        seriesName = String(rec.fields[3] || '').trim();
      }
    }

    if (rowErr) {
      invalidCount += 1;
      rows.push({
        line: rec.line,
        status: 'invalid',
        isbn: normalizeIsbn(isbn13 || isbn10),
        title,
        reason: rowErr,
      });
      continue;
    }

    const pair = validateIsbnPair(isbn10, isbn13);
    const pref = pair.isbn13 || pair.isbn10;
    if (pair.error) {
      invalidCount += 1;
      rows.push({
        line: rec.line,
        status: 'invalid',
        isbn: pref,
        title,
        reason: pair.error,
      });
      continue;
    }
    if (!title && !pref) {
      invalidCount += 1;
      rows.push({
        line: rec.line,
        status: 'invalid',
        isbn: '',
        title: '',
        reason: 'isbn or title is required',
      });
      continue;
    }

    const isDup = (pair.isbn13 && seen13.has(pair.isbn13)) || (pair.isbn10 && seen10.has(pair.isbn10));
    if (isDup) {
      duplicateCount += 1;
      rows.push({
        line: rec.line,
        status: 'duplicate_skipped',
        isbn: pref,
        title: title || `ISBN ${pref}`,
        authors,
        seriesName,
        reason: 'duplicate ISBN',
      });
      continue;
    }

    if (pair.isbn13) seen13.add(pair.isbn13);
    if (pair.isbn10) seen10.add(pair.isbn10);
    validCount += 1;
    rows.push({
      line: rec.line,
      status: 'ready',
      isbn: pref,
      title: title || `ISBN ${pref}`,
      authors,
      seriesName,
      reason: '',
    });
  }

  return {
    rows,
    totalCount: dataRecords.length,
    validCount,
    invalidCount,
    duplicateCount,
    overLimit,
    maxRows,
  };
}

function stableSignature(payload) {
  const csv = String(payload?.csv || '').replace(/\r\n/g, '\n').trim();
  const defStatus = String(payload?.default_reading_status || '').trim();
  const defType = String(payload?.default_item_type || '').trim();
  const defLoc = String(payload?.default_location_id || '').trim();
  const raw = JSON.stringify({ csv, defStatus, defType, defLoc });
  // Compact FNV-1a 64-bit-ish hex pair for synchronous dedup without async subtle-crypto requirement.
  let h1 = 0x811c9dc5;
  let h2 = 0x01000193;
  for (let i = 0; i < raw.length; i += 1) {
    const c = raw.charCodeAt(i);
    h1 ^= c;
    h1 = Math.imul(h1, 0x01000193) >>> 0;
    h2 ^= c + i;
    h2 = Math.imul(h2, 0x85ebca6b) >>> 0;
  }
  return `sig-${raw.length}-${h1.toString(16).padStart(8, '0')}${h2.toString(16).padStart(8, '0')}`;
}

function makeBatchId() {
  if (typeof crypto !== 'undefined' && typeof crypto.randomUUID === 'function') {
    return `imp-${crypto.randomUUID()}`;
  }
  return `imp-${Date.now()}-${Math.random().toString(36).slice(2, 10)}`;
}

function createMemoryStorage() {
  const map = new Map();
  return {
    getItem: (k) => (map.has(k) ? map.get(k) : null),
    setItem: (k, v) => { map.set(k, String(v)); },
    removeItem: (k) => { map.delete(k); },
  };
}

function openIdb(idbFactory) {
  return new Promise((resolve, reject) => {
    try {
      const req = idbFactory.open(IDB_NAME, IDB_VERSION);
      req.onupgradeneeded = () => {
        const db = req.result;
        if (!db.objectStoreNames.contains(IDB_STORE)) {
          db.createObjectStore(IDB_STORE, { keyPath: 'id' });
        }
      };
      req.onsuccess = () => resolve(req.result);
      req.onerror = () => reject(req.error || new Error('IndexedDB open failed'));
    } catch (err) {
      reject(err);
    }
  });
}

function idbTx(db, mode, fn) {
  return new Promise((resolve, reject) => {
    try {
      const tx = db.transaction(IDB_STORE, mode);
      const store = tx.objectStore(IDB_STORE);
      const req = fn(store);
      let result;
      if (req && typeof req === 'object' && 'onsuccess' in req) {
        req.onsuccess = () => { result = req.result; };
        req.onerror = () => reject(req.error || new Error('IndexedDB request failed'));
      }
      tx.oncomplete = () => resolve(result);
      tx.onerror = () => reject(tx.error || new Error('IndexedDB transaction failed'));
      tx.onabort = () => reject(tx.error || new Error('IndexedDB transaction aborted'));
    } catch (err) {
      reject(err);
    }
  });
}

export function createOfflineQueue({
  indexedDB: idbOverride,
  storage: storageOverride,
} = {}) {
  const hasGlobalIdb = typeof globalThis !== 'undefined' && 'indexedDB' in globalThis && globalThis.indexedDB;
  const idbFactory = idbOverride === undefined ? (hasGlobalIdb ? globalThis.indexedDB : null) : idbOverride;
  let fallbackStorage = storageOverride;
  if (!fallbackStorage) {
    try {
      fallbackStorage = typeof globalThis !== 'undefined' && globalThis.localStorage ? globalThis.localStorage : createMemoryStorage();
    } catch {
      fallbackStorage = createMemoryStorage();
    }
  }

  let dbPromise = null;
  let flushing = null;
  let mutationChain = Promise.resolve();
  let clearChain = Promise.resolve();
  let queueGeneration = 0;

  function withMutation(fn) {
    const task = mutationChain.then(fn, fn);
    mutationChain = task.catch(() => {});
    return task;
  }

  function syncPendingFlag(count) {
    try {
      if (count > 0) fallbackStorage.setItem(QUEUE_PENDING_FLAG_KEY, '1');
      else fallbackStorage.removeItem(QUEUE_PENDING_FLAG_KEY);
    } catch {
      // ignore storage errors on flag hint
    }
  }

  async function getDb() {
    if (!idbFactory) return null;
    if (!dbPromise) {
      dbPromise = openIdb(idbFactory).catch(() => null);
    }
    return dbPromise;
  }

  function readLS() {
    try {
      const raw = fallbackStorage.getItem(LS_FALLBACK_KEY);
      if (!raw) return [];
      const parsed = JSON.parse(raw);
      return Array.isArray(parsed) ? parsed.filter(isValidQueueEntry) : [];
    } catch {
      return [];
    }
  }

  function writeLS(items) {
    try {
      fallbackStorage.setItem(LS_FALLBACK_KEY, JSON.stringify(items));
    } catch (err) {
      const quotaErr = new Error('Offline queue storage is full. Remove a queued batch or import while online.');
      quotaErr.code = 'QUEUE_STORAGE_FULL';
      quotaErr.cause = err;
      throw quotaErr;
    }
  }

  async function list(expectedOwnerUid) {
    const db = await getDb();
    let items;
    if (db) {
      try {
        const raw = (await idbTx(db, 'readonly', (store) => store.getAll())) || [];
        items = Array.isArray(raw) ? raw.filter(isValidQueueEntry) : [];
      } catch {
        items = readLS();
      }
    } else {
      items = readLS();
    }
    if (expectedOwnerUid) {
      items = items.filter((it) => String(it.ownerUid || '') === String(expectedOwnerUid));
    }
    return items.slice().sort((a, b) => String(a.createdAt || '').localeCompare(String(b.createdAt || '')));
  }

  async function putRaw(entry, expectedGen) {
    const db = await getDb();
    if (expectedGen !== undefined && expectedGen !== queueGeneration) {
      const clearedErr = new Error('Offline queue was cleared before batch could be saved.');
      clearedErr.code = 'QUEUE_CLEARED';
      throw clearedErr;
    }
    if (db) {
      try {
        await idbTx(db, 'readwrite', (store) => store.put(entry));
        if (expectedGen !== undefined && expectedGen !== queueGeneration) {
          try { await idbTx(db, 'readwrite', (store) => store.delete(entry.id)); } catch {}
          const clearedErr = new Error('Offline queue was cleared before batch could be saved.');
          clearedErr.code = 'QUEUE_CLEARED';
          throw clearedErr;
        }
        syncPendingFlag(1);
        return entry;
      } catch (err) {
        if (err?.code === 'QUEUE_CLEARED') throw err;
        // fall through to localStorage
      }
    }
    if (expectedGen !== undefined && expectedGen !== queueGeneration) {
      const clearedErr = new Error('Offline queue was cleared before batch could be saved.');
      clearedErr.code = 'QUEUE_CLEARED';
      throw clearedErr;
    }
    const items = readLS();
    const idx = items.findIndex((it) => it.id === entry.id);
    if (idx >= 0) {
      items[idx] = entry;
    } else {
      items.push(entry);
    }
    writeLS(items);
    syncPendingFlag(items.length);
    return entry;
  }

  function put(entry, expectedGen) {
    const waitClear = clearChain;
    return withMutation(async () => {
      await waitClear;
      return putRaw(entry, expectedGen);
    });
  }

  function remove(id) {
    const gen = queueGeneration;
    const waitClear = clearChain;
    return withMutation(async () => {
      await waitClear;
      if (gen !== queueGeneration) return;
      const db = await getDb();
      if (gen !== queueGeneration) return;
      if (db) {
        try {
          await idbTx(db, 'readwrite', (store) => store.delete(id));
          if (gen !== queueGeneration) return;
          const lsItems = readLS();
          if (lsItems.some((it) => it.id === id)) {
            try {
              writeLS(lsItems.filter((it) => it.id !== id));
            } catch {
              // ignore fallback prune error
            }
          }
          const rem = await list();
          if (gen !== queueGeneration) return;
          syncPendingFlag(rem.length);
          return;
        } catch {
          // fall through to localStorage
        }
      }
      if (gen !== queueGeneration) return;
      const next = readLS().filter((it) => it.id !== id);
      writeLS(next);
      syncPendingFlag(next.length);
    });
  }

  function clear() {
    queueGeneration += 1;
    const myGen = queueGeneration;
    const task = clearChain.then(async () => {
      if (myGen !== queueGeneration) return;
      const db = await getDb();
      if (myGen !== queueGeneration) return;
      if (db) {
        try {
          await idbTx(db, 'readwrite', (store) => store.clear());
        } catch {
          // ignore
        }
      }
      if (myGen !== queueGeneration) return;
      try {
        fallbackStorage.removeItem(LS_FALLBACK_KEY);
      } catch {
        // ignore
      }
      syncPendingFlag(0);
    });
    clearChain = task.catch(() => {});
    return task;
  }

  function enqueue(payload, previewCount = 0, ownerUid = '') {
    const csv = String(payload?.csv || '');
    if (utf8ByteLength(csv) > MAX_IMPORT_BYTES) {
      const sizeErr = new Error(`Batch exceeds the ${MAX_IMPORT_BYTES / 1024} KB limit.`);
      sizeErr.code = 'IMPORT_TOO_LARGE';
      return Promise.reject(sizeErr);
    }
    const gen = queueGeneration;
    const waitClear = clearChain;
    const uid = String(ownerUid || '');
    const signature = stableSignature(payload);
    return withMutation(async () => {
      await waitClear;
      if (gen !== queueGeneration) {
        const clearedErr = new Error('Offline queue was cleared before batch could be saved.');
        clearedErr.code = 'QUEUE_CLEARED';
        throw clearedErr;
      }
      const allExisting = await list();
      if (gen !== queueGeneration) {
        const clearedErr = new Error('Offline queue was cleared before batch could be saved.');
        clearedErr.code = 'QUEUE_CLEARED';
        throw clearedErr;
      }
      const existing = uid ? allExisting.filter((it) => String(it.ownerUid || '') === uid) : allExisting;
      const dup = existing.find((it) => it.signature === signature && it.status !== 'failed');
      if (dup) {
        return { entry: dup, duplicate: true };
      }
      if (existing.length >= MAX_QUEUED_BATCHES) {
        const capErr = new Error(`Offline queue is full (max ${MAX_QUEUED_BATCHES} batches). Remove or sync existing batches first.`);
        capErr.code = 'QUEUE_FULL';
        throw capErr;
      }
      const entry = {
        id: makeBatchId(),
        signature,
        ownerUid: uid,
        createdAt: new Date().toISOString(),
        payload,
        previewCount: Number(previewCount) || 0,
        attempts: 0,
        lastError: '',
        status: 'queued',
      };
      await putRaw(entry, gen);
      if (gen !== queueGeneration) {
        const clearedErr = new Error('Offline queue was cleared before batch could be saved.');
        clearedErr.code = 'QUEUE_CLEARED';
        throw clearedErr;
      }
      return { entry, duplicate: false };
    });
  }

  async function flush(opts = {}) {
    const { apiFn, isOnline, onBatchResult, expectedOwnerUid = '' } = opts;
    const targetUid = String(expectedOwnerUid || '');
    const callGen = queueGeneration;
    if (flushing) {
      if (flushing.gen === callGen && flushing.uid === targetUid) {
        return flushing.promise;
      }
      await flushing.promise.catch(() => {});
      if (callGen !== queueGeneration) {
        return { flushed: 0, remaining: 0, failed: 0, results: [] };
      }
      if (flushing) {
        return flush(opts);
      }
    }
    const gen = queueGeneration;
    const promise = (async () => {
      const online = typeof isOnline === 'function'
        ? isOnline()
        : (typeof navigator === 'undefined' || navigator.onLine !== false);
      const snapshot = await list();
      const scoped = [];
      for (const entry of snapshot) {
        if (targetUid && String(entry.ownerUid || '') !== targetUid) {
          if (gen === queueGeneration) {
            await remove(entry.id);
          }
          continue;
        }
        scoped.push(entry);
      }
      const pending = scoped.filter((it) => it.status !== 'failed');
      if (!online || pending.length === 0 || gen !== queueGeneration) {
        return {
          flushed: 0,
          remaining: scoped.length,
          failed: scoped.filter((it) => it.status === 'failed').length,
          results: [],
        };
      }

      let flushed = 0;
      const results = [];
      for (const entry of pending) {
        if (gen !== queueGeneration) break;
        try {
          const res = await apiFn('/api/items/import', {
            method: 'POST',
            headers: { 'Content-Type': 'application/json' },
            body: JSON.stringify(entry.payload),
          });
          if (gen !== queueGeneration) break;
          await remove(entry.id);
          flushed += 1;
          results.push({ id: entry.id, result: res });
          if (typeof onBatchResult === 'function') onBatchResult(entry, res);
        } catch (err) {
          const status = Number(err?.status || 0);
          const code = String(err?.code || '');
          const msg = String(err?.message || 'sync failed');
          // On 401 or concurrent clear() (e.g. sign-out), never re-persist the batch.
          if (status === 401 || gen !== queueGeneration) {
            break;
          }
          const nextAction = await withMutation(async () => {
            if (gen !== queueGeneration) return 'break';
            const stillPresent = (await list()).some((it) => it.id === entry.id);
            if (!stillPresent || gen !== queueGeneration) {
              return status === 403 ? 'break' : 'continue';
            }
            const nextEntry = {
              ...entry,
              attempts: (entry.attempts || 0) + 1,
              lastError: msg,
              status: (status === 400 || status === 413) ? 'failed' : 'queued',
            };
            try {
              await putRaw(nextEntry, gen);
            } catch {
              // Preserve loop progress even if queue was cleared or localStorage metadata update hits quota.
            }
            return '';
          });
          if (nextAction === 'break') break;
          if (nextAction === 'continue') continue;
          if (status === 403 || status === 429 || code === 'OFFLINE' || status === 0 || status === 503 || status >= 500) {
            break;
          }
        }
      }

      if (gen !== queueGeneration) {
        return { flushed, remaining: 0, failed: 0, results };
      }
      const after = await list(targetUid || undefined);
      syncPendingFlag(after.length);
      return {
        flushed,
        remaining: after.length,
        failed: after.filter((it) => it.status === 'failed').length,
        results,
      };
    })().finally(() => {
      if (flushing && flushing.promise === promise) {
        flushing = null;
      }
    });
    flushing = { promise, gen, uid: targetUid };
    return promise;
  }

  return { list, enqueue, remove, clear, flush, put };
}

export const defaultImportQueue = createOfflineQueue();

export function enqueueImportBatch(payload, previewCount, ownerUid = '') {
  return defaultImportQueue.enqueue(payload, previewCount, ownerUid);
}

export function listQueuedBatches(ownerUid) {
  return defaultImportQueue.list(ownerUid);
}

export function removeQueuedBatch(id) {
  return defaultImportQueue.remove(id);
}

export function clearQueuedBatches() {
  return defaultImportQueue.clear();
}

export function flushImportQueue(opts) {
  return defaultImportQueue.flush(opts);
}

function makeEl(tag, attrs = {}, text = '') {
  const node = document.createElement(tag);
  for (const [k, v] of Object.entries(attrs)) {
    if (v === undefined || v === null || v === false) continue;
    if (v === true) node.setAttribute(k, '');
    else node.setAttribute(k, String(v));
  }
  if (text !== '') node.textContent = String(text);
  return node;
}

function isFocusable(el) {
  if (!(el instanceof HTMLElement)) return false;
  if (el.disabled || el.hidden || el.getAttribute('aria-hidden') === 'true') return false;
  const tabIndex = el.getAttribute('tabindex');
  if (tabIndex !== null && Number(tabIndex) < 0) return false;
  if (el.getClientRects().length === 0) return false;
  return true;
}

export function bindDialogA11y(modal, onClose) {
  const selector = 'a[href], button, input, select, textarea, [tabindex]:not([tabindex="-1"])';
  const onKeyDown = (e) => {
    if (e.key !== 'Tab' || !modal.open) return;
    const focusables = Array.from(modal.querySelectorAll(selector)).filter(isFocusable);
    if (focusables.length === 0) return;
    const first = focusables[0];
    const last = focusables[focusables.length - 1];
    const active = document.activeElement;
    if (e.shiftKey) {
      if (active === first || !modal.contains(active)) {
        e.preventDefault();
        last.focus();
      }
    } else if (active === last || !modal.contains(active)) {
      e.preventDefault();
      first.focus();
    }
  };
  const onCancel = (e) => {
    e.preventDefault();
    if (typeof onClose === 'function') onClose();
    else if (modal.open) modal.close();
  };
  const onBackdropClick = (e) => {
    if (e.target === modal) {
      if (typeof onClose === 'function') onClose();
      else if (modal.open) modal.close();
    }
  };
  modal.addEventListener('keydown', onKeyDown);
  modal.addEventListener('cancel', onCancel);
  modal.addEventListener('click', onBackdropClick);
  return () => {
    modal.removeEventListener('keydown', onKeyDown);
    modal.removeEventListener('cancel', onCancel);
    modal.removeEventListener('click', onBackdropClick);
  };
}

let activeImportCleanup = null;

export async function openImportModal({ apiFn, t, toast, onImported, onQueueChange, ownerUid = '' } = {}) {
  const modal = document.getElementById('import-modal');
  const body = document.getElementById('import-modal-body');
  if (!modal || !body) return;

  if (typeof activeImportCleanup === 'function') {
    activeImportCleanup();
    activeImportCleanup = null;
  }

  const openerEl = document.activeElement instanceof HTMLElement ? document.activeElement : null;
  body.replaceChildren();
  let previewDebounceTimer = null;
  let isClosed = false;
  let isSubmitting = false;
  let isSyncing = false;
  let fileReadSeq = 0;

  const runCleanup = () => {
    isClosed = true;
    if (previewDebounceTimer) {
      clearTimeout(previewDebounceTimer);
      previewDebounceTimer = null;
    }
    if (typeof activeImportCleanup === 'function') {
      const cleanup = activeImportCleanup;
      activeImportCleanup = null;
      cleanup();
    }
  };

  const closeModal = () => {
    runCleanup();
    try {
      if (modal.open) modal.close();
    } catch {
      // ignore
    }
    if (openerEl && openerEl.isConnected) openerEl.focus();
  };

  // Header
  const header = makeEl('div', { class: 'modal-header' });
  const titleEl = makeEl('h2', { id: 'import-modal-title' }, t('import.title'));
  const closeBtn = makeEl('button', {
    type: 'button',
    class: 'btn-icon-ghost import-close-btn',
    id: 'btn-import-close',
    'aria-label': t('import.closeAria'),
  }, '✕');
  header.append(titleEl, closeBtn);

  // Content
  const content = makeEl('div', { class: 'modal-content import-modal-content' });
  const lead = makeEl('p', { class: 'muted import-lead' }, t('import.lead'));

  const fileLabel = makeEl('label', { class: 'field import-field', for: 'import-file-input' }, t('import.fileLabel'));
  const fileInput = makeEl('input', {
    type: 'file',
    id: 'import-file-input',
    accept: '.csv,text/csv,text/plain',
  });
  fileLabel.append(fileInput);

  const textLabel = makeEl('label', { class: 'field import-field', for: 'import-textarea' }, t('import.pasteLabel'));
  const textarea = makeEl('textarea', {
    id: 'import-textarea',
    rows: '6',
    placeholder: t('import.pastePlaceholder'),
    spellcheck: 'false',
  });
  textLabel.append(textarea);

  const defaultsRow = makeEl('div', { class: 'import-defaults-row' });
  const statusLabel = makeEl('label', { class: 'field', for: 'import-default-status' }, t('import.defaultStatusLabel'));
  const statusSelect = makeEl('select', { id: 'import-default-status' });
  for (const [val, labelKey] of [
    ['unread', 'enum.readingStatus.unread'],
    ['reading', 'enum.readingStatus.reading'],
    ['read', 'enum.readingStatus.read'],
    ['wishlist', 'enum.readingStatus.wishlist'],
  ]) {
    statusSelect.append(makeEl('option', { value: val }, t(labelKey)));
  }
  statusLabel.append(statusSelect);

  const typeLabel = makeEl('label', { class: 'field', for: 'import-default-type' }, t('import.defaultTypeLabel'));
  const typeSelect = makeEl('select', { id: 'import-default-type' });
  for (const [val, labelKey] of [
    ['book', 'enum.itemType.book'],
    ['comic', 'enum.itemType.comic'],
    ['manga', 'enum.itemType.manga'],
    ['graphic_novel', 'enum.itemType.graphic_novel'],
    ['magazine', 'enum.itemType.magazine'],
  ]) {
    typeSelect.append(makeEl('option', { value: val }, t(labelKey)));
  }
  typeLabel.append(typeSelect);
  defaultsRow.append(statusLabel, typeLabel);

  const liveRegion = makeEl('div', {
    id: 'import-live-status',
    class: 'import-status-banner',
    role: 'status',
    'aria-live': 'polite',
  });
  liveRegion.hidden = true;

  const previewBox = makeEl('div', { class: 'import-preview-box', id: 'import-preview-box' });
  previewBox.hidden = true;

  const actions = makeEl('div', { class: 'row-actions import-actions' });
  const submitBtn = makeEl('button', {
    type: 'button',
    class: 'btn btn-primary import-touch-btn',
    id: 'btn-import-submit',
    disabled: true,
  }, t('import.submitBtn'));
  const queueBtn = makeEl('button', {
    type: 'button',
    class: 'btn btn-secondary import-touch-btn',
    id: 'btn-import-queue',
    disabled: true,
  }, t('import.queueBtn'));
  const cancelBtn = makeEl('button', {
    type: 'button',
    class: 'btn import-touch-btn',
    id: 'btn-import-cancel',
  }, t('confirm.cancel'));
  actions.append(submitBtn, queueBtn, cancelBtn);

  const resultsBox = makeEl('div', {
    id: 'import-results-box',
    class: 'import-results-box',
    'aria-live': 'polite',
  });
  resultsBox.hidden = true;

  const queueSection = makeEl('section', {
    class: 'import-queue-section',
    'aria-labelledby': 'import-queue-heading',
  });
  const queueHead = makeEl('div', { class: 'import-queue-head' });
  const queueHeading = makeEl('h3', { id: 'import-queue-heading' }, t('import.queueTitle'));
  const retrySyncBtn = makeEl('button', {
    type: 'button',
    class: 'btn btn-sm import-touch-btn',
    id: 'btn-import-retry-sync',
  }, t('import.retrySyncBtn'));
  queueHead.append(queueHeading, retrySyncBtn);
  const queueList = makeEl('div', { id: 'import-queue-list', class: 'import-queue-list' });
  queueSection.append(queueHead, queueList);

  content.append(lead, fileLabel, textLabel, defaultsRow, liveRegion, previewBox, actions, resultsBox, queueSection);
  body.append(header, content);

  const statusLabelText = (st) => {
    if (st === 'created') return t('import.statusCreated');
    if (st === 'duplicate_skipped') return t('import.statusDuplicate');
    if (st === 'invalid') return t('import.statusInvalid');
    return t('import.statusReady');
  };

  const renderRowsTable = (rows, captionText) => {
    const wrap = makeEl('div', { class: 'import-table-wrap' });
    const table = makeEl('table', { class: 'import-preview-table' });
    table.append(makeEl('caption', { class: 'sr-only' }, captionText));
    const thead = makeEl('thead');
    const hrow = makeEl('tr');
    for (const h of [t('import.colLine'), t('import.colStatus'), t('import.colIsbn'), t('import.colTitle'), t('import.colReason')]) {
      hrow.append(makeEl('th', { scope: 'col' }, h));
    }
    thead.append(hrow);
    const tbody = makeEl('tbody');
    const displayRows = rows.slice(0, 25);
    for (const r of displayRows) {
      const tr = makeEl('tr');
      tr.append(makeEl('td', {}, String(r.line || '')));
      const statusCell = makeEl('td');
      const safeStatus = VALID_ROW_STATUSES.has(r.status) ? r.status : 'invalid';
      statusCell.append(makeEl('span', { class: `import-status-badge is-${safeStatus}` }, statusLabelText(safeStatus)));
      tr.append(statusCell);
      tr.append(makeEl('td', { class: 'mono' }, r.isbn || '—'));
      tr.append(makeEl('td', {}, r.title || '—'));
      tr.append(makeEl('td', { class: 'muted' }, r.reason || ''));
      tbody.append(tr);
    }
    table.append(thead, tbody);
    wrap.append(table);
    if (rows.length > displayRows.length) {
      wrap.append(makeEl('p', { class: 'muted import-more-note' }, t('import.moreRowsNote', { count: rows.length - displayRows.length })));
    }
    return wrap;
  };

  const updatePreview = () => {
    const rawVal = textarea.value;
    if (utf8ByteLength(rawVal) > MAX_IMPORT_BYTES) {
      previewBox.replaceChildren();
      previewBox.hidden = true;
      submitBtn.disabled = true;
      queueBtn.disabled = true;
      setLive(t('import.fileTooLarge'), true);
      return;
    }
    const parsed = parseImportInput(rawVal);
    previewBox.replaceChildren();
    const hasText = parsed.totalCount > 0;
    const offline = typeof navigator !== 'undefined' && navigator.onLine === false;
    submitBtn.disabled = isSubmitting || !hasText || parsed.overLimit || offline;
    queueBtn.disabled = isSubmitting || !hasText || parsed.overLimit;

    if (!hasText) {
      previewBox.hidden = true;
      return;
    }
    previewBox.hidden = false;

    const summary = makeEl('div', { class: 'import-summary-grid' });
    summary.append(
      makeEl('span', { class: 'badge' }, t('import.previewReady', { count: parsed.validCount })),
      makeEl('span', { class: 'badge' }, t('import.previewDup', { count: parsed.duplicateCount })),
      makeEl('span', { class: 'badge' }, t('import.previewInvalid', { count: parsed.invalidCount })),
    );
    previewBox.append(summary);

    if (parsed.overLimit) {
      const warn = makeEl('p', { class: 'import-error-note', role: 'alert' }, t('import.overLimitError', { max: parsed.maxRows, count: parsed.totalCount }));
      previewBox.append(warn);
    } else if (parsed.rows.length > 0) {
      previewBox.append(renderRowsTable(parsed.rows, t('import.previewCaption')));
    }
  };

  const setLive = (msg, isError = false) => {
    liveRegion.hidden = !msg;
    liveRegion.className = `import-status-banner${isError ? ' is-error' : ''}`;
    liveRegion.setAttribute('role', isError ? 'alert' : 'status');
    liveRegion.setAttribute('aria-live', isError ? 'assertive' : 'polite');
    liveRegion.textContent = msg;
  };

  const renderResults = (res) => {
    resultsBox.replaceChildren();
    resultsBox.hidden = false;
    const sum = res?.summary || {};
    const head = makeEl('h3', {}, t('import.resultsTitle'));
    const stats = makeEl('div', { class: 'import-summary-grid' });
    stats.append(
      makeEl('span', { class: 'badge' }, t('import.resCreated', { count: sum.created || 0 })),
      makeEl('span', { class: 'badge' }, t('import.resSkipped', { count: sum.duplicate_skipped || 0 })),
      makeEl('span', { class: 'badge' }, t('import.resInvalid', { count: sum.invalid || 0 })),
    );
    resultsBox.append(head, stats);
    if (Array.isArray(res?.results) && res.results.length > 0) {
      resultsBox.append(renderRowsTable(res.results, t('import.resultsCaption')));
    }
  };

  const schedulePreview = () => {
    if (previewDebounceTimer) clearTimeout(previewDebounceTimer);
    previewDebounceTimer = setTimeout(() => {
      previewDebounceTimer = null;
      updatePreview();
    }, 150);
  };

  const renderQueue = async () => {
    const items = await listQueuedBatches(ownerUid || undefined);
    if (isClosed) return;
    if (typeof onQueueChange === 'function') onQueueChange(items.length);
    queueList.replaceChildren();
    retrySyncBtn.disabled = isSyncing || items.length === 0 || (typeof navigator !== 'undefined' && navigator.onLine === false);
    if (items.length === 0) {
      queueList.append(makeEl('p', { class: 'muted import-queue-empty' }, t('import.queueEmpty')));
      return;
    }
    for (const item of items) {
      const row = makeEl('div', { class: 'import-queue-item' });
      const meta = makeEl('div', { class: 'import-queue-meta' });
      const statusTxt = item.status === 'failed' ? t('import.queueStatusFailed') : t('import.queueStatusPending');
      meta.append(
        makeEl('strong', {}, t('import.queueItemLabel', { count: item.previewCount || 0, status: statusTxt })),
        makeEl('div', { class: 'muted import-queue-sub' }, item.lastError || formatQueueTimestamp(item.createdAt)),
      );
      const rmBtn = makeEl('button', {
        type: 'button',
        class: 'btn btn-sm btn-danger import-touch-btn',
        'aria-label': t('import.removeQueuedAria'),
      }, t('import.removeBtn'));
      rmBtn.addEventListener('click', async () => {
        await removeQueuedBatch(item.id);
        await renderQueue();
        setLive(t('import.removedQueuedToast'));
      });
      row.append(meta, rmBtn);
      queueList.append(row);
    }
  };

  const buildPayload = () => ({
    csv: textarea.value,
    default_reading_status: statusSelect.value,
    default_item_type: typeSelect.value,
  });

  const onFileChange = async () => {
    const file = fileInput.files?.[0];
    if (!file) return;
    if (file.size > MAX_IMPORT_BYTES) {
      setLive(t('import.fileTooLarge'), true);
      fileInput.value = '';
      return;
    }
    const seq = ++fileReadSeq;
    try {
      const text = await file.text();
      if (isClosed || seq !== fileReadSeq) return;
      textarea.value = text;
      updatePreview();
      setLive(t('import.fileLoaded', { name: file.name }));
    } catch {
      if (isClosed || seq !== fileReadSeq) return;
      setLive(t('import.fileReadError'), true);
    }
  };

  const onQueueSubmit = async () => {
    if (isSubmitting) return;
    if (utf8ByteLength(textarea.value) > MAX_IMPORT_BYTES) {
      setLive(t('import.fileTooLarge'), true);
      return;
    }
    const parsed = parseImportInput(textarea.value);
    if (parsed.totalCount === 0 || parsed.overLimit) return;
    try {
      const { duplicate } = await enqueueImportBatch(buildPayload(), parsed.totalCount, ownerUid);
      if (isClosed) return;
      await renderQueue();
      if (isClosed) return;
      const msg = duplicate ? t('import.alreadyQueuedMsg') : t('import.queuedMsg', { count: parsed.totalCount });
      setLive(msg);
      if (typeof toast === 'function') toast(msg);
    } catch (err) {
      if (isClosed) return;
      const msg = err?.message || t('app.requestFailed');
      setLive(msg, true);
      if (typeof toast === 'function') toast(msg, true);
    }
  };

  const onSubmitNow = async () => {
    if (isSubmitting) return;
    if (utf8ByteLength(textarea.value) > MAX_IMPORT_BYTES) {
      setLive(t('import.fileTooLarge'), true);
      return;
    }
    const parsed = parseImportInput(textarea.value);
    if (parsed.totalCount === 0 || parsed.overLimit) return;
    isSubmitting = true;
    submitBtn.disabled = true;
    queueBtn.disabled = true;
    submitBtn.setAttribute('aria-busy', 'true');
    setLive(t('import.importingMsg'));
    try {
      const res = await apiFn('/api/items/import', {
        method: 'POST',
        headers: { 'Content-Type': 'application/json' },
        body: JSON.stringify(buildPayload()),
      });
      if (isClosed) return;
      renderResults(res);
      const sum = res?.summary || {};
      const msg = t('import.doneToast', {
        created: sum.created || 0,
        skipped: sum.duplicate_skipped || 0,
        invalid: sum.invalid || 0,
      });
      setLive(msg);
      if (typeof toast === 'function') toast(msg);
      if (typeof onImported === 'function' && (sum.created || 0) > 0) {
        onImported(res);
      }
    } catch (err) {
      if (isClosed) return;
      const status = Number(err?.status || 0);
      const isOfflineErr = status !== 401 && status !== 403 && (
        err?.code === 'OFFLINE'
        || status === 503
        || status === 0
        || (typeof navigator !== 'undefined' && navigator.onLine === false)
      );
      if (isOfflineErr) {
        try {
          await enqueueImportBatch(buildPayload(), parsed.totalCount, ownerUid);
          if (isClosed) return;
          await renderQueue();
          if (isClosed) return;
          const msg = t('import.offlineFallbackQueued', { count: parsed.totalCount });
          setLive(msg);
          if (typeof toast === 'function') toast(msg);
        } catch (qErr) {
          if (isClosed) return;
          const msg = qErr?.message || t('app.requestFailed');
          setLive(msg, true);
          if (typeof toast === 'function') toast(msg, true);
        }
      } else {
        setLive(err?.message || t('app.requestFailed'), true);
      }
    } finally {
      isSubmitting = false;
      submitBtn.removeAttribute('aria-busy');
      if (!isClosed) updatePreview();
    }
  };

  const onRetrySync = async () => {
    if (isSyncing) return;
    isSyncing = true;
    retrySyncBtn.disabled = true;
    setLive(t('import.syncingQueueMsg'));
    try {
      const out = await flushImportQueue({
        apiFn,
        expectedOwnerUid: ownerUid,
        onBatchResult: (_entry, res) => {
          if (isClosed) return;
          renderResults(res);
          if (typeof onImported === 'function' && (res?.summary?.created || 0) > 0) {
            onImported(res);
          }
        },
      });
      if (isClosed) return;
      await renderQueue();
      if (isClosed) return;
      if (out.flushed > 0) {
        const msg = t('import.syncCompleteToast', { flushed: out.flushed, remaining: out.remaining });
        setLive(msg);
        if (typeof toast === 'function') toast(msg);
      } else if (out.remaining > 0) {
        setLive(t('import.syncIncompleteMsg', { remaining: out.remaining }), true);
      }
    } catch (err) {
      if (!isClosed) setLive(err?.message || t('app.requestFailed'), true);
    } finally {
      isSyncing = false;
      if (!isClosed) renderQueue().catch(() => {});
    }
  };

  const onOnlineStatus = () => {
    if (isClosed) return;
    updatePreview();
    renderQueue().catch(() => {});
  };

  fileInput.addEventListener('change', onFileChange);
  textarea.addEventListener('input', schedulePreview);
  submitBtn.addEventListener('click', onSubmitNow);
  queueBtn.addEventListener('click', onQueueSubmit);
  retrySyncBtn.addEventListener('click', onRetrySync);
  closeBtn.addEventListener('click', closeModal);
  cancelBtn.addEventListener('click', closeModal);
  window.addEventListener('online', onOnlineStatus);
  window.addEventListener('offline', onOnlineStatus);

  const onExternalClose = () => {
    runCleanup();
    if (openerEl && openerEl.isConnected) openerEl.focus();
  };
  modal.addEventListener('close', onExternalClose, { once: true });

  const unbindA11y = bindDialogA11y(modal, closeModal);
  activeImportCleanup = () => {
    modal.removeEventListener('close', onExternalClose);
    fileInput.removeEventListener('change', onFileChange);
    textarea.removeEventListener('input', schedulePreview);
    submitBtn.removeEventListener('click', onSubmitNow);
    queueBtn.removeEventListener('click', onQueueSubmit);
    retrySyncBtn.removeEventListener('click', onRetrySync);
    closeBtn.removeEventListener('click', closeModal);
    cancelBtn.removeEventListener('click', closeModal);
    window.removeEventListener('online', onOnlineStatus);
    window.removeEventListener('offline', onOnlineStatus);
    unbindA11y();
  };

  if (!modal.open) modal.showModal();
  textarea.focus();
  await renderQueue();
  if (!isClosed) updatePreview();
}
