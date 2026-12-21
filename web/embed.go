package web

import "embed"

//go:embed index.html styles.css *.js favicon.svg manifest.webmanifest views/*.js locales/*.js
var Assets embed.FS
