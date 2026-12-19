PRAGMA foreign_keys = ON;

CREATE TABLE IF NOT EXISTS schema_migrations (
    version INTEGER PRIMARY KEY,
    applied_at TEXT NOT NULL
);

CREATE TABLE IF NOT EXISTS locations (
    id TEXT PRIMARY KEY,
    name TEXT NOT NULL,
    description TEXT NOT NULL DEFAULT '',
    parent_id TEXT REFERENCES locations(id) ON DELETE SET NULL,
    created_at TEXT NOT NULL,
    updated_at TEXT NOT NULL
);

CREATE INDEX IF NOT EXISTS idx_locations_parent ON locations(parent_id);

CREATE TABLE IF NOT EXISTS labels (
    id TEXT PRIMARY KEY,
    name TEXT NOT NULL UNIQUE COLLATE NOCASE,
    color TEXT NOT NULL DEFAULT '#6b7280',
    created_at TEXT NOT NULL
);

CREATE TABLE IF NOT EXISTS series (
    id TEXT PRIMARY KEY,
    name TEXT NOT NULL UNIQUE COLLATE NOCASE,
    item_type TEXT NOT NULL DEFAULT 'comic',
    publisher TEXT NOT NULL DEFAULT '',
    expected_total INTEGER,
    notes TEXT NOT NULL DEFAULT '',
    created_at TEXT NOT NULL,
    updated_at TEXT NOT NULL
);

CREATE TABLE IF NOT EXISTS items (
    id TEXT PRIMARY KEY,
    title TEXT NOT NULL,
    subtitle TEXT NOT NULL DEFAULT '',
    item_type TEXT NOT NULL DEFAULT 'book',
    series_id TEXT REFERENCES series(id) ON DELETE SET NULL,
    series_name TEXT NOT NULL DEFAULT '',
    volume_number TEXT NOT NULL DEFAULT '',
    volume_num_sort REAL,
    authors TEXT NOT NULL DEFAULT '',
    illustrators TEXT NOT NULL DEFAULT '',
    publisher TEXT NOT NULL DEFAULT '',
    published_year INTEGER,
    isbn10 TEXT NOT NULL DEFAULT '',
    isbn13 TEXT NOT NULL DEFAULT '',
    language TEXT NOT NULL DEFAULT '',
    page_count INTEGER,
    summary TEXT NOT NULL DEFAULT '',
    notes TEXT NOT NULL DEFAULT '',
    location_id TEXT REFERENCES locations(id) ON DELETE SET NULL,
    reading_status TEXT NOT NULL DEFAULT 'unread',
    rating INTEGER NOT NULL DEFAULT 0,
    loaned_to TEXT NOT NULL DEFAULT '',
    loaned_at TEXT NOT NULL DEFAULT '',
    loan_due_at TEXT NOT NULL DEFAULT '',
    cover_path TEXT NOT NULL DEFAULT '',
    cover_source_url TEXT NOT NULL DEFAULT '',
    enrich_status TEXT NOT NULL DEFAULT 'pending',
    enrich_error TEXT NOT NULL DEFAULT '',
    scan_candidate_id TEXT,
    created_at TEXT NOT NULL,
    updated_at TEXT NOT NULL
);

CREATE INDEX IF NOT EXISTS idx_items_location ON items(location_id);
CREATE INDEX IF NOT EXISTS idx_items_series ON items(series_id);
CREATE INDEX IF NOT EXISTS idx_items_type ON items(item_type);
CREATE INDEX IF NOT EXISTS idx_items_reading_status ON items(reading_status);
CREATE INDEX IF NOT EXISTS idx_items_isbn13 ON items(isbn13);
CREATE INDEX IF NOT EXISTS idx_items_isbn10 ON items(isbn10);
CREATE INDEX IF NOT EXISTS idx_items_updated ON items(updated_at DESC);

CREATE TABLE IF NOT EXISTS item_labels (
    item_id TEXT NOT NULL REFERENCES items(id) ON DELETE CASCADE,
    label_id TEXT NOT NULL REFERENCES labels(id) ON DELETE CASCADE,
    PRIMARY KEY (item_id, label_id)
);

CREATE TABLE IF NOT EXISTS scan_sessions (
    id TEXT PRIMARY KEY,
    image_path TEXT NOT NULL,
    image_mime TEXT NOT NULL DEFAULT 'image/jpeg',
    image_width INTEGER NOT NULL DEFAULT 0,
    image_height INTEGER NOT NULL DEFAULT 0,
    default_location_id TEXT REFERENCES locations(id) ON DELETE SET NULL,
    status TEXT NOT NULL DEFAULT 'analyzing',
    error_message TEXT NOT NULL DEFAULT '',
    model_used TEXT NOT NULL DEFAULT '',
    created_at TEXT NOT NULL,
    updated_at TEXT NOT NULL
);

CREATE TABLE IF NOT EXISTS scan_candidates (
    id TEXT PRIMARY KEY,
    session_id TEXT NOT NULL REFERENCES scan_sessions(id) ON DELETE CASCADE,
    position INTEGER NOT NULL DEFAULT 0,
    box_ymin INTEGER NOT NULL DEFAULT 0,
    box_xmin INTEGER NOT NULL DEFAULT 0,
    box_ymax INTEGER NOT NULL DEFAULT 0,
    box_xmax INTEGER NOT NULL DEFAULT 0,
    raw_spine_text TEXT NOT NULL DEFAULT '',
    title TEXT NOT NULL DEFAULT '',
    subtitle TEXT NOT NULL DEFAULT '',
    series_name TEXT NOT NULL DEFAULT '',
    volume_number TEXT NOT NULL DEFAULT '',
    authors TEXT NOT NULL DEFAULT '',
    illustrators TEXT NOT NULL DEFAULT '',
    publisher TEXT NOT NULL DEFAULT '',
    item_type TEXT NOT NULL DEFAULT 'book',
    language TEXT NOT NULL DEFAULT '',
    isbn TEXT NOT NULL DEFAULT '',
    confidence TEXT NOT NULL DEFAULT 'medium',
    status TEXT NOT NULL DEFAULT 'pending',
    confirmed_item_id TEXT REFERENCES items(id) ON DELETE SET NULL,
    created_at TEXT NOT NULL,
    updated_at TEXT NOT NULL
);

CREATE INDEX IF NOT EXISTS idx_scan_candidates_session ON scan_candidates(session_id, position);

CREATE TABLE IF NOT EXISTS settings (
    key TEXT PRIMARY KEY,
    value TEXT NOT NULL DEFAULT ''
);

CREATE VIRTUAL TABLE IF NOT EXISTS items_fts USING fts5(
    title,
    subtitle,
    series_name,
    authors,
    illustrators,
    publisher,
    isbn10,
    isbn13,
    summary,
    notes,
    content='items',
    content_rowid='rowid'
);

CREATE TRIGGER IF NOT EXISTS items_ai AFTER INSERT ON items BEGIN
    INSERT INTO items_fts(rowid, title, subtitle, series_name, authors, illustrators, publisher, isbn10, isbn13, summary, notes)
    VALUES (new.rowid, new.title, new.subtitle, new.series_name, new.authors, new.illustrators, new.publisher, new.isbn10, new.isbn13, new.summary, new.notes);
END;

CREATE TRIGGER IF NOT EXISTS items_ad AFTER DELETE ON items BEGIN
    INSERT INTO items_fts(items_fts, rowid, title, subtitle, series_name, authors, illustrators, publisher, isbn10, isbn13, summary, notes)
    VALUES ('delete', old.rowid, old.title, old.subtitle, old.series_name, old.authors, old.illustrators, old.publisher, old.isbn10, old.isbn13, old.summary, old.notes);
END;

CREATE TRIGGER IF NOT EXISTS items_au AFTER UPDATE ON items BEGIN
    INSERT INTO items_fts(items_fts, rowid, title, subtitle, series_name, authors, illustrators, publisher, isbn10, isbn13, summary, notes)
    VALUES ('delete', old.rowid, old.title, old.subtitle, old.series_name, old.authors, old.illustrators, old.publisher, old.isbn10, old.isbn13, old.summary, old.notes);
    INSERT INTO items_fts(rowid, title, subtitle, series_name, authors, illustrators, publisher, isbn10, isbn13, summary, notes)
    VALUES (new.rowid, new.title, new.subtitle, new.series_name, new.authors, new.illustrators, new.publisher, new.isbn10, new.isbn13, new.summary, new.notes);
END;
