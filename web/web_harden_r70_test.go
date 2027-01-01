package web

import (
	"bytes"
	"os/exec"
	"strings"
	"testing"
)

func TestUnreadableUserKeyStatusAndAuthSessionHardeningR70(t *testing.T) {
	nodeBin, err := exec.LookPath("node")
	if err != nil {
		t.Skip("node not available in PATH")
	}

	script := `
import assert from 'node:assert/strict';
import fs from 'node:fs';

// 1. byok_wizard.js renderQuotaPill must treat user_key_status === 'unreadable' as danger.
const byokSrc = fs.readFileSync('byok_wizard.js', 'utf8');
assert.ok(
  byokSrc.includes("quota.user_key_status === 'invalid' || quota.user_key_status === 'unreadable'"),
  'renderQuotaPill must treat unreadable user key as danger pill',
);

// 2. voice.js must surface fix-key CTA and USER_KEY_UNREADABLE diagnosis when unreadable.
const voiceSrc = fs.readFileSync('voice.js', 'utf8');
assert.ok(
  voiceSrc.includes("quota.user_key_status === 'invalid' || quota.user_key_status === 'unreadable'"),
  'voice.js renderVoiceQuotaBar must check unreadable status',
);
assert.ok(
  voiceSrc.includes("if (q.user_key_status === 'unreadable')"),
  'voice.js diagnoseVoiceBYOK must handle unreadable status',
);

// 3. views/settings.js must show unreadable danger banner and pass USER_KEY_UNREADABLE to wizard.
const settingsSrc = fs.readFileSync('views/settings.js', 'utf8');
assert.ok(
  settingsSrc.includes("quota.user_key_status === 'unreadable'"),
  'views/settings.js must handle unreadable user key status',
);
assert.ok(
  settingsSrc.includes("byok.reasonKeyUnreadableBody"),
  'views/settings.js must render unreadable key explanation copy',
);
assert.ok(
  settingsSrc.includes("'USER_KEY_UNREADABLE'"),
  'views/settings.js must open BYOK wizard with USER_KEY_UNREADABLE reason',
);

// 4. views/scan.js must treat unreadable user key as needsSetup with danger banner and wizard reason.
const scanSrc = fs.readFileSync('views/scan.js', 'utf8');
assert.ok(
  scanSrc.includes("quota.user_key_status === 'unreadable'"),
  'views/scan.js must handle unreadable user key status',
);
assert.ok(
  scanSrc.includes("byok.reasonKeyUnreadableTitle"),
  'views/scan.js must render unreadable key banner title',
);
assert.ok(
  scanSrc.includes("'USER_KEY_UNREADABLE'"),
  'views/scan.js must open BYOK wizard with USER_KEY_UNREADABLE reason',
);

// 5. auth.js must require sessionResp.authenticated === true on /api/auth/session responses.
const authSrc = fs.readFileSync('auth.js', 'utf8');
const matches = authSrc.match(/sessionResp\.authenticated\s*!==\s*true/g) || [];
assert.equal(matches.length, 2, 'auth.js must verify sessionResp.authenticated === true in both redirect and popup sign-in flows');

console.log('R70_WEB_OK');
`
	cmd := exec.Command(nodeBin, "--input-type=module", "-e", script)
	var out bytes.Buffer
	cmd.Stdout = &out
	cmd.Stderr = &out
	if err := cmd.Run(); err != nil {
		t.Fatalf("node R70 web test failed: %v\n%s", err, out.String())
	}
	if !strings.Contains(out.String(), "R70_WEB_OK") {
		t.Fatalf("missing R70_WEB_OK marker:\n%s", out.String())
	}
}
