/**
 * Netdev / Paquay Unified Estate Analytics Loader (nd-analytics.js v4.3)
 * -----------------------------------------------------------------------------
 * Account : Netdev.be (5386301)
 * Property: "http://netdev.be - GA4" (properties/351416548)
 * BigQuery: netdev-edge.analytics_351416548 (europe-west1, Daily + Streaming)
 *
 * Single-Stream-Per-Estate Routing (Zero Double-Counting):
 *   1. *.netdev.be   -> Stream 4459211697  | G-YQNYQKCE0D | estate_domain="netdev"
 *   2. *.paquay.org  -> Stream 16572950273 | G-S6LZX88H8G | estate_domain="paquay"
 *
 * Security & Privacy Guarantees:
 *   - Strictly 1 Measurement ID per hostname (eliminates duplicate property hits).
 *   - Host Allow-List: suppresses *.web.app, *.firebaseapp.com, *.github.io, localhost.
 *   - Zero Ads: ad_storage, ad_user_data, ad_personalization permanently denied.
 *   - Opt-Out & Purge: [data-nd-consent] opens consent controls; Decline sets 180-day
 *     nd_consent=denied cookie and purges _ga* cookies.
 *   - Self-Exclusion: visit ?nd_internal=1 once per browser (400-day cookie).
 *   - DebugView: visit ?nd_debug=1 to enable GA4 DebugView mode.
 *   - DOM Safety: document.createElement & textContent only (zero innerHTML).
 *   - Zero PII: allow-listed event names & param keys; values sanitized to [a-z0-9_./:-].
 *   - LCP-Safe Deferred Boot (v4.3): bootGtag() is deferred until after `load` via
 *     requestIdleCallback (1500ms fallback) or immediately on first user interaction /
 *     [data-nd-consent] click so GA4 never blocks Largest Contentful Paint.
 *   - Subdomain Clarity: gtag('set', baseParams) + content_group = canonicalHost +
 *     explicit manual initial page_view.
 */
(function () {
  'use strict';

  if (window.__ndAnalyticsLoaded) return;
  window.__ndAnalyticsLoaded = true;

  var ESTATES = {
    netdev: {
      measurementId: 'G-YQNYQKCE0D',
      ga4StreamId: '4459211697',
      ga4StreamLabel: 'netdev-ga4',
      cookieDomain: 'netdev.be',
      stripQuery: true,
      allowConsentBanner: true
    },
    paquay: {
      measurementId: 'G-S6LZX88H8G',
      ga4StreamId: '16572950273',
      ga4StreamLabel: 'paquay-org',
      cookieDomain: 'paquay.org',
      stripQuery: true,
      allowConsentBanner: true
    }
  };

  var CONSENT_COOKIE = 'nd_consent';
  var INTERNAL_COOKIE = 'nd_internal';

  // Logical classification of public *.netdev.be hosts (single G-YQNYQKCE0D stream)
  var NETDEV_HOST_CATALOG = {
    'netdev.be':                  { section: 'netdev', surface: 'apex' },
    'www.netdev.be':              { section: 'netdev', surface: 'apex' },
    'blog.netdev.be':             { section: 'netdev', surface: 'blog' },
    'v3.netdev.be':               { section: 'netdev', surface: 'v3' },
    'web3.netdev.be':             { section: 'netdev', surface: 'web3' },
    'fb.netdev.be':               { section: 'netdev', surface: 'bbbc' },
    'bike.netdev.be':             { section: 'netdev', surface: 'bbbc' },
    'beyond.netdev.be':           { section: 'netdev', surface: 'beyond' },
    'bg.netdev.be':               { section: 'netdev', surface: 'barogroove' },
    'barogroove.netdev.be':       { section: 'netdev', surface: 'barogroove' },
    'quiz.netdev.be':             { section: 'netdev', surface: 'sheetquiz' },
    '24dec.quizz.netdev.be':      { section: 'netdev', surface: 'sheetquiz' },
    'host.24dec.quizz.netdev.be': { section: 'netdev', surface: 'sheetquiz' },
    'shelfbox.netdev.be':         { section: 'netdev', surface: 'shelfbox' }
  };

  var ALLOWED_EVENTS = {
    contact_intent: 1,
    showcase_open: 1,
    lab_run: 1,
    cta_click: 1,
    blog_read_complete: 1,
    station_open: 1,
    ai_ask: 1,
    login: 1,
    spotify_connect: 1,
    playlist_generate: 1,
    module_deploy: 1,
    blueprint_estimate: 1,
    tender_qualify: 1,
    agent_invoke: 1,
    filter_change: 1,
    node_inspect: 1
  };

  var ALLOWED_PARAMS = {
    method: 1,
    showcase: 1,
    target_section: 1,
    lab_id: 1,
    cta_id: 1,
    station_id: 1,
    content_pillar: 1,
    estate_domain: 1,
    estate_section: 1,
    site_surface: 1,
    site_host: 1,
    stream_id: 1,
    stream_label: 1,
    page_context: 1,
    filter_name: 1,
    node_id: 1
  };

  function cleanVal(val) {
    if (val === undefined || val === null) return '';
    var raw = String(val);
    if (/[a-z0-9._%+-]+@[a-z0-9.-]+\.[a-z]{2,}/i.test(raw)) return '';
    var qIdx = raw.search(/[?#]/);
    if (qIdx !== -1) raw = raw.slice(0, qIdx);
    return raw
      .toLowerCase()
      .replace(/[^a-z0-9_./:-]/g, '-')
      .replace(/-+/g, '-')
      .slice(0, 64);
  }

  function resolveHost(hostname) {
    var h = String(hostname || '').toLowerCase().replace(/\.$/, '');
    if (!h) return null;
    var canonicalHost = h.indexOf('www.') === 0 ? h.slice(4) : h;

    if (h === 'netdev.be' || h.endsWith('.netdev.be')) {
      var nd = ESTATES.netdev;
      var entry = Object.prototype.hasOwnProperty.call(NETDEV_HOST_CATALOG, h)
        ? NETDEV_HOST_CATALOG[h]
        : null;
      var section = entry ? entry.section : 'netdev';
      var surface = entry
        ? entry.surface
        : cleanVal(canonicalHost.slice(0, -'.netdev.be'.length)) || 'spoke';
      return {
        estateDomain: 'netdev',
        section: section,
        surface: surface,
        canonicalHost: canonicalHost,
        measurementId: nd.measurementId,
        ga4StreamId: nd.ga4StreamId,
        ga4StreamLabel: nd.ga4StreamLabel,
        cookieDomain: nd.cookieDomain,
        stripQuery: nd.stripQuery,
        allowConsentBanner: nd.allowConsentBanner,
        host: h
      };
    }

    if (h === 'paquay.org' || h.endsWith('.paquay.org')) {
      var pq = ESTATES.paquay;
      var pqSurface = h === 'paquay.org' || h === 'www.paquay.org'
        ? 'apex'
        : cleanVal(canonicalHost.slice(0, -'.paquay.org'.length)) || 'site';
      return {
        estateDomain: 'paquay',
        section: 'paquay',
        surface: pqSurface,
        canonicalHost: canonicalHost,
        measurementId: pq.measurementId,
        ga4StreamId: pq.ga4StreamId,
        ga4StreamLabel: pq.ga4StreamLabel,
        cookieDomain: pq.cookieDomain,
        stripQuery: pq.stripQuery,
        allowConsentBanner: pq.allowConsentBanner,
        host: h
      };
    }

    return null;
  }

  function resolveContext(info, pathname) {
    var p = String(pathname || '/');
    var s = p.toLowerCase();

    if (info.estateDomain === 'paquay') {
      return {
        pageContext: info.surface === 'jerome' ? 'portfolio' : 'site',
        pillar: 'personal',
        contentGroup: info.canonicalHost
      };
    }

    var pageContext = 'page';
    if (info.surface === 'barogroove' || info.surface === 'bbbc' || info.surface === 'sheetquiz' || info.surface === 'shelfbox') {
      pageContext = 'app';
    } else if (info.surface === 'v3' || info.surface === 'beyond') {
      pageContext = 'showcase';
    } else if (info.surface === 'blog' || /^\/blog(\/|$)/.test(s) || /^\/\d{4}-\d{2}-\d{2}-/.test(s)) {
      pageContext = 'writing';
    } else if (/^\/(about|aboutme)(\/|$)/.test(s)) {
      pageContext = 'portfolio';
    } else if (/^\/garage(\/|$)/.test(s)) {
      pageContext = 'labs';
    } else if (/^\/(tags|categories|search)(\/|$)/.test(s)) {
      pageContext = 'discovery';
    } else if (/netdev\.html$/.test(s) || /^\/web3\//.test(s)) {
      pageContext = 'legacy';
    } else if (/^\/(index\.html)?$/.test(s)) {
      pageContext = 'home';
    }

    var pillar =
      /(security|nis2|slsa|pqc|quantum|cyber|waf|codemender|beyond)/.test(s) || info.surface === 'beyond'
        ? 'cloud-security'
        : /(agentic|adk|aether|llm|genai|gemini|alphaevolve|\bai-)/.test(s) || info.surface === 'v3'
        ? 'agentic-ai'
        : /(gdpr|ai-act|\beu-|sovereign|policy|presidency|atomium)/.test(s)
        ? 'eu-policy'
        : /(bike|velo|cycl|bbc|car-free|voiture)/.test(s) || info.surface === 'bbbc'
        ? 'cycling'
        : /(barogroove|music|lastfm|daylist)/.test(s) || info.surface === 'barogroove'
        ? 'music'
        : /^\/blog\/words\//.test(s)
        ? 'personal-words'
        : 'general';

    return {
      pageContext: pageContext,
      pillar: pillar,
      contentGroup: info.canonicalHost
    };
  }

  function getCookie(name) {
    var m = document.cookie.match(new RegExp('(?:^|; )' + name.replace(/[.$?*|{}()[\]\\/+^]/g, '\\$&') + '=([^;]*)'));
    if (!m) return null;
    try {
      return decodeURIComponent(m[1]);
    } catch (_) {
      return m[1];
    }
  }

  function setCookie(name, value, days, domain) {
    var maxAge = Math.max(0, Math.round(days * 86400));
    var domainAttr = domain && domain !== 'auto' ? '; Domain=' + domain : '';
    document.cookie =
      name +
      '=' +
      encodeURIComponent(value) +
      domainAttr +
      '; Path=/; Max-Age=' +
      maxAge +
      '; SameSite=Lax; Secure';
  }

  function purgeGaCookies(domain) {
    var parts = document.cookie ? document.cookie.split(';') : [];
    for (var i = 0; i < parts.length; i++) {
      var eq = parts[i].indexOf('=');
      var cname = (eq > -1 ? parts[i].slice(0, eq) : parts[i]).trim();
      if (cname === '_ga' || cname.indexOf('_ga_') === 0 || cname === '_gid' || cname === '_gat') {
        if (domain && domain !== 'auto') {
          document.cookie = cname + '=; Domain=' + domain + '; Path=/; Max-Age=0; SameSite=Lax; Secure';
          document.cookie = cname + '=; Domain=.' + domain + '; Path=/; Max-Age=0; SameSite=Lax; Secure';
        }
        document.cookie = cname + '=; Path=/; Max-Age=0; SameSite=Lax; Secure';
      }
    }
  }

  var hostInfo = resolveHost(window.location.hostname);
  if (!hostInfo) {
    window.ndTrack = function () {};
    return;
  }

  var ctx = resolveContext(hostInfo, window.location.pathname);
  var debugMode = false;

  try {
    var urlObj = new URL(window.location.href);
    var changedUrl = false;
    if (urlObj.searchParams.has('nd_internal')) {
      var iv = urlObj.searchParams.get('nd_internal');
      if (iv === '1') setCookie(INTERNAL_COOKIE, '1', 400, hostInfo.cookieDomain);
      else if (iv === '0') setCookie(INTERNAL_COOKIE, '', -1, hostInfo.cookieDomain);
      urlObj.searchParams.delete('nd_internal');
      changedUrl = true;
    }
    if (urlObj.searchParams.get('nd_debug') === '1') {
      debugMode = true;
    }
    if (changedUrl && window.history && window.history.replaceState) {
      window.history.replaceState(null, '', urlObj.pathname + (urlObj.search || '') + (urlObj.hash || ''));
    }
  } catch (_) {}

  var isInternal = getCookie(INTERNAL_COOKIE) === '1';
  var gtagLoaded = false;
  var bootScheduled = false;
  var idleTimerId = null;
  var idleHandleId = null;
  var interactionEvents = ['pointerdown', 'keydown', 'touchstart', 'scroll'];

  window.dataLayer = window.dataLayer || [];
  function gtag() {
    window.dataLayer.push(arguments);
  }
  window.gtag = gtag;

  function safePageLocation() {
    if (hostInfo.stripQuery) {
      return window.location.origin + window.location.pathname;
    }
    return window.location.href;
  }

  function safePageReferrer() {
    var ref = document.referrer || '';
    if (!ref) return '';
    if (!hostInfo.stripQuery) return ref;
    try {
      var r = new URL(ref);
      return r.origin + r.pathname;
    } catch (_) {
      return '';
    }
  }

  function buildBaseParams() {
    var p = {
      content_group: ctx.contentGroup,
      estate_domain: hostInfo.estateDomain,
      estate_section: hostInfo.section,
      site_surface: hostInfo.surface,
      site_host: hostInfo.canonicalHost,
      stream_id: hostInfo.ga4StreamId,
      stream_label: hostInfo.ga4StreamLabel,
      page_context: ctx.pageContext,
      content_pillar: ctx.pillar,
      page_location: safePageLocation()
    };
    if (hostInfo.stripQuery) {
      p.page_referrer = safePageReferrer();
    }
    if (isInternal) p.traffic_type = 'internal';
    if (debugMode) p.debug_mode = true;
    return p;
  }

  function cleanupBootTriggers() {
    if (idleTimerId !== null) {
      clearTimeout(idleTimerId);
      idleTimerId = null;
    }
    if (idleHandleId !== null && typeof window.cancelIdleCallback === 'function') {
      window.cancelIdleCallback(idleHandleId);
      idleHandleId = null;
    }
    for (var i = 0; i < interactionEvents.length; i++) {
      window.removeEventListener(interactionEvents[i], onFirstInteraction, true);
    }
  }

  function bootGtag() {
    if (gtagLoaded) return;
    gtagLoaded = true;
    cleanupBootTriggers();

    gtag('consent', 'default', {
      ad_storage: 'denied',
      ad_user_data: 'denied',
      ad_personalization: 'denied',
      analytics_storage: 'granted',
      functionality_storage: 'granted',
      security_storage: 'granted'
    });

    gtag('js', new Date());

    var baseParams = buildBaseParams();
    gtag('set', baseParams);

    var cfg = {
      send_page_view: false,
      cookie_domain: hostInfo.cookieDomain,
      cookie_flags: 'SameSite=Lax;Secure'
    };
    if (isInternal) cfg.traffic_type = 'internal';
    if (debugMode) cfg.debug_mode = true;

    gtag('config', hostInfo.measurementId, cfg);

    var initialPv = buildBaseParams();
    initialPv.page_path = window.location.pathname;
    gtag('event', 'page_view', initialPv);

    var s = document.createElement('script');
    s.async = true;
    s.src = 'https://www.googletagmanager.com/gtag/js?id=' + encodeURIComponent(hostInfo.measurementId);
    (document.head || document.documentElement).appendChild(s);
  }

  function onFirstInteraction() {
    if (getCookie(CONSENT_COOKIE) === 'denied') {
      cleanupBootTriggers();
      return;
    }
    bootGtag();
  }

  function scheduleIdleBootAfterLoad() {
    if (gtagLoaded || getCookie(CONSENT_COOKIE) === 'denied') return;
    idleTimerId = setTimeout(function () {
      if (getCookie(CONSENT_COOKIE) !== 'denied') bootGtag();
    }, 1500);
    if (typeof window.requestIdleCallback === 'function') {
      idleHandleId = window.requestIdleCallback(
        function () {
          if (getCookie(CONSENT_COOKIE) !== 'denied') bootGtag();
        },
        { timeout: 1500 }
      );
    }
  }

  function scheduleBoot() {
    if (gtagLoaded || bootScheduled || getCookie(CONSENT_COOKIE) === 'denied') return;
    bootScheduled = true;

    for (var i = 0; i < interactionEvents.length; i++) {
      window.addEventListener(interactionEvents[i], onFirstInteraction, { passive: true, capture: true, once: true });
    }

    if (document.readyState === 'complete') {
      scheduleIdleBootAfterLoad();
    } else {
      window.addEventListener('load', scheduleIdleBootAfterLoad, { once: true });
    }
  }

  function safeTrack(eventName, rawParams) {
    if (getCookie(CONSENT_COOKIE) === 'denied') return;
    var ename = cleanVal(eventName);
    if (!Object.prototype.hasOwnProperty.call(ALLOWED_EVENTS, ename)) return;
    if (!gtagLoaded) bootGtag();

    var clean = buildBaseParams();
    if (rawParams && typeof rawParams === 'object') {
      var keys = Object.keys(rawParams);
      for (var i = 0; i < keys.length; i++) {
        var k = keys[i];
        if (Object.prototype.hasOwnProperty.call(ALLOWED_PARAMS, k)) {
          var v = cleanVal(rawParams[k]);
          if (v) clean[k] = v;
        }
      }
    }
    gtag('event', ename, clean);
  }

  window.ndTrack = safeTrack;

  var bannerEl = null;
  var bannerOpenerEl = null;
  function onBannerKeydown(e) {
    if (e.key === 'Escape' && bannerEl) {
      hideBanner(true);
    }
  }
  function hideBanner(restoreFocus) {
    var shouldRestore = !!(restoreFocus && bannerEl && bannerEl.contains(document.activeElement));
    document.removeEventListener('keydown', onBannerKeydown, true);
    if (bannerEl && bannerEl.parentNode) {
      bannerEl.parentNode.removeChild(bannerEl);
    }
    bannerEl = null;
    if (shouldRestore && bannerOpenerEl && typeof bannerOpenerEl.focus === 'function') {
      bannerOpenerEl.focus();
    }
    bannerOpenerEl = null;
  }

  function showBanner() {
    if (!hostInfo.allowConsentBanner || bannerEl || !document.body) return;
    var bar = document.createElement('div');
    bar.setAttribute('role', 'region');
    bar.setAttribute('aria-label', 'Cookie consent');
    bar.setAttribute('data-nd-banner', '1');
    bar.style.position = 'fixed';
    bar.style.bottom = '16px';
    bar.style.right = '16px';
    bar.style.left = '16px';
    bar.style.maxWidth = '520px';
    bar.style.margin = '0 auto';
    bar.style.zIndex = '2147483647';
    bar.style.background = '#0f172a';
    bar.style.color = '#f8fafc';
    bar.style.border = '1px solid #334155';
    bar.style.borderRadius = '12px';
    bar.style.padding = '14px 16px';
    bar.style.boxShadow = '0 12px 32px rgba(0,0,0,0.45)';
    bar.style.font = '13px/1.45 system-ui,-apple-system,sans-serif';
    bar.style.display = 'flex';
    bar.style.flexWrap = 'wrap';
    bar.style.alignItems = 'center';
    bar.style.justifyContent = 'space-between';
    bar.style.gap = '12px';

    var msg = document.createElement('span');
    msg.style.flex = '1 1 260px';
    msg.style.color = '#e2e8f0';
    msg.textContent =
      'Analytics cookies help measure what resonates across *.' +
      hostInfo.cookieDomain +
      ' (zero ads, zero cross-site tracking).';

    var actions = document.createElement('div');
    actions.style.display = 'flex';
    actions.style.gap = '8px';
    actions.style.flexShrink = '0';

    function styleConsentBtn(btn) {
      btn.style.cursor = 'pointer';
      btn.style.borderRadius = '8px';
      btn.style.padding = '10px 14px';
      btn.style.minHeight = '40px';
      btn.style.font = '600 12px/1 system-ui,-apple-system,sans-serif';
      btn.style.border = '1px solid #475569';
      btn.style.background = '#1e293b';
      btn.style.color = '#f8fafc';
    }

    var declineBtn = document.createElement('button');
    declineBtn.type = 'button';
    declineBtn.setAttribute('data-nd-action', 'decline');
    styleConsentBtn(declineBtn);
    declineBtn.textContent = 'Decline';

    var acceptBtn = document.createElement('button');
    acceptBtn.type = 'button';
    acceptBtn.setAttribute('data-nd-action', 'accept');
    styleConsentBtn(acceptBtn);
    acceptBtn.textContent = 'Accept';

    declineBtn.addEventListener('click', function () {
      setCookie(CONSENT_COOKIE, 'denied', 180, hostInfo.cookieDomain);
      cleanupBootTriggers();
      if (gtagLoaded) {
        gtag('consent', 'update', { analytics_storage: 'denied' });
      }
      purgeGaCookies(hostInfo.cookieDomain);
      hideBanner(true);
    });

    acceptBtn.addEventListener('click', function () {
      setCookie(CONSENT_COOKIE, 'granted', 180, hostInfo.cookieDomain);
      if (gtagLoaded) {
        gtag('consent', 'update', { analytics_storage: 'granted' });
      }
      hideBanner(true);
      bootGtag();
    });

    actions.appendChild(declineBtn);
    actions.appendChild(acceptBtn);
    bar.appendChild(msg);
    bar.appendChild(actions);
    bannerOpenerEl = document.activeElement;
    document.body.appendChild(bar);
    bannerEl = bar;
    document.addEventListener('keydown', onBannerKeydown, true);
    declineBtn.focus();
  }

  function initConsent() {
    var stored = getCookie(CONSENT_COOKIE);
    if (stored !== 'denied') {
      if (stored !== 'granted') {
        setCookie(CONSENT_COOKIE, 'granted', 180, hostInfo.cookieDomain);
      }
      scheduleBoot();
    }
  }

  document.addEventListener(
    'click',
    function (e) {
      var target = e.target;
      if (!target || typeof target.closest !== 'function') return;

      var consentTrigger = target.closest('[data-nd-consent]');
      if (consentTrigger) {
        e.preventDefault();
        if (getCookie(CONSENT_COOKIE) !== 'denied') bootGtag();
        if (bannerEl) hideBanner(true);
        else showBanner();
        return;
      }

      var evEl = target.closest('[data-nd-event]');
      if (evEl) {
        var evName = evEl.getAttribute('data-nd-event');
        var params = {};
        if (evEl.hasAttribute('data-nd-lab-id')) params.lab_id = evEl.getAttribute('data-nd-lab-id');
        if (evEl.hasAttribute('data-nd-cta-id')) params.cta_id = evEl.getAttribute('data-nd-cta-id');
        if (evEl.hasAttribute('data-nd-method')) params.method = evEl.getAttribute('data-nd-method');
        safeTrack(evName, params);
      }

      var link = target.closest('a[href]');
      if (!link) return;
      var href = link.getAttribute('href') || '';

      if (/^mailto:/i.test(href)) {
        safeTrack('contact_intent', { method: 'email' });
        return;
      }

      try {
        var dest = new URL(href, window.location.href);
        var dh = dest.hostname.toLowerCase();
        if (dh.indexOf('linkedin.com') !== -1 && /\/in\//i.test(dest.pathname)) {
          safeTrack('contact_intent', { method: 'linkedin' });
          return;
        }
        if (dh === 'github.com' && /^\/jpaquay(\/|$)/i.test(dest.pathname)) {
          safeTrack('contact_intent', { method: 'github' });
          return;
        }
        var destInfo = resolveHost(dh);
        if (destInfo && destInfo.surface !== hostInfo.surface) {
          safeTrack('showcase_open', {
            showcase: destInfo.surface,
            target_section: destInfo.section
          });
        }
      } catch (_) {}
    },
    true
  );

  // Automatic blog_read_complete Key Event: fires once when a reader on a
  // 'writing' article scrolls >= 75% and has engaged for >= 15 seconds.
  var readCompleted = false;
  var pageEnteredAt = Date.now ? Date.now() : 0;
  function checkReadComplete() {
    if (readCompleted || ctx.pageContext !== 'writing') return;
    var now = Date.now ? Date.now() : 0;
    if (now - pageEnteredAt < 15000) return;
    var docEl = document.documentElement;
    if (!docEl) return;
    var scrollTop = window.pageYOffset || docEl.scrollTop || 0;
    var winH = window.innerHeight || docEl.clientHeight || 0;
    var docH = docEl.scrollHeight || 0;
    if (docH > 0 && (scrollTop + winH) / docH >= 0.75) {
      readCompleted = true;
      safeTrack('blog_read_complete', { content_pillar: ctx.pillar });
    }
  }
  if (window.addEventListener) {
    window.addEventListener('scroll', checkReadComplete, { passive: true });
  }

  function trackVirtualPageView() {
    ctx = resolveContext(hostInfo, window.location.pathname);
    readCompleted = false;
    pageEnteredAt = Date.now ? Date.now() : 0;
    if (gtagLoaded && getCookie(CONSENT_COOKIE) !== 'denied') {
      var pv = buildBaseParams();
      pv.page_path = window.location.pathname;
      gtag('event', 'page_view', pv);
    }
  }

  if (window.history && window.history.pushState) {
    var origPush = window.history.pushState;
    window.history.pushState = function () {
      var ret = origPush.apply(this, arguments);
      trackVirtualPageView();
      return ret;
    };
  }
  if (window.addEventListener) {
    window.addEventListener('popstate', trackVirtualPageView);
  }

  initConsent();
})();
