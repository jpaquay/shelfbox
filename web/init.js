(function () {
  try {
    var saved = localStorage.getItem('shelfbox-theme');
    var metaCS = document.querySelector('meta[name="color-scheme"]');
    if (saved === 'dark' || saved === 'light') {
      if (metaCS) metaCS.content = saved;
      document.documentElement.setAttribute('data-theme', saved);
    } else {
      if (metaCS) metaCS.content = 'light dark';
      var prefersDark = window.matchMedia && window.matchMedia('(prefers-color-scheme: dark)').matches;
      document.documentElement.setAttribute('data-theme', prefersDark ? 'dark' : 'light');
    }
  } catch (_) {}

  try {
    var savedLocale = (localStorage.getItem('shelfbox-locale') || '').toLowerCase().split(/[-_]/)[0];
    var lang = (savedLocale === 'en' || savedLocale === 'fr') ? savedLocale : '';
    if (!lang) {
      var langs = navigator.languages && navigator.languages.length ? navigator.languages : [navigator.language];
      for (var i = 0; i < langs.length; i++) {
        var code = String(langs[i] || '').toLowerCase().split(/[-_]/)[0];
        if (code === 'en' || code === 'fr') { lang = code; break; }
      }
    }
    document.documentElement.lang = lang || 'en';
  } catch (_) {}
})();
