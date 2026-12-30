#!/usr/bin/env bash
# Builds the CosmJS bundle served by the wallet, locally and without a CDN.
#
# The wallet is the page where the user types a recovery phrase, so its cryptographic library must
# not come from a third-party CDN:
#
#   1. No integrity check is possible. The `integrity` attribute (SRI) does not apply to a dynamic
#      `import()`, and the CDN's `/+esm` bundle re-imports its own dependencies from the CDN. Only a
#      self-contained bundle closes this; otherwise hostile CDN code would run on the seed-entry page.
#
#   2. CosmJS 0.32.4 is deprecated upstream for security reasons: it uses `elliptic`, whose
#      maintainers write "several security-relevant bugs [...] private keys might still be at
#      risk". 0.34.0 replaced the cryptographic library. The 0.39 used here relies on
#      `@noble/curves`, `@noble/hashes` and `@scure/bip39` instead.
#
# What the script checks:
#   - derivation is identical across versions: the same mnemonic yields the same address, so a
#     version bump cannot lock anyone out of an existing account (step 2);
#   - the bundle contains no remote import (step 4);
#   - the served page loads that bundle and nothing else (step 5);
#   - version.json, which the page reads before it signs, names the script of that page (step 7, and both checks).
#
# What it cannot check is browser behaviour. Node is no substitute (emulating a browser by removing
# `Buffer` breaks Node's own `undici`), so the manual browser test printed at the end is required.
#
# Usage: bash wallet/build-vendor.sh [--check | --check-source | --check-served URL...]
# Check modes: 0 equal, 1 different, 2 not measured. They never publish files.
set -euo pipefail

CHECK=0
SOURCE_ONLY=0
SERVED_ONLY=0
case "${1:-}" in
  "") ;;
  --check) CHECK=1 ;;
  --check-source) CHECK=1; SOURCE_ONLY=1 ;;
  --check-served) SERVED_ONLY=1; shift ;;
  *) echo "Usage: bash wallet/build-vendor.sh [--check | --check-source | --check-served URL...]"; exit 2 ;;
esac
if [ "$SERVED_ONLY" = 1 ]; then
  [ "$#" -gt 0 ] || { echo "[X] --check-served requires at least one URL"; exit 2; }
else
  [ "$#" -le 1 ] || { echo "[X] too many arguments"; exit 2; }
fi
VERSION="0.39.0"
ROOT="$(cd "$(dirname "${BASH_SOURCE[0]}")/.." && pwd)"
LOCK="$ROOT/wallet/vendor-build"
OUT="$ROOT/wallet/web/vendor"
WORK="$(mktemp -d)" || exit 2
trap 'rm -rf "$WORK"' EXIT

read_digest() {
  local record="$LOCK/cosmjs-$VERSION.js.sha256"
  [ -r "$record" ] || { echo "[X] bundle digest missing"; exit 1; }
  mapfile -t LINES < "$record"
  if [ "${#LINES[@]}" != 1 ] || [[ ! "${LINES[0]}" =~ ^([0-9a-f]{64})\ \ cosmjs-0\.39\.0\.js$ ]]; then
    echo "[X] bundle digest malformed"; exit 1
  fi
  EXPECTED_DIGEST="${BASH_REMATCH[1]}"
}
# What version.json says beside a page: the digest of its inline script, the word its policy uses. An open page compares
# it with its own script before it signs, so a stale one stops every signature, and so does a missing one.
# The script carries the digest of the page around it, so a change of the markup alone (the default node, a warning) changes
# the version too. With "write", that digest is put in the page first; without it, a page that carries another one is refused.
page_version() { # page ["write"]
  node - "$@" <<'EOF'
const fs = require("fs"), [file, write] = process.argv.slice(2), SCRIPT = /<script\b[^>]*>([\s\S]*?)<\/script>/g, LINE = /(\/\/ The page around this script: )(sha256-\S*)/g;
const sha = text => "sha256-" + require("crypto").createHash("sha256").update(text).digest("base64");
const refuse = why => { console.error(`[X] ${file} ${why}`); process.exit(1); };
const raw = fs.readFileSync(file, "utf8"), text = raw.replace(/\r\n/g, "\n"), bodies = [...text.matchAll(SCRIPT)];
if (bodies.length !== 1) refuse(`holds ${bodies.length} scripts, not one`);
let [[, body]] = bodies;
const lines = [...body.matchAll(LINE)], around = sha(text.replace(SCRIPT, ""));
if (lines.length !== 1) refuse(`names the page around its script ${lines.length} times, not once`);
if (lines[0][2] !== around) {
  if (write !== "write") refuse(`changed around its script, which still names ${lines[0][2]}, not ${around}. Run bash wallet/build-vendor.sh, which writes it.`);
  body = body.replace(LINE, "$1" + around);
  fs.writeFileSync(file, raw.replace(LINE, "$1" + around)); }
console.log(JSON.stringify({ script: sha(body) }));
EOF
}
check_version() { # folder of a page, relative to the repository
  local said want
  want="$(page_version "$ROOT/$1/index.html")" || exit 1
  said="$(cat "$ROOT/$1/version.json" 2>/dev/null)" || { echo "[X] $1/version.json is missing: the page would sign nothing"; exit 1; }
  if [ "$said" != "$want" ]; then
    echo "[X] $1/version.json is not the version of the page beside it, which would sign nothing:"
    echo "    expected : $want"
    echo "    got      : $said"
    echo "    Run bash wallet/build-vendor.sh, which writes it."
    exit 1
  fi
}

# The file served carries the first 12 characters of its SHA-256 in its name, so a browser that kept an older bundle
# never pairs it with a newer page.
bundle_name() { printf 'cosmjs-%s-%s.js' "$VERSION" "${1:0:12}"; }

if [ "$SERVED_ONLY" = 1 ]; then
  for tool in curl sha256sum; do
    command -v "$tool" >/dev/null || { echo "[X] $tool required"; exit 2; }
  done
  read_digest
  RESULT=0
  for url in "$@"; do
    : > "$WORK/response" || exit 2
    # Ignore curl configuration and request identity encoding. Never ask curl to decompress.
    if ! STATUS="$(curl --disable --silent --show-error --connect-timeout 10 --max-time 30 \
      --proto '=http,https' --header 'Accept-Encoding: identity' \
      --output "$WORK/response" --write-out '%{http_code}' --url "$url" 2>"$WORK/curl-error")"; then
      echo "[X] URL=$url status=${STATUS:-000} sha256=unavailable (response could not be read)"
      RESULT=2
      continue
    fi
    ACTUAL="$(sha256sum "$WORK/response")" || { echo "[X] cannot hash response: $url"; exit 2; }
    ACTUAL="${ACTUAL%% *}"
    if [ "$STATUS" = 200 ] && [ "$ACTUAL" = "$EXPECTED_DIGEST" ]; then
      echo "[OK] URL=$url status=$STATUS sha256=$ACTUAL"
    else
      echo "[X] URL=$url status=$STATUS sha256=$ACTUAL expected=$EXPECTED_DIGEST"
      [ "$RESULT" = 2 ] || RESULT=1
    fi
  done
  exit "$RESULT"
fi

for tool in npm node sha256sum; do
  command -v "$tool" >/dev/null || { echo "[X] $tool required"; exit 2; }
done
if [ "$CHECK" = 1 ]; then
  OUT="$WORK/output"
  check_version wallet/web
  if [ "$SOURCE_ONLY" = 0 ]; then
    check_version sites/wallet
    if [ -d "$ROOT/sites/app/wallet" ]; then check_version sites/app/wallet; fi
  fi
fi
mkdir -p "$OUT" || { echo "[X] output directory unavailable"; exit 2; }

echo "## 1) dependencies (isolated in $WORK, nothing is installed into the repository)"
# Pinning `@cosmjs/*@0.39.0` is not enough for a reproducible digest: npm resolves transitive
# dependencies at install time, so two builds can differ by a few bytes. The committed lockfile
# freezes the whole tree, which lets a third party reproduce the published SHA-256.
cd "$WORK" || exit 2
if [ -f "$LOCK/package-lock.json" ] && [ -f "$LOCK/package.json" ]; then
  cp "$LOCK/package.json" "$LOCK/package-lock.json" . || exit 2
  # The lockfile names the digest of every package: a copy this machine already holds is the same package, and a
  # connection that drops once is asked again. The words of npm are shown when it fails.
  dependencies() { npm ci --prefer-offline --no-audit --no-fund > "$WORK/npm.log" 2>&1; }
  dependencies || { sleep 5; dependencies; } || { echo "[X] dependency install failed"; tail -4 "$WORK/npm.log" | cut -c1-200; exit 2; }
  echo "   [OK] dependency tree frozen (npm ci on the committed lockfile)"
else
  [ "$CHECK" = 0 ] || { echo "[X] committed lockfile inputs missing"; exit 2; }
  npm init -y >/dev/null 2>&1
  npm i --silent --no-audit --no-fund \
    esbuild buffer process \
    "@cosmjs/proto-signing@$VERSION" "@cosmjs/stargate@$VERSION" >/dev/null
  mkdir -p "$LOCK"; cp package.json package-lock.json "$LOCK/"
  echo "   [!] lockfile missing, generated in wallet/vendor-build/. Commit it:"
  echo "       without it, the published SHA256 is not reproducible by a third party."
fi

echo "## 2) check before the build: derivation must not change"
cat > derive.cjs <<'EOF'
const { DirectSecp256k1HdWallet } = require("@cosmjs/proto-signing");
// Standard public test vector (BIP-39). Obviously not a key used anywhere.
const M = "abandon abandon abandon abandon abandon abandon abandon abandon abandon abandon abandon about";
(async () => {
  const w = await DirectSecp256k1HdWallet.fromMnemonic(M, { prefix: "dendra" });
  console.log((await w.getAccounts())[0].address);
})();
EOF
GOT="$(node derive.cjs)" || { echo "[X] derivation could not run"; exit 2; }
EXPECTED="dendra19rl4cm2hmr8afy4kldpxz3fka4jguq0ax8k3fr"
if [ "$GOT" != "$EXPECTED" ]; then
  echo "[X] derivation differs: do not deploy."
  echo "    expected : $EXPECTED"
  echo "    got      : $GOT"
  echo "    A different address means existing accounts would become inaccessible."
  if [ "$CHECK" = 1 ]; then exit 1; else exit 2; fi
fi
echo "   [OK] same mnemonic -> same address ($EXPECTED)"

echo "## 3) self-contained bundle"
cp "$LOCK/dendra-messages.js" . || { echo "[X] wallet/vendor-build/dendra-messages.js missing: the page could sign nothing"; exit 2; }
cat > entry.js <<'EOF'
export { DirectSecp256k1HdWallet } from "@cosmjs/proto-signing";
export { SigningStargateClient, StargateClient, GasPrice } from "@cosmjs/stargate";
export { registry, aminoTypes, messagesOf, grantable } from "./dendra-messages.js";
EOF
# `Buffer` and `process` are Node globals that CosmJS still touches. Without these injected polyfills
# the bundle throws `Cannot read properties of undefined (reading 'alloc')`, but only in the browser,
# where no Node test would catch it.
cat > shim.js <<'EOF'
import { Buffer } from "buffer";
import process from "process";
export { Buffer, process };
EOF
./node_modules/.bin/esbuild entry.js --bundle --format=esm --platform=browser --target=es2020 \
  --inject:./shim.js --define:global=globalThis --minify --legal-comments=none \
  --outfile="$WORK/bundle.js" || { echo "[X] bundle build failed"; exit 2; }
BUILT="$(sha256sum "$WORK/bundle.js")" || { echo "[X] cannot hash the bundle"; exit 2; }
NAME="$(bundle_name "${BUILT%% *}")"

if [ "$CHECK" = 1 ]; then
  read_digest
  SERVED="$(bundle_name "$EXPECTED_DIGEST")"
  BUNDLES=("$WORK/bundle.js" "$ROOT/wallet/web/vendor/$SERVED")
  if [ "$SOURCE_ONLY" = 0 ]; then
    BUNDLES+=("$ROOT/sites/wallet/vendor/$SERVED")
    # The old address keeps the bundle under its old name too: that is the URL people were given to check.
    if [ -d "$ROOT/sites/app/wallet" ]; then
      BUNDLES+=("$ROOT/sites/app/wallet/vendor/$SERVED" "$ROOT/sites/app/wallet/vendor/cosmjs-$VERSION.js")
    fi
  fi
  for bundle in "${BUNDLES[@]}"; do
    [ -r "$bundle" ] || { echo "[X] bundle missing: $bundle"; exit 1; }
    ACTUAL="$(sha256sum "$bundle")" || { echo "[X] cannot hash $bundle"; exit 2; }
    [ "${ACTUAL%% *}" = "$EXPECTED_DIGEST" ] || { echo "[X] bundle digest differs: $bundle"; exit 1; }
  done
  if [ "$SOURCE_ONLY" = 1 ]; then
    echo "[OK] rebuilt bundle and source copy match $EXPECTED_DIGEST; served copies are not part of this check"
  else
    echo "[OK] rebuilt bundle and its $((${#BUNDLES[@]} - 1)) copies match $EXPECTED_DIGEST"
  fi
  exit 0
fi
cp "$WORK/bundle.js" "$OUT/$NAME" || { echo "[X] the bundle cannot be written"; exit 2; }

echo "## 4) guard: no remote import may remain"
if grep -qE 'from"https?://|import\("https?://' "$OUT/$NAME"; then
  echo "[X] the bundle still calls out to a CDN, so self-hosting would achieve nothing."; exit 3
fi
echo "   [OK] self-contained bundle"

echo "## 5) guard: the served page must load the local bundle and nothing else"
# The bundle only helps if it is the one the page loads, so a CDN URL coming back into the page fails
# the build here instead of reaching production.
if grep -q "cdn.jsdelivr.net" "$ROOT/wallet/web/index.html"; then
  echo "[X] wallet/web/index.html still calls a CDN, so the local bundle would achieve nothing."; exit 4
fi
if ! grep -qF "import(\"./vendor/$NAME\")" "$ROOT/wallet/web/index.html"; then
  echo "[X] wallet/web/index.html does not load ./vendor/$NAME, the bundle built here."; exit 4
fi
echo "   [OK] index.html loads ./vendor/$NAME, 0 CDN calls"
page_version "$ROOT/wallet/web/index.html" write > "$WORK/version.json" || exit 4
# Throwaway page for the browser test below: identical to the served page but outside the web root,
# so a test in progress is never mistaken for the deployed page. It is derived, never edited by hand.
cp "$ROOT/wallet/web/index.html" "$ROOT/wallet/web/_vendor-test.html"
cp "$WORK/version.json" "$ROOT/wallet/web/version.json" || { echo "[X] wallet/web/version.json cannot be written"; exit 2; }
echo "   [OK] version.json names the script of the page"

# Three outcomes here, not two. The next two sections publish into `sites/` and read its `_headers` files. That tree is
# absent from a published clone, where this script would otherwise create it and then fail with exit 6, reporting a
# defect where there is only an absence.
# A third party's goal is already met above (vendored bundle, no CDN, SHA-256 printed below).
# Wherever `sites/wallet/` exists, a missing `_headers` is a real defect and still fails hard.
if [ -d "$ROOT/sites/wallet" ]; then
echo "## 6) publication: sites/wallet/ and, while it is there, sites/app/wallet/: copy, never edit"
# `sites/wallet/` is the source of wallet.dendranetwork.com. `sites/app/wallet/` gives the same page at the old address,
# until sites/app/_redirects sends it to the new one. The single source stays `wallet/web/`. The assembly
# (deploy/site/assemble.py) then writes sites/dist/ with the header partial in place; it refuses
# any change to the inline script bytes, so the digest checked in step 7 is that of the served page.
#
# The comparison runs before the copy: after `cp` the two files are equal whatever happened. A
# difference found first means someone edited the published copy instead of its source, and copying
# over it would silently destroy that edit, so the script stops and asks for an explicit decision.
publish() { # folder, relative to the repository
  local site="$ROOT/$1"
  mkdir -p "$site/vendor"
  if [ -f "$site/index.html" ] && ! cmp -s "$ROOT/wallet/web/index.html" "$site/index.html"; then
    echo "[X] $1/index.html differs from its source wallet/web/index.html:"
    diff -u "$ROOT/wallet/web/index.html" "$site/index.html" | head -40 | sed "s/^/      /" || true
    if [ "${WALLET_SYNC:-0}" != "1" ]; then
      echo "    The published page is derived. Port the difference into wallet/web/index.html (the"
      echo "    source) and run again, or overwrite the copy from the source on purpose:"
      echo "        WALLET_SYNC=1 bash wallet/build-vendor.sh"
      exit 5
    fi
    echo "   [!] WALLET_SYNC=1: the published copy is overwritten from the source."
  fi
  cp "$ROOT/wallet/web/index.html" "$site/index.html"
  cp "$ROOT/wallet/web/version.json" "$site/version.json"
  cp "$OUT/$NAME"                  "$site/vendor/$NAME"
  echo "   [OK] $1/ synchronised (page + version.json + bundle)"
}
publish sites/wallet
if [ -d "$ROOT/sites/app/wallet" ]; then publish sites/app/wallet; fi

echo "## 7) guard: the policy each address applies to the page must name its inline script, and nothing else"
# The wallet page has its own policy, which names its single inline script by SHA-256 instead of
# allowing every inline script. The digest lives in a `_headers` file, and only this check ties the two
# files together. A stale digest stops the page from running at all, so it must be caught here.
#
# The check parses the file instead of grepping for the digest. A grep only proves the string exists:
# it stayed green with 'unsafe-inline' added beside the digest, and with the rules of the page deleted
# and the digest left in a comment. So the file is parsed into blocks by path and directives by name,
# the rule that binds the wallet URLs is selected, and its script-src is read token by token. Step 7b
# replays those two states against the guard.
cat > csp_check.cjs <<'EOF'
"use strict";
// usage: node csp_check.cjs <page.html> [<_headers> <folder URL of the page>]
//   page only            -> checks the page, prints "OK <digest>"
//   page + headers + URL -> also checks the policy that binds the wallet URLs
// failure: prints "FAIL:<reason>" on stdout, the explanation on stderr, exits 1.
const fs = require("fs"), crypto = require("crypto");
const PAGE = process.argv[2], HEADERS = process.argv[3], FOLDER = process.argv[4];
let LF = null;
function die(reason, msg) {
  console.log("FAIL:" + reason);
  console.error("    " + msg);
  if (LF) {
    console.error("    The script-src of the rules serving " + (FOLDER || "the page") + " must carry this, quotes included:");
    console.error("        '" + LF + "'");
  }
  process.exit(1);
}

/* ---------- 1. the page ---------------------------------------------------------------- */
const src = fs.readFileSync(PAGE, "utf8");
// Count every script element: a second inline script placed before the module is just as uncovered
// by the digest as one placed after it, and runs under the same policy.
const scripts = (src.match(/<script\b/gi) || []).length;
if (scripts !== 1) die("script-count", "the page holds " + scripts + " <script> element(s); one digest covers exactly one, wherever the others sit.");
// A hash-based script-src refuses inline event-handler attributes and javascript: URLs outright,
// which would leave the deployed page half broken, so both are caught here.
const handlers = (src.match(/<[a-z][^>]*\son[a-z]+\s*=/gi) || []).length;
if (handlers) die("inline-handler", handlers + " inline event-handler attribute(s): a hash-based script-src refuses them.");
const jsurl = (src.match(/javascript:/gi) || []).length;
if (jsurl) die("javascript-url", jsurl + " javascript: URL(s): a hash-based script-src refuses them.");

const OPEN = "<script type=\"module\">";
const a = src.indexOf(OPEN), b = src.indexOf("</script>", a);
if (a < 0 || b < 0) die("no-module", "no inline module script found in " + PAGE);
const body = src.slice(a + OPEN.length, b).replace(/\r\n/g, "\n");
const h = x => "sha256-" + crypto.createHash("sha256").update(x, "utf8").digest("base64");
// One digest, taken with LF line endings: a browser turns CRLF into LF before it takes the digest of a script, so a
// page checked out with CRLF endings runs under the same line.
LF = h(body);
if (!HEADERS) { console.log("OK " + LF); process.exit(0); }

/* ---------- 2. the policy file ---------------------------------------------------------- */
// Grammar: a line with no leading whitespace is a path; the indented "Name: value" lines under it
// are that path's headers. Full-line comments are stripped first, so a digest kept in a comment
// satisfies nothing.
const blocks = [];
let cur = null;
for (const raw of fs.readFileSync(HEADERS, "utf8").split(/\r?\n/)) {
  if (/^\s*#/.test(raw) || !raw.trim()) continue;
  if (!/^\s/.test(raw)) { cur = { path: raw.trim(), headers: {} }; blocks.push(cur); continue; }
  const i = raw.indexOf(":");
  if (i < 0 || !cur) continue;
  const name = raw.slice(0, i).trim().toLowerCase(), val = raw.slice(i + 1).trim();
  // The same header twice in one block: the platform sends both and the browser enforces both.
  cur.headers[name] = cur.headers[name] ? cur.headers[name] + ", " + val : val;
}
const toRe = p => new RegExp("^" + p
  .replace(/[.+^${}()|[\]\\?]/g, "\\$&")
  .replace(/:[A-Za-z_][A-Za-z0-9_]*/g, "[^/]+")
  .replace(/\*/g, ".*") + "$");
const literal = p => p.replace(/\*/g, "").replace(/:[A-Za-z_][A-Za-z0-9_]*/g, "").length;

// The page is fetched at both of these; a rule matching one is not guaranteed to match the other.
const URLS = [FOLDER, FOLDER + "index.html"];
// Tokens that undo the digest. 'strict-dynamic' is listed on purpose: with it, the hashed script may
// load any further script, on the page where a seed is typed.
const LOOSE = ["'unsafe-inline'", "'unsafe-eval'", "'strict-dynamic'", "'unsafe-hashes'", "*", "data:", "blob:", "http:", "https:"];

for (const url of URLS) {
  const hits = blocks.filter(x => toRe(x.path).test(url) && x.headers["content-security-policy"]);
  // No rule means the platform default, which is no policy at all.
  if (!hits.length) die("no-rule", "no rule of the _headers file carries a Content-Security-Policy for " + url + ".");
  // The binding rule is the most specific match. If the platform applies only the most specific rule,
  // it is this one; if it merges every matching rule, the browser enforces the intersection, which is
  // at least as strict as this one.
  const top = Math.max.apply(null, hits.map(x => literal(x.path)));
  for (const blk of hits.filter(x => literal(x.path) === top)) {
    const dirs = {};
    for (const part of blk.headers["content-security-policy"].split(";")) {
      const t = part.trim().split(/\s+/).filter(Boolean);
      if (t.length) dirs[t[0].toLowerCase()] = t.slice(1);
    }
    // Read the policy as the browser does: with no script-src it falls back to default-src.
    const eff = dirs["script-src"] || dirs["default-src"];
    const which = dirs["script-src"] ? "script-src" : "default-src (script-src absent; the browser falls back to it)";
    if (!eff) die("no-script-src", blk.path + " has neither script-src nor default-src, so nothing constrains a script on " + url + ".");
    // Browsers treat CSP keywords and schemes as ASCII case-insensitive, so this comparison does too:
    // with 'UNSAFE-INLINE' in script-src, a case-sensitive check answered OK while the browser ran the
    // inline script. The digest comparison below stays case-sensitive, because base64 is.
    const effLower = eff.map(t => t.toLowerCase());
    for (const bad of LOOSE) {
      if (effLower.indexOf(bad) >= 0) die("loose-" + bad.replace(/\W/g, ""), blk.path + ": " + which + " contains " + bad + " for " + url + ", which lets an inline script run next to the seed whatever the digest.");
    }
    if (eff.indexOf("'" + LF + "'") < 0) {
      die("digest-missing", blk.path + ": " + which + " does not name this page's script for " + url + ".");
    }
  }
}
console.log("OK " + LF);
EOF

bench () { # $1 = label, $2 = page, $3 = headers ("-" = none), $4 = folder URL, $5 = expected verdict
  local out rc=0 exp="$5"
  if [ "$3" = "-" ]; then out="$(node csp_check.cjs "$2" 2>/dev/null)" || rc=$?
  else                    out="$(node csp_check.cjs "$2" "$3" "$4" 2>/dev/null)" || rc=$?; fi
  out="$(printf '%s' "$out" | awk '{print $1}')"
  if [ "$out" = "$exp" ]; then printf '      [ok]   %-52s -> %s\n' "$1" "$out"
  else printf '      [FAIL] %-52s -> %s (expected %s)\n' "$1" "$out" "$exp"; BENCH_FAIL=1; fi
}

guard_policy() { # folder of the page, _headers file, folder URL, verdict once the rules of the page are deleted
  local page="$ROOT/$1/index.html" headers="$ROOT/$2" url="$3" digest
  [ -f "$headers" ] || { echo "[X] $2 is missing: $1/ would be served without its own policy."; exit 6; }
  # The digest first, from the page alone: it is what the mutations below have to be built from, and
  # the page-level checks (one script, no handler attribute, no javascript: URL) gate everything after.
  digest="$(node csp_check.cjs "$page")" || { echo "[X] $1/index.html cannot be covered by a single digest (reason above)."; exit 6; }
  digest="${digest#OK }"
  if [ "$(cat "$ROOT/$1/version.json" 2>/dev/null)" != "{\"script\":\"$digest\"}" ]; then
    echo "[X] $1/version.json does not name $digest, the script of the page beside it: that page would sign nothing."
    exit 6
  fi

  echo "   ## 7b) $2: bench of the guard itself: it must fail on what it exists to forbid"
  # Each case below is a state that must not ship; the bench asserts the guard refuses it for the right
  # reason. The first two are the states in which a grep for the digest stayed green.
  BENCH_FAIL=0
  # (a) 'unsafe-inline' put back beside the digest: the digest is still in the right rules, and the
  #     policy no longer forbids anything.
  sed "s|script-src 'self' 'sha256-|script-src 'self' 'unsafe-inline' 'sha256-|g" "$headers" > h_unsafe
  # (b) the rules of the page deleted, the digest archived in a comment: the string survives, the rule does
  #     not. At the old address the page falls back to the policy of the site, which names no digest before the
  #     assembly; at the new one there is no other rule.
  awk -v p="$url" 'BEGIN{keep=1} /^[^ \t#]/ {keep = (index($0, p) != 1)} keep {print}' "$headers" > h_comment
  printf "#   archived digest: '%s'\n" "$digest" >> h_comment
  # (c) a digest gone stale, the failure this step was first written for.
  sed "s|'$digest'|'sha256-AAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAA='|" "$headers" > h_stale
  # (d) script-src dropped from the rules: the browser falls back to default-src, which names
  #     no digest. A checker that only looks at script-src reports nothing here.
  sed "s|script-src 'self' 'sha256-[^;]*; ||" "$headers" > h_nosrc
  # (e) a second inline script inserted before the module: outside the digest, inside the same policy.
  awk '/<script type="module">/ && !d {print "<script>window.__x=1;</script>"; d=1} 1' "$page" > p_two.html
  # (f) the same defeat as (a) in upper case. Browsers read CSP keywords case-insensitively, so
  #     `script-src 'self' 'UNSAFE-INLINE'` runs the inline script; a case-sensitive check missed it.
  sed "s|script-src 'self' 'sha256-|script-src 'self' 'UNSAFE-INLINE' 'sha256-|g" "$headers" > h_upper
  # (g) the page checked out with CRLF endings: the browser reads the same script, so the same line covers it.
  sed 's/$/\r/' "$page" > p_crlf.html

  bench "untouched page + untouched _headers"              "$page"     "$headers" "$url" "OK"
  bench "(a) 'unsafe-inline' back beside the digest"       "$page"     h_unsafe   "$url" "FAIL:loose-unsafeinline"
  bench "(b) the page's rules deleted, digest in a comment" "$page"    h_comment  "$url" "$4"
  bench "(c) the digest is stale"                          "$page"     h_stale    "$url" "FAIL:digest-missing"
  bench "(d) script-src dropped, default-src takes over"   "$page"     h_nosrc    "$url" "FAIL:digest-missing"
  bench "(e) a second <script> before the module"          p_two.html  "-"        "$url" "FAIL:script-count"
  bench "(f) 'UNSAFE-INLINE' in upper case"                "$page"     h_upper    "$url" "FAIL:loose-unsafeinline"
  bench "(g) the page with CRLF endings"                   p_crlf.html "$headers" "$url" "OK"
  # stdout carries the verdict, stderr the explanation and the line to paste: only stdout is muted.
  if ! node csp_check.cjs "$page" "$headers" "$url" >/dev/null; then
    echo "[X] the policy $2 applies to $url does not cover the page served there (reason above)."
    exit 6
  fi
  if [ "$BENCH_FAIL" != 0 ]; then
    echo "[X] the policy guard accepts a state it exists to forbid, so it cannot vouch for $2."
    exit 6
  fi
  echo "   [OK] $url names this page's script, with no token that undoes it"
}
guard_policy sites/wallet sites/wallet/_headers / "FAIL:no-rule"
if [ -d "$ROOT/sites/app/wallet" ]; then guard_policy sites/app/wallet sites/app/_headers /wallet/ "FAIL:digest-missing"; fi
else
  echo "## 6-7) publication under sites/ and the policy guard -- [not measured]"
  echo "   sites/wallet/ is not in this tree, which is expected in a published clone: the site"
  echo "   is hosted separately with its own headers. This run did establish the rest: the"
  echo "   bundle is vendored, loads no CDN, and its SHA-256 is printed below so that a third"
  echo "   party can reproduce it."
fi

echo
echo "============================================================"
echo " Written : $OUT/$NAME"
echo " Size    : $(wc -c < "$OUT/$NAME") B"
echo " SHA256  : $(sha256sum "$OUT/$NAME" | cut -d' ' -f1)"
echo
echo " Required manual step: browser test (Node is no substitute):"
echo "   cd $ROOT/wallet/web && python3 -m http.server --bind 127.0.0.1 8899"
echo "   then open http://localhost:8899/_vendor-test.html and check, in this order:"
echo "     a) create a wallet -> 24 words displayed"
echo "     b) import it in another tab -> same address"
echo "     c) query the balance -> the network answers"
echo "     d) click Lock -> the 24 words and the import box are empty, not merely hidden"
echo "     e) create a wallet again, follow a link in the top nav and press Back ->"
echo "        the 24 words are gone and window.__pendingMnemonic is null (console)"
echo "     f) create a wallet, switch to another window, come back -> the 24 words are still there"
echo "     g) browser console -> no error"
echo "   (b) is the test that matters for the bundle: it shows derivation works in the browser,"
echo "   not only under Node. (d), (e) and (f) matter for the page. (e) cannot be replaced by"
echo "   reading the code: the back/forward cache restores a live document, and the test needs a"
echo "   server that does not send Cache-Control: no-store, since that header disables the cache"
echo "   and makes the test pass for the wrong reason. (f) is the other half: erasing a phrase"
echo "   its owner has not written down yet also does harm, so leaving the page wipes it and"
echo "   looking away does not."
echo "============================================================"
