#!/usr/bin/env bash
# Read the plans a tree can apply without running its updater.
PLAN_NAME_RE='^[A-Za-z0-9._-]{1,128}$'

# plans_of_tree <tree> -> PLANS (space-separated), PLANS_STATE (read|none|unreadable), PLANS_WHY: the plan names the
# tree's binary can apply, read from chain/app/upgrades.go, the variable upgradePlans. Its items are string
# literals or constants declared in that file (const X = "name", alone or in a const block). Any other item, a name
# outside PLAN_NAME_RE, or no such variable, is unreadable: a halt is never matched against a guessed list.
plans_of_tree(){
  local f="$1/chain/app/upgrades.go" out l p
  PLANS=""; PLANS_STATE=unreadable; PLANS_WHY=""
  if [ ! -e "$1/chain" ]; then f="$1/chain/app/upgrades.go"; fi
  [ -r "$f" ] || { PLANS_WHY="app/upgrades.go is not readable in the supplied tree"; return 0; }
  out="$(tr -d '\r' < "$f" | awk '
    function trim(s) { sub(/^[[:blank:]]+/, "", s); sub(/[[:blank:]]+$/, "", s); return s }
    { l = $0; sub(/[/][/].*$/, "", l) }
    inconst && l ~ /^[[:blank:]]*[)]/ { inconst = 0 }
    l ~ /^const[[:blank:]]*[(][[:blank:]]*$/ { inconst = 1; next }
    {
      c = ""
      if (l ~ /^const[[:blank:]]+/) { c = l; sub(/^const[[:blank:]]+/, "", c) } else if (inconst) c = l
      if (c ~ /^[[:blank:]]*[A-Za-z_][A-Za-z0-9_]*[[:blank:]]*(string[[:blank:]]*)?=[[:blank:]]*"[^"]*"[[:blank:]]*$/) {
        name = trim(c); sub(/[^A-Za-z0-9_].*$/, "", name)
        val = c; sub(/^[^"]*"/, "", val); sub(/"[[:blank:]]*$/, "", val)
        cst[name] = val
      }
    }
    invar { body = body " " l; if (l ~ /[}]/) { invar = 0; done = 1 }; next }
    l ~ /^var[[:blank:]]+upgradePlans[[:blank:]]*=[[:blank:]]*[[][]][[:blank:]]*string[[:blank:]]*[{]/ {
      found = 1; body = l; sub(/^[^{]*[{]/, "", body)
      if (body ~ /[}]/) done = 1; else invar = 1
      next
    }
    l ~ /^var[[:blank:]]+upgradePlans[[:blank:]]+[[][]][[:blank:]]*string[[:blank:]]*$/ { found = 1; done = 1; body = ""; next }
    END {
      if (!found || !done) { print "ERR it declares no var upgradePlans = []string{...}"; exit }
      sub(/[}].*$/, "", body)
      n = split(body, it, ",")
      for (i = 1; i <= n; i++) {
        x = trim(it[i])
        if (x == "") continue
        if (x ~ /^"[^"]*"$/) { print "PLAN " substr(x, 2, length(x) - 2); continue }
        if (x ~ /^[A-Za-z_][A-Za-z0-9_]*$/ && (x in cst)) { print "PLAN " cst[x]; continue }
        print "ERR an item of upgradePlans is neither a string literal nor a constant of the file: " x
        exit
      }
    }')"
  case "$out" in
    *"ERR "*) PLANS_WHY="app/upgrades.go: $(printf '%s\n' "$out" | sed -n 's/^ERR //p' | head -1)"; return 0 ;;
  esac
  while IFS= read -r l; do
    [ -n "$l" ] || continue
    p="${l#PLAN }"
    [[ $p =~ $PLAN_NAME_RE ]] || { PLANS=""; PLANS_WHY="a name in upgradePlans is outside the alphabet this kit reads (letters, digits and . _ -): $p"; return 0; }
    PLANS="${PLANS:+$PLANS }$p"
  done <<< "$out"
  if [ -n "$PLANS" ]; then PLANS_STATE="read"; else PLANS_STATE=none; PLANS_WHY="upgradePlans of the staged tree is empty"; fi
}

if [ "${BASH_SOURCE[0]}" = "$0" ]; then
  if [ "$#" -ne 1 ] || [ -z "$1" ]; then
    printf 'Usage: %s <source tree>\n' "${0##*/}" >&2
    exit 3
  fi
  plans_of_tree "$1"
  printf 'plans_state=%s\nplans=%s\nplans_why=%s\n' "$PLANS_STATE" "$PLANS" "$PLANS_WHY"
  case "$PLANS_STATE" in read) exit 0 ;; none) exit 2 ;; *) exit 3 ;; esac
fi
