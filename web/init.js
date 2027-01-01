(function () {
  var saved = '';
  try {
    saved = localStorage.getItem('shelfbox-theme') || '';
  } catch (_) {}

  try {
    var hasExplicit = saved === 'dark' || saved === 'light';
    var prefersDark = false;
    if (!hasExplicit) {
      try {
        var mql = window.matchMedia && window.matchMedia('(prefers-color-scheme: dark)');
        prefersDark = Boolean(mql && mql.matches);
      } catch (_) {}
    }
    var resolved = hasExplicit ? saved : (prefersDark ? 'dark' : 'light');
    var metaCS = document.querySelector('meta[name="color-scheme"]');
    if (metaCS) metaCS.content = hasExplicit ? saved : 'light dark';
    var metaTC = document.querySelector('meta[name="theme-color"]');
    if (metaTC) metaTC.setAttribute('content', resolved === 'dark' ? '#0f1115' : '#f7f6f2');
    document.documentElement.setAttribute('data-theme', resolved);
  } catch (_) {}

  var savedLocale = '';
  try {
    savedLocale = String(localStorage.getItem('shelfbox-locale') || '').trim().toLowerCase().split(/[-_]/)[0];
  } catch (_) {}

  try {
    var lang = (savedLocale === 'en' || savedLocale === 'fr') ? savedLocale : '';
    if (!lang) {
      var langs = navigator.languages && navigator.languages.length ? navigator.languages : [navigator.language];
      for (var i = 0; i < langs.length; i++) {
        var code = String(langs[i] || '').trim().toLowerCase().split(/[-_]/)[0];
        if (code === 'en' || code === 'fr') { lang = code; break; }
      }
    }
    document.documentElement.lang = lang || 'en';
  } catch (_) {}
})();
