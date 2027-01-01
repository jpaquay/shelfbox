import { t } from './i18n.js';

// Client-side Read-Only Sample Shelf for unauthenticated visitors on shelfbox.netdev.be.
// Contains 14 sample items: 13 owned (9 comics + 4 books) + 1 wishlist (Castel Or-Azur).
// Backend auth remains 100% fail-closed: this module only intercepts GET requests in the UI
// when auth_mode === 'firebase' && !authenticated.

const SAMPLE_SCAN_SVG =
  'data:image/svg+xml;utf8,' +
  encodeURIComponent(
    `<svg xmlns="http://www.w3.org/2000/svg" viewBox="0 0 1200 600">` +
      `<rect width="1200" height="600" fill="#efe9dd"/>` +
      `<rect x="30" y="30" width="1140" height="540" rx="12" fill="#d9cbb8" stroke="#4a3728" stroke-width="6"/>` +
      `<rect x="60" y="70" width="84" height="440" rx="4" fill="#c2410c" stroke="#1f2937" stroke-width="4"/>` +
      `<rect x="152" y="82" width="76" height="428" rx="4" fill="#ea580c" stroke="#1f2937" stroke-width="4"/>` +
      `<rect x="236" y="74" width="82" height="436" rx="4" fill="#b45309" stroke="#1f2937" stroke-width="4"/>` +
      `<rect x="330" y="96" width="90" height="414" rx="4" fill="#1e293b" stroke="#0f172a" stroke-width="4"/>` +
      `<rect x="428" y="92" width="86" height="418" rx="4" fill="#334155" stroke="#0f172a" stroke-width="4"/>` +
      `<rect x="526" y="80" width="78" height="430" rx="4" fill="#1d4ed8" stroke="#1e3a8a" stroke-width="4"/>` +
      `<rect x="612" y="84" width="78" height="426" rx="4" fill="#2563eb" stroke="#1e3a8a" stroke-width="4"/>` +
      `<rect x="698" y="76" width="82" height="434" rx="4" fill="#15803d" stroke="#14532d" stroke-width="4"/>` +
      `<rect x="794" y="66" width="110" height="444" rx="4" fill="#7c2d12" stroke="#1f2937" stroke-width="4"/>` +
      `<rect x="914" y="78" width="102" height="432" rx="4" fill="#0f766e" stroke="#134e4a" stroke-width="4"/>` +
      `<rect x="1026" y="86" width="108" height="424" rx="4" fill="#4338ca" stroke="#1e1b4b" stroke-width="4"/>` +
      `<rect x="45" y="510" width="1110" height="24" fill="#6b4f3a" stroke="#3b2618" stroke-width="3"/>` +
      `<text x="102" y="295" transform="rotate(-90 102 295)" fill="#fff7ed" font-family="sans-serif" font-size="22" font-weight="700" text-anchor="middle">LANFEUST #1</text>` +
      `<text x="190" y="295" transform="rotate(-90 190 295)" fill="#fff7ed" font-family="sans-serif" font-size="22" font-weight="700" text-anchor="middle">LANFEUST #2</text>` +
      `<text x="277" y="295" transform="rotate(-90 277 295)" fill="#fff7ed" font-family="sans-serif" font-size="22" font-weight="700" text-anchor="middle">LANFEUST #4</text>` +
      `<text x="375" y="305" transform="rotate(-90 375 305)" fill="#f8fafc" font-family="sans-serif" font-size="22" font-weight="700" text-anchor="middle">BLACKSAD #1</text>` +
      `<text x="471" y="305" transform="rotate(-90 471 305)" fill="#f8fafc" font-family="sans-serif" font-size="22" font-weight="700" text-anchor="middle">BLACKSAD #3</text>` +
      `<text x="565" y="295" transform="rotate(-90 565 295)" fill="#eff6ff" font-family="sans-serif" font-size="22" font-weight="700" text-anchor="middle">TINTIN · OBJECTIF LUNE</text>` +
      `<text x="651" y="295" transform="rotate(-90 651 295)" fill="#eff6ff" font-family="sans-serif" font-size="20" font-weight="700" text-anchor="middle">TINTIN · MARCHE SUR LA LUNE</text>` +
      `<text x="739" y="295" transform="rotate(-90 739 295)" fill="#ecfdf5" font-family="sans-serif" font-size="21" font-weight="700" text-anchor="middle">ASTÉRIX EN HISPANIE</text>` +
      `<text x="849" y="290" transform="rotate(-90 849 290)" fill="#fff7ed" font-family="sans-serif" font-size="21" font-weight="700" text-anchor="middle">DDIA · KLEPPMANN</text>` +
      `<text x="965" y="295" transform="rotate(-90 965 295)" fill="#f0fdfa" font-family="sans-serif" font-size="21" font-weight="700" text-anchor="middle">GOOGLE SRE BOOK</text>` +
      `<text x="1080" y="295" transform="rotate(-90 1080 295)" fill="#eef2ff" font-family="sans-serif" font-size="21" font-weight="700" text-anchor="middle">THE PHOENIX PROJECT</text>` +
      `</svg>`
  );

const DEMO_LOCATIONS = [
  { id: 'loc-living', name: 'Living Room', parent_id: '', path: 'Living Room', description: 'Main oak bookcase', total_count: 9 },
  { id: 'loc-bd', name: 'BD Wall', parent_id: 'loc-living', path: 'Living Room / BD Wall', description: 'Franco-Belgian albums', total_count: 8 },
  { id: 'loc-study', name: 'Study / Engineering', parent_id: '', path: 'Study / Engineering', description: 'Architecture & SRE desk shelf', total_count: 4 },
];

const DEMO_LABELS = [
  { id: 'lbl-lc', name: 'Ligne Claire', color: '#2563eb', item_count: 4 },
  { id: 'lbl-arch', name: 'Architecture', color: '#0f766e', item_count: 4 },
  { id: 'lbl-fav', name: 'Favorites', color: '#c2410c', item_count: 6 },
];

const DEMO_ITEMS = [
  {
    id: 'demo-lanfeust-1',
    title: "L'Ivoire du Magohamoth",
    series_id: 'ser-lanfeust',
    series_name: 'Lanfeust de Troy',
    volume_number: 1,
    authors: 'Christophe Arleston',
    illustrators: 'Didier Tarquin',
    publisher: 'Soleil',
    published_year: 1994,
    isbn13: '9782877642460',
    language: 'fr',
    item_type: 'comic',
    reading_status: 'read',
    rating: 5,
    location_id: 'loc-bd',
    location_path: 'Living Room / BD Wall',
    labels: [DEMO_LABELS[2]],
    summary: 'On Troy, every inhabitant possesses one magical power—except Lanfeust, until he touches an ivory hilt.',
    notes: 'First edition print on the main living room wall.',
    loaned_to: '',
    loan_due_at: '',
    updated_at: '2026-12-20T10:15:00Z',
  },
  {
    id: 'demo-lanfeust-2',
    title: 'Thanos le Répugnant',
    series_id: 'ser-lanfeust',
    series_name: 'Lanfeust de Troy',
    volume_number: 2,
    authors: 'Christophe Arleston',
    illustrators: 'Didier Tarquin',
    publisher: 'Soleil',
    published_year: 1995,
    isbn13: '9782877643061',
    language: 'fr',
    item_type: 'comic',
    reading_status: 'read',
    rating: 4,
    location_id: 'loc-bd',
    location_path: 'Living Room / BD Wall',
    labels: [],
    summary: 'Lanfeust and Nicolède travel toward Eckmül while Thanos closes in on the sword.',
    notes: '',
    loaned_to: '',
    loan_due_at: '',
    updated_at: '2026-12-20T10:14:00Z',
  },
  {
    id: 'demo-lanfeust-4',
    title: 'Le Paladin d’Eckmül',
    series_id: 'ser-lanfeust',
    series_name: 'Lanfeust de Troy',
    volume_number: 4,
    authors: 'Christophe Arleston',
    illustrators: 'Didier Tarquin',
    publisher: 'Soleil',
    published_year: 1996,
    isbn13: '9782877645522',
    language: 'fr',
    item_type: 'comic',
    reading_status: 'read',
    rating: 5,
    location_id: 'loc-bd',
    location_path: 'Living Room / BD Wall',
    labels: [DEMO_LABELS[2]],
    summary: 'Note: Volume #3 (Castel Or-Azur) is missing from this run—check the Series tab to spot the gap!',
    notes: 'Sample missing-volume gap demo (#3 intentionally absent).',
    loaned_to: '',
    loan_due_at: '',
    updated_at: '2026-12-20T10:13:00Z',
  },
  {
    id: 'demo-blacksad-1',
    title: 'Quelque part entre les ombres',
    series_id: 'ser-blacksad',
    series_name: 'Blacksad',
    volume_number: 1,
    authors: 'Juan Díaz Canales',
    illustrators: 'Juanjo Guarnido',
    publisher: 'Dargaud',
    published_year: 2000,
    isbn13: '9782205049657',
    language: 'fr',
    item_type: 'graphic_novel',
    reading_status: 'read',
    rating: 5,
    location_id: 'loc-bd',
    location_path: 'Living Room / BD Wall',
    labels: [DEMO_LABELS[2]],
    summary: 'Noir detective John Blacksad investigates the murder of actress Natalia Wilford.',
    notes: 'Masterpiece watercolor lighting.',
    loaned_to: '',
    loan_due_at: '',
    updated_at: '2026-12-19T18:00:00Z',
  },
  {
    id: 'demo-blacksad-3',
    title: 'Âme rouge',
    series_id: 'ser-blacksad',
    series_name: 'Blacksad',
    volume_number: 3,
    authors: 'Juan Díaz Canales',
    illustrators: 'Juanjo Guarnido',
    publisher: 'Dargaud',
    published_year: 2005,
    isbn13: '9782205055641',
    language: 'fr',
    item_type: 'graphic_novel',
    reading_status: 'reading',
    rating: 5,
    location_id: 'loc-bd',
    location_path: 'Living Room / BD Wall',
    labels: [],
    summary: 'Blacksad crosses paths with nuclear scientists and Cold War paranoia (Volume #2 Arctic-Nation missing).',
    notes: '',
    loaned_to: 'Marc',
    loan_due_at: '2027-01-15',
    updated_at: '2026-12-19T17:45:00Z',
  },
  {
    id: 'demo-tintin-16',
    title: 'Objectif Lune',
    series_id: 'ser-tintin',
    series_name: 'Les Aventures de Tintin',
    volume_number: 16,
    authors: 'Hergé',
    illustrators: 'Hergé',
    publisher: 'Casterman',
    published_year: 1953,
    isbn13: '9782203001152',
    language: 'fr',
    item_type: 'comic',
    reading_status: 'read',
    rating: 5,
    location_id: 'loc-bd',
    location_path: 'Living Room / BD Wall',
    labels: [DEMO_LABELS[0], DEMO_LABELS[2]],
    summary: 'Professor Calculus builds the iconic red-and-white checkered X-FLR6 moon rocket in Syldavia.',
    notes: 'Classic Ligne Claire technical blueprint aesthetic.',
    loaned_to: '',
    loan_due_at: '',
    updated_at: '2026-12-18T14:20:00Z',
  },
  {
    id: 'demo-tintin-17',
    title: 'On a marché sur la Lune',
    series_id: 'ser-tintin',
    series_name: 'Les Aventures de Tintin',
    volume_number: 17,
    authors: 'Hergé',
    illustrators: 'Hergé',
    publisher: 'Casterman',
    published_year: 1954,
    isbn13: '9782203001169',
    language: 'fr',
    item_type: 'comic',
    reading_status: 'read',
    rating: 5,
    location_id: 'loc-bd',
    location_path: 'Living Room / BD Wall',
    labels: [DEMO_LABELS[0]],
    summary: 'Sixteen years before Apollo 11, Tintin and Captain Haddock set foot on the Moon.',
    notes: '',
    loaned_to: '',
    loan_due_at: '',
    updated_at: '2026-12-18T14:15:00Z',
  },
  {
    id: 'demo-asterix-14',
    title: 'Astérix en Hispanie',
    series_id: 'ser-asterix',
    series_name: 'Astérix',
    volume_number: 14,
    authors: 'René Goscinny',
    illustrators: 'Albert Uderzo',
    publisher: 'Dargaud',
    published_year: 1969,
    isbn13: '9782012101463',
    language: 'fr',
    item_type: 'comic',
    reading_status: 'unread',
    rating: 4,
    location_id: 'loc-bd',
    location_path: 'Living Room / BD Wall',
    labels: [DEMO_LABELS[0]],
    summary: 'Asterix and Obelix escort young Pepe back to Hispania while dodging Roman patrols.',
    notes: '',
    loaned_to: '',
    loan_due_at: '',
    updated_at: '2026-12-17T09:10:00Z',
  },
  {
    id: 'demo-blake-1',
    title: 'La Marque Jaune',
    series_id: 'ser-blake',
    series_name: 'Blake et Mortimer',
    volume_number: 6,
    authors: 'Edgar P. Jacobs',
    illustrators: 'Edgar P. Jacobs',
    publisher: 'Le Lombard',
    published_year: 1956,
    isbn13: '9782870970065',
    language: 'fr',
    item_type: 'comic',
    reading_status: 'read',
    rating: 5,
    location_id: 'loc-living',
    location_path: 'Living Room',
    labels: [DEMO_LABELS[0], DEMO_LABELS[2]],
    summary: 'A mysterious "M" terrorizes fog-draped London in this Brussels Ligne Claire landmark.',
    notes: '',
    loaned_to: '',
    loan_due_at: '',
    updated_at: '2026-12-16T21:00:00Z',
  },
  {
    id: 'demo-ddia',
    title: 'Designing Data-Intensive Applications',
    series_id: '',
    series_name: '',
    volume_number: 0,
    authors: 'Martin Kleppmann',
    illustrators: '',
    publisher: "O'Reilly Media",
    published_year: 2017,
    isbn13: '9781449373320',
    language: 'en',
    item_type: 'book',
    reading_status: 'read',
    rating: 5,
    location_id: 'loc-study',
    location_path: 'Study / Engineering',
    labels: [DEMO_LABELS[1], DEMO_LABELS[2]],
    summary: 'The big ideas behind reliable, scalable, and maintainable distributed systems.',
    notes: 'Reference bible for consensus, logs, and storage engines.',
    loaned_to: '',
    loan_due_at: '',
    updated_at: '2026-12-15T11:00:00Z',
  },
  {
    id: 'demo-sre',
    title: 'Site Reliability Engineering',
    series_id: '',
    series_name: '',
    volume_number: 0,
    authors: 'Betsy Beyer, Chris Jones, Jennifer Petoff, Niall Richard Murphy',
    illustrators: '',
    publisher: "O'Reilly Media",
    published_year: 2016,
    isbn13: '9781491929124',
    language: 'en',
    item_type: 'book',
    reading_status: 'read',
    rating: 5,
    location_id: 'loc-study',
    location_path: 'Study / Engineering',
    labels: [DEMO_LABELS[1]],
    summary: 'How Google runs production systems: error budgets, toil elimination, and blameless postmortems.',
    notes: '',
    loaned_to: '',
    loan_due_at: '',
    updated_at: '2026-12-14T16:30:00Z',
  },
  {
    id: 'demo-go',
    title: 'The Go Programming Language',
    series_id: '',
    series_name: '',
    volume_number: 0,
    authors: 'Alan A. A. Donovan, Brian W. Kernighan',
    illustrators: '',
    publisher: 'Addison-Wesley',
    published_year: 2015,
    isbn13: '9780134190440',
    language: 'en',
    item_type: 'book',
    reading_status: 'read',
    rating: 5,
    location_id: 'loc-study',
    location_path: 'Study / Engineering',
    labels: [DEMO_LABELS[1]],
    summary: 'Idiomatic Go concurrency, interfaces, and stdlib craft—fitting for a single-binary Go app like ShelfBox.',
    notes: '',
    loaned_to: '',
    loan_due_at: '',
    updated_at: '2026-12-13T10:00:00Z',
  },
  {
    id: 'demo-phoenix',
    title: 'The Phoenix Project',
    series_id: '',
    series_name: '',
    volume_number: 0,
    authors: 'Gene Kim, Kevin Behr, George Spafford',
    illustrators: '',
    publisher: 'IT Revolution Press',
    published_year: 2013,
    isbn13: '9780988262591',
    language: 'en',
    item_type: 'book',
    reading_status: 'unread',
    rating: 4,
    location_id: 'loc-study',
    location_path: 'Study / Engineering',
    labels: [DEMO_LABELS[1]],
    summary: 'A novel about IT, DevOps, and helping your business win through flow and feedback.',
    notes: '',
    loaned_to: '',
    loan_due_at: '',
    updated_at: '2026-12-12T08:40:00Z',
  },
  {
    id: 'demo-lanfeust-3-wish',
    title: 'Castel Or-Azur',
    series_id: 'ser-lanfeust',
    series_name: 'Lanfeust de Troy',
    volume_number: 3,
    authors: 'Christophe Arleston',
    illustrators: 'Didier Tarquin',
    publisher: 'Soleil',
    published_year: 1996,
    isbn13: '9782877644464',
    language: 'fr',
    item_type: 'comic',
    reading_status: 'wishlist',
    rating: 0,
    location_id: '',
    location_path: '',
    labels: [],
    summary: 'Missing volume #3 queued on the wishlist so Series Gap Tracker stays visible in action.',
    notes: 'Sample wishlist item.',
    loaned_to: '',
    loan_due_at: '',
    updated_at: '2026-12-11T09:00:00Z',
  },
];

function escapeXml(str) {
  return String(str || '').replace(/[&<>"']/g, (ch) => (
    ch === '&' ? '&amp;' : ch === '<' ? '&lt;' : ch === '>' ? '&gt;' : ch === '"' ? '&quot;' : '&apos;'
  ));
}

function makeDemoCoverSvg(title, series, accent, author) {
  const shortTitle = escapeXml(String(title || '').slice(0, 26));
  const shortSeries = escapeXml(String(series || 'Technical Library').slice(0, 24));
  const shortAuthor = escapeXml(String(author || '').slice(0, 24));
  return (
    'data:image/svg+xml;charset=utf-8,' +
    encodeURIComponent(
      `<svg xmlns="http://www.w3.org/2000/svg" viewBox="0 0 240 340">` +
        `<rect width="240" height="340" rx="10" fill="#faf7f0"/>` +
        `<rect x="10" y="10" width="220" height="320" rx="6" fill="${accent}" stroke="#0f172a" stroke-width="4"/>` +
        `<rect x="24" y="28" width="192" height="22" rx="4" fill="rgba(15,23,42,0.22)"/>` +
        `<text x="120" y="43" fill="#f8fafc" font-family="sans-serif" font-size="11" font-weight="700" text-anchor="middle">${shortSeries}</text>` +
        `<rect x="24" y="88" width="192" height="128" rx="6" fill="#fffdf8" stroke="#0f172a" stroke-width="3"/>` +
        `<text x="120" y="148" fill="#0f172a" font-family="sans-serif" font-size="14" font-weight="800" text-anchor="middle">${shortTitle}</text>` +
        `<text x="120" y="288" fill="#f8fafc" font-family="sans-serif" font-size="11" font-weight="600" text-anchor="middle">${shortAuthor}</text>` +
      `</svg>`
    )
  );
}

const DEMO_SERIES = [
  {
    id: 'ser-lanfeust',
    name: 'Lanfeust de Troy',
    item_type: 'comic',
    publisher: 'Soleil',
    expected_total: 8,
    max_volume: 4,
    owned_count: 3,
    wishlist_count: 1,
    owned_volumes: [1, 2, 4],
    wishlist_volumes: [3],
    missing_volumes: [5, 6, 7, 8],
    notes: 'Sample fantasy BD series demonstrating owned, wishlist, and missing volume pills.',
  },
  {
    id: 'ser-blacksad',
    name: 'Blacksad',
    item_type: 'comic',
    publisher: 'Dargaud',
    expected_total: 7,
    max_volume: 3,
    owned_count: 2,
    wishlist_count: 0,
    owned_volumes: [1, 3],
    wishlist_volumes: [],
    missing_volumes: [2, 4, 5, 6, 7],
    notes: '',
  },
  {
    id: 'ser-tintin',
    name: 'Les Aventures de Tintin',
    item_type: 'comic',
    publisher: 'Casterman',
    expected_total: 2,
    max_volume: 17,
    owned_count: 2,
    wishlist_count: 0,
    owned_volumes: [16, 17],
    wishlist_volumes: [],
    missing_volumes: [],
    notes: '',
  },
  {
    id: 'ser-asterix',
    name: 'Astérix',
    item_type: 'comic',
    publisher: 'Dargaud',
    expected_total: 1,
    max_volume: 14,
    owned_count: 1,
    wishlist_count: 0,
    owned_volumes: [14],
    wishlist_volumes: [],
    missing_volumes: [],
    notes: '',
  },
  {
    id: 'ser-blake',
    name: 'Blake et Mortimer',
    item_type: 'comic',
    publisher: 'Le Lombard',
    expected_total: 1,
    max_volume: 6,
    owned_count: 1,
    wishlist_count: 0,
    owned_volumes: [6],
    wishlist_volumes: [],
    missing_volumes: [],
    notes: '',
  },
];

const DEMO_SCANS = [
  {
    id: 'demo-scan-1',
    status: 'completed',
    total_candidates: 3,
    confirmed_count: 3,
    skipped_count: 0,
    pending_count: 0,
    default_location_id: 'loc-bd',
    image_url: SAMPLE_SCAN_SVG,
    image_width: 1200,
    image_height: 600,
    created_at: '2026-12-20T10:12:00Z',
    triage: {
      model: 'gemini-decision-2',
      latency_ms: 942,
      output_tokens: 0,
      route: 'decision_single_shelf',
      skipped_pass1: true,
      tile_count: 8,
      reader_model: 'gemini-4-neon',
      shelf_tiers: 1,
      media_family: 'mixed',
      shot_type: 'single_shelf',
    },
    candidates: [
      {
        id: 'cand-1',
        status: 'confirmed',
        title: "L'Ivoire du Magohamoth",
        series_name: 'Lanfeust de Troy',
        volume_number: 1,
        authors: 'Christophe Arleston',
        illustrators: 'Didier Tarquin',
        publisher: 'Soleil',
        isbn: '9782877642460',
        language: 'fr',
        item_type: 'comic',
        confidence: 'high',
        raw_spine_text: 'LANFEUST DE TROY 1',
        box_xmin: 50,
        box_ymin: 117,
        box_xmax: 120,
        box_ymax: 850,
        matched_item_id: 'demo-lanfeust-1',
      },
      {
        id: 'cand-2',
        status: 'confirmed',
        title: 'Objectif Lune',
        series_name: 'Les Aventures de Tintin',
        volume_number: 16,
        authors: 'Hergé',
        illustrators: 'Hergé',
        publisher: 'Casterman',
        isbn: '9782203001152',
        language: 'fr',
        item_type: 'comic',
        confidence: 'high',
        raw_spine_text: 'TINTIN OBJECTIF LUNE',
        box_xmin: 438,
        box_ymin: 133,
        box_xmax: 503,
        box_ymax: 850,
        matched_item_id: 'demo-tintin-16',
      },
      {
        id: 'cand-3',
        status: 'confirmed',
        title: 'Designing Data-Intensive Applications',
        series_name: '',
        volume_number: 0,
        authors: 'Martin Kleppmann',
        illustrators: '',
        publisher: "O'Reilly Media",
        isbn: '9781449373320',
        language: 'en',
        item_type: 'book',
        confidence: 'high',
        raw_spine_text: 'DDIA KLEPPMANN',
        box_xmin: 662,
        box_ymin: 110,
        box_xmax: 753,
        box_ymax: 850,
        matched_item_id: 'demo-ddia',
      },
    ],
  },
];

function computeStats() {
  const owned = DEMO_ITEMS.filter((i) => i.reading_status !== 'wishlist');
  return {
    total_items: DEMO_ITEMS.length,
    books_count: owned.filter((i) => i.item_type === 'book').length,
    comics_count: owned.filter((i) => i.item_type !== 'book').length,
    series_count: DEMO_SERIES.length,
    wishlist_count: DEMO_ITEMS.filter((i) => i.reading_status === 'wishlist').length,
    loaned_count: DEMO_ITEMS.filter((i) => Boolean(i.loaned_to)).length,
    missing_covers: owned.filter((i) => !i.cover_url).length,
    missing_summaries: 0,
    pending_scans: 0,
    blob_backend: 'local',
  };
}

const DEMO_COVER_ACCENTS = {
  'ser-lanfeust': '#c2410c',
  'ser-blacksad': '#1e293b',
  'ser-tintin': '#1d4ed8',
  'ser-asterix': '#15803d',
  'ser-blake': '#9a3412',
};
for (const item of DEMO_ITEMS) {
  if (item.reading_status !== 'wishlist' && !item.cover_url) {
    const accent = DEMO_COVER_ACCENTS[item.series_id] || (item.item_type === 'book' ? '#0f766e' : '#334155');
    item.cover_url = makeDemoCoverSvg(item.title, item.series_name, accent, item.authors);
  }
}

function safeDecodeSegment(raw) {
  try {
    return decodeURIComponent(raw);
  } catch {
    const err = new Error('Invalid resource identifier');
    err.status = 400;
    throw err;
  }
}

function expandLocationIDs(rootLocId) {
  const ids = new Set([rootLocId]);
  let changed = true;
  while (changed) {
    changed = false;
    for (const loc of DEMO_LOCATIONS) {
      if (loc.parent_id && ids.has(loc.parent_id) && !ids.has(loc.id)) {
        ids.add(loc.id);
        changed = true;
      }
    }
  }
  return ids;
}

function filterDemoItems(urlObj) {
  const p = urlObj.searchParams;
  const q = (p.get('q') || '').trim().toLowerCase();
  const loc = p.get('location_id') || '';
  const locIDs = loc ? expandLocationIDs(loc) : null;
  const lbl = p.get('label_id') || '';
  const tp = p.get('item_type') || '';
  const rs = p.get('reading_status') || '';
  const cov = p.get('cover_status') || '';
  const loaned = p.get('loaned') || '';
  const ser = p.get('series_id') || '';
  const sort = p.get('sort') || 'updated_desc';
  const rawLimit = Number(p.get('limit'));
  const limit = Number.isFinite(rawLimit) && rawLimit > 0 ? Math.min(500, Math.floor(rawLimit)) : 120;
  const rawOffset = Number(p.get('offset'));
  const offset = Number.isFinite(rawOffset) && rawOffset >= 0 ? Math.floor(rawOffset) : 0;

  let list = DEMO_ITEMS.filter((it) => {
    if (q) {
      const hay = `${it.title} ${it.series_name} ${it.authors} ${it.illustrators} ${it.publisher} ${it.isbn13}`.toLowerCase();
      if (!hay.includes(q)) return false;
    }
    if (locIDs && !locIDs.has(it.location_id)) return false;
    if (lbl && !(it.labels || []).some((l) => l.id === lbl)) return false;
    if (tp && it.item_type !== tp) return false;
    if (rs && it.reading_status !== rs) return false;
    if (cov === 'with_cover' && (it.reading_status === 'wishlist' || !it.cover_url)) return false;
    if (cov === 'missing_cover' && (it.reading_status === 'wishlist' || Boolean(it.cover_url))) return false;
    if (loaned === 'true' && !it.loaned_to) return false;
    if (ser && it.series_id !== ser) return false;
    return true;
  });

  list = list.slice().sort((a, b) => {
    if (sort === 'title_asc') return a.title.localeCompare(b.title);
    if (sort === 'year_desc') return (b.published_year || 0) - (a.published_year || 0);
    if (sort === 'series_asc') {
      const cmp = (a.series_name || 'zzz').localeCompare(b.series_name || 'zzz');
      return cmp !== 0 ? cmp : (a.volume_number || 0) - (b.volume_number || 0);
    }
    return b.updated_at.localeCompare(a.updated_at);
  });

  return {
    items: list.slice(offset, offset + limit),
    total: list.length,
    limit,
    offset,
  };
}

export async function handleDemoApi(path, opts = {}) {
  const method = String((opts && opts.method) || 'GET').toUpperCase();
  if (method !== 'GET') {
    const err = new Error(t('demo.readOnlyError'));
    err.status = 403;
    err.code = 'DEMO_READ_ONLY';
    throw err;
  }

  let urlObj;
  try {
    urlObj = new URL(String(path || '/'), 'https://demo.local');
  } catch {
    const err = new Error('Invalid request path');
    err.status = 400;
    throw err;
  }
  if (urlObj.origin !== 'https://demo.local') {
    const err = new Error('Invalid request path');
    err.status = 400;
    throw err;
  }
  const clean = urlObj.pathname;

  if (clean === '/api/stats') return computeStats();
  if (clean === '/api/locations') return { locations: DEMO_LOCATIONS };
  if (clean === '/api/labels') return { labels: DEMO_LABELS };
  if (clean === '/api/items') return filterDemoItems(urlObj);

  if (clean.startsWith('/api/items/')) {
    const id = safeDecodeSegment(clean.slice('/api/items/'.length));
    const item = DEMO_ITEMS.find((i) => i.id === id);
    if (!item) {
      const err = new Error('Sample item not found');
      err.status = 404;
      throw err;
    }
    return { ...item };
  }

  if (clean === '/api/series') return { series: DEMO_SERIES };
  if (clean.startsWith('/api/series/')) {
    const id = safeDecodeSegment(clean.slice('/api/series/'.length));
    const ser = DEMO_SERIES.find((s) => s.id === id);
    if (!ser) {
      const err = new Error('Sample series not found');
      err.status = 404;
      throw err;
    }
    return {
      ...ser,
      items: DEMO_ITEMS.filter((i) => i.series_id === id).sort(
        (a, b) => (a.volume_number || 0) - (b.volume_number || 0)
      ),
    };
  }

  if (clean === '/api/lookup' || clean.endsWith('/lookup')) return { matches: [] };
  if (clean === '/api/scans') return { scans: DEMO_SCANS };
  if (clean.startsWith('/api/scans/')) {
    const id = safeDecodeSegment(clean.slice('/api/scans/'.length));
    const scan = DEMO_SCANS.find((s) => s.id === id);
    if (!scan) {
      const err = new Error('Sample scan not found');
      err.status = 404;
      throw err;
    }
    return { ...scan };
  }

  if (clean === '/api/settings') {
    return {
      storage_backend: 'sample-demo',
      blob_backend: 'local',
      vision_model: 'gemini-4-helium',
      summary_model: 'gemini-3.5-flash-lite',
      preferred_language: '',
      has_api_key: false,
      scan_config: {
        default_mode: 'single_shelf',
        poll_interval_ms: 2000,
        quick_identify_max_dim: 1600,
        cover_max_dim: 1200,
        modes: [
          { id: 'single_shelf', max_dim: 2560, resolution: 'high' },
          { id: 'full_shelf', max_dim: 3400, resolution: 'ultra_high' },
        ],
      },
      quota: {
        auth_required: true,
        has_user_key: false,
        server_key_available: true,
        starter_scans_used: 0,
        starter_scans_limit: 5,
        starter_quick_scans_used: 0,
        starter_quick_scans_limit: 25,
        starter_voice_used: 0,
        starter_voice_limit: 5,
      },
    };
  }

  if (clean === '/api/voice/status') {
    return { enabled: false, demo_readonly: true };
  }

  return {};
}
